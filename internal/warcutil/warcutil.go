package warcutil

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v6"
)

// We intentionally only archive response records (the payload warc2zim needs).
func recordOptions() []gowarc.WarcRecordOption {
	return []gowarc.WarcRecordOption{
		gowarc.WithAddMissingRecordId(true),
		gowarc.WithAddMissingContentLength(true),
		gowarc.WithAddMissingDigest(true),
	}
}

// NewWriter creates a gzip WARC writer that rotates files at maxFileSize.
func NewWriter(dir, prefix string, maxFileSize int64, software string) (*gowarc.FileWriter, error) {
	opts := []gowarc.FileWriterOption{
		gowarc.WithFileNameGenerator(&gowarc.PatternNameGenerator{Directory: dir, Prefix: prefix}),
		gowarc.WithMaxFileSize(maxFileSize),
		gowarc.WithCompression(true),
		gowarc.WithRecordOptions(recordOptions()...),
		gowarc.WithWarcInfoFunc(func(b gowarc.WarcRecordBuilder) error {
			b.AddWarcHeader("software", software)
			b.AddWarcHeader("format", "WARC File Format 1.1")
			b.AddWarcHeader("conformsTo", "http://iipc.github.io/warc-specifications/specifications/warc-format/warc-1.1/")
			return nil
		}),
	}
	return gowarc.NewFileWriter(opts...)
}

var hopHeaders = map[string]bool{
	"connection":          true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
}

// sensitiveResponseHeaders should not be preserved in public WARC archives.
var sensitiveResponseHeaders = map[string]bool{
	"set-cookie":  true,
	"set-cookie2": true,
}

// RecoverOpenFiles salvages unfinalized gowarc .open files left behind by an
// interrupted crawl. Complete records are preserved; a truncated trailing
// record is discarded. Fully valid files are simply renamed to .warc.gz.
func RecoverOpenFiles(dir string, logf func(string, ...any)) error {
	matches, err := filepath.Glob(filepath.Join(dir, "*.open"))
	if err != nil {
		return err
	}
	sort.Strings(matches)
	for _, path := range matches {
		if err := recoverOpenFile(path, logf); err != nil && logf != nil {
			logf("recover %s: %v", filepath.Base(path), err)
		}
	}
	return nil
}

