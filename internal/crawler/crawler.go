package crawler

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v6"
	"github.com/temoto/robotstxt"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"

	"github.com/MCSeekeri/scp-offline/internal/extract"
	"github.com/MCSeekeri/scp-offline/internal/model"
	"github.com/MCSeekeri/scp-offline/internal/sitemap"
	"github.com/MCSeekeri/scp-offline/internal/store"
	"github.com/MCSeekeri/scp-offline/internal/urlutil"
	"github.com/MCSeekeri/scp-offline/internal/warcutil"
)

const defaultUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"

var defaultBlockedScriptHosts = []string{
	"s.nitropay.com", "doubleclick.net", "googletagmanager.com", "google-analytics.com",
	"ad-delivery.net", "btloader.com", "consent.nit.ro", "onesignal.com", "zh.xjo.ch",
	"dun.163.com", "music.163.com", "bilibili.com", "bilivideo.com", "fbcdn.net",
	"vimeocdn.com", "vimeo.com", "player.vimeo.com", "soundcloud.com", "scpdb.org", "avn.sh",
	"youtube.com", "youtube-nocookie.com", "twitter.com", "platform.twitter.com", "facebook.com", "disqus.com",
}

type Config struct {
	DataDir              string
	SitemapURL           string
	URLFile              string
	SeedURL              string
	MaxDepth             int
	PagesOnly            bool
	IncludeThreads       bool
	GoogleFonts          string
	RespectRobots        bool
	RetryFailed          bool
	RetrySkipped         bool
	Incremental          bool
	UserAgent            string
	PageConcurrency      int
	AssetConcurrency     int
	PageRPS              float64
	AssetRPS             float64
	AssetHostConcurrency int
	MaxAttempts          int
	AttemptTimeout       time.Duration
	MaxBodyBytes         int64
	MaxParseBytes        int64
	WarcMaxFileSize      int64
	BlockScriptHosts     []string
	Logger               *log.Logger
}

func (c Config) withDefaults() Config {
	if c.DataDir == "" {
		c.DataDir = "data"
	}
	if c.PageConcurrency <= 0 {
		c.PageConcurrency = 10
	}
	if c.AssetConcurrency <= 0 {
		c.AssetConcurrency = 10
	}
	if c.PageRPS <= 0 {
		c.PageRPS = 10
	}
	if c.AssetRPS <= 0 {
		c.AssetRPS = 16
	}
	if c.AssetHostConcurrency <= 0 {
		c.AssetHostConcurrency = 4
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 4
	}
	if c.AttemptTimeout <= 0 {
		c.AttemptTimeout = 60 * time.Second
	}
	if c.MaxBodyBytes <= 0 {
		c.MaxBodyBytes = 512 << 20
	}
	if c.MaxParseBytes <= 0 {
		c.MaxParseBytes = 32 << 20
	}
	if c.WarcMaxFileSize <= 0 {
		c.WarcMaxFileSize = 1 << 30
	}
	if c.UserAgent == "" {
		c.UserAgent = defaultUserAgent
	}
	if c.Logger == nil {
		c.Logger = log.New(os.Stderr, "", log.LstdFlags)
	}
	if c.BlockScriptHosts == nil {
		c.BlockScriptHosts = append([]string(nil), defaultBlockedScriptHosts...)
	}
	return c
}

type robotsEntry struct {
	data *robotstxt.RobotsData
}

type pageSeed struct {
	URL   string
	Depth int
}

type fetchResult struct {
	FinalURL        string
	TempPath        string
	WireSize        int64
	SHA256          string
	StatusCode      int
	ContentType     string
	ContentEncoding string
}

type httpStatusError struct {
	status     int
	url        string
	retryAfter time.Duration
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d for %s", e.status, e.url)
}
func (e *httpStatusError) retryable() bool {
	return e.status == 408 || e.status == 425 || e.status == 429 || e.status >= 500
}

type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

var errTooLarge = errors.New("body exceeds max size")

func isGoogleFontsCSSHost(host string) bool {
	switch strings.ToLower(host) {
	case "fonts.googleapis.com", "fonts.googleapis.cn":
		return true
	}
	return false
}

type Crawler struct {
	cfg          Config
	store        *store.Store
	writer       *gowarc.FileWriter
	client       *http.Client
	assetClient  *http.Client
	metaClient   *http.Client
	pageLimiter  *rate.Limiter
	assetLimiter *rate.Limiter

	pageQ  *urlQueue
	assetQ *urlQueue

	known   map[string]struct{}
	knownMu sync.Mutex

	sitemapLastMod map[string]time.Time
	sitemapURLs    map[string]struct{}

	hostMu   sync.Mutex
	hostSems map[string]chan struct{}

	robotsMu sync.RWMutex
	robots   map[string]robotsEntry
	robotsSF singleflight.Group

	blockedScript map[string]bool
	tmpDir        string

	depthMode      bool
	depthHost      string
	depthPush      func(string) bool
	nextLevelMu    sync.Mutex
	nextLevelPages []string

	wg       sync.WaitGroup
	workerWG sync.WaitGroup

	cancel   context.CancelFunc
	errMu    sync.Mutex
	firstErr error

	pagesDone  atomic.Int64
	assetsDone atomic.Int64
	failed     atomic.Int64
	skipped    atomic.Int64
}

func (c *Crawler) logf(format string, args ...any) {
	c.cfg.Logger.Printf(format, args...)
}

func (c *Crawler) fail(err error) {
	if err == nil {
		return
	}
	c.errMu.Lock()
	if c.firstErr == nil {
		c.firstErr = err
	}
	c.errMu.Unlock()
	if c.cancel != nil {
		c.cancel()
	}
}

func (c *Crawler) fatalErr() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.firstErr
}

func (c *Crawler) isBlockedHost(host string) bool {
	host = strings.ToLower(host)
	for b := range c.blockedScript {
		if host == b || strings.HasSuffix(host, "."+b) {
			return true
		}
	}
	return false
}

