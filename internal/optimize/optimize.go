package optimize

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nationallibraryofnorway/gowarc/v6"

	"github.com/MCSeekeri/scp-offline/internal/cleanhtml"
	"github.com/MCSeekeri/scp-offline/internal/media"
	"github.com/MCSeekeri/scp-offline/internal/urlutil"
	"github.com/MCSeekeri/scp-offline/internal/warcutil"
)

type Config struct {
	DataDir       string
	InDir         string
	OutDir        string
	Jobs          int
	Clean         bool
	MaxMediaBytes int64
	Media         media.Config
	Logger        *log.Logger
}

type fileStats struct {
	file      string
	responses int
	converted int
	cleaned   int
	kept      int
}

type job struct {
	file string
}

type marker struct {
	Input     string    `json:"input"`
	Size      int64     `json:"size"`
	ModTime   time.Time `json:"mod_time"`
	Outputs   []string  `json:"outputs"`
	Responses int       `json:"responses"`
	Converted int       `json:"converted"`
	Cleaned   int       `json:"cleaned"`
	Kept      int       `json:"kept"`
}

type result struct {
	stats fileStats
	err   error
}

func Run(ctx context.Context, cfg Config) error {
	if cfg.DataDir == "" {
		cfg.DataDir = "data"
	}
	if cfg.InDir == "" {
		cfg.InDir = filepath.Join(cfg.DataDir, "warcs")
	}
	if cfg.OutDir == "" {
		cfg.OutDir = filepath.Join(cfg.DataDir, "zim-warcs")
	}
	if cfg.Jobs <= 0 {
		cfg.Jobs = max(1, runtime.NumCPU())
	}
	if cfg.MaxMediaBytes <= 0 {
		cfg.MaxMediaBytes = 2 << 30
	}
	if cfg.Media.CacheDir == "" {
		cfg.Media.CacheDir = filepath.Join(cfg.DataDir, "media-cache")
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(os.Stderr, "", log.LstdFlags)
	}
	inAbs, err := filepath.Abs(cfg.InDir)
	if err != nil {
		return err
	}
	outAbs, err := filepath.Abs(cfg.OutDir)
	if err != nil {
		return err
	}
	if filepath.Clean(inAbs) == filepath.Clean(outAbs) {
		return fmt.Errorf("input and output WARC directories must differ (both are %s)", inAbs)
	}
	if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
		return err
	}
	doneDir := filepath.Join(cfg.OutDir, ".done")
	workRoot := filepath.Join(cfg.OutDir, ".tmp")
	if cfg.Clean {
		for _, pat := range []string{"*.warc.gz", "*.open"} {
			matches, _ := filepath.Glob(filepath.Join(cfg.OutDir, pat))
			for _, m := range matches {
				if err := os.Remove(m); err != nil {
					return fmt.Errorf("clean %s: %w", m, err)
				}
			}
		}
		if err := os.RemoveAll(doneDir); err != nil {
			return fmt.Errorf("clean %s: %w", doneDir, err)
		}
		if err := os.RemoveAll(workRoot); err != nil {
			return fmt.Errorf("clean %s: %w", workRoot, err)
		}
	}
	if err := os.MkdirAll(doneDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(workRoot, 0o755); err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(cfg.InDir, "*.warc.gz"))
	if err != nil {
		return err
	}
	sort.Strings(files)
	if len(files) == 0 {
		return fmt.Errorf("no input warc files in %s", cfg.InDir)
	}
	if open, _ := filepath.Glob(filepath.Join(cfg.InDir, "*.open")); len(open) > 0 {
		cfg.Logger.Printf("optimize: warning: %d unfinalized input .open WARC(s) ignored; resume crawl to recover them", len(open))
	}
	if foreign, ok := foreignOutput(cfg.OutDir, files); ok {
		return fmt.Errorf("output dir %s contains foreign/old-format WARC %s; use -clean or another -out", cfg.OutDir, foreign)
	}
	var pending []string
	skipped := 0
	for _, f := range files {
		if _, ok := loadMarker(cfg.OutDir, doneDir, f); ok {
			skipped++
			cfg.Logger.Printf("optimize: skip already completed %s", filepath.Base(f))
			continue
		}
		pending = append(pending, f)
	}
	if len(pending) == 0 {
		cfg.Logger.Printf("optimize: all %d input warc(s) already completed; nothing to do", len(files))
		return nil
	}
	if err := os.MkdirAll(filepath.Join(cfg.Media.CacheDir, "tmp"), 0o755); err != nil {
		return err
	}
	activeJobs := max(1, min(cfg.Jobs, len(pending)))
	if cfg.Media.Threads <= 0 {
		cfg.Media.Threads = max(1, runtime.NumCPU()/activeJobs)
	}
	svc, err := media.New(cfg.Media)
	if err != nil {
		return err
	}
	cfg.Logger.Printf("optimize: %d input warc(s) (%d already done, %d pending), jobs=%d, media_threads=%d, out=%s, media=%s",
		len(files), skipped, len(pending), cfg.Jobs, cfg.Media.Threads, cfg.OutDir, cfg.Media.CacheDir)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobsCh := make(chan job)
	resultsCh := make(chan result, len(pending))
	var wg sync.WaitGroup
	for range cfg.Jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobsCh {
				st, err := processOne(runCtx, j.file, cfg, doneDir, workRoot, svc)
				resultsCh <- result{stats: st, err: err}
				if err != nil {
					cancel()
				}
			}
		}()
	}
	go func() {
		defer close(jobsCh)
		for _, f := range pending {
			select {
			case jobsCh <- job{file: f}:
			case <-runCtx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(resultsCh)
	}()

	var firstErr error
	var totalResponses, totalConverted, totalCleaned, totalKept int
	for res := range resultsCh {
		if res.err != nil && firstErr == nil {
			firstErr = res.err
		}
		totalResponses += res.stats.responses
		totalConverted += res.stats.converted
		totalCleaned += res.stats.cleaned
		totalKept += res.stats.kept
		if res.stats.file != "" {
			cfg.Logger.Printf("optimize %s: responses=%d converted=%d cleaned=%d kept=%d",
				filepath.Base(res.stats.file), res.stats.responses, res.stats.converted, res.stats.cleaned, res.stats.kept)
		}
	}
	if firstErr != nil {
		return firstErr
	}
	cfg.Logger.Printf("optimize finished: processed=%d skipped_inputs=%d responses=%d converted=%d cleaned=%d kept=%d",
		len(pending), skipped, totalResponses, totalConverted, totalCleaned, totalKept)
	return nil
}

func inputTag(inputPath string) string {
	base := filepath.Base(inputPath)
	clean := sanitizeBase(base)
	sum := sha256.Sum256([]byte(base))
	return clean + "-" + hex.EncodeToString(sum[:4])
}

func sanitizeBase(base string) string {
	base = strings.TrimSuffix(base, ".warc.gz")
	var b strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "warc"
	}
	return b.String()
}

