package rewrite

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/cssrewrite"
	"github.com/MCSeekeri/scp-offline/internal/rewrite/htmlrewrite"
	"github.com/MCSeekeri/scp-offline/internal/rewrite/jsrewrite"
	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"
	"github.com/MCSeekeri/scp-offline/internal/rewrite/urlrewrite"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/transform"
)

var htmlTypes = map[string]bool{
	"text/html":             true,
	"application/xhtml":     true,
	"application/xhtml+xml": true,
}

var jsTypes = map[string]bool{
	"text/javascript":          true,
	"application/javascript":   true,
	"application/x-javascript": true,
}

var allowedOverrideMimes = map[string]bool{
	"application/pdf": true,
	"image/png":       true,
	"image/jpeg":      true,
	"image/gif":       true,
	"image/webp":      true,
	"image/avif":      true,
}

var encodingRe = regexp.MustCompile(`(?i)(charset|encoding)=(['"]?)((?:[a-zA-Z0-9_.\-]|&#[xX]?[0-9a-fA-F]+;|&(?:ndash|mdash|minus|hyphen|dash|horbar);)+)(['"]?)`)

var jsonpRegex = regexp.MustCompile(`^(?:\s*(?:(?:/\*[^*]*\*/)|(?://[^\n]+\n)))*\s*([0-9A-Za-z_.\p{L}\p{N}]+)\([{[]`)
var jsonpCallbackRe = regexp.MustCompile(`(?i)\?.*(?:callback|jsonp)=([^&]+)`)

// RecordInput is one WARC response record's relevant data.
type RecordInput struct {
	URL          string
	Method       string
	ContentType  string
	ResourceType string
	Content      []byte
}

// RecordOutput is the rewritten item ready for the ZIM packer.
type RecordOutput struct {
	Path     types.ZimPath
	Title    string
	MIMEType string
	Content  []byte
	Mode     string
}

// RewriteOptions controls record-level rewriting.
type RewriteOptions struct {
	ExistingZimPaths         map[types.ZimPath]struct{}
	MissingZimPaths          map[types.ZimPath]struct{}
	JSModules                map[types.ZimPath]struct{}
	CharsetsToTry            []string
	ContentHeaderBytesLength int
	CustomCSS                bool
	NotifyModule             func(types.ZimPath)
	Deleted                  map[types.ZimPath]struct{}
}

func declaredMIME(contentType string) string {
	if i := strings.IndexByte(contentType, ';'); i >= 0 {
		contentType = contentType[:i]
	}
	return strings.ToLower(strings.TrimSpace(contentType))
}

func sniffMIME(content []byte) string {
	n := len(content)
	if n >= 8 && bytes.HasPrefix(content, []byte("\x89PNG\r\n\x1a\n")) {
		return "image/png"
	}
	if n >= 3 && content[0] == 0xff && content[1] == 0xd8 && content[2] == 0xff {
		return "image/jpeg"
	}
	if n >= 6 && (bytes.HasPrefix(content, []byte("GIF87a")) || bytes.HasPrefix(content, []byte("GIF89a"))) {
		return "image/gif"
	}
	if n >= 12 && bytes.Equal(content[:4], []byte("RIFF")) && bytes.Equal(content[8:12], []byte("WEBP")) {
		return "image/webp"
	}
	if n >= 12 && bytes.Equal(content[4:8], []byte("ftyp")) {
		box := content[8:min(n, 32)]
		if bytes.Contains(box, []byte("avif")) || bytes.Contains(box, []byte("avis")) {
			return "image/avif"
		}
	}
	if n >= 5 && bytes.HasPrefix(content, []byte("%PDF-")) {
		return "application/pdf"
	}
	return ""
}

func resolveMIME(declared string, content []byte) string {
	declared = strings.ToLower(strings.TrimSpace(declared))
	if declared == "text/html" || declared == "application/xhtml" || declared == "application/xhtml+xml" ||
		declared == "text/plain" || declared == "" || declared == "application/octet-stream" {
		if detected := sniffMIME(content); detected != "" && allowedOverrideMimes[detected] && detected != declared {
			return detected
		}
	}
	return declared
}

func extractJSONPCallback(origURL string) string {
	m := jsonpCallbackRe.FindStringSubmatch(origURL)
	if len(m) < 2 || m[1] == "?" {
		return ""
	}
	return m[1]
}