func (c *Crawler) allowedByRobots(ctx context.Context, rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return true
	}
	key := u.Scheme + "://" + u.Host
	c.robotsMu.RLock()
	entry, ok := c.robots[key]
	c.robotsMu.RUnlock()
	if !ok {
		v, _, _ := c.robotsSF.Do(key, func() (any, error) {
			c.robotsMu.RLock()
			e, ok := c.robots[key]
			c.robotsMu.RUnlock()
			if ok {
				return e, nil
			}
			e = robotsEntry{data: c.fetchRobots(ctx, key)}
			c.robotsMu.Lock()
			c.robots[key] = e
			c.robotsMu.Unlock()
			return e, nil
		})
		entry, _ = v.(robotsEntry)
	}
	if entry.data == nil {
		return true
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return entry.data.TestAgent(path, c.cfg.UserAgent)
}

func (c *Crawler) fetchRobots(ctx context.Context, base string) *robotstxt.RobotsData {
	rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, base+"/robots.txt", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := c.metaClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil
	}
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil
		}
		data, err = io.ReadAll(io.LimitReader(gz, 2<<20))
		gz.Close()
		if err != nil {
			return nil
		}
	}
	rd, err := robotstxt.FromStatusAndBytes(resp.StatusCode, data)
	if err != nil {
		return nil
	}
	return rd
}

