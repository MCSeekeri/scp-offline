package sitemap

import (
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestLoadFiltersAndDedupes(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
<sitemap><loc>/sitemap_page_1.xml</loc></sitemap>
<sitemap><loc>/sitemap_thread_1.xml</loc></sitemap>
<sitemap><loc>/sitemap_category_1.xml</loc></sitemap>
</sitemapindex>`))
	})
	mux.HandleFunc("/sitemap_page_1.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		gz.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
<url><loc>https://Example.COM/a</loc></url>
<url><loc>https://example.com/a#frag</loc></url>
<url><loc>https://example.com/b</loc></url>
</urlset>`))
		gz.Close()
	})
	mux.HandleFunc("/sitemap_thread_1.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<urlset><url><loc>https://example.com/forum/t-1</loc></url></urlset>`))
	})
	mux.HandleFunc("/sitemap_category_1.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<urlset><url><loc>https://example.com/category:x</loc></url></urlset>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := &http.Client{}
	got, err := Load(context.Background(), client, srv.URL+"/sitemap.xml", "test-agent", false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"https://example.com/a", "https://example.com/b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pages = %v, want %v", got, want)
	}

	gotThreads, err := Load(context.Background(), client, srv.URL+"/sitemap.xml", "test-agent", true)
	if err != nil {
		t.Fatal(err)
	}
	wantThreads := []string{"https://example.com/a", "https://example.com/b", "https://example.com/forum/t-1"}
	if !reflect.DeepEqual(gotThreads, wantThreads) {
		t.Fatalf("with threads = %v, want %v", gotThreads, wantThreads)
	}
}

func TestLoadEntriesLastMod(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<sitemapindex><sitemap><loc>/sitemap_page_1.xml</loc></sitemap></sitemapindex>`))
	})
	mux.HandleFunc("/sitemap_page_1.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<urlset>
<url><loc>https://example.com/a</loc><lastmod>2026-12-20T10:00:00+00:00</lastmod></url>
<url><loc>https://Example.COM/a#frag</loc><lastmod>2026-12-23T12:34:56+00:00</lastmod></url>
<url><loc>https://example.com/b</loc></url>
<url><loc>https://example.com/bad-date</loc><lastmod>not-a-date</lastmod></url>
</urlset>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	got, err := LoadEntries(context.Background(), &http.Client{}, srv.URL+"/sitemap.xml", "test-agent", false)
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{URL: "https://example.com/a", LastMod: time.Date(2026, 12, 23, 12, 34, 56, 0, time.UTC)},
		{URL: "https://example.com/b"},
		{URL: "https://example.com/bad-date"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %#v, want %#v", got, want)
	}
}
