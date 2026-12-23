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
