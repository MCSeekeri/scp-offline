package optimize

import (
	"bytes"
	"compress/gzip"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v6"

	"github.com/MCSeekeri/scp-offline/internal/media"
	"github.com/MCSeekeri/scp-offline/internal/warcutil"
)

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	seed := uint64(0x9e3779b97f4a7c15)
	next := func() uint64 {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		return seed
	}
	for y := range 256 {
		for x := range 256 {
			r := next()
			img.SetRGBA(x, y, color.RGBA{uint8(r), uint8(r >> 8), uint8(r >> 16), 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeTestWARC(t *testing.T, dir string, pngData []byte) string {
	t.Helper()
	w, err := warcutil.NewWriter(dir, "in-", 1<<20, "test")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	imgHeaders := http.Header{}
	imgHeaders.Set("Content-Type", "image/png")
	imgHeaders.Set("Content-Length", "0")
	rec, err := warcutil.BuildResponseRecord("https://example.test/img.png", now, "HTTP/1.1 200 OK", imgHeaders, bytes.NewReader(pngData))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(rec); err != nil {
		t.Fatal(err)
	}
	rec.Close()

	html := []byte(`<!doctype html><html><head><title>x</title></head><body><div id="search-top-box" class="form-search"><form id="search-top-box-form" action="dummy"><input type="text" name="query"></form></div><div class="menu-item"><img src="/i.png"><a href="/random:random-scp">随机SCP</a></div><div class="menu-item"><a href="/">主页</a></div><p>hello</p></body></html>`)
	htmlHeaders := http.Header{}
	htmlHeaders.Set("Content-Type", "text/html; charset=utf-8")
	htmlHeaders.Set("Content-Encoding", "gzip")
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := gz.Write(html); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	html = gzBuf.Bytes()
	rec2, err := warcutil.BuildResponseRecord("https://example.test/", now, "HTTP/1.1 200 OK", htmlHeaders, bytes.NewReader(html))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(rec2); err != nil {
		t.Fatal(err)
	}
	rec2.Close()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.warc.gz"))
	if len(files) != 1 {
		t.Fatalf("expected 1 input warc, got %v", files)
	}
	return files[0]
}

func TestRunConvertsMediaAndKeepsHTML(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	inDir := t.TempDir()
	outDir := t.TempDir()
	inputWARC := writeTestWARC(t, inDir, testPNG(t))
	origBytes, err := os.ReadFile(inputWARC)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		InDir:         inDir,
		OutDir:        outDir,
		Jobs:          1,
		MaxMediaBytes: 1 << 20,
		Logger:        log.New(io.Discard, "", 0),
		Media:         media.Config{CacheDir: t.TempDir(), ImageCodec: "avif"},
	}
	if err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	afterBytes, _ := os.ReadFile(inputWARC)
	if !bytes.Equal(origBytes, afterBytes) {
		t.Fatalf("input WARC must not be modified")
	}
	outFiles, _ := filepath.Glob(filepath.Join(outDir, "*.warc.gz"))
	if len(outFiles) == 0 {
		t.Fatalf("no output warc produced")
	}
	// Re-running must skip already completed input WARC files.
	before := map[string]int64{}
	for _, f := range outFiles {
		st, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		before[filepath.Base(f)] = st.Size()
	}
	if err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("second run should skip completed inputs: %v", err)
	}
	outFiles2, _ := filepath.Glob(filepath.Join(outDir, "*.warc.gz"))
	if len(outFiles2) != len(outFiles) {
		t.Fatalf("second run changed output count: %v -> %v", outFiles, outFiles2)
	}
	for _, f := range outFiles2 {
		st, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if before[filepath.Base(f)] != st.Size() {
			t.Fatalf("completed output %s was modified by second run", f)
		}
	}
	// Simulate a crash after moving outputs but before writing the marker.
	if err := os.RemoveAll(filepath.Join(outDir, ".done")); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("resume after missing marker: %v", err)
	}
	outFiles, _ = filepath.Glob(filepath.Join(outDir, "*.warc.gz"))
	if len(outFiles) != 1 {
		t.Fatalf("expected 1 output warc after resume, got %v", outFiles)
	}

	rd, err := gowarc.Open(outFiles[0], gowarc.ReaderConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	seen := map[string]string{}
	seenBody := map[string]string{}
	seenEncoding := map[string]string{}
	seenLength := map[string]string{}
	responses := 0
	for {
		rec, err := rd.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read optimized warc: %v", err)
		}
		if len(rec.Validation) > 0 {
			t.Errorf("validation findings: %v", rec.Validation)
		}
		wr := rec.WarcRecord
		if wr != nil && wr.Type() == gowarc.Response {
			responses++
			block := wr.Block().(gowarc.HttpBlock)
			target := wr.WarcHeader().Get(gowarc.WarcTargetURI)
			seen[target] = block.HttpHeader().Get("Content-Type")
			seenEncoding[target] = block.HttpHeader().Get("Content-Encoding")
			seenLength[target] = block.HttpHeader().Get("Content-Length")
			if br, berr := block.PayloadBytes(); berr == nil {
				if body, rerr := io.ReadAll(br); rerr == nil {
					seenBody[target] = string(body)
				}
			}
		}
		rec.Close()
	}
	if responses != 2 {
		t.Fatalf("expected 2 responses, got %d", responses)
	}
	if ct := seen["https://example.test/img.png"]; ct != "image/avif" {
		t.Fatalf("image content-type = %q, want image/avif", ct)
	}
	if ct := seen["https://example.test/"]; !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("html content-type = %q", ct)
	}
	htmlBody := seenBody["https://example.test/"]
	if strings.Contains(htmlBody, "search-top-box") || strings.Contains(htmlBody, "/random:") {
		t.Fatalf("search/random UI was not stripped: %s", htmlBody)
	}
	if !strings.Contains(htmlBody, "主页") || !strings.Contains(htmlBody, "hello") {
		t.Fatalf("cleaned HTML lost content: %s", htmlBody)
	}
	if enc := seenEncoding["https://example.test/"]; enc != "" {
		t.Fatalf("cleaned HTML Content-Encoding = %q, want empty", enc)
	}
	if cl := seenLength["https://example.test/"]; cl != strconv.Itoa(len(htmlBody)) {
		t.Fatalf("cleaned HTML Content-Length = %q, want %d", cl, len(htmlBody))
	}
}
