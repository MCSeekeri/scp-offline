package crawler

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v6"

	"github.com/MCSeekeri/scp-offline/internal/model"
	"github.com/MCSeekeri/scp-offline/internal/store"
)

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := range 16 {
		for x := range 16 {
			img.SetRGBA(x, y, color.RGBA{uint8(x * 16), uint8(y * 16), 128, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestShouldRefetchIncremental(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	done := model.Item{Kind: model.KindPage, Status: model.StatusDone, UpdatedAt: now}
	if !shouldRefetchIncremental(done, now.Add(time.Second)) {
		t.Fatal("newer sitemap lastmod must schedule refetch when state has no stored lastmod")
	}
	if shouldRefetchIncremental(done, now) || shouldRefetchIncremental(done, now.Add(-time.Second)) {
		t.Fatal("same/older sitemap lastmod must not schedule refetch")
	}
	withLast := done
	withLast.UpdatedAt = now.Add(-time.Hour)
	withLast.SitemapLastMod = now
	if shouldRefetchIncremental(withLast, now) {
		t.Fatal("stored sitemap lastmod must be used instead of fetch time")
	}
	if !shouldRefetchIncremental(withLast, now.Add(time.Second)) {
		t.Fatal("newer lastmod than stored lastmod must schedule refetch")
	}
	if shouldRefetchIncremental(model.Item{Kind: model.KindAsset, Status: model.StatusDone, UpdatedAt: now}, now.Add(time.Hour)) {
		t.Fatal("assets are not scheduled by sitemap lastmod")
	}
	if shouldRefetchIncremental(model.Item{Kind: model.KindPage, Status: model.StatusFailed, UpdatedAt: now}, now.Add(time.Hour)) {
		t.Fatal("only done pages are scheduled by incremental mode")
	}
	if shouldRefetchIncremental(done, time.Time{}) {
		t.Fatal("missing sitemap lastmod must not schedule refetch")
	}
}

func TestIncrementalDynamicPageClassification(t *testing.T) {
	dynamic := []string{
		"https://scp-wiki-cn.wikidot.com/scp-173/offset/1",
		"https://scp-wiki-cn.wikidot.com/SCP-9341/clearance_offset/2/page_offset/11",
		"https://scp-wiki-cn.wikidot.com/system:page-tags/tag/%E4%B8%AD%E5%BF%83",
		"https://scp-wiki-cn.wikidot.com/scp-173?action=history",
	}
	for _, u := range dynamic {
		if !isDynamicNonSitemapPage(u) {
			t.Errorf("%s should be treated as dynamic", u)
		}
	}
	for _, u := range []string{
		"https://scp-wiki-cn.wikidot.com/scp-1444-exploration-log-1",
		"https://scp-wiki-cn.wikidot.com/scp-cn-4809",
	} {
		if isDynamicNonSitemapPage(u) {
			t.Errorf("%s should be candidate for live 404 probe", u)
		}
	}
}

func TestCrawlEndToEndLocal(t *testing.T) {
	pngData := tinyPNG(t)

	var assetHits, frameImgHits, iterHits atomic.Int32
	var assetReferer atomic.Value
	assetMux := http.NewServeMux()
	assetMux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "User-agent: *\nDisallow: /\n")
	})
	assetMux.HandleFunc("/img.png", func(w http.ResponseWriter, r *http.Request) {
		assetHits.Add(1)
		assetReferer.Store(r.Header.Get("Referer"))
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngData)
	})
	assetMux.HandleFunc("/frame-img.png", func(w http.ResponseWriter, r *http.Request) {
		frameImgHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngData)
	})
	assetMux.HandleFunc("/frame.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<html><body><img src="/frame-img.png"></body></html>`)
	})
	assetMux.HandleFunc("/iter.png", func(w http.ResponseWriter, r *http.Request) {
		iterHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngData)
	})
	assetSrv := httptest.NewServer(assetMux)
	defer assetSrv.Close()

	var flakyHits atomic.Int32
	pageMux := http.NewServeMux()
	pageMux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "User-agent: *\nDisallow: /private\n")
	})
	pageMux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<html><body><img src="%s/img.png"><img src="%s/img.png"><a href="/page/offset/1">iter</a><iframe src="%s/frame.html"></iframe><iframe src="https://www.youtube.com/embed/x"></iframe></body></html>`, assetSrv.URL, assetSrv.URL, assetSrv.URL)
	})
	pageMux.HandleFunc("/page/offset/1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<html><body><a href="/page/offset/2">next</a><img src="%s/iter.png"></body></html>`, assetSrv.URL)
	})
	pageMux.HandleFunc("/page/offset/2", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<html><body>end</body></html>`)
	})
	pageMux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/page", http.StatusFound)
	})
	pageMux.HandleFunc("/flaky", func(w http.ResponseWriter, r *http.Request) {
		if flakyHits.Add(1) == 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, "<html><body>recovered</body></html>")
	})
	pageMux.HandleFunc("/private", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("robots-disallowed URL was requested")
		http.Error(w, "no", http.StatusForbidden)
	})
	pageMux.HandleFunc("/missing", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	pageSrv := httptest.NewServer(pageMux)
	defer pageSrv.Close()

	dataDir := t.TempDir()
	urlFile := filepath.Join(dataDir, "urls.txt")
	urls := []string{
		pageSrv.URL + "/page",
		pageSrv.URL + "/old",
		pageSrv.URL + "/flaky",
		pageSrv.URL + "/private",
		pageSrv.URL + "/missing",
		pageSrv.URL + "/page",
	}
	if err := os.WriteFile(urlFile, []byte(strings.Join(urls, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		DataDir:              dataDir,
		URLFile:              urlFile,
		PageConcurrency:      2,
		AssetConcurrency:     2,
		PageRPS:              100,
		AssetRPS:             100,
		AssetHostConcurrency: 4,
		MaxAttempts:          3,
		AttemptTimeout:       5 * time.Second,
		Logger:               log.New(io.Discard, "", 0),
		GoogleFonts:          "compact",
		RespectRobots:        true,
	}
	if err := New(cfg).Run(context.Background()); err != nil {
		t.Fatalf("crawl: %v", err)
	}

	st, err := store.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	items := map[string]model.Item{}
	if err := st.ForEach(func(it model.Item) error {
		items[it.URL] = it
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	expect := func(u, status string) model.Item {
		t.Helper()
		it, ok := items[u]
		if !ok {
			t.Fatalf("missing state for %s", u)
		}
		if it.Status != status {
			t.Fatalf("%s status=%q want %q (err=%q http=%d)", u, it.Status, status, it.Error, it.HTTPStatus)
		}
		return it
	}
	expect(pageSrv.URL+"/page", model.StatusDone)
	expect(pageSrv.URL+"/page/offset/1", model.StatusDone)
	expect(pageSrv.URL+"/page/offset/2", model.StatusDone)
	expect(pageSrv.URL+"/old", model.StatusDone)
	expect(pageSrv.URL+"/flaky", model.StatusDone)
	expect(pageSrv.URL+"/private", model.StatusSkipped)
	expect(assetSrv.URL+"/img.png", model.StatusDone)
	expect(assetSrv.URL+"/frame.html", model.StatusDone)
	expect(assetSrv.URL+"/frame-img.png", model.StatusDone)
	expect(assetSrv.URL+"/iter.png", model.StatusDone)
	if _, ok := items["https://www.youtube.com/embed/x"]; ok {
		t.Fatalf("blocked iframe host must not be queued")
	}
	if missing := expect(pageSrv.URL+"/missing", model.StatusFailed); missing.HTTPStatus != 404 {
		t.Fatalf("missing HTTPStatus=%d", missing.HTTPStatus)
	}

	if flakyHits.Load() < 2 {
		t.Fatalf("flaky page should be retried, hits=%d", flakyHits.Load())
	}
	if assetHits.Load() != 1 {
		t.Fatalf("deduplicated external asset should be fetched once, hits=%d", assetHits.Load())
	}
	if frameImgHits.Load() != 1 || iterHits.Load() != 1 {
		t.Fatalf("frame/offset assets hits: frame=%d iter=%d", frameImgHits.Load(), iterHits.Load())
	}
	if ref, _ := assetReferer.Load().(string); !strings.HasPrefix(ref, pageSrv.URL+"/") {
		t.Fatalf("asset Referer=%q", ref)
	}

	files, _ := filepath.Glob(filepath.Join(dataDir, "warcs", "*.warc.gz"))
	if len(files) == 0 {
		t.Fatalf("no warc files")
	}
	sort.Strings(files)
	uris := map[string]int{}
	statusLine := map[string]string{}
	for _, f := range files {
		rd, err := gowarc.Open(f, gowarc.ReaderConfig{})
		if err != nil {
			t.Fatal(err)
		}
		for {
			rec, err := rd.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				rd.Close()
				t.Fatalf("read %s: %v", f, err)
			}
			if len(rec.Validation) > 0 {
				t.Errorf("validation: %v", rec.Validation)
			}
			wr := rec.WarcRecord
			if wr != nil && wr.Type() == gowarc.Response {
				u := wr.WarcHeader().Get(gowarc.WarcTargetURI)
				uris[u]++
				if blk, ok := wr.Block().(gowarc.HttpBlock); ok {
					line := strings.SplitN(string(blk.ProtocolHeaderBytes()), "\n", 2)[0]
					statusLine[u] = strings.TrimSpace(line)
				}
			}
			rec.Close()
		}
		rd.Close()
	}
	if uris[assetSrv.URL+"/img.png"] != 1 {
		t.Fatalf("asset WARC responses=%d want 1", uris[assetSrv.URL+"/img.png"])
	}
	for _, u := range []string{
		pageSrv.URL + "/page/offset/1",
		pageSrv.URL + "/page/offset/2",
		assetSrv.URL + "/frame.html",
		assetSrv.URL + "/frame-img.png",
		assetSrv.URL + "/iter.png",
	} {
		if uris[u] == 0 {
			t.Fatalf("expected WARC response for %s", u)
		}
	}
	if uris[pageSrv.URL+"/page"] < 1 || uris[pageSrv.URL+"/flaky"] != 1 {
		t.Fatalf("page WARC responses: /page=%d /flaky=%d", uris[pageSrv.URL+"/page"], uris[pageSrv.URL+"/flaky"])
	}
	if !strings.Contains(statusLine[pageSrv.URL+"/old"], "302") {
		t.Fatalf("redirect record status=%q", statusLine[pageSrv.URL+"/old"])
	}
	if _, ok := statusLine[pageSrv.URL+"/missing"]; ok {
		t.Fatalf("404 response should not be written to WARC")
	}
	if _, ok := statusLine[pageSrv.URL+"/private"]; ok {
		t.Fatalf("robots-disallowed response should not be written to WARC")
	}
	if _, ok := statusLine["https://www.youtube.com/embed/x"]; ok {
		t.Fatalf("blocked iframe must not be fetched")
	}
}

func TestCrawlIgnoresRobotsByDefault(t *testing.T) {
	var robotsHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			robotsHits.Add(1)
			io.WriteString(w, "User-agent: *\nDisallow: /\n")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, "<html><body>ok</body></html>")
	}))
	defer srv.Close()
	dir := t.TempDir()
	urlFile := filepath.Join(dir, "urls.txt")
	if err := os.WriteFile(urlFile, []byte(srv.URL+"/page\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		DataDir:          dir,
		URLFile:          urlFile,
		PageConcurrency:  1,
		AssetConcurrency: 1,
		PageRPS:          50,
		AssetRPS:         50,
		MaxAttempts:      1,
		AttemptTimeout:   5 * time.Second,
		Logger:           log.New(io.Discard, "", 0),
	}
	if err := New(cfg).Run(context.Background()); err != nil {
		t.Fatalf("crawl: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	it, ok, err := st.Get(srv.URL + "/page")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || it.Status != model.StatusDone {
		t.Fatalf("page should be crawled despite robots.txt: %+v", it)
	}
	if robotsHits.Load() != 0 {
		t.Fatalf("robots.txt must not be requested by default, hits=%d", robotsHits.Load())
	}
}

func TestIsFollowablePageLinkAllowsTagPages(t *testing.T) {
	c := &Crawler{}
	for _, raw := range []string{
		"https://scp-wiki-cn.wikidot.com/system:page-tags",
		"https://scp-wiki-cn.wikidot.com/system:page-tags/tag/scp",
	} {
		if !c.isFollowablePageLink(raw) {
			t.Errorf("expected %s to be followable", raw)
		}
	}
	for _, raw := range []string{
		"https://scp-wiki-cn.wikidot.com/system:join",
		"https://scp-wiki-cn.wikidot.com/system:page-tags/tag/scp?page=2",
	} {
		if c.isFollowablePageLink(raw) {
			t.Errorf("expected %s not to be followable", raw)
		}
	}
}

func TestDepthCrawlFromSeed(t *testing.T) {
	var forbidden atomic.Int32
	mux := http.NewServeMux()
	page := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, "<html><body>"+body+"</body></html>")
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		page(w, `<a href="/a">a</a><a href="/b">b</a><a href="/random:random-scp">random</a><a href="/search:site">search</a><a href="/forum:start">forum</a><a href="/system:join">system</a><a href="/tag-search">tags</a><a href="https://example.org/ext">ext</a><img src="/img.png">`)
	})
	mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) {
		page(w, `<a href="/a2">a2</a><a href="/a/offset/1">offset1</a><a href="/a">self</a>`)
	})
	mux.HandleFunc("/b", func(w http.ResponseWriter, r *http.Request) {
		page(w, `<a href="/b2">b2</a><a href="/a2">a2</a>`)
	})
	mux.HandleFunc("/a/offset/1", func(w http.ResponseWriter, r *http.Request) {
		page(w, `<a href="/a3">a3</a><a href="/a/offset/2">offset2</a>`)
	})
	mux.HandleFunc("/a/offset/2", func(w http.ResponseWriter, r *http.Request) {
		page(w, `<p>end</p>`)
	})
	mux.HandleFunc("/a2", func(w http.ResponseWriter, r *http.Request) {
		page(w, `<a href="/too-deep">too deep</a>`)
	})
	mux.HandleFunc("/b2", func(w http.ResponseWriter, r *http.Request) { page(w, `<p>b2</p>`) })
	mux.HandleFunc("/a3", func(w http.ResponseWriter, r *http.Request) { page(w, `<p>a3</p>`) })
	mux.HandleFunc("/too-deep", func(w http.ResponseWriter, r *http.Request) {
		forbidden.Add(1)
		page(w, `<p>too deep</p>`)
	})
	mux.HandleFunc("/img.png", func(w http.ResponseWriter, r *http.Request) {
		forbidden.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Write(tinyPNG(t))
	})
	for _, p := range []string{"/random:random-scp", "/search:site", "/forum:start", "/system:join", "/tag-search"} {
		p := p
		mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			forbidden.Add(1)
			page(w, `<p>forbidden</p>`)
		})
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	cfg := Config{
		DataDir:          dir,
		SeedURL:          srv.URL + "/",
		MaxDepth:         2,
		PagesOnly:        true,
		PageConcurrency:  3,
		AssetConcurrency: 1,
		PageRPS:          100,
		AssetRPS:         100,
		MaxAttempts:      1,
		AttemptTimeout:   5 * time.Second,
		Logger:           log.New(io.Discard, "", 0),
	}
	if err := New(cfg).Run(context.Background()); err != nil {
		t.Fatalf("crawl: %v", err)
	}
	if forbidden.Load() != 0 {
		t.Fatalf("forbidden URLs were fetched: %d", forbidden.Load())
	}
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	items := map[string]model.Item{}
	if err := st.ForEach(func(it model.Item) error {
		items[it.URL] = it
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantDepth := map[string]int{
		srv.URL + "/":           0,
		srv.URL + "/a":          1,
		srv.URL + "/b":          1,
		srv.URL + "/a/offset/1": 1,
		srv.URL + "/a/offset/2": 1,
		srv.URL + "/a2":         2,
		srv.URL + "/b2":         2,
		srv.URL + "/a3":         2,
	}
	for u, d := range wantDepth {
		it, ok := items[u]
		if !ok {
			t.Errorf("missing state for %s", u)
			continue
		}
		if it.Status != model.StatusDone {
			t.Errorf("%s status=%q want done (err=%q)", u, it.Status, it.Error)
		}
		if it.Depth != d {
			t.Errorf("%s depth=%d want %d", u, it.Depth, d)
		}
	}
	for _, u := range []string{
		srv.URL + "/too-deep",
		srv.URL + "/img.png",
		srv.URL + "/random:random-scp",
		srv.URL + "/search:site",
		srv.URL + "/forum:start",
		srv.URL + "/system:join",
		srv.URL + "/tag-search",
		"https://example.org/ext",
	} {
		if _, ok := items[u]; ok {
			t.Errorf("URL %s must not be queued", u)
		}
	}
}

func TestCrawlResumeSkipsCompleted(t *testing.T) {
	var pageHits, assetHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		pageHits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<html><body><img src="/a.png"></body></html>`)
	})
	mux.HandleFunc("/a.png", func(w http.ResponseWriter, r *http.Request) {
		assetHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Write(tinyPNG(t))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dir := t.TempDir()
	urlFile := filepath.Join(dir, "urls.txt")
	if err := os.WriteFile(urlFile, []byte(srv.URL+"/page\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		DataDir:          dir,
		URLFile:          urlFile,
		PageConcurrency:  1,
		AssetConcurrency: 1,
		PageRPS:          100,
		AssetRPS:         100,
		MaxAttempts:      1,
		AttemptTimeout:   5 * time.Second,
		Logger:           log.New(io.Discard, "", 0),
	}
	if err := New(cfg).Run(context.Background()); err != nil {
		t.Fatalf("first crawl: %v", err)
	}
	if pageHits.Load() != 1 || assetHits.Load() != 1 {
		t.Fatalf("first crawl hits page=%d asset=%d", pageHits.Load(), assetHits.Load())
	}
	if err := New(cfg).Run(context.Background()); err != nil {
		t.Fatalf("resume crawl: %v", err)
	}
	if pageHits.Load() != 1 || assetHits.Load() != 1 {
		t.Fatalf("resume refetched completed items: page=%d asset=%d", pageHits.Load(), assetHits.Load())
	}
}

func TestIsPermanentNetworkError(t *testing.T) {
	if !isPermanentNetworkError(&net.DNSError{IsNotFound: true}) {
		t.Fatal("NXDOMAIN should be permanent")
	}
	if isPermanentNetworkError(&net.DNSError{IsTimeout: true}) {
		t.Fatal("DNS timeout should remain retryable")
	}
	if !isPermanentNetworkError(&url.Error{Op: "Get", URL: "https://x", Err: x509.CertificateInvalidError{}}) {
		t.Fatal("certificate error should be permanent")
	}
	if isPermanentNetworkError(errors.New("temporary network blip")) {
		t.Fatal("generic error should remain retryable")
	}
}