func foreignOutput(outDir string, inputs []string) (string, bool) {
	existing, _ := filepath.Glob(filepath.Join(outDir, "*.warc.gz"))
	if len(existing) == 0 {
		return "", false
	}
	prefixes := make([]string, 0, len(inputs))
	for _, f := range inputs {
		prefixes = append(prefixes, "opt-"+inputTag(f)+"-")
	}
	for _, p := range existing {
		base := filepath.Base(p)
		ok := false
		for _, pref := range prefixes {
			if strings.HasPrefix(base, pref) {
				ok = true
				break
			}
		}
		if !ok {
			return base, true
		}
	}
	return "", false
}

func markerPath(doneDir, inputPath string) string {
	return filepath.Join(doneDir, filepath.Base(inputPath)+".done")
}

func loadMarker(outDir, doneDir, inputPath string) (marker, bool) {
	info, err := os.Stat(inputPath)
	if err != nil {
		return marker{}, false
	}
	data, err := os.ReadFile(markerPath(doneDir, inputPath))
	if err != nil {
		return marker{}, false
	}
	var m marker
	if err := json.Unmarshal(data, &m); err != nil {
		return marker{}, false
	}
	if m.Size != info.Size() || !m.ModTime.Equal(info.ModTime().UTC()) {
		return marker{}, false
	}
	for _, name := range m.Outputs {
		st, err := os.Stat(filepath.Join(outDir, name))
		if err != nil || st.Size() == 0 {
			return marker{}, false
		}
	}
	return m, true
}

func writeMarker(path string, m marker) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".marker-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