func (c *Crawler) acquireHost(ctx context.Context, host string) (func(), error) {
	c.hostMu.Lock()
	ch := c.hostSems[host]
	if ch == nil {
		ch = make(chan struct{}, c.cfg.AssetHostConcurrency)
		c.hostSems[host] = ch
	}
	c.hostMu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Run performs (or resumes) the crawl. It returns context.Canceled when the
// caller's context is cancelled, leaving remaining work persisted in the store.
func (c *Crawler) Run(ctx context.Context) error {
	c.cfg = c.cfg.withDefaults()
	cfg := c.cfg
	switch cfg.GoogleFonts {
	case "", "compact":
		cfg.GoogleFonts = "compact"
	case "sliced":
	default:
		return fmt.Errorf("invalid -google-fonts value %q (want compact or sliced)", cfg.GoogleFonts)
	}
	c.cfg = cfg
	c.blockedScript = map[string]bool{}
	for _, h := range cfg.BlockScriptHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			c.blockedScript[h] = true
		}
	}
	c.tmpDir = filepath.Join(cfg.DataDir, "tmp")
	for _, d := range []string{cfg.DataDir, c.tmpDir, filepath.Join(cfg.DataDir, "warcs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		return err
	}
	c.store = st
	defer st.Close()

	// No other crawler can hold this data dir now (bbolt lock). Clean stale
	// temp bodies and salvage WARC files left under .open by a crash.
	if err := os.RemoveAll(c.tmpDir); err == nil {
		_ = os.MkdirAll(c.tmpDir, 0o755)
	}
	if err := warcutil.RecoverOpenFiles(filepath.Join(cfg.DataDir, "warcs"), c.logf); err != nil {
		c.logf("warning: recover open WARC files: %v", err)
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   32,
		MaxConnsPerHost:       16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 45 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
	}
	defer transport.CloseIdleConnections()
	c.client = &http.Client{
		Transport: transport,
		Jar:       jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	c.metaClient = &http.Client{Transport: transport, Jar: jar, Timeout: 60 * time.Second}
	// Assets use HTTP/1.1 with multiple connections per host: many image/font
	// hosts perform better than multiplexing everything over one HTTP/2
	// connection, and it lets the per-host semaphore actually run parallel
	// streams on separate TCP connections.
	assetTransport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   64,
		MaxConnsPerHost:       64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 45 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
	}
	defer assetTransport.CloseIdleConnections()
	c.assetClient = &http.Client{
		Transport: assetTransport,
		Jar:       jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	c.pageLimiter = rate.NewLimiter(rate.Limit(cfg.PageRPS), max(1, cfg.PageConcurrency))
	c.assetLimiter = rate.NewLimiter(rate.Limit(cfg.AssetRPS), max(1, cfg.AssetConcurrency))

	writer, err := warcutil.NewWriter(filepath.Join(cfg.DataDir, "warcs"), "scp-", cfg.WarcMaxFileSize, "scpcrawl/1.0")
	if err != nil {
		return err
	}
	c.writer = writer

	c.known = map[string]struct{}{}
	c.hostSems = map[string]chan struct{}{}
	c.robots = map[string]robotsEntry{}
	c.sitemapLastMod = map[string]time.Time{}
	c.sitemapURLs = map[string]struct{}{}

	var seeds []string
	if cfg.SeedURL != "" {
		if cfg.Incremental {
			writer.Close()
			return fmt.Errorf("-incremental requires sitemap-based seeds (do not combine with -seed-url or -url-file)")
		}
		if _, ok := urlutil.Normalize(cfg.SeedURL); !ok {
			writer.Close()
			return fmt.Errorf("invalid -seed-url %q", cfg.SeedURL)
		}
		seeds = []string{cfg.SeedURL}
		c.logf("using seed URL %s", cfg.SeedURL)
	} else if cfg.URLFile != "" {
		if cfg.Incremental {
			writer.Close()
			return fmt.Errorf("-incremental requires sitemap-based seeds (do not combine with -seed-url or -url-file)")
		}
		seeds, err = readURLFile(cfg.URLFile)
		if err != nil {
			writer.Close()
			return err
		}
		c.logf("loaded %d URLs from %s", len(seeds), cfg.URLFile)
	} else {
		entries, lerr := sitemap.LoadEntries(ctx, c.metaClient, cfg.SitemapURL, cfg.UserAgent, cfg.IncludeThreads)
		if lerr != nil {
			writer.Close()
			return fmt.Errorf("load sitemap: %w", lerr)
		}
		seeds = make([]string, 0, len(entries))
		for _, e := range entries {
			seeds = append(seeds, e.URL)
			c.sitemapURLs[e.URL] = struct{}{}
			if !e.LastMod.IsZero() {
				c.sitemapLastMod[e.URL] = e.LastMod
			}
		}
		c.logf("loaded %d unique URLs from sitemap %s (%d with lastmod)",
			len(seeds), cfg.SitemapURL, len(c.sitemapLastMod))
	}

	now := time.Now().UTC()
	var initialPages []pageSeed
	var initialAssets []string
	var resetItems []model.Item
	var deleteCandidates []model.Item
	incrementalChanges := 0
	revivedPages := 0
	if err := c.store.ForEach(func(it model.Item) error {
		c.known[it.URL] = struct{}{}
		if cfg.Incremental && it.Kind == model.KindPage {
			_, inSitemap := c.sitemapURLs[it.URL]
			if it.Status == model.StatusDeleted {
				if !inSitemap {
					return nil
				}
				// A previously deleted page reappeared in the sitemap.
				it.Status = model.StatusPending
				it.Attempts = 0
				it.Error = ""
				it.HTTPStatus = 0
				it.UpdatedAt = now
				it.InSitemap = true
				if lm, ok := c.sitemapLastMod[it.URL]; ok {
					it.SitemapLastMod = lm
				}
				resetItems = append(resetItems, it)
				initialPages = append(initialPages, pageSeed{URL: it.URL, Depth: it.Depth})
				revivedPages++
				return nil
			}
			if it.Status == model.StatusDone && inSitemap {
				if lm, ok := c.sitemapLastMod[it.URL]; ok && shouldRefetchIncremental(it, lm) {
					it.Status = model.StatusPending
					it.Attempts = 0
					it.Error = ""
					it.HTTPStatus = 0
					it.UpdatedAt = now
					it.SitemapLastMod = lm
					it.InSitemap = true
					resetItems = append(resetItems, it)
					initialPages = append(initialPages, pageSeed{URL: it.URL, Depth: it.Depth})
					incrementalChanges++
					return nil
				}
			}
			if it.Status == model.StatusDone && !inSitemap && !isDynamicNonSitemapPage(it.URL) {
				// Absent from sitemap: confirm HTTP 404/410 before deleting, so
				// live orphan pages are not lost.
				deleteCandidates = append(deleteCandidates, it)
				return nil
			}
		}
		switch it.Status {
		case model.StatusDone, model.StatusDeleted:
			return nil
		case model.StatusSkipped:
			if !cfg.RetrySkipped {
				return nil
			}
			it.Attempts = 0
			it.Error = ""
			it.HTTPStatus = 0
			it.Status = model.StatusPending
			it.UpdatedAt = now
			resetItems = append(resetItems, it)
		case model.StatusFailed:
			if !cfg.RetryFailed {
				return nil
			}
			it.Attempts = 0
			it.Error = ""
			it.HTTPStatus = 0
			it.Status = model.StatusPending
			it.UpdatedAt = now
			resetItems = append(resetItems, it)
		default:
			if it.Status == "" {
				it.Status = model.StatusPending
			}
		}
		if it.Kind == model.KindPage {
			initialPages = append(initialPages, pageSeed{URL: it.URL, Depth: it.Depth})
		} else {
			initialAssets = append(initialAssets, it.URL)
		}
		return nil
	}); err != nil {
		writer.Close()
		return fmt.Errorf("load state: %w", err)
	}
	if len(resetItems) > 0 {
		if err := c.store.PutMany(resetItems); err != nil {
			writer.Close()
			return fmt.Errorf("reset failed items: %w", err)
		}
	}
	deletedPages := 0
	if len(deleteCandidates) > 0 {
		var delUpdates []model.Item
		for _, it := range deleteCandidates {
			if ctx.Err() != nil {
				writer.Close()
				return ctx.Err()
			}
			gone, perr := c.probeGone(ctx, it.URL)
			if perr != nil {
				c.logf("incremental: probe %s failed (kept): %v", it.URL, perr)
				continue
			}
			if !gone {
				c.logf("incremental: sitemap-missing page still live (kept): %s", it.URL)
				continue
			}
			it.Status = model.StatusDeleted
			it.Error = "removed from sitemap (HTTP 404/410)"
			it.UpdatedAt = now
			delUpdates = append(delUpdates, it)
			c.logf("incremental: page deleted: %s", it.URL)
		}
		if len(delUpdates) > 0 {
			if err := c.store.PutMany(delUpdates); err != nil {
				writer.Close()
				return fmt.Errorf("save deleted items: %w", err)
			}
			deletedPages = len(delUpdates)
		}
	}
	if cfg.Incremental {
		c.logf("incremental: scheduled %d changed, revived %d, deleted %d page(s)", incrementalChanges, revivedPages, deletedPages)
		if err := c.writeDeletedURLs(); err != nil {
			writer.Close()
			return err
		}
	}

	var newItems []model.Item
	for _, raw := range seeds {
		u, ok := urlutil.Normalize(raw)
		if !ok {
			continue
		}
		if _, exists := c.known[u]; exists {
			continue
		}
		c.known[u] = struct{}{}
		_, inSitemap := c.sitemapURLs[u]
		it := model.Item{URL: u, Kind: model.KindPage, Status: model.StatusPending, UpdatedAt: now, SitemapLastMod: c.sitemapLastMod[u], InSitemap: inSitemap}
		newItems = append(newItems, it)
		initialPages = append(initialPages, pageSeed{URL: u, Depth: 0})
	}
	const putBatch = 1000
	for start := 0; start < len(newItems); start += putBatch {
		end := min(start+putBatch, len(newItems))
		if err := c.store.PutMany(newItems[start:end]); err != nil {
			writer.Close()
			return fmt.Errorf("save seed state: %w", err)
		}
	}

	c.logf("starting crawl: data=%s page_workers=%d asset_workers=%d page_rps=%.1f asset_rps=%.1f per_host=%d attempts=%d respect_robots=%v retry_failed=%v retry_skipped=%v incremental=%v google_fonts=%s seed=%q max_depth=%d pages_only=%v",
		cfg.DataDir, cfg.PageConcurrency, cfg.AssetConcurrency, cfg.PageRPS, cfg.AssetRPS,
		cfg.AssetHostConcurrency, cfg.MaxAttempts, cfg.RespectRobots, cfg.RetryFailed, cfg.RetrySkipped, cfg.Incremental, cfg.GoogleFonts,
		cfg.SeedURL, cfg.MaxDepth, cfg.PagesOnly)

	c.pageQ = newURLQueue()
	c.assetQ = newURLQueue()
	runCtx, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	defer cancel()

	c.depthMode = cfg.MaxDepth > 0
	c.depthHost = ""
	if cfg.SeedURL != "" {
		c.depthHost = normalizeHost(urlutil.Host(cfg.SeedURL))
	}
	if c.depthHost == "" && len(initialPages) > 0 {
		c.depthHost = normalizeHost(urlutil.Host(initialPages[0].URL))
	}

	if !c.depthMode {
		for range cfg.PageConcurrency {
			c.workerWG.Add(1)
			go c.worker(runCtx, c.pageQ)
		}
	}
	for range cfg.AssetConcurrency {
		c.workerWG.Add(1)
		go c.worker(runCtx, c.assetQ)
	}

	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				c.logf("progress: pages_done=%d assets_done=%d failed=%d skipped=%d",
					c.pagesDone.Load(), c.assetsDone.Load(), c.failed.Load(), c.skipped.Load())
			}
		}
	}()

	var runErr error
	if c.depthMode {
		c.wg.Add(len(initialAssets))
		go func() {
			for _, u := range initialAssets {
				if runCtx.Err() != nil || !c.assetQ.push(u) {
					return
				}
			}
		}()
		depthErr := c.runDepthLevels(runCtx, initialPages)
		if depthErr != nil && !errors.Is(depthErr, context.Canceled) {
			runErr = depthErr
		}
		assetsDone := make(chan struct{})
		go func() {
			c.wg.Wait()
			c.assetQ.close()
			close(assetsDone)
		}()
		select {
		case <-assetsDone:
			c.workerWG.Wait()
			if e := c.fatalErr(); e != nil {
				runErr = e
			}
		case <-runCtx.Done():
			c.workerWG.Wait()
			if e := c.fatalErr(); e != nil {
				runErr = e
			} else if ctx.Err() != nil {
				runErr = ctx.Err()
			} else if runErr == nil {
				runErr = runCtx.Err()
			}
		}
	} else {
		c.wg.Add(len(initialPages) + len(initialAssets))
		go func() {
			for _, p := range initialPages {
				if runCtx.Err() != nil || !c.pageQ.push(p.URL) {
					return
				}
			}
			for _, u := range initialAssets {
				if runCtx.Err() != nil || !c.assetQ.push(u) {
					return
				}
			}
		}()

		done := make(chan struct{})
		go func() {
			c.wg.Wait()
			c.pageQ.close()
			c.assetQ.close()
			close(done)
		}()

		select {
		case <-done:
			c.workerWG.Wait()
			runErr = c.fatalErr()
		case <-runCtx.Done():
			c.workerWG.Wait()
			if e := c.fatalErr(); e != nil {
				runErr = e
			} else if ctx.Err() != nil {
				runErr = ctx.Err()
			} else {
				runErr = runCtx.Err()
			}
		}
	}

	if err := writer.Close(); err != nil && runErr == nil {
		runErr = err
	}
	c.writer = nil

	failedFile := filepath.Join(cfg.DataDir, "failed.jsonl")
	if n, err := c.writeFailedFile(failedFile); err != nil {
		c.logf("failed to write %s: %v", failedFile, err)
	} else if n > 0 {
		c.logf("wrote %d failed URLs to %s", n, failedFile)
	}
	c.logSummary()
	if c.depthMode {
		c.logDepthSummary()
	}
	if runErr != nil {
		return runErr
	}
	c.logf("crawl finished: pages_done=%d assets_done=%d failed=%d skipped=%d",
		c.pagesDone.Load(), c.assetsDone.Load(), c.failed.Load(), c.skipped.Load())
	return nil
}