func rewriteMode(record RecordInput, mime string, path types.ZimPath) string {
	mimeMode := func() string {
		if htmlTypes[mime] {
			if record.Method == "POST" {
				return ""
			}
			return "html"
		}
		if mime == "text/css" {
			return "css"
		}
		if jsTypes[mime] {
			if extractJSONPCallback(record.URL) != "" {
				return "jsonp"
			}
			if strings.HasSuffix(string(path), ".json") {
				return "json"
			}
			return "javascript"
		}
		if mime == "application/json" {
			return "json"
		}
		return ""
	}()

	rt := strings.ToLower(strings.TrimSpace(record.ResourceType))
	if rt == "" {
		return mimeMode
	}
	switch {
	case (rt == "document" || rt == "xhr" || rt == "fetch") && htmlTypes[mime]:
		if record.Method == "" || record.Method == "GET" {
			return "html"
		}
		return ""
	case rt == "stylesheet":
		return "css"
	case (rt == "script" || rt == "fetch" || rt == "other" || rt == "xhr" || rt == "manifest") &&
		(mime == "application/json" || strings.HasSuffix(string(path), ".json")):
		return "json"
	case (rt == "script" || rt == "other" || rt == "xhr") && jsTypes[mime]:
		if extractJSONPCallback(record.URL) != "" {
			return "jsonp"
		}
		return "javascript"
	default:
		return ""
	}
}

func normalizeEncodingName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.Trim(name, "'\"")
	name = strings.ReplaceAll(name, "\u2013", "-")
	name = strings.ReplaceAll(name, "\u2014", "-")
	name = strings.ToLower(name)
	switch name {
	case "utf8", "utf-8", "u", "unicode", "65001":
		return "utf-8"
	case "iso-8859-1", "iso88591", "latin1", "latin-1":
		return "iso-8859-1"
	case "ansi", "windows-8859-1":
		return "windows-1252"
	}
	return name
}

func decodeBytes(content []byte, charset string) (string, bool) {
	cs := normalizeEncodingName(charset)
	if cs == "" {
		return "", false
	}
	switch cs {
	case "utf-8", "utf8", "ascii":
		return strings.ToValidUTF8(string(content), "\uFFFD"), true
	case "iso-8859-1", "latin1", "latin-1":
		var b strings.Builder
		b.Grow(len(content))
		for _, c := range content {
			b.WriteRune(rune(c))
		}
		return b.String(), true
	}
	if enc, err := ianaindex.MIME.Encoding(cs); err == nil && enc != nil {
		out, _, err := transform.Bytes(enc.NewDecoder(), content)
		if err == nil {
			return strings.ToValidUTF8(string(out), "\uFFFD"), true
		}
	}
	if enc, err := ianaindex.IANA.Encoding(cs); err == nil && enc != nil {
		out, _, err := transform.Bytes(enc.NewDecoder(), content)
		if err == nil {
			return strings.ToValidUTF8(string(out), "\uFFFD"), true
		}
	}
	return "", false
}

func contentHeaderEncoding(content []byte, headerLen int) string {
	if headerLen <= 0 {
		headerLen = 1024
	}
	if headerLen > len(content) {
		headerLen = len(content)
	}
	head := content[:headerLen]
	// Try ASCII-compatible and UTF-16/32 decodings, like warc2zim.
	var candidates []string
	candidates = append(candidates, strings.ToValidUTF8(string(head), "\uFFFD"))
	if s, ok := decodeBytes(head, "utf-16"); ok {
		candidates = append(candidates, s)
	}
	if s, ok := decodeBytes(head, "utf-32"); ok {
		candidates = append(candidates, s)
	}
	for _, s := range candidates {
		if m := encodingRe.FindStringSubmatch(s); len(m) >= 4 {
			return m[3]
		}
	}
	return ""
}