func recoverOpenFile(path string, logf func(string, ...any)) error {
	n, complete, scanErr := scanWARC(path)
	final := strings.TrimSuffix(path, ".open")
	if final == path {
		final += ".warc.gz"
	}
	final = uniqueWARCPath(final)
	if complete {
		if err := os.Rename(path, final); err != nil {
			return err
		}
		if logf != nil {
			logf("recovered %s (%d records)", filepath.Base(final), n)
		}
		return nil
	}
	if n == 0 {
		bad := path + ".bad"
		if err := os.Rename(path, bad); err != nil {
			return err
		}
		return fmt.Errorf("no complete records (%v); moved to %s", scanErr, filepath.Base(bad))
	}
	dir := filepath.Dir(path)
	tmpDir, err := os.MkdirTemp(dir, ".recover-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	w, err := NewWriter(tmpDir, "recovered-", 1<<30, "scpcrawl recover")
	if err != nil {
		return err
	}
	rd, err := gowarc.Open(path, gowarc.ReaderConfig{})
	if err != nil {
		w.Close()
		return err
	}
	copied := 0
	for {
		rec, rerr := rd.Next()
		if rerr != nil {
			if rec.WarcRecord != nil {
				rec.Close()
			}
			break
		}
		if rec.WarcRecord == nil {
			rec.Close()
			continue
		}
		if rec.WarcRecord.Type() != gowarc.Warcinfo {
			if _, werr := w.Write(rec.WarcRecord); werr != nil {
				rec.Close()
				rd.Close()
				w.Close()
				return werr
			}
			copied++
		}
		rec.Close()
	}
	rd.Close()
	if err := w.Close(); err != nil {
		return err
	}
	outFiles, _ := filepath.Glob(filepath.Join(tmpDir, "*.warc.gz"))
	sort.Strings(outFiles)
	if len(outFiles) == 0 {
		return fmt.Errorf("salvage produced no output")
	}
	baseFinal := strings.TrimSuffix(final, ".warc.gz")
	for i, src := range outFiles {
		dst := final
		if i > 0 {
			dst = fmt.Sprintf("%s-%d.warc.gz", baseFinal, i+1)
		}
		dst = uniqueWARCPath(dst)
		if err := os.Rename(src, dst); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	if logf != nil {
		logf("recovered %s: kept %d records, discarded truncated tail (%v)", filepath.Base(final), copied, scanErr)
	}
	return nil
}

func scanWARC(path string) (count int, complete bool, err error) {
	rd, err := gowarc.Open(path, gowarc.ReaderConfig{})
	if err != nil {
		return 0, false, err
	}
	defer rd.Close()
	for {
		rec, rerr := rd.Next()
		if rerr == io.EOF {
			return count, true, nil
		}
		if rerr != nil {
			if rec.WarcRecord != nil {
				rec.Close()
			}
			return count, false, rerr
		}
		if rec.WarcRecord != nil {
			count++
		}
		if cerr := rec.Close(); cerr != nil {
			return count, false, cerr
		}
	}
}

func uniqueWARCPath(p string) string {
	if _, err := os.Stat(p); os.IsNotExist(err) {
		return p
	}
	const suffix = ".warc.gz"
	if strings.HasSuffix(p, suffix) {
		stem := strings.TrimSuffix(p, suffix)
		for i := 1; ; i++ {
			cand := fmt.Sprintf("%s-recovered-%d%s", stem, i, suffix)
			if _, err := os.Stat(cand); os.IsNotExist(err) {
				return cand
			}
		}
	}
	for i := 1; ; i++ {
		cand := fmt.Sprintf("%s-recovered-%d", p, i)
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			return cand
		}
	}
}

// CleanHeaders clones h and strips hop-by-hop headers.
func CleanHeaders(h http.Header) http.Header {
	out := make(http.Header, len(h))
	for k, vv := range h {
		lk := strings.ToLower(k)
		if hopHeaders[lk] || sensitiveResponseHeaders[lk] {
			continue
		}
		out[k] = append([]string(nil), vv...)
	}
	return out
}

// BuildResponseRecord builds a WARC response record whose HTTP block is
// statusLine+headers+CRLF+body. Content-Length must match the body bytes in
// headers (callers set it to the exact body size).
func BuildResponseRecord(targetURI string, date time.Time, statusLine string, headers http.Header, body io.Reader) (gowarc.WarcRecord, error) {
	if date.IsZero() {
		date = time.Now().UTC()
	}
	b := gowarc.NewRecordBuilder(gowarc.Response, recordOptions()...)
	b.AddWarcHeaderTime(gowarc.WarcDate, date)
	b.AddWarcHeader(gowarc.WarcTargetURI, targetURI)
	b.AddWarcHeader(gowarc.ContentType, "application/http;msgtype=response")
	if ct := headers.Get("Content-Type"); ct != "" {
		b.AddWarcHeader(gowarc.WarcIdentifiedPayloadType, ct)
	}
	if _, err := b.WriteString(statusLine + "\r\n"); err != nil {
		b.Close()
		return nil, err
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range headers[k] {
			if _, err := fmt.Fprintf(b, "%s: %s\r\n", k, v); err != nil {
				b.Close()
				return nil, err
			}
		}
	}
	if _, err := b.WriteString("\r\n"); err != nil {
		b.Close()
		return nil, err
	}
	if body != nil {
		if _, err := b.ReadFrom(body); err != nil {
			b.Close()
			return nil, err
		}
	}
	rec, validation, err := b.Build()
	if err != nil {
		b.Close()
		return nil, err
	}
	for _, v := range validation {
		_ = v // non-fatal validation warnings are intentionally ignored
	}
	return rec, nil
}