func (c *Crawler) worker(ctx context.Context, q *urlQueue) {
	defer c.workerWG.Done()
	for {
		u, ok := q.pop(ctx)
		if !ok {
			return
		}
		c.handleItem(ctx, u)
		c.wg.Done()
	}
}

func shouldRefetchIncremental(it model.Item, sitemapLastMod time.Time) bool {
	if it.Kind != model.KindPage || it.Status != model.StatusDone || sitemapLastMod.IsZero() {
		return false
	}
	baseline := it.SitemapLastMod
	if baseline.IsZero() {
		// State written before sitemap lastmod tracking existed: the last
		// successful fetch time is the safest available baseline.
		baseline = it.UpdatedAt
	}
	return sitemapLastMod.After(baseline)
}

func isDynamicNonSitemapPage(rawURL string) bool {
	if extract.IsOffsetURL(rawURL) {
		return true
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return true
	}
	if u.RawQuery != "" {
		return true
	}
	p := strings.ToLower(u.Path)
	return strings.Contains(p, ":page-tags") || strings.Contains(p, "/system:") || strings.HasPrefix(p, "/system:")
}

func (c *Crawler) probeGone(ctx context.Context, rawURL string) (bool, error) {
	pctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8")
	resp, err := c.metaClient.Do(req)
	if err != nil {
		return false, err
	}
	// Only the status is needed; do not download the 404 page body.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	resp.Body.Close()
	return resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone, nil
}