func processOne(ctx context.Context, inFile string, cfg Config, doneDir, workRoot string, svc *media.Service) (fileStats, error) {
	st := fileStats{file: inFile}
	tag := inputTag(inFile)
	workDir := filepath.Join(workRoot, tag)
	if err := os.RemoveAll(workDir); err != nil {
		return st, err
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return st, err
	}
	defer os.RemoveAll(workDir)
	// Remove outputs from a crash after moving files but before writing the
	// completion marker; they will be regenerated cleanly.
	for _, pat := range []string{
		fmt.Sprintf("opt-%s-*.warc.gz", tag),
		fmt.Sprintf("opt-%s-*.open", tag),
	} {
		matches, _ := filepath.Glob(filepath.Join(cfg.OutDir, pat))
		for _, m := range matches {
			if err := os.Remove(m); err != nil {
				return st, err
			}
		}
	}
	st, err := processFile(ctx, inFile, workDir, "part-", svc, filepath.Join(cfg.Media.CacheDir, "tmp"), cfg.MaxMediaBytes, cfg.Logger)
	if err != nil {
		return st, err
	}
	parts, _ := filepath.Glob(filepath.Join(workDir, "*.warc.gz"))
	sort.Strings(parts)
	outputs := make([]string, 0, len(parts))
	for i, src := range parts {
		name := fmt.Sprintf("opt-%s-%04d.warc.gz", tag, i+1)
		if err := os.Rename(src, filepath.Join(cfg.OutDir, name)); err != nil {
			return st, err
		}
		outputs = append(outputs, name)
	}
	info, err := os.Stat(inFile)
	if err != nil {
		return st, err
	}
	m := marker{
		Input:     filepath.Base(inFile),
		Size:      info.Size(),
		ModTime:   info.ModTime().UTC(),
		Outputs:   outputs,
		Responses: st.responses,
		Converted: st.converted,
		Cleaned:   st.cleaned,
		Kept:      st.kept,
	}
	if err := writeMarker(markerPath(doneDir, inFile), m); err != nil {
		return st, err
	}
	return st, nil
}

func processFile(ctx context.Context, inFile, outDir, prefix string, svc *media.Service, tmpDir string, maxMediaBytes int64, logger *log.Logger) (fileStats, error) {
	st := fileStats{file: inFile}
	rd, err := gowarc.Open(inFile, gowarc.ReaderConfig{})
	if err != nil {
		return st, fmt.Errorf("open %s: %w", inFile, err)
	}
	defer rd.Close()
	w, err := warcutil.NewWriter(outDir, prefix, 1<<30, "scpcrawl optimize")
	if err != nil {
		return st, err
	}
	closed := false
	defer func() {
		if !closed {
			_ = w.Close()
		}
	}()
	for {
		rec, err := rd.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if rec.WarcRecord != nil {
				rec.Close()
			}
			return st, fmt.Errorf("read %s: %w", inFile, err)
		}
		wr := rec.WarcRecord
		var perr error
		if wr.Type() == gowarc.Response {
			st.responses++
			perr = processRecord(ctx, w, svc, wr, tmpDir, maxMediaBytes, logger, &st)
		}
		cerr := rec.Close()
		if perr != nil {
			return st, perr
		}
		if cerr != nil {
			return st, cerr
		}
	}
	if err := w.Close(); err != nil {
		closed = true
		return st, err
	}
	closed = true
	return st, nil
}