func toText(content []byte, httpEncoding string, opts RewriteOptions, ignoreContentHeader bool) string {
	if len(content) == 0 {
		return ""
	}
	if !ignoreContentHeader {
		if enc := contentHeaderEncoding(content, opts.ContentHeaderBytesLength); enc != "" {
			if s, ok := decodeBytes(content, enc); ok {
				return s
			}
		}
	}
	if httpEncoding != "" {
		if s, ok := decodeBytes(content, httpEncoding); ok {
			return s
		}
	}
	charsets := opts.CharsetsToTry
	if len(charsets) == 0 {
		charsets = []string{"UTF-8", "ISO-8859-1"}
	}
	for _, cs := range charsets {
		if s, ok := decodeBytes(content, cs); ok {
			return s
		}
	}
	return strings.ToValidUTF8(string(content), "\uFFFD")
}

func extractHTTPEncoding(contentType string) string {
	if m := encodingRe.FindStringSubmatch(contentType); len(m) >= 4 {
		return m[3]
	}
	return ""
}

// RewriteRecord rewrites one WARC response according to warc2zim's mode rules.
func RewriteRecord(in RecordInput, opts RewriteOptions) (RecordOutput, error) {
	path, err := urlrewrite.NormalizeURL(in.URL)
	if err != nil {
		return RecordOutput{}, err
	}
	declared := declaredMIME(in.ContentType)
	mime := resolveMIME(declared, in.Content)
	mode := rewriteMode(in, mime, path)
	out := RecordOutput{
		Path:     path,
		MIMEType: mime,
		Content:  in.Content,
		Mode:     mode,
	}
	if mode == "" {
		if out.MIMEType == "application/pdf" {
			out.Title = extractPDFTitle(in.Content)
		}
		return out, nil
	}
	urw, err := urlrewrite.NewArticleURLRewriter(in.URL, opts.ExistingZimPaths, opts.MissingZimPaths)
	if err != nil {
		return RecordOutput{}, err
	}
	httpEncoding := extractHTTPEncoding(in.ContentType)
	ignoreContentHeader := mode != "html"
	text := toText(in.Content, httpEncoding, opts, ignoreContentHeader)
	notify := opts.NotifyModule
	if notify == nil {
		notify = func(types.ZimPath) {}
	}

	switch mode {
	case "html":
		staticPrefix := urw.GetDocumentURI("_zim_static/", "")
		pre := renderHeadInsert(path, in.URL, staticPrefix)
		post := renderPostHeadInsert(staticPrefix, opts.CustomCSS)
		cssFactory := func(baseHref *string) types.CSSRewriter {
			return cssrewrite.New(urw, baseHref)
		}
		jsFactory := func(baseHref *string) types.JSRewriter {
			return jsrewrite.New(urw, baseHref, notify)
		}
		hr := htmlrewrite.New(urw, cssFactory, jsFactory, pre, post, notify)
		title, rewritten, err := hr.Rewrite([]byte(text))
		if err != nil {
			return RecordOutput{}, err
		}
		out.Title = title
		out.MIMEType = "text/html"
		out.Content = rewritten
	case "css":
		cr := cssrewrite.New(urw, nil)
		rewritten, err := cr.Rewrite([]byte(text))
		if err != nil {
			return RecordOutput{}, err
		}
		out.Content = rewritten
	case "javascript":
		jr := jsrewrite.New(urw, nil, notify)
		var rewritten []byte
		var err error
		if opts.JSModules != nil {
			if _, ok := opts.JSModules[path]; ok {
				rewritten, err = jr.Rewrite([]byte(text), true)
			} else {
				rewritten, err = jr.RewriteAuto([]byte(text))
			}
		} else {
			rewritten, err = jr.RewriteAuto([]byte(text))
		}
		if err != nil {
			return RecordOutput{}, err
		}
		out.Content = rewritten
	case "jsonp":
		m := jsonpRegex.FindStringSubmatchIndex(text)
		if m == nil {
			jr := jsrewrite.New(urw, nil, notify)
			rewritten, err := jr.RewriteAuto([]byte(text))
			if err != nil {
				return RecordOutput{}, err
			}
			out.Content = rewritten
		} else if cb := extractJSONPCallback(in.URL); cb != "" {
			out.Content = []byte(text[:m[2]] + cb + text[m[3]:])
		} else {
			out.Content = []byte(text)
		}
	case "json":
		m := jsonpRegex.FindStringSubmatchIndex(text)
		if m != nil {
			if cb := extractJSONPCallback(in.URL); cb != "" {
				out.Content = []byte(text[:m[2]] + cb + text[m[3]:])
				return out, nil
			}
		}
		out.Content = []byte(text)
	}
	return out, nil
}