func (c *Crawler) writeDeletedURLs() error {
	var urls []string
	if err := c.store.ForEach(func(it model.Item) error {
		if it.Kind == model.KindPage && it.Status == model.StatusDeleted {
			urls = append(urls, it.URL)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("list deleted pages: %w", err)
	}
	sort.Strings(urls)
	var b strings.Builder
	for _, u := range urls {
		b.WriteString(u)
		b.WriteByte('\n')
	}
	path := filepath.Join(c.cfg.DataDir, "deleted-urls.txt")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}

func (c *Crawler) markSkipped(ctx context.Context, it model.Item, reason string) {
	if ctx.Err() != nil {
		return
	}
	it.Status = model.StatusSkipped
	it.Error = reason
	it.UpdatedAt = time.Now().UTC()
	if err := c.store.Put(it); err != nil {
		c.fail(fmt.Errorf("store put skipped %s: %w", it.URL, err))
		return
	}
	c.skipped.Add(1)
}

func (c *Crawler) handleItem(ctx context.Context, rawURL string) {
	it, found, err := c.store.Get(rawURL)
	if err != nil {
		c.fail(fmt.Errorf("store get %s: %w", rawURL, err))
		return
	}
	if !found {
		it = model.Item{URL: rawURL, Kind: model.KindPage, Status: model.StatusPending}
	}
	if ctx.Err() != nil {
		return
	}
	if it.Kind == model.KindJS && c.isBlockedHost(urlutil.Host(rawURL)) {
		c.markSkipped(ctx, it, "blocked script host")
		return
	}
	if c.cfg.RespectRobots && it.Kind == model.KindPage && !c.allowedByRobots(ctx, rawURL) {
		if ctx.Err() != nil {
			return
		}
		c.markSkipped(ctx, it, "disallowed by robots.txt")
		return
	}
	limiter := c.pageLimiter
	if it.Kind != model.KindPage {
		limiter = c.assetLimiter
	}
	res, attempts, ferr := c.fetchWithRetry(ctx, rawURL, it.Kind, it.Referer, limiter)
	if ferr != nil {
		if ctx.Err() != nil || c.fatalErr() != nil {
			return
		}
		it.Status = model.StatusFailed
		it.Attempts = attempts
		it.Error = ferr.Error()
		var he *httpStatusError
		if errors.As(ferr, &he) {
			it.HTTPStatus = he.status
		}
		it.UpdatedAt = time.Now().UTC()
		if err := c.store.Put(it); err != nil {
			c.fail(fmt.Errorf("store put failed %s: %w", rawURL, err))
			return
		}
		c.failed.Add(1)
		c.logf("FAILED %s (%s) attempts=%d: %v", rawURL, it.Kind, attempts, ferr)
		return
	}
	defer os.Remove(res.TempPath)

	if err := c.parseAndEnqueue(ctx, it, res); err != nil {
		if ctx.Err() == nil && c.fatalErr() == nil {
			c.fail(err)
		}
		return
	}

	it.Status = model.StatusDone
	it.Attempts = attempts
	it.HTTPStatus = res.StatusCode
	it.ContentType = res.ContentType
	it.Size = res.WireSize
	it.SHA256 = res.SHA256
	it.Error = ""
	it.UpdatedAt = time.Now().UTC()
	if lm, ok := c.sitemapLastMod[rawURL]; ok {
		it.SitemapLastMod = lm
	}
	if _, ok := c.sitemapURLs[rawURL]; ok {
		it.InSitemap = true
	}
	if err := c.store.Put(it); err != nil {
		c.fail(fmt.Errorf("store put done %s: %w", rawURL, err))
		return
	}
	if it.Kind == model.KindPage {
		c.pagesDone.Add(1)
	} else {
		c.assetsDone.Add(1)
	}
}

func (c *Crawler) parseAndEnqueue(ctx context.Context, it model.Item, res fetchResult) error {
	mime := strings.ToLower(strings.TrimSpace(strings.Split(res.ContentType, ";")[0]))
	var mode string
	switch {
	case it.Kind == model.KindPage || it.Kind == model.KindFrame:
		mode = "html"
	case it.Kind == model.KindCSS || mime == "text/css":
		mode = "css"
	case it.Kind == model.KindJS || strings.Contains(mime, "javascript") || strings.Contains(mime, "ecmascript"):
		mode = "js"
	default:
		return nil
	}
	body, err := c.readDecoded(res, c.cfg.MaxParseBytes)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			c.logf("skip parse (too large > %d bytes): %s", c.cfg.MaxParseBytes, res.FinalURL)
			return nil
		}
		c.logf("skip parse (%v): %s", err, res.FinalURL)
		return nil
	}
	var found []extract.Discovered
	var pageLinks []string
	switch mode {
	case "html":
		found = extract.FromHTML(res.FinalURL, body)
		if c.depthMode && it.Kind == model.KindPage && it.Depth < c.cfg.MaxDepth {
			for _, link := range extract.PageLinks(res.FinalURL, body) {
				if c.isFollowablePageLink(link) {
					pageLinks = append(pageLinks, link)
				}
			}
		}
	case "css":
		found = extract.FromCSS(res.FinalURL, body)
	case "js":
		found = extract.FromJS(res.FinalURL, body)
	}
	if len(found) == 0 && len(pageLinks) == 0 {
		return nil
	}
	return c.enqueueDiscovered(ctx, res.FinalURL, it.Kind, it.Depth, found, pageLinks)
}

func (c *Crawler) isFollowablePageLink(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if c.depthHost != "" && normalizeHost(u.Hostname()) != c.depthHost {
		return false
	}
	if u.RawQuery != "" && !extract.IsOffsetURL(raw) {
		return false
	}
	p := strings.ToLower(u.Path)
	if p == "" {
		return false
	}
	if p == "/" {
		return true
	}
	if p == "/system:page-tags" || strings.HasPrefix(p, "/system:page-tags/tag/") {
		return true
	}
	if strings.HasPrefix(p, "/_") {
		return false
	}
	for _, seg := range []string{
		"/random", "/search", "/forum", "/system", "/nav", "/component", "/admin",
		"/edit", "/history", "/source", "/print", "/talk", "/comments", "/norender",
		"/abandoned", "/tag-search", "/page-tags", "/local--files", "/local--file--",
	} {
		if p == seg || strings.HasPrefix(p, seg+"/") || strings.HasPrefix(p, seg+":") {
			return false
		}
	}
	if ext := urlutil.Ext(raw); ext != "" {
		switch ext {
		case ".php", ".html", ".htm", ".xml", ".txt", ".json", ".pdf", ".zip", ".rar", ".7z", ".gz", ".tar",
			".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx", ".csv", ".md":
			return false
		}
		if urlutil.KindFromURL(raw) != model.KindAsset {
			return false
		}
	}
	return true
}

