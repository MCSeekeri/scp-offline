package sitemap

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/MCSeekeri/scp-offline/internal/urlutil"
)

const maxSitemapBytes = 64 << 20

type urlset struct {
	URLs []struct {
		Loc string `xml:"loc"`
	} `xml:"url"`
	Sitemaps []struct {
		Loc string `xml:"loc"`
	} `xml:"sitemap"`
}

// Load reads a sitemap or sitemap index, returning normalized unique URLs.
// Thread sitemaps are skipped unless includeThreads is set; category sitemaps
// are always skipped.
func Load(ctx context.Context, client *http.Client, indexURL, userAgent string, includeThreads bool) ([]string, error) {
	seen := map[string]struct{}{}
	var out []string
	var walk func(string, int) error
	walk = func(u string, depth int) error {
		if depth > 2 {
			return nil
		}
		body, err := fetch(ctx, client, u, userAgent)
		if err != nil {
			return err
		}
		var sm urlset
		if err := xml.Unmarshal(body, &sm); err != nil {
			return fmt.Errorf("parse sitemap %s: %w", u, err)
		}
		baseURL, err := url.Parse(u)
		if err != nil {
			return fmt.Errorf("parse sitemap URL %s: %w", u, err)
		}
		if len(sm.Sitemaps) > 0 {
			for _, child := range sm.Sitemaps {
				loc, ok := urlutil.Resolve(baseURL, child.Loc)
				if !ok {
					continue
				}
				base := path.Base(loc)
				if strings.Contains(base, "category") {
					continue
				}
				if strings.Contains(base, "thread") && !includeThreads {
					continue
				}
				if err := walk(loc, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		if len(sm.URLs) == 0 {
			return fmt.Errorf("sitemap %s contains no URLs", u)
		}
		for _, entry := range sm.URLs {
			norm, ok := urlutil.Resolve(baseURL, entry.Loc)
			if !ok {
				continue
			}
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
		return nil
	}
	if err := walk(indexURL, 0); err != nil {
		return nil, err
	}
	return out, nil
}

func fetch(ctx context.Context, client *http.Client, rawURL, userAgent string) ([]byte, error) {
	current := rawURL
	redirects := 0
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, "GET", current, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Accept", "application/xml,text/xml,*/*;q=0.8")
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := resp.Header.Get("Location")
			resp.Body.Close()
			if loc == "" {
				lastErr = fmt.Errorf("redirect without location for %s", current)
				continue
			}
			redirects++
			if redirects > 8 {
				lastErr = fmt.Errorf("too many redirects for %s", rawURL)
				break
			}
			next, err := url.Parse(loc)
			if err != nil {
				lastErr = err
				continue
			}
			base, _ := url.Parse(current)
			current = base.ResolveReference(next).String()
			attempt--
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxSitemapBytes+1))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if len(data) > maxSitemapBytes {
			lastErr = fmt.Errorf("sitemap %s exceeds %d bytes", current, maxSitemapBytes)
			continue
		}
		if resp.StatusCode != 200 {
			lastErr = fmt.Errorf("sitemap %s: HTTP %d", current, resp.StatusCode)
			continue
		}
		if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
			gz, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				lastErr = err
				continue
			}
			plain, err := io.ReadAll(io.LimitReader(gz, maxSitemapBytes+1))
			gz.Close()
			if err != nil {
				lastErr = err
				continue
			}
			if len(plain) > maxSitemapBytes {
				lastErr = fmt.Errorf("sitemap %s decompressed data exceeds %d bytes", current, maxSitemapBytes)
				continue
			}
			data = plain
		}
		return data, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("failed to fetch %s", rawURL)
	}
	return nil, lastErr
}
