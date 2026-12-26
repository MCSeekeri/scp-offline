package rewrite

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"
)

func TestSpoolWriterBlobPack(t *testing.T) {
	dir := t.TempDir()
	sw, err := newSpoolWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	shaA, offA, sizeA, err := sw.writeBlob([]byte("same"))
	if err != nil {
		t.Fatal(err)
	}
	shaA2, offA2, sizeA2, err := sw.writeBlob([]byte("same"))
	if err != nil {
		t.Fatal(err)
	}
	if shaA != shaA2 || offA != offA2 || sizeA != sizeA2 {
		t.Fatalf("duplicate blob not deduped: %q/%d/%d vs %q/%d/%d", shaA, offA, sizeA, shaA2, offA2, sizeA2)
	}
	shaB, offB, sizeB, err := sw.writeBlob([]byte("other"))
	if err != nil {
		t.Fatal(err)
	}
	if offB != offA+sizeA {
		t.Fatalf("second blob offset = %d, want %d", offB, offA+sizeA)
	}
	if err := sw.writeEntry(SpoolEntry{Kind: "item", Path: "-/a", MIMEType: "text/plain", SHA256: shaB, BlobOffset: offB, Size: sizeB}); err != nil {
		t.Fatal(err)
	}
	if err := sw.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "blobs")); !os.IsNotExist(err) {
		t.Fatalf("legacy blobs directory should not exist: %v", err)
	}
	pack, err := os.ReadFile(filepath.Join(dir, "blobs.pack"))
	if err != nil {
		t.Fatal(err)
	}
	if string(pack) != "sameother" {
		t.Fatalf("pack = %q", pack)
	}
	f, err := os.Open(filepath.Join(dir, "entries.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		t.Fatal("missing entry")
	}
	var e SpoolEntry
	if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
		t.Fatal(err)
	}
	if e.BlobOffset != offB || e.Size != sizeB || e.SHA256 != shaB {
		t.Fatalf("entry = %+v", e)
	}
}

func TestWriteStreamedItem(t *testing.T) {
	dir := t.TempDir()
	sw, err := newSpoolWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := sw.writeStreamedItem("https://example.com/a.png", "-/example.com/a.png", "image/png", "", strings.NewReader("pngdata")); err != nil {
		t.Fatal(err)
	}
	if err := sw.close(); err != nil {
		t.Fatal(err)
	}
	pack, err := os.ReadFile(filepath.Join(dir, "blobs.pack"))
	if err != nil {
		t.Fatal(err)
	}
	if string(pack) != "pngdata" {
		t.Fatalf("pack = %q", pack)
	}
	b, err := os.ReadFile(filepath.Join(dir, "entries.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var e SpoolEntry
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(b))), &e); err != nil {
		t.Fatal(err)
	}
	if e.Path != "-/example.com/a.png" || e.MIMEType != "image/png" || e.BlobOffset != 0 || e.Size != 7 || e.SHA256 == "" {
		t.Fatalf("entry = %+v", e)
	}
}

func TestCanStreamNonHTML(t *testing.T) {
	p := types.ZimPath("-/example.com/a.png")
	cases := []struct {
		name, ct, rt string
		path         types.ZimPath
		want         bool
	}{
		{"image", "image/png", "", p, true},
		{"video", "video/mp4; charset=binary", "", types.ZimPath("-/example.com/a.mp4"), true},
		{"css", "text/css", "", types.ZimPath("-/example.com/a.css"), false},
		{"js", "application/javascript", "", types.ZimPath("-/example.com/a.js"), false},
		{"json mime", "application/json", "", types.ZimPath("-/example.com/a"), false},
		{"json path", "image/png", "", types.ZimPath("-/example.com/a.json"), false},
		{"pdf", "application/pdf", "", types.ZimPath("-/example.com/a.pdf"), false},
		{"octet sniffable", "application/octet-stream", "", types.ZimPath("-/example.com/a"), false},
		{"stylesheet resource type", "image/png", "stylesheet", p, false},
		{"script resource type", "image/png", "script", p, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := canStreamNonHTML("https://example.com/a", tc.ct, tc.rt, tc.path)
			if got != tc.want {
				t.Fatalf("canStreamNonHTML(%q, %q, %q) = %v, want %v", tc.ct, tc.rt, tc.path, got, tc.want)
			}
		})
	}
}

func TestListWARCFilesNewestFirst(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"scp-20261221101342-0001-a.warc.gz", "scp-20261223110634-0001-a.warc.gz", "scp-20261222101342-0001-a.warc.gz"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files, err := listWARCFiles([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"scp-20261223110634-0001-a.warc.gz", "scp-20261222101342-0001-a.warc.gz", "scp-20261221101342-0001-a.warc.gz"}
	if len(files) != len(want) {
		t.Fatalf("files = %v", files)
	}
	for i := range want {
		if filepath.Base(files[i]) != want[i] {
			t.Fatalf("files[%d] = %s, want %s (all=%v)", i, filepath.Base(files[i]), want[i], files)
		}
	}
}

func TestAutoDiscoverDeletedFile(t *testing.T) {
	root := t.TempDir()
	warcDir := filepath.Join(root, "zim-warcs")
	if err := os.MkdirAll(warcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "deleted-urls.txt"), []byte("https://scp-wiki-cn.wikidot.com/scp-cn-4809\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := discoverDeletedFiles([]string{warcDir}); len(got) != 1 || got[0] != filepath.Join(root, "deleted-urls.txt") {
		t.Fatalf("discoverDeletedFiles(dir) = %v", got)
	}
	warc := filepath.Join(warcDir, "opt-x-0001.warc.gz")
	if err := os.WriteFile(warc, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := discoverDeletedFiles([]string{warc}); len(got) != 1 || got[0] != filepath.Join(root, "deleted-urls.txt") {
		t.Fatalf("discoverDeletedFiles(file) = %v", got)
	}
	got, err := loadDeletedFromInputs([]string{warcDir})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("auto deleted paths = %v", got)
	}
	// No tombstone anywhere: nil, no error.
	if got, err := loadDeletedFromInputs([]string{t.TempDir()}); err != nil || got != nil {
		t.Fatalf("no tombstone: got=%v err=%v", got, err)
	}
}

func TestLoadDeletedPaths(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "deleted.txt")
	if err := os.WriteFile(p, []byte("\n# comment\nhttps://scp-wiki-cn.wikidot.com/scp-cn-4809\nhttps://scp-wiki-cn.wikidot.com/scp-l371#frag\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := loadDeletedPaths(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d deleted paths: %v", len(got), got)
	}
	if _, err := loadDeletedPaths(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing deleted file must error")
	}
	if err := os.WriteFile(p, []byte("not a URL\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDeletedPaths(p); err == nil {
		t.Fatal("invalid URL in deleted file must error")
	}
}

func TestNewSpoolWriterRefusesNonSpoolDirectory(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(marker, []byte("important"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := newSpoolWriter(dir); err == nil {
		t.Fatal("expected refusal to clear non-empty non-spool directory")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("existing file was removed: %v", err)
	}
}