func (c *Crawler) enqueueDiscovered(ctx context.Context, parentURL, parentKind string, parentDepth int, list []extract.Discovered, extraLinks []string) error {
	now := time.Now().UTC()
	var newItems []model.Item
	addCandidate := func(raw, kind string) {
		u, ok := urlutil.Normalize(raw)
		if !ok || u == parentURL {
			return
		}
		if c.cfg.PagesOnly && kind != model.KindPage {
			return
		}
		if c.depthMode && kind == model.KindPage && parentKind != model.KindPage {
			return
		}
		if (kind == model.KindJS || kind == model.KindFrame) && c.isBlockedHost(urlutil.Host(u)) {
			return
		}
		depth := parentDepth
		if kind == model.KindPage {
			if extract.IsOffsetURL(u) {
				depth = parentDepth
			} else {
				depth = parentDepth + 1
			}
			if c.depthMode && depth > c.cfg.MaxDepth {
				return
			}
		}
		c.knownMu.Lock()
		if _, exists := c.known[u]; exists {
			c.knownMu.Unlock()
			return
		}
		c.known[u] = struct{}{}
		c.knownMu.Unlock()
		newItems = append(newItems, model.Item{
			URL:       u,
			Kind:      kind,
			Status:    model.StatusPending,
			Referer:   parentURL,
			Depth:     depth,
			UpdatedAt: now,
		})
	}
	for _, d := range list {
		addCandidate(d.URL, d.Kind)
	}
	for _, link := range extraLinks {
		addCandidate(link, model.KindPage)
	}
	if len(newItems) == 0 {
		return nil
	}
	if err := c.store.PutMany(newItems); err != nil {
		return fmt.Errorf("store put discovered: %w", err)
	}
	for _, it := range newItems {
		if c.depthMode && it.Kind == model.KindPage {
			if it.Depth <= parentDepth {
				if c.depthPush != nil && !c.depthPush(it.URL) {
					return ctx.Err()
				}
			} else {
				c.nextLevelMu.Lock()
				c.nextLevelPages = append(c.nextLevelPages, it.URL)
				c.nextLevelMu.Unlock()
			}
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		q := c.assetQ
		if it.Kind == model.KindPage {
			q = c.pageQ
		}
		c.wg.Add(1)
		if !q.push(it.URL) {
			c.wg.Done()
			return fmt.Errorf("enqueue %s: queue closed", it.URL)
		}
	}
	return nil
}

func normalizeHost(h string) string {
	return strings.TrimPrefix(strings.ToLower(h), "www.")
}

func dedupeURLs(urls []string) []string {
	if len(urls) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(urls))
	out := make([]string, 0, len(urls))
	for _, u := range urls {
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	return out
}

func (c *Crawler) runDepthLevels(ctx context.Context, initialPages []pageSeed) error {
	pending := make([][]string, c.cfg.MaxDepth+1)
	for _, p := range initialPages {
		if p.Depth >= 0 && p.Depth <= c.cfg.MaxDepth {
			pending[p.Depth] = append(pending[p.Depth], p.URL)
		}
	}
	current := dedupeURLs(pending[0])
	for depth := 0; depth <= c.cfg.MaxDepth; depth++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.nextLevelMu.Lock()
		c.nextLevelPages = nil
		c.nextLevelMu.Unlock()
		if len(current) > 0 {
			if err := c.runDepthLevel(ctx, current); err != nil {
				return err
			}
		}
		if depth == c.cfg.MaxDepth {
			break
		}
		c.nextLevelMu.Lock()
		discovered := append([]string(nil), c.nextLevelPages...)
		c.nextLevelMu.Unlock()
		current = dedupeURLs(append(discovered, pending[depth+1]...))
	}
	return nil
}

func (c *Crawler) runDepthLevel(ctx context.Context, urls []string) error {
	workCh := make(chan string, 4096)
	var pending atomic.Int64
	pending.Store(int64(len(urls)))
	var closeOnce sync.Once
	finishOne := func() {
		if pending.Add(-1) == 0 {
			closeOnce.Do(func() { close(workCh) })
		}
	}
	push := func(u string) bool {
		pending.Add(1)
		select {
		case workCh <- u:
			return true
		case <-ctx.Done():
			pending.Add(-1)
			return false
		}
	}
	c.depthPush = push
	defer func() { c.depthPush = nil }()

	var lwg sync.WaitGroup
	for range c.cfg.PageConcurrency {
		lwg.Add(1)
		go func() {
			defer lwg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case u, ok := <-workCh:
					if !ok {
						return
					}
					c.handleItem(ctx, u)
					finishOne()
				}
			}
		}()
	}
	go func() {
		for _, u := range urls {
			select {
			case workCh <- u:
			case <-ctx.Done():
				return
			}
		}
	}()
	lwg.Wait()
	return ctx.Err()
}

func (c *Crawler) logDepthSummary() {
	done := make(map[int]int)
	failed := make(map[int]int)
	offsets := 0
	total := 0
	_ = c.store.ForEach(func(it model.Item) error {
		if it.Kind != model.KindPage {
			return nil
		}
		switch it.Status {
		case model.StatusDone:
			done[it.Depth]++
			total++
			if extract.IsOffsetURL(it.URL) {
				offsets++
			}
		case model.StatusFailed:
			failed[it.Depth]++
		}
		return nil
	})
	parts := make([]string, 0, c.cfg.MaxDepth+1)
	for d := 0; d <= c.cfg.MaxDepth; d++ {
		part := fmt.Sprintf("depth=%d done=%d", d, done[d])
		if failed[d] > 0 {
			part += fmt.Sprintf(" failed=%d", failed[d])
		}
		parts = append(parts, part)
	}
	c.logf("page depth summary: %s total_done=%d offsets_done=%d", strings.Join(parts, " "), total, offsets)
}

