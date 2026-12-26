package rewrite

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v6"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/jsrewrite"
	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"
	"github.com/MCSeekeri/scp-offline/internal/rewrite/urlrewrite"
)

// Manifest is the spool manifest consumed by scripts/pack_spool.py.
type Manifest struct {
	Format          int      `json:"format"`
	Name            string   `json:"name"`
	Language        string   `json:"language"`
	Title           string   `json:"title"`
	Description     string   `json:"description"`
	LongDescription string   `json:"long_description,omitempty"`
	Creator         string   `json:"creator"`
	Publisher       string   `json:"publisher"`
	Date            string   `json:"date,omitempty"`
	Tags            []string `json:"tags,omitempty"`
	Scraper         string   `json:"scraper,omitempty"`
	XContentDate    string   `json:"x_content_date,omitempty"`
	MainPath        string   `json:"main_path"`
	CustomCSS       bool     `json:"custom_css"`
	BlobFile        string   `json:"blob_file,omitempty"`
}

// SpoolEntry is one line of entries.jsonl.
type SpoolEntry struct {
	Kind       string `json:"kind"`
	Path       string `json:"path"`
	Title      string `json:"title,omitempty"`
	MIMEType   string `json:"mimetype,omitempty"`
	Front      bool   `json:"front,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Size       int64  `json:"size,omitempty"`
	BlobOffset int64  `json:"blob_offset"`
	SourceURL  string `json:"source_url,omitempty"`
	Target     string `json:"target,omitempty"`
}

// PipelineOptions configures BuildSpool.
type PipelineOptions struct {
	Inputs                   []string
	SpoolDir                 string
	MainURL                  string
	Name                     string
	Title                    string
	Description              string
	LongDescription          string
	Creator                  string
	Publisher                string
	Language                 string
	Date                     string
	Tags                     string
	Scraper                  string
	CustomCSS                bool
	Workers                  int
	CharsetsToTry            []string
	ContentHeaderBytesLength int
	DeletedFile              string
	deleted                  map[types.ZimPath]struct{}
}

type gatherResult struct {
	files        []string
	expected     map[types.ZimPath]struct{}
	redirections map[types.ZimPath]types.ZimPath
	revisits     map[types.ZimPath]types.ZimPath
	mainPath     types.ZimPath
	mainFound    bool
	title        string
	language     string
	warcSoftware string
	contentDate  string
}

func listWARCFiles(inputs []string) ([]string, error) {
	var files []string
	seen := map[string]bool{}
	for _, in := range inputs {
		st, err := os.Stat(in)
		if err != nil {
			return nil, err
		}
		if !st.IsDir() {
			if !seen[in] {
				seen[in] = true
				files = append(files, in)
			}
			continue
		}
		ents, err := os.ReadDir(in)
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasSuffix(name, ".warc.gz") || strings.HasSuffix(name, ".warc") {
				p := filepath.Join(in, name)
				if !seen[p] {
					seen[p] = true
					files = append(files, p)
				}
			}
		}
	}
	sort.Slice(files, func(i, j int) bool {
		// Newest capture first: duplicate URLs are resolved first-wins by the
		// spool writer, so incremental updates must precede old WARCs.
		return filepath.Base(files[i]) > filepath.Base(files[j])
	})
	return files, nil
}

func discoverDeletedFiles(inputs []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(dir string) {
		p := filepath.Join(dir, "deleted-urls.txt")
		if seen[p] {
			return
		}
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, in := range inputs {
		st, err := os.Stat(in)
		if err != nil {
			continue
		}
		dir := in
		if !st.IsDir() {
			dir = filepath.Dir(dir)
		}
		add(dir)
		if parent := filepath.Dir(dir); parent != dir {
			add(parent)
		}
	}
	sort.Strings(out)
	return out
}

func loadDeletedFromInputs(inputs []string) (map[types.ZimPath]struct{}, error) {
	files := discoverDeletedFiles(inputs)
	if len(files) == 0 {
		return nil, nil
	}
	out := map[types.ZimPath]struct{}{}
	for _, f := range files {
		part, err := loadDeletedPaths(f)
		if err != nil {
			return nil, err
		}
		for p := range part {
			out[p] = struct{}{}
		}
	}
	return out, nil
}

func loadDeletedPaths(file string) (map[types.ZimPath]struct{}, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("read deleted file %s: %w", file, err)
	}
	out := map[types.ZimPath]struct{}{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		p, err := urlrewrite.NormalizeURL(line)
		if err != nil {
			return nil, fmt.Errorf("deleted file %s:%d: invalid URL %q: %w", file, i+1, line, err)
		}
		out[p] = struct{}{}
	}
	return out, nil
}

func httpBlockOf(wr gowarc.WarcRecord) gowarc.HttpBlock {
	if wr == nil {
		return nil
	}
	b, _ := wr.Block().(gowarc.HttpBlock)
	return b
}

func headersOf(wr gowarc.WarcRecord) http.Header {
	b := httpBlockOf(wr)
	if b == nil {
		return nil
	}
	h := b.HttpHeader()
	if h == nil {
		return nil
	}
	return *h
}

func statusOf(wr gowarc.WarcRecord) int {
	b := httpBlockOf(wr)
	if b == nil {
		return 0
	}
	line := string(b.ProtocolHeaderBytes())
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = line[:i]
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	var code int
	_, _ = fmt.Sscanf(fields[1], "%d", &code)
	return code
}

func isProcessableStatus(code int) bool {
	switch code {
	case 200, 201, 202, 203, 206, 301, 302, 307, 308:
		return true
	}
	return false
}

func isRedirectStatus(code int) bool {
	return code == 301 || code == 302 || code == 307 || code == 308
}

func resolveURL(base, ref string) string {
	bu, err := url.Parse(base)
	if err != nil {
		return ref
	}
	ru, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return bu.ResolveReference(ru).String()
}

func payloadBytes(wr gowarc.WarcRecord, headers http.Header) ([]byte, error) {
	b, ok := wr.Block().(gowarc.PayloadBlock)
	if !ok {
		return nil, nil
	}
	r, err := b.PayloadBytes()
	if err != nil {
		return nil, err
	}
	if rc, ok := r.(io.Closer); ok {
		defer rc.Close()
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if headers != nil && strings.Contains(strings.ToLower(headers.Get("Content-Encoding")), "gzip") {
		zr, zerr := gzip.NewReader(bytes.NewReader(data))
		if zerr != nil {
			return nil, fmt.Errorf("decode gzip payload: %w", zerr)
		}
		defer zr.Close()
		decoded, derr := io.ReadAll(zr)
		if derr != nil {
			return nil, fmt.Errorf("decode gzip payload: %w", derr)
		}
		return decoded, nil
	}
	return data, nil
}

// payloadReader returns a streaming reader for a response payload, decoding
// Content-Encoding: gzip when present. The caller must invoke closeFn before
// advancing the WARC reader.
func payloadReader(wr gowarc.WarcRecord, headers http.Header) (io.Reader, func(), error) {
	b, ok := wr.Block().(gowarc.PayloadBlock)
	if !ok {
		return bytes.NewReader(nil), func() {}, nil
	}
	r, err := b.PayloadBytes()
	if err != nil {
		return nil, nil, err
	}
	closers := make([]io.Closer, 0, 2)
	if rc, ok := r.(io.Closer); ok {
		closers = append(closers, rc)
	}
	closeAll := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			_ = closers[i].Close()
		}
	}
	if headers != nil && strings.Contains(strings.ToLower(headers.Get("Content-Encoding")), "gzip") {
		zr, zerr := gzip.NewReader(r)
		if zerr != nil {
			closeAll()
			return nil, nil, fmt.Errorf("decode gzip payload: %w", zerr)
		}
		closers = append(closers, zr)
		r = zr
	}
	return r, closeAll, nil
}

// canStreamNonHTML reports whether a non-HTML response needs no in-memory
// rewrite or PDF title extraction and can be copied straight to blobs.pack.
func canStreamNonHTML(u, contentType, resourceType string, p types.ZimPath) bool {
	dm := declaredMIME(contentType)
	switch dm {
	case "", "text/css", "application/json", "application/pdf", "text/plain", "application/octet-stream":
		return false
	}
	if htmlTypes[dm] || jsTypes[dm] || strings.HasSuffix(string(p), ".json") {
		return false
	}
	mode := rewriteMode(RecordInput{
		URL:          u,
		Method:       "GET",
		ContentType:  contentType,
		ResourceType: resourceType,
	}, dm, p)
	return mode == ""
}

func titleFromHTML(content []byte) string {
	s := string(content)
	lower := strings.ToLower(s)
	i := strings.Index(lower, "<title")
	if i < 0 {
		return ""
	}
	j := strings.IndexByte(lower[i:], '>')
	if j < 0 {
		return ""
	}
	start := i + j + 1
	k := strings.Index(lower[start:], "</title")
	if k < 0 {
		return ""
	}
	title := strings.TrimSpace(s[start : start+k])
	title = strings.TrimSpace(htmlUnescape(title))
	return title
}

func htmlUnescape(s string) string {
	// Minimal entity unescape sufficient for <title>.
	repl := strings.NewReplacer(
		"&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'", "&apos;", "'",
	)
	return repl.Replace(s)
}

func downloadFilename(headers http.Header) string {
	if headers == nil {
		return ""
	}
	cd := headers.Get("Content-Disposition")
	if cd == "" {
		return ""
	}
	_, params, err := mime.ParseMediaType(cd)
	if err != nil {
		return ""
	}
	name := params["filename"]
	if name == "" {
		name = params["filename*"]
	}
	if name == "" {
		return ""
	}
	if idx := strings.LastIndexAny(name, `/\`); idx >= 0 {
		name = name[idx+1:]
	}
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return ""
	}
	return name
}

func gatherAll(ctx context.Context, opts PipelineOptions) (*gatherResult, error) {
	files, err := listWARCFiles(opts.Inputs)
	if err != nil {
		return nil, err
	}
	mainURL := opts.MainURL
	if mainURL == "" {
		return nil, fmt.Errorf("main URL is required")
	}
	mainPath, err := urlrewrite.NormalizeURL(mainURL)
	if err != nil {
		return nil, err
	}
	res := &gatherResult{
		files:        files,
		expected:     map[types.ZimPath]struct{}{},
		redirections: map[types.ZimPath]types.ZimPath{},
		revisits:     map[types.ZimPath]types.ZimPath{},
		mainPath:     mainPath,
		language:     opts.Language,
	}
	var minDate, maxDate string
	seenRecords := map[types.ZimPath]struct{}{}
	for _, f := range files {
		rd, err := gowarc.Open(f, gowarc.ReaderConfig{})
		if err != nil {
			return nil, err
		}
		for {
			if err := ctx.Err(); err != nil {
				rd.Close()
				return nil, err
			}
			rec, err := rd.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				rec.Close()
				rd.Close()
				return nil, fmt.Errorf("read %s: %w", f, err)
			}
			wr := rec.WarcRecord
			if wr == nil {
				rec.Close()
				continue
			}
			switch wr.Type() {
			case gowarc.Warcinfo:
				if res.warcSoftware == "" {
					if data, perr := payloadBytes(wr, nil); perr == nil {
						for _, line := range strings.Split(string(data), "\n") {
							if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "software:") {
								res.warcSoftware = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "Software:"))
								break
							}
						}
					}
				}
			case gowarc.Response, gowarc.Revisit:
				u := wr.WarcHeader().Get(gowarc.WarcTargetURI)
				if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
					rec.Close()
					continue
				}
				p, perr := urlrewrite.NormalizeURL(u)
				if perr != nil {
					rec.Close()
					continue
				}
				if _, dead := opts.deleted[p]; dead {
					rec.Close()
					continue
				}
				if _, seen := seenRecords[p]; seen {
					rec.Close()
					continue
				}
				seenRecords[p] = struct{}{}
				hdrs := headersOf(wr)
				code := statusOf(wr)
				if wr.Type() == gowarc.Revisit && code == 0 {
					code = 200
				}
				if !isProcessableStatus(code) {
					if wr.Type() == gowarc.Response && !res.mainFound && p == res.mainPath {
						rec.Close()
						rd.Close()
						return nil, fmt.Errorf("main URL returned unprocessable HTTP code %d", code)
					}
					rec.Close()
					continue
				}
				if wr.Type() == gowarc.Response {
					if date := wr.WarcHeader().Get(gowarc.WarcDate); len(date) >= 10 {
						d := date[:10]
						if minDate == "" || d < minDate {
							minDate = d
						}
						if maxDate == "" || d > maxDate {
							maxDate = d
						}
					}
				}
				if wr.Type() == gowarc.Revisit {
					ref := wr.WarcHeader().Get("WARC-Refers-To-Target-URI")
					if ref != "" && ref != u {
						if tp, e := urlrewrite.NormalizeURL(ref); e == nil && tp != p {
							res.revisits[p] = tp
						}
					}
				}
				if isRedirectStatus(code) {
					if _, exists := res.redirections[p]; !exists && hdrs != nil {
						if loc := hdrs.Get("Location"); loc != "" {
							if tp, e := urlrewrite.NormalizeURL(resolveURL(u, loc)); e == nil && tp != p {
								res.redirections[p] = tp
							}
						}
					}
				} else {
					res.expected[p] = struct{}{}
				}
				if wr.Type() == gowarc.Response && !res.mainFound {
					if p == res.mainPath {
						if code == 301 || code == 302 || code == 307 {
							if hdrs != nil {
								if loc := hdrs.Get("Location"); loc != "" {
									if np, e := urlrewrite.NormalizeURL(resolveURL(u, loc)); e == nil {
										res.mainPath = np
									}
								}
							}
						} else {
							res.mainFound = true
							if res.title == "" && (declaredMIME(hdrs.Get("Content-Type")) == "text/html" || declaredMIME(hdrs.Get("Content-Type")) == "application/xhtml+xml" || declaredMIME(hdrs.Get("Content-Type")) == "application/xhtml") {
								if data, e := payloadBytes(wr, hdrs); e == nil {
									res.title = titleFromHTML(data)
								}
							}
						}
					}
				}
			}
			rec.Close()
		}
		rd.Close()
	}

	// Resolve redirect chains / drop redirects whose final target is absent.
	var drop []types.ZimPath
	for src, target := range res.redirections {
		if _, ok := res.expected[src]; ok {
			drop = append(drop, src)
			continue
		}
		final := target
		seen := map[types.ZimPath]bool{src: true}
		loop := false
		for {
			if seen[final] {
				loop = true
				break
			}
			next, ok := res.redirections[final]
			if !ok {
				break
			}
			if _, isExpected := res.expected[final]; isExpected {
				break
			}
			seen[final] = true
			final = next
		}
		if loop {
			drop = append(drop, src)
			continue
		}
		if _, ok := res.expected[final]; ok {
			res.expected[src] = struct{}{}
		} else {
			drop = append(drop, src)
		}
	}
	for _, p := range drop {
		delete(res.redirections, p)
	}
	if !res.mainFound {
		return nil, fmt.Errorf("main page not found: %s", res.mainPath)
	}
	if minDate != "" {
		if minDate == maxDate {
			res.contentDate = minDate
		} else {
			res.contentDate = minDate + "," + maxDate
		}
	}
	return res, nil
}

type blobRef struct {
	offset int64
	size   int64
}

type spoolWriter struct {
	spool      string
	entries    *bufio.Writer
	entryFile  *os.File
	entryMu    sync.Mutex
	pack       *bufio.Writer
	packFile   *os.File
	packOffset int64
	packMu     sync.Mutex
	blobs      map[string]blobRef
	stateMu    sync.Mutex
	added      map[types.ZimPath]struct{}
	redirs     map[types.ZimPath]types.ZimPath
	modMu      sync.Mutex
	modules    map[types.ZimPath]struct{}
	items      int
	redirect   int
}

// prepareSpoolDir refuses to recursively remove obviously dangerous or
// unrelated non-empty directories. A directory is treated as an existing spool
// only when it is empty or contains at least one known spool marker.
func prepareSpoolDir(spool string) error {
	if strings.TrimSpace(spool) == "" {
		return fmt.Errorf("spool directory is required")
	}
	abs, err := filepath.Abs(spool)
	if err != nil {
		return err
	}
	abs = filepath.Clean(abs)
	if abs == string(filepath.Separator) {
		return fmt.Errorf("refusing to clear filesystem root %q", abs)
	}
	if cwd, err := os.Getwd(); err == nil && abs == filepath.Clean(cwd) {
		return fmt.Errorf("refusing to clear current working directory %q", abs)
	}
	if home, err := os.UserHomeDir(); err == nil && abs == filepath.Clean(home) {
		return fmt.Errorf("refusing to clear home directory %q", abs)
	}
	st, err := os.Stat(abs)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("spool path is not a directory: %s", abs)
	}
	ents, err := os.ReadDir(abs)
	if err != nil {
		return err
	}
	if len(ents) == 0 {
		return nil
	}
	for _, marker := range []string{"manifest.json", "commit.json", "entries.jsonl", "blobs.pack"} {
		if _, err := os.Stat(filepath.Join(abs, marker)); err == nil {
			return nil
		}
	}
	return fmt.Errorf("refusing to clear non-empty non-spool directory %s (remove it manually if intended)", abs)
}

func newSpoolWriter(spool string) (*spoolWriter, error) {
	if err := prepareSpoolDir(spool); err != nil {
		return nil, err
	}
	if err := os.RemoveAll(spool); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(spool, 0o755); err != nil {
		return nil, err
	}
	ef, err := os.Create(filepath.Join(spool, "entries.jsonl"))
	if err != nil {
		return nil, err
	}
	pf, err := os.Create(filepath.Join(spool, "blobs.pack"))
	if err != nil {
		ef.Close()
		return nil, err
	}
	return &spoolWriter{
		spool:     spool,
		entries:   bufio.NewWriterSize(ef, 1<<20),
		entryFile: ef,
		pack:      bufio.NewWriterSize(pf, 4<<20),
		packFile:  pf,
		blobs:     map[string]blobRef{},
		added:     map[types.ZimPath]struct{}{},
		redirs:    map[types.ZimPath]types.ZimPath{},
		modules:   map[types.ZimPath]struct{}{},
	}, nil
}

func (w *spoolWriter) close() error {
	var firstErr error
	w.entryMu.Lock()
	if err := w.entries.Flush(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := w.entryFile.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	w.entryMu.Unlock()
	w.packMu.Lock()
	if err := w.pack.Flush(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := w.packFile.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	w.packMu.Unlock()
	return firstErr
}

func (w *spoolWriter) notify(p types.ZimPath) {
	w.modMu.Lock()
	w.modules[p] = struct{}{}
	w.modMu.Unlock()
}

func (w *spoolWriter) snapshotModules() map[types.ZimPath]struct{} {
	w.modMu.Lock()
	defer w.modMu.Unlock()
	out := make(map[types.ZimPath]struct{}, len(w.modules))
	for k := range w.modules {
		out[k] = struct{}{}
	}
	return out
}

func (w *spoolWriter) writeEntry(e SpoolEntry) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	w.entryMu.Lock()
	defer w.entryMu.Unlock()
	if _, err := w.entries.Write(b); err != nil {
		return err
	}
	return w.entries.WriteByte('\n')
}

func (w *spoolWriter) writeBlob(content []byte) (string, int64, int64, error) {
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	size := int64(len(content))
	w.packMu.Lock()
	defer w.packMu.Unlock()
	if ref, ok := w.blobs[sha]; ok {
		return sha, ref.offset, ref.size, nil
	}
	offset := w.packOffset
	if _, err := w.pack.Write(content); err != nil {
		return "", 0, 0, err
	}
	w.packOffset += size
	w.blobs[sha] = blobRef{offset: offset, size: size}
	return sha, offset, size, nil
}

// writeBlobStream appends a payload directly to blobs.pack without buffering
// the whole resource in memory. It still computes the content SHA-256 while
// streaming. Unlike writeBlob, duplicate streamed payloads are not reclaimed;
// this is rare for media and avoids a second read/temp file.
func (w *spoolWriter) writeBlobStream(r io.Reader) (string, int64, int64, error) {
	w.packMu.Lock()
	defer w.packMu.Unlock()
	offset := w.packOffset
	h := sha256.New()
	n, err := io.Copy(w.pack, io.TeeReader(r, h))
	if err != nil {
		return "", 0, 0, err
	}
	w.packOffset += n
	sha := hex.EncodeToString(h.Sum(nil))
	if _, ok := w.blobs[sha]; !ok {
		w.blobs[sha] = blobRef{offset: offset, size: n}
	}
	return sha, offset, n, nil
}

func (w *spoolWriter) writeStreamedItem(urlStr string, p types.ZimPath, mimeType, disposition string, r io.Reader) error {
	w.stateMu.Lock()
	if _, dup := w.added[p]; dup {
		w.stateMu.Unlock()
		return nil
	}
	w.stateMu.Unlock()
	entry := SpoolEntry{
		Kind:      "item",
		Path:      string(p),
		MIMEType:  mimeType,
		SourceURL: urlStr,
	}
	if disposition != "" && !strings.HasPrefix(mimeType, "text/") &&
		!strings.Contains(mimeType, "javascript") && !strings.Contains(mimeType, "json") {
		name := downloadFilename(http.Header{"Content-Disposition": {disposition}})
		if name != "" {
			last := string(p)
			if i := strings.LastIndexByte(last, '/'); i >= 0 {
				last = last[i+1:]
			}
			if name != last {
				entry.Path = string(p) + "/" + name
			}
		}
	}
	sha, offset, size, err := w.writeBlobStream(r)
	if err != nil {
		return err
	}
	if size == 0 {
		return nil
	}
	w.stateMu.Lock()
	if _, dup := w.added[p]; dup {
		w.stateMu.Unlock()
		return nil
	}
	w.added[p] = struct{}{}
	if entry.Path != string(p) {
		alias := types.ZimPath(entry.Path)
		if _, dupAlias := w.added[alias]; dupAlias {
			entry.Path = string(p)
		} else {
			w.added[alias] = struct{}{}
			w.redirs[p] = alias
		}
	}
	w.items++
	w.stateMu.Unlock()
	entry.SHA256 = sha
	entry.BlobOffset = offset
	entry.Size = size
	return w.writeEntry(entry)
}

type recordJob struct {
	URL          string
	Path         types.ZimPath
	Method       string
	ContentType  string
	ResourceType string
	Disposition  string
	Content      []byte
}

type recordResult struct {
	job   recordJob
	out   RecordOutput
	entry SpoolEntry
	skip  bool
	err   error
}

func processRecordJob(job recordJob, opts RewriteOptions) recordResult {
	out, err := RewriteRecord(RecordInput{
		URL:          job.URL,
		Method:       job.Method,
		ContentType:  job.ContentType,
		ResourceType: job.ResourceType,
		Content:      job.Content,
	}, opts)
	if err != nil {
		return recordResult{job: job, err: err}
	}
	if len(out.Content) == 0 {
		return recordResult{job: job, out: out, skip: true}
	}
	entry := SpoolEntry{
		Kind:      "item",
		Path:      string(out.Path),
		Title:     out.Title,
		MIMEType:  out.MIMEType,
		Front:     out.Title != "" && (out.MIMEType == "text/html" || out.MIMEType == "application/pdf"),
		SourceURL: job.URL,
	}
	// Content-Disposition download alias.
	if job.Disposition != "" && !strings.HasPrefix(out.MIMEType, "text/") &&
		!strings.Contains(out.MIMEType, "javascript") && !strings.Contains(out.MIMEType, "json") {
		name := downloadFilename(http.Header{"Content-Disposition": {job.Disposition}})
		if name != "" {
			last := string(out.Path)
			if i := strings.LastIndexByte(last, '/'); i >= 0 {
				last = last[i+1:]
			}
			if name != last {
				entry.Path = string(out.Path) + "/" + name
			}
		}
	}
	return recordResult{job: job, out: out, entry: entry}
}

type jsSource struct {
	url     string
	host    string
	content []byte
}

func discoverJSModules(sources map[types.ZimPath]jsSource, initial map[types.ZimPath]struct{}, opts RewriteOptions) map[types.ZimPath]struct{} {
	modules := make(map[types.ZimPath]struct{}, len(initial))
	queue := make([]types.ZimPath, 0, len(initial))
	for p := range initial {
		modules[p] = struct{}{}
		queue = append(queue, p)
	}
	// Standalone JS files can be ES modules without being referenced by a
	// <script type="module"> tag (e.g. imports discovered from another
	// module). Python's shared js_modules set treats them as modules when
	// auto-detection succeeds; seed the closure with all such files too.
	for p, src := range sources {
		if _, ok := modules[p]; ok {
			continue
		}
		if !bytes.Contains(src.content, []byte("import")) && !bytes.Contains(src.content, []byte("export")) {
			continue
		}
		text := toText(src.content, "", opts, true)
		if jsrewrite.DetectModule([]byte(text), src.host) {
			modules[p] = struct{}{}
			queue = append(queue, p)
		}
	}
	processed := make(map[types.ZimPath]struct{}, len(modules))
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if _, done := processed[p]; done {
			continue
		}
		processed[p] = struct{}{}
		src, ok := sources[p]
		if !ok {
			continue
		}
		urw, err := urlrewrite.NewArticleURLRewriter(src.url, opts.ExistingZimPaths, opts.MissingZimPaths)
		if err != nil {
			continue
		}
		jr := jsrewrite.New(urw, nil, func(np types.ZimPath) {
			if _, ok := modules[np]; !ok {
				modules[np] = struct{}{}
				queue = append(queue, np)
			}
		})
		text := toText(src.content, "", opts, true)
		_, _ = jr.Rewrite([]byte(text), true)
	}
	return modules
}

func (w *spoolWriter) runPass(ctx context.Context, files []string, workers int, htmlPass bool, moduleSnapshot map[types.ZimPath]struct{}, jsCollect map[types.ZimPath]jsSource, opts RewriteOptions) error {
	if workers <= 0 {
		workers = max(1, runtime.NumCPU())
	}
	jobs := make(chan recordJob, workers*2)
	results := make(chan recordResult, workers*2)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				results <- processRecordJob(job, opts)
			}
		}()
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	var errMu sync.Mutex
	var firstErr error
	setErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for res := range results {
			if res.err != nil {
				setErr(fmt.Errorf("%s: %w", res.job.URL, res.err))
				continue
			}
			if res.skip {
				continue
			}
			origPath := res.out.Path
			w.stateMu.Lock()
			if _, dup := w.added[origPath]; dup {
				w.stateMu.Unlock()
				continue
			}
			w.added[origPath] = struct{}{}
			if res.entry.Path != string(origPath) {
				alias := types.ZimPath(res.entry.Path)
				if _, dupAlias := w.added[alias]; dupAlias {
					res.entry.Path = string(origPath)
				} else {
					w.added[alias] = struct{}{}
					w.redirs[origPath] = alias
				}
			}
			w.stateMu.Unlock()
			sha, offset, size, err := w.writeBlob(res.out.Content)
			if err != nil {
				setErr(err)
				continue
			}
			res.entry.SHA256 = sha
			res.entry.BlobOffset = offset
			res.entry.Size = size
			if err := w.writeEntry(res.entry); err != nil {
				setErr(err)
				continue
			}
			w.stateMu.Lock()
			w.items++
			w.stateMu.Unlock()
		}
	}()

	feederErr := func() error {
		for _, f := range files {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			rd, err := gowarc.Open(f, gowarc.ReaderConfig{})
			if err != nil {
				return err
			}
			for {
				rec, err := rd.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					rec.Close()
					rd.Close()
					return fmt.Errorf("read %s: %w", f, err)
				}
				wr := rec.WarcRecord
				if wr != nil && wr.Type() == gowarc.Response {
					u := wr.WarcHeader().Get(gowarc.WarcTargetURI)
					if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
						p, perr := urlrewrite.NormalizeURL(u)
						if perr == nil {
							if _, dead := opts.Deleted[p]; dead {
								rec.Close()
								continue
							}
							code := statusOf(wr)
							if isProcessableStatus(code) && !isRedirectStatus(code) {
								hdrs := headersOf(wr)
								ct := ""
								disp := ""
								if hdrs != nil {
									ct = hdrs.Get("Content-Type")
									disp = hdrs.Get("Content-Disposition")
								}
								isHTML := htmlTypes[declaredMIME(ct)]
								rt := wr.WarcHeader().Get("WARC-Resource-Type")
								if htmlPass && jsCollect != nil && jsTypes[declaredMIME(ct)] {
									data, derr := payloadBytes(wr, hdrs)
									if derr != nil {
										rec.Close()
										rd.Close()
										return derr
									}
									if _, ok := jsCollect[p]; !ok {
										host := ""
										if uu, uerr := url.Parse(u); uerr == nil {
											host = strings.ToLower(uu.Hostname())
										}
										jsCollect[p] = jsSource{url: u, host: host, content: data}
									}
								}
								streamable := !htmlPass && !isHTML && canStreamNonHTML(u, ct, rt, p)
								if (htmlPass && isHTML) || (!htmlPass && !isHTML && !streamable) {
									data, derr := payloadBytes(wr, hdrs)
									if derr != nil {
										rec.Close()
										rd.Close()
										return derr
									}
									job := recordJob{
										URL:          u,
										Path:         p,
										Method:       "GET",
										ContentType:  ct,
										ResourceType: rt,
										Disposition:  disp,
										Content:      data,
									}
									select {
									case jobs <- job:
									case <-ctx.Done():
										rec.Close()
										rd.Close()
										return ctx.Err()
									}
								} else if streamable {
									r, closeFn, rerr := payloadReader(wr, hdrs)
									if rerr != nil {
										rec.Close()
										rd.Close()
										return rerr
									}
									werr := w.writeStreamedItem(u, p, declaredMIME(ct), disp, r)
									closeFn()
									if werr != nil {
										rec.Close()
										rd.Close()
										return werr
									}
								}
							}
						}
					}
				}
				rec.Close()
			}
			rd.Close()
		}
		return nil
	}()
	close(jobs)
	<-writerDone
	if feederErr != nil {
		return feederErr
	}
	errMu.Lock()
	fe := firstErr
	errMu.Unlock()
	if fe != nil {
		return fe
	}
	return nil
}

// BuildSpool scans optimized WARCs, rewrites records in parallel and writes a
// spool directory consumable by scripts/pack_spool.py.
func BuildSpool(ctx context.Context, opts PipelineOptions) (*Manifest, error) {
	if opts.SpoolDir == "" {
		return nil, fmt.Errorf("spool dir is required")
	}
	if opts.Workers <= 0 {
		opts.Workers = max(1, runtime.NumCPU())
	}
	if len(opts.CharsetsToTry) == 0 {
		opts.CharsetsToTry = []string{"UTF-8", "ISO-8859-1"}
	}
	if opts.ContentHeaderBytesLength == 0 {
		opts.ContentHeaderBytesLength = 1024
	}
	if opts.DeletedFile != "" {
		deleted, derr := loadDeletedPaths(opts.DeletedFile)
		if derr != nil {
			return nil, derr
		}
		opts.deleted = deleted
	} else {
		deleted, derr := loadDeletedFromInputs(opts.Inputs)
		if derr != nil {
			return nil, derr
		}
		opts.deleted = deleted
	}
	g, err := gatherAll(ctx, opts)
	if err != nil {
		return nil, err
	}
	title := opts.Title
	if title == "" {
		title = g.title
	}
	if title == "" {
		title = "Untitled"
	}
	if len([]rune(title)) > 30 {
		r := []rune(title)
		title = string(r[:29]) + "…"
	}
	lang := opts.Language
	if lang == "" {
		lang = "zho"
	}
	sw, err := newSpoolWriter(opts.SpoolDir)
	if err != nil {
		return nil, err
	}
	closed := false
	defer func() {
		if !closed {
			_ = sw.close()
		}
	}()
	for src, target := range g.redirections {
		sw.redirs[src] = target
	}
	baseOpts := RewriteOptions{
		ExistingZimPaths:         g.expected,
		MissingZimPaths:          nil,
		CharsetsToTry:            opts.CharsetsToTry,
		ContentHeaderBytesLength: opts.ContentHeaderBytesLength,
		CustomCSS:                opts.CustomCSS,
		NotifyModule:             sw.notify,
		Deleted:                  opts.deleted,
	}

	log.Printf("rewrite: pass 1/3 html (%d expected paths)", len(g.expected))
	jsSources := map[types.ZimPath]jsSource{}
	if err := sw.runPass(ctx, g.files, opts.Workers, true, nil, jsSources, baseOpts); err != nil {
		return nil, err
	}
	modules := discoverJSModules(jsSources, sw.snapshotModules(), baseOpts)
	jsSources = nil
	baseOpts.JSModules = modules
	log.Printf("rewrite: pass 2/3 non-html (%d modules)", len(modules))
	if err := sw.runPass(ctx, g.files, opts.Workers, false, modules, nil, baseOpts); err != nil {
		return nil, err
	}
	// HTTP/download redirects, then revisit redirects not shadowed by items.
	for src, target := range sw.redirs {
		if err := sw.writeEntry(SpoolEntry{Kind: "redirect", Path: string(src), Target: string(target)}); err != nil {
			return nil, err
		}
		sw.redirect++
	}
	for src, target := range g.revisits {
		if _, ok := sw.added[src]; ok {
			continue
		}
		if err := sw.writeEntry(SpoolEntry{Kind: "redirect", Path: string(src), Target: string(target)}); err != nil {
			return nil, err
		}
		sw.redirect++
	}
	if err := sw.close(); err != nil {
		return nil, fmt.Errorf("close spool: %w", err)
	}
	closed = true

	tags := opts.Tags
	if tags == "" {
		tags = "_ftindex:yes;_category:other"
	}
	manifest := &Manifest{
		Format:          2,
		Name:            opts.Name,
		Language:        lang,
		Title:           title,
		Description:     opts.Description,
		LongDescription: opts.LongDescription,
		Creator:         opts.Creator,
		Publisher:       opts.Publisher,
		Date:            opts.Date,
		Tags:            strings.Split(tags, ";"),
		Scraper:         opts.Scraper,
		XContentDate:    g.contentDate,
		MainPath:        string(g.mainPath),
		CustomCSS:       opts.CustomCSS,
		BlobFile:        "blobs.pack",
	}
	mb, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(opts.SpoolDir, "manifest.json"), mb, 0o644); err != nil {
		return nil, err
	}
	commit := map[string]any{
		"format":    2,
		"items":     sw.items,
		"redirects": sw.redirect,
		"entries":   "entries.jsonl",
		"blob_file": "blobs.pack",
		"created":   time.Now().UTC().Format(time.RFC3339),
	}
	cb, _ := json.MarshalIndent(commit, "", "  ")
	if err := os.WriteFile(filepath.Join(opts.SpoolDir, "commit.json"), cb, 0o644); err != nil {
		return nil, err
	}
	log.Printf("rewrite finished: items=%d redirects=%d spool=%s", sw.items, sw.redirect, opts.SpoolDir)
	return manifest, nil
}