func processRecord(ctx context.Context, w *gowarc.FileWriter, svc *media.Service, wr gowarc.WarcRecord, tmpDir string, maxMediaBytes int64, logger *log.Logger, st *fileStats) error {
	block, ok := wr.Block().(gowarc.HttpBlock)
	if !ok {
		st.kept++
		return writeOriginal(w, wr)
	}
	headers := block.HttpHeader()
	if headers == nil {
		st.kept++
		return writeOriginal(w, wr)
	}
	mime := strings.ToLower(strings.TrimSpace(strings.Split(headers.Get("Content-Type"), ";")[0]))
	targetURI := wr.WarcHeader().Get(gowarc.WarcTargetURI)
	ext := urlutil.Ext(targetURI)
	if mime == "text/html" || mime == "application/xhtml+xml" {
		cleaned, err := processHTMLRecord(w, wr, block, headers, targetURI, tmpDir, logger, st)
		if err != nil {
			return err
		}
		if cleaned {
			return nil
		}
		st.kept++
		return writeOriginal(w, wr)
	}
	if !media.Candidate(mime, ext) {
		st.kept++
		return writeOriginal(w, wr)
	}
	statusLine := firstLine(block.ProtocolHeaderBytes())
	if !isSuccess(statusLine) {
		st.kept++
		return writeOriginal(w, wr)
	}
	payload, err := block.PayloadBytes()
	if err != nil {
		st.kept++
		return writeOriginal(w, wr)
	}
	enc := strings.ToLower(strings.TrimSpace(headers.Get("Content-Encoding")))
	var r io.Reader = payload
	switch enc {
	case "", "identity":
	case "gzip", "x-gzip":
		gz, gerr := gzip.NewReader(payload)
		if gerr != nil {
			st.kept++
			return writeOriginal(w, wr)
		}
		defer gz.Close()
		r = gz
	default:
		st.kept++
		return writeOriginal(w, wr)
	}
	tmp, err := os.CreateTemp(tmpDir, "src-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	n, cerr := io.Copy(tmp, io.LimitReader(r, maxMediaBytes+1))
	closeErr := tmp.Close()
	if cerr != nil || closeErr != nil || n > maxMediaBytes {
		os.Remove(tmpPath)
		if cerr != nil || closeErr != nil {
			st.kept++
			return writeOriginal(w, wr)
		}
		st.kept++
		return writeOriginal(w, wr)
	}
	res, perr := svc.Process(ctx, tmpPath, mime, ext)
	os.Remove(tmpPath)
	if perr != nil {
		return perr
	}
	if res.UseOriginal || res.OutputPath == "" {
		st.kept++
		return writeOriginal(w, wr)
	}
	newHeaders := warcutil.CleanHeaders(*headers)
	for _, k := range []string{"Content-Length", "Content-Encoding", "ETag", "Content-MD5", "Digest", "Content-Digest", "Accept-Ranges", "Content-Range", "Trailer"} {
		newHeaders.Del(k)
	}
	newHeaders.Set("Content-Type", res.ContentType)
	newHeaders.Set("Content-Length", strconv.FormatInt(res.Size, 10))
	f, err := os.Open(res.OutputPath)
	if err != nil {
		st.kept++
		return writeOriginal(w, wr)
	}
	date, derr := wr.Date()
	if derr != nil || date.IsZero() {
		date = time.Now().UTC()
	}
	rec, err := warcutil.BuildResponseRecord(targetURI, date, statusLine, newHeaders, f)
	f.Close()
	if err != nil {
		logger.Printf("optimize: rebuild %s failed, keeping original: %v", targetURI, err)
		st.kept++
		return writeOriginal(w, wr)
	}
	_, werr := w.Write(rec)
	rec.Close()
	if werr != nil {
		return fmt.Errorf("write optimized %s: %w", targetURI, werr)
	}
	st.converted++
	return nil
}

func processHTMLRecord(w *gowarc.FileWriter, wr gowarc.WarcRecord, block gowarc.HttpBlock, headers *http.Header, targetURI, tmpDir string, logger *log.Logger, st *fileStats) (bool, error) {
	statusLine := firstLine(block.ProtocolHeaderBytes())
	if !isSuccess(statusLine) {
		return false, nil
	}
	payload, err := block.PayloadBytes()
	if err != nil {
		return false, nil
	}
	plain, ok := decodeHTMLPayload(payload, headers.Get("Content-Encoding"))
	if !ok {
		return false, nil
	}
	newBody, changed, err := cleanhtml.StripSearchUI(plain)
	if err != nil || !changed {
		return false, nil
	}
	newHeaders := warcutil.CleanHeaders(*headers)
	for _, k := range []string{
		"Content-Length", "Content-Encoding", "ETag", "Content-MD5",
		"Digest", "Content-Digest", "Accept-Ranges", "Content-Range",
		"Trailer", "Transfer-Encoding",
	} {
		newHeaders.Del(k)
	}
	newHeaders.Set("Content-Length", strconv.FormatInt(int64(len(newBody)), 10))
	date, derr := wr.Date()
	if derr != nil || date.IsZero() {
		date = time.Now().UTC()
	}
	rec, err := warcutil.BuildResponseRecord(targetURI, date, statusLine, newHeaders, bytes.NewReader(newBody))
	if err != nil {
		logger.Printf("optimize: rebuild HTML %s failed, keeping original: %v", targetURI, err)
		return false, nil
	}
	_, werr := w.Write(rec)
	rec.Close()
	if werr != nil {
		return false, fmt.Errorf("write cleaned %s: %w", targetURI, werr)
	}
	st.cleaned++
	return true, nil
}

func decodeHTMLPayload(payload io.Reader, encoding string) ([]byte, bool) {
	const maxHTMLBytes = 64 << 20
	var r io.Reader = payload
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(payload)
		if err != nil {
			return nil, false
		}
		defer gz.Close()
		r = gz
	default:
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(r, maxHTMLBytes+1))
	if err != nil || len(b) > maxHTMLBytes {
		return nil, false
	}
	return b, true
}

func writeOriginal(w *gowarc.FileWriter, wr gowarc.WarcRecord) error {
	_, err := w.Write(wr)
	return err
}

func firstLine(b []byte) string {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		b = b[:i]
	}
	return strings.TrimSpace(string(b))
}

func isSuccess(statusLine string) bool {
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		return false
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil {
		return false
	}
	return code >= 200 && code < 300
}