func (c *Crawler) readDecoded(res fetchResult, maxBytes int64) ([]byte, error) {
	f, err := os.Open(res.TempPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var r io.Reader = f
	enc := strings.ToLower(strings.TrimSpace(res.ContentEncoding))
	switch enc {
	case "", "identity":
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		r = gz
	default:
		return nil, fmt.Errorf("unsupported content-encoding %q", enc)
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errTooLarge
	}
	return data, nil
}

func (c *Crawler) fetchWithRetry(ctx context.Context, rawURL, kind, referer string, limiter *rate.Limiter) (fetchResult, int, error) {
	attempts := 0
	curReferer := referer
	noRefTried := false
	var lastErr error
	for attempts < c.cfg.MaxAttempts {
		if ctx.Err() != nil {
			return fetchResult{}, attempts, ctx.Err()
		}
		if c.fatalErr() != nil {
			return fetchResult{}, attempts, c.fatalErr()
		}
		attempts++
		res, err := c.fetchAttempt(ctx, rawURL, kind, curReferer, limiter)
		if err == nil {
			return res, attempts, nil
		}
		lastErr = err
		if ctx.Err() != nil || c.fatalErr() != nil {
			return fetchResult{}, attempts, err
		}
		var pe *permanentError
		if errors.As(err, &pe) {
			return fetchResult{}, attempts, err
		}
		if isPermanentNetworkError(err) {
			return fetchResult{}, attempts, err
		}
		var he *httpStatusError
		if errors.As(err, &he) {
			if he.status == http.StatusForbidden && curReferer != "" && !noRefTried {
				noRefTried = true
				curReferer = ""
				if attempts >= c.cfg.MaxAttempts {
					break
				}
				continue
			}
			if !he.retryable() {
				return fetchResult{}, attempts, err
			}
			if attempts >= c.cfg.MaxAttempts {
				break
			}
			delay := he.retryAfter
			if delay <= 0 {
				delay = backoffDelay(attempts)
			} else if delay > time.Minute {
				delay = time.Minute
			}
			if err := sleepCtx(ctx, delay); err != nil {
				return fetchResult{}, attempts, err
			}
			continue
		}
		if attempts >= c.cfg.MaxAttempts {
			break
		}
		if err := sleepCtx(ctx, backoffDelay(attempts)); err != nil {
			return fetchResult{}, attempts, err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("exhausted attempts for %s", rawURL)
	}
	return fetchResult{}, attempts, lastErr
}

func (c *Crawler) fetchAttempt(ctx context.Context, rawURL, kind, referer string, limiter *rate.Limiter) (fetchResult, error) {
	current := rawURL
	if norm, ok := urlutil.Normalize(rawURL); ok {
		current = norm
	}
	if strings.HasPrefix(current, "http://") && strings.HasSuffix(normalizeHost(urlutil.Host(current)), ".wikidot.com") {
		current = "https://" + strings.TrimPrefix(current, "http://")
	}
	isPage := kind == model.KindPage
	for range 8 {
		if err := ctx.Err(); err != nil {
			return fetchResult{}, err
		}
		if err := limiter.Wait(ctx); err != nil {
			return fetchResult{}, err
		}
		release := func() {}
		if !isPage {
			var err error
			release, err = c.acquireHost(ctx, urlutil.Host(current))
			if err != nil {
				return fetchResult{}, err
			}
		}
		// The per-attempt timeout covers only the HTTP exchange (request,
		// headers and body), never time spent waiting for the rate limiter or
		// the per-host semaphore.
		hopCtx, cancel := context.WithTimeout(ctx, c.cfg.AttemptTimeout)
		req, err := http.NewRequestWithContext(hopCtx, http.MethodGet, current, nil)
		if err != nil {
			cancel()
			release()
			return fetchResult{}, &permanentError{err}
		}
		c.setRequestHeaders(req, isPage, referer)
		httpClient := c.client
		if !isPage {
			httpClient = c.assetClient
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			cancel()
			release()
			return fetchResult{}, err
		}
		status := resp.StatusCode
		if status >= 300 && status < 400 {
			loc := resp.Header.Get("Location")
			redirectCap := min(c.cfg.MaxBodyBytes, 8<<20)
			tmpPath, size, _, terr := writeTempBody(resp, c.tmpDir, redirectCap)
			cancel()
			release()
			if terr != nil {
				return fetchResult{}, terr
			}
			if loc == "" {
				os.Remove(tmpPath)
				return fetchResult{}, &httpStatusError{status: status, url: current}
			}
			next, ok := resolveRedirect(current, loc)
			if !ok {
				os.Remove(tmpPath)
				return fetchResult{}, &permanentError{fmt.Errorf("invalid redirect %q from %s", loc, current)}
			}
			werr := c.writeTempResponse(current, resp, tmpPath, size)
			os.Remove(tmpPath)
			if werr != nil {
				return fetchResult{}, werr
			}
			current = next
			continue
		}
		if status < 200 || status >= 300 {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			cancel()
			release()
			he := &httpStatusError{status: status, url: current}
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				he.retryAfter = parseRetryAfter(ra)
			}
			return fetchResult{}, he
		}
		tmpPath, size, sha, terr := writeTempBody(resp, c.tmpDir, c.cfg.MaxBodyBytes)
		cancel()
		release()
		if terr != nil {
			if errors.Is(terr, errTooLarge) {
				return fetchResult{}, &permanentError{terr}
			}
			return fetchResult{}, terr
		}
		if werr := c.writeTempResponse(current, resp, tmpPath, size); werr != nil {
			os.Remove(tmpPath)
			return fetchResult{}, werr
		}
		return fetchResult{
			FinalURL:        current,
			TempPath:        tmpPath,
			WireSize:        size,
			SHA256:          sha,
			StatusCode:      status,
			ContentType:     resp.Header.Get("Content-Type"),
			ContentEncoding: resp.Header.Get("Content-Encoding"),
		}, nil
	}
	return fetchResult{}, &permanentError{fmt.Errorf("too many redirects for %s", rawURL)}
}

const legacyGoogleFontsUA = "Mozilla/5.0 (Windows NT 6.1; Trident/7.0; rv:11.0) like Gecko"

func (c *Crawler) setRequestHeaders(req *http.Request, isPage bool, referer string) {
	ua := c.cfg.UserAgent
	if c.cfg.GoogleFonts == "compact" && req.URL != nil && isGoogleFontsCSSHost(req.URL.Hostname()) {
		// Legacy browser UA makes Google Fonts serve one compact @font-face per
		// weight with a whole WOFF font, instead of hundreds of unicode-range slices.
		ua = legacyGoogleFontsUA
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.5")
	if isPage {
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	} else {
		req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/*,*/*;q=0.8")
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
}

func (c *Crawler) writeTempResponse(target string, resp *http.Response, tmpPath string, size int64) error {
	headers := warcutil.CleanHeaders(resp.Header)
	headers.Del("Content-Length")
	headers.Set("Content-Length", strconv.FormatInt(size, 10))
	f, err := os.Open(tmpPath)
	if err != nil {
		return err
	}
	defer f.Close()
	rec, err := warcutil.BuildResponseRecord(target, time.Now().UTC(), "HTTP/1.1 "+resp.Status, headers, f)
	if err != nil {
		return &permanentError{fmt.Errorf("build warc record %s: %w", target, err)}
	}
	_, werr := c.writer.Write(rec)
	cerr := rec.Close()
	if werr != nil {
		c.fail(fmt.Errorf("write warc %s: %w", target, werr))
		return werr
	}
	if cerr != nil {
		c.fail(fmt.Errorf("close warc record %s: %w", target, cerr))
		return cerr
	}
	return nil
}

func writeTempBody(resp *http.Response, tmpDir string, maxBytes int64) (string, int64, string, error) {
	tmp, err := os.CreateTemp(tmpDir, "body-*")
	if err != nil {
		resp.Body.Close()
		return "", 0, "", err
	}
	hasher := sha256.New()
	n, cerr := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(resp.Body, maxBytes+1))
	resp.Body.Close()
	if cerr != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", 0, "", cerr
	}
	if n > maxBytes {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", 0, "", fmt.Errorf("%w: %d > %d", errTooLarge, n, maxBytes)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", 0, "", err
	}
	return tmp.Name(), n, hex.EncodeToString(hasher.Sum(nil)), nil
}

func resolveRedirect(baseRaw, loc string) (string, bool) {
	base, err := url.Parse(baseRaw)
	if err != nil {
		return "", false
	}
	ref, err := url.Parse(strings.TrimSpace(loc))
	if err != nil {
		return "", false
	}
	return urlutil.Normalize(base.ResolveReference(ref).String())
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func isPermanentNetworkError(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return true
	}
	var certInvalid x509.CertificateInvalidError
	var hostErr x509.HostnameError
	var unknownAuth x509.UnknownAuthorityError
	return errors.As(err, &certInvalid) || errors.As(err, &hostErr) || errors.As(err, &unknownAuth)
}

func backoffDelay(attempt int) time.Duration {
	base := 500 * time.Millisecond
	for i := 1; i < attempt && base < 30*time.Second; i++ {
		base *= 2
	}
	if base > 30*time.Second {
		base = 30 * time.Second
	}
	jitter := time.Duration(rand.Int64N(int64(250 * time.Millisecond)))
	return base + jitter
}

func New(cfg Config) *Crawler {
	return &Crawler{cfg: cfg}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func readURLFile(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out, nil
}

func (c *Crawler) writeFailedFile(path string) (int, error) {
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	enc := json.NewEncoder(f)
	n := 0
	ferr := c.store.ForEach(func(it model.Item) error {
		if it.Status != model.StatusFailed {
			return nil
		}
		n++
		return enc.Encode(it)
	})
	cerr := f.Close()
	if ferr != nil {
		return n, ferr
	}
	return n, cerr
}

func (c *Crawler) logSummary() {
	summary, err := stateSummary(c.store)
	if err != nil {
		return
	}
	c.logf("state summary: %s", summary)
}

func stateSummary(st *store.Store) (string, error) {
	counts := map[string]int{}
	err := st.ForEach(func(it model.Item) error {
		counts[it.Kind+"."+it.Status]++
		return nil
	})
	if err != nil {
		return "", err
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, counts[k]))
	}
	return strings.Join(parts, " "), nil
}

