package warcutil

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v6"
)

func writeOpenWARC(t *testing.T, dir, name string, bodies []string) string {
	t.Helper()
	w, err := NewWriter(dir, "src-", 1<<20, "test")
	if err != nil {
		t.Fatal(err)
	}
	for i, body := range bodies {
		h := http.Header{}
		h.Set("Content-Type", "text/plain")
		rec, err := BuildResponseRecord("https://example.test/"+string(rune('a'+i)), time.Now().UTC(), "HTTP/1.1 200 OK", h, bytes.NewReader([]byte(body)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(rec); err != nil {
			t.Fatal(err)
		}
		rec.Close()
	}
	openFiles, _ := filepath.Glob(filepath.Join(dir, "*.open"))
	if len(openFiles) != 1 {
		t.Fatalf("expected 1 .open file, got %v", openFiles)
	}
	data, err := os.ReadFile(openFiles[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, name)
	if err := os.WriteFile(out, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return out
}

func countRecords(t *testing.T, path string) int {
	t.Helper()
	rd, err := gowarc.Open(path, gowarc.ReaderConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	n := 0
	for {
		rec, err := rd.Next()
		if err == io.EOF {
			return n
		}
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if rec.WarcRecord != nil {
			n++
		}
		rec.Close()
	}
}

func TestRecoverOpenFiles(t *testing.T) {
	t.Run("valid open file is renamed", func(t *testing.T) {
		dir := t.TempDir()
		writeOpenWARC(t, dir, "valid.warc.gz.open", []string{"one", "two"})
		RecoverOpenFiles(dir, t.Logf)
		final := filepath.Join(dir, "valid.warc.gz")
		if n := countRecords(t, final); n != 3 { // warcinfo + 2 responses
			t.Fatalf("recovered records=%d want 3", n)
		}
		if _, err := os.Stat(filepath.Join(dir, "valid.warc.gz.open")); !os.IsNotExist(err) {
			t.Fatalf(".open should be removed")
		}
	})
	t.Run("truncated tail is discarded", func(t *testing.T) {
		dir := t.TempDir()
		path := writeOpenWARC(t, dir, "trunc.warc.gz.open", []string{strings.Repeat("one", 2000), strings.Repeat("two", 2000)})
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, st.Size()-30); err != nil {
			t.Fatal(err)
		}
		RecoverOpenFiles(dir, t.Logf)
		final := filepath.Join(dir, "trunc.warc.gz")
		if n := countRecords(t, final); n != 2 { // warcinfo + 1 complete response
			t.Fatalf("recovered records=%d want 2", n)
		}
	})
}