// Status prints a human-readable summary of the crawl state.
func Status(dataDir string, w io.Writer) error {
	if dataDir == "" {
		dataDir = "data"
	}
	st, err := store.OpenReadOnly(filepath.Join(dataDir, "state.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	type row struct {
		kind, status string
		count        int
		bytes        int64
	}
	rows := map[string]*row{}
	err = st.ForEach(func(it model.Item) error {
		key := it.Kind + "\x00" + it.Status
		r := rows[key]
		if r == nil {
			r = &row{kind: it.Kind, status: it.Status}
			rows[key] = r
		}
		r.count++
		r.bytes += it.Size
		return nil
	})
	if err != nil {
		return err
	}
	list := make([]*row, 0, len(rows))
	for _, r := range rows {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].kind != list[j].kind {
			return list[i].kind < list[j].kind
		}
		return list[i].status < list[j].status
	})
	fmt.Fprintf(w, "%-8s %-9s %8s %14s\n", "KIND", "STATUS", "COUNT", "BYTES")
	for _, r := range list {
		fmt.Fprintf(w, "%-8s %-9s %8d %14d\n", r.kind, r.status, r.count, r.bytes)
	}
	if summary, err := stateSummary(st); err == nil {
		fmt.Fprintf(w, "\n%s\n", summary)
	}
	return nil
}
