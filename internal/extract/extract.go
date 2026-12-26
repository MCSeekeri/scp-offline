package extract

import (
	"bytes"
	"encoding/base64"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/css"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/MCSeekeri/scp-offline/internal/model"
	"github.com/MCSeekeri/scp-offline/internal/urlutil"
)

// Discovered is a resource URL referenced by a page, stylesheet, or script.
type Discovered struct {
	URL  string
	Kind string
}

type collector struct {
	base         *url.URL
	page         string
	pageHost     string
	seen         map[string]int
	out          []Discovered
	dataCSSDepth int
}

var (
	// Matches iteration URL arguments anywhere in the path, including multi-arg
	// pages like /page/offset/1/page2_limit/1.
	reOffsetPage = regexp.MustCompile(`(?i)(?:^|/)(?:[a-z0-9_-]*offset)/\d+(?:/|$)`)
	reQuoted     = regexp.MustCompile("\"([^\"]+)\"|'([^']+)'|`([^`]+)`")
	reJSImage    = regexp.MustCompile(`(?i)(?:https?:)?//[^"'\s<>()\\]+?\.(?:png|jpe?g|gif|webp|svg|avif|bmp|ico|apng|tiff?)(?:\?[^"'\s<>()\\]*)?|/local--files/[^"'\s<>()\\]+?\.(?:png|jpe?g|gif|webp|svg|avif|bmp|ico|apng|tiff?)(?:\?[^"'\s<>()\\]*)?`)
)

var jsAssetExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".svg": true,
	".avif": true, ".bmp": true, ".ico": true, ".apng": true, ".tif": true, ".tiff": true,
	".js": true, ".mjs": true, ".css": true, ".json": true, ".wasm": true,
	".mp3": true, ".ogg": true, ".oga": true, ".wav": true, ".flac": true, ".m4a": true,
	".aac": true, ".opus": true, ".mp4": true, ".m4v": true, ".webm": true, ".mov": true,
	".ogv": true, ".vtt": true, ".srt": true, ".woff": true, ".woff2": true, ".ttf": true,
	".otf": true, ".eot": true,
}

func (c *collector) add(raw, hint string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	if strings.HasPrefix(strings.ToLower(raw), "data:text/css") {
		if c.dataCSSDepth >= 2 {
			return
		}
		if decoded, ok := decodeDataURLCSS(raw); ok {
			c.dataCSSDepth++
			c.addCSS(decoded)
			c.dataCSSDepth--
		}
		return
	}
	abs, ok := urlutil.Resolve(c.base, raw)
	if !ok || abs == c.page {
		return
	}
	kind := hint
	if kind == "" {
		kind = urlutil.KindFromURL(abs)
	}
	if kind == "" {
		kind = model.KindAsset
	}
	if idx, ok := c.seen[abs]; ok {
		if c.out[idx].Kind == model.KindAsset && kind != model.KindAsset {
			c.out[idx].Kind = kind
		}
		return
	}
	c.seen[abs] = len(c.out)
	c.out = append(c.out, Discovered{URL: abs, Kind: kind})
}

func (c *collector) addSrcset(value, hint string) {
	if strings.TrimSpace(value) == "" {
		return
	}
	for _, cand := range parseSrcset(value) {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(cand.url)), "data:") {
			continue
		}
		c.add(cand.url, hint)
	}
}

type srcsetCandidate struct {
	url         string
	descriptors []string
}

func isSrcsetWS(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

// parseSrcset scans a srcset value following the HTML parsing
// algorithm: skip whitespace and commas, collect the URL up to
// whitespace (commas inside the URL, e.g. "?x=1,2", are preserved;
// trailing commas belong to the separator and are stripped), then
// collect descriptor tokens up to the next comma or end of value.
func parseSrcset(value string) []srcsetCandidate {
	var out []srcsetCandidate
	n := len(value)
	i := 0
	for i < n {
		for i < n && (isSrcsetWS(value[i]) || value[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && !isSrcsetWS(value[i]) {
			i++
		}
		rawURL := value[start:i]
		u := strings.TrimRight(rawURL, ",")
		if u == "" {
			continue
		}
		cand := srcsetCandidate{url: u}
		if len(u) < len(rawURL) {
			// URL was terminated by its trailing comma(s): no descriptors.
			out = append(out, cand)
			continue
		}
		for i < n {
			for i < n && isSrcsetWS(value[i]) {
				i++
			}
			if i >= n {
				break
			}
			if value[i] == ',' {
				i++
				break
			}
			ds := i
			for i < n && !isSrcsetWS(value[i]) && value[i] != ',' {
				i++
			}
			cand.descriptors = append(cand.descriptors, value[ds:i])
		}
		out = append(out, cand)
	}
	return out
}

func (c *collector) addCSS(body string) {
	if strings.TrimSpace(body) == "" {
		return
	}
	lexer := css.NewLexer(parse.NewInput(strings.NewReader(body)))
	prevAt := ""
	for {
		tt, data := lexer.Next()
		if tt == css.ErrorToken {
			break
		}
		switch tt {
		case css.WhitespaceToken, css.CommentToken, css.CDOToken, css.CDCToken:
			// keep prevAt across whitespace/comments
		case css.AtKeywordToken:
			prevAt = strings.ToLower(string(data))
		case css.URLToken:
			hint := ""
			if prevAt == "@import" {
				hint = model.KindCSS
			}
			c.add(urlFromCSSToken(string(data)), hint)
			prevAt = ""
		case css.StringToken:
			if prevAt == "@import" {
				c.add(unquoteCSS(string(data)), model.KindCSS)
			}
			prevAt = ""
		default:
			prevAt = ""
		}
	}
}

func normalizeHost(h string) string {
	h = strings.ToLower(h)
	return strings.TrimPrefix(h, "www.")
}

func (c *collector) maybeAddOffset(raw string) {
	abs, ok := urlutil.Resolve(c.base, raw)
	if !ok {
		return
	}
	u, err := url.Parse(abs)
	if err != nil {
		return
	}
	if normalizeHost(u.Hostname()) != normalizeHost(c.pageHost) {
		return
	}
	if isOffsetURL(u) {
		c.add(raw, model.KindPage)
	}
}

func isOffsetURL(u *url.URL) bool {
	if reOffsetPage.MatchString(u.Path) {
		return true
	}
	for k, vals := range u.Query() {
		if !strings.Contains(strings.ToLower(k), "offset") {
			continue
		}
		for _, v := range vals {
			if v != "" && strings.Trim(v, "0123456789") == "" {
				return true
			}
		}
	}
	return false
}

// IsOffsetURL reports whether rawURL is a Wikidot ListPages iteration page.
func IsOffsetURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return isOffsetURL(u)
}

// PageLinks returns same-host candidate wiki page URLs referenced by <a href>
// in an HTML document. It is used by depth-limited BFS crawls; resource URLs
// and links to known file paths are skipped.
func PageLinks(pageURL string, body []byte) []string {
	pageNorm, ok := urlutil.Normalize(pageURL)
	if !ok {
		return nil
	}
	base, _ := url.Parse(pageNorm)
	root, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	var baseHref string
	walk(root, func(n *html.Node) {
		if baseHref != "" || n.Type != html.ElementNode || n.Data != "base" {
			return
		}
		for _, a := range n.Attr {
			if strings.EqualFold(a.Key, "href") && strings.TrimSpace(a.Val) != "" {
				baseHref = a.Val
				return
			}
		}
	})
	if baseHref != "" {
		if resolved, ok := urlutil.Resolve(base, baseHref); ok {
			if u, err := url.Parse(resolved); err == nil {
				base = u
			}
		}
	}
	pageHost := base.Hostname()
	if pu, err := url.Parse(pageNorm); err == nil {
		pageHost = pu.Hostname()
	}
	seen := map[string]struct{}{}
	var out []string
	walk(root, func(n *html.Node) {
		if n.Type != html.ElementNode || n.Data != "a" {
			return
		}
		for _, v := range attrValues(n, "href") {
			v = strings.TrimSpace(v)
			if v == "" || strings.HasPrefix(v, "#") {
				continue
			}
			abs, ok := urlutil.Resolve(base, v)
			if !ok || abs == pageNorm {
				continue
			}
			u, err := url.Parse(abs)
			if err != nil || normalizeHost(u.Hostname()) != normalizeHost(pageHost) {
				continue
			}
			if urlutil.LooksLikeImageURL(abs) {
				continue
			}
			p := strings.ToLower(u.Path)
			if strings.HasPrefix(p, "/local--files/") || strings.HasPrefix(p, "/local--file--") {
				continue
			}
			if ext := urlutil.Ext(abs); ext != "" && urlutil.KindFromURL(abs) != model.KindAsset {
				continue
			}
			if _, dup := seen[abs]; dup {
				continue
			}
			seen[abs] = struct{}{}
			out = append(out, abs)
		}
	})
	return out
}

func (c *collector) scanJS(text string) {
	if !strings.Contains(text, "/") {
		return
	}
	text = strings.ReplaceAll(text, `\/`, "/")
	for _, m := range reQuoted.FindAllStringSubmatch(text, -1) {
		tok := ""
		for _, g := range m[1:] {
			if g != "" {
				tok = g
				break
			}
		}
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		lowTok := strings.ToLower(tok)
		if strings.Contains(lowTok, "/offset/") || strings.Contains(lowTok, "offset=") {
			c.maybeAddOffset(tok)
		}
		if looksLikeJSAsset(tok) {
			c.add(tok, "")
		}
	}
	for _, m := range reJSImage.FindAllString(text, -1) {
		c.add(m, "")
	}
}

func looksLikeJSAsset(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\r\n<>\"'`") {
		return false
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "data:") || strings.HasPrefix(low, "javascript:") || strings.HasPrefix(low, "#") {
		return false
	}
	if !strings.Contains(low, "/") {
		return false
	}
	if !(strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") ||
		strings.HasPrefix(low, "//") || strings.HasPrefix(low, "/") ||
		strings.HasPrefix(low, "./") || strings.HasPrefix(low, "../")) {
		return false
	}
	ext := urlutil.Ext(s)
	if ext == "" {
		if u, err := url.Parse(s); err == nil {
			ext = strings.ToLower(path.Ext(u.Path))
		}
	}
	return jsAssetExts[ext]
}

// FromHTML extracts embedded resources from an HTML document.
func FromHTML(pageURL string, body []byte) []Discovered {
	pageNorm, ok := urlutil.Normalize(pageURL)
	if !ok {
		return nil
	}
	base, _ := url.Parse(pageNorm)
	root, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	var baseHref string
	walk(root, func(n *html.Node) {
		if baseHref != "" || n.Type != html.ElementNode || n.Data != "base" {
			return
		}
		for _, a := range n.Attr {
			if strings.EqualFold(a.Key, "href") && strings.TrimSpace(a.Val) != "" {
				baseHref = a.Val
				return
			}
		}
	})
	if baseHref != "" {
		if resolved, ok := urlutil.Resolve(base, baseHref); ok {
			if u, err := url.Parse(resolved); err == nil {
				base = u
			}
		}
	}
	pageHost := base.Hostname()
	if pu, err := url.Parse(pageNorm); err == nil {
		pageHost = pu.Hostname()
	}
	c := &collector{base: base, page: pageNorm, pageHost: pageHost, seen: map[string]int{}}

	var handle func(*html.Node)
	handle = func(n *html.Node) {
		if n.Type == html.TextNode {
			if n.Parent == nil {
				return
			}
			switch n.Parent.Data {
			case "style":
				c.addCSS(n.Data)
			case "script":
				c.scanJS(n.Data)
			case "noscript":
				if frag, err := html.ParseFragment(strings.NewReader(n.Data), &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}); err == nil {
					for _, fn := range frag {
						walk(fn, handle)
					}
				}
			}
			return
		}
		if n.Type != html.ElementNode {
			return
		}
		for _, v := range attrValues(n, "style") {
			c.addCSS(v)
		}
		for _, v := range attrValues(n, "background") {
			c.add(v, model.KindImage)
		}
		for _, k := range []string{"data-bg", "data-background", "data-background-image"} {
			for _, v := range attrValues(n, k) {
				c.add(v, model.KindImage)
			}
		}
		switch n.Data {
		case "img":
			for _, k := range []string{
				"src", "data-src", "data-original", "data-original-src", "data-lazy", "data-lazy-src",
				"data-lazysrc", "data-url", "data-image", "data-image-src",
			} {
				for _, v := range attrValues(n, k) {
					c.add(v, model.KindImage)
				}
			}
			for _, k := range []string{"srcset", "data-srcset", "data-lazy-srcset"} {
				for _, v := range attrValues(n, k) {
					c.addSrcset(v, model.KindImage)
				}
			}
		case "source":
			switch {
			case hasAncestor(n, "video"):
				for _, k := range []string{"src", "data-src"} {
					for _, v := range attrValues(n, k) {
						c.add(v, model.KindVideo)
					}
				}
			case hasAncestor(n, "audio"):
				for _, k := range []string{"src", "data-src"} {
					for _, v := range attrValues(n, k) {
						c.add(v, model.KindAudio)
					}
				}
			default:
				for _, k := range []string{"srcset", "data-srcset"} {
					for _, v := range attrValues(n, k) {
						c.addSrcset(v, model.KindImage)
					}
				}
				for _, k := range []string{"src", "data-src"} {
					for _, v := range attrValues(n, k) {
						c.add(v, model.KindImage)
					}
				}
			}
		case "video":
			for _, k := range []string{"src", "data-src"} {
				for _, v := range attrValues(n, k) {
					c.add(v, model.KindVideo)
				}
			}
			for _, k := range []string{"poster", "data-poster"} {
				for _, v := range attrValues(n, k) {
					c.add(v, model.KindImage)
				}
			}
		case "audio":
			for _, k := range []string{"src", "data-src"} {
				for _, v := range attrValues(n, k) {
					c.add(v, model.KindAudio)
				}
			}
		case "track":
			for _, k := range []string{"src", "data-src"} {
				for _, v := range attrValues(n, k) {
					c.add(v, model.KindAsset)
				}
			}
		case "link":
			rel := strings.ToLower(strings.Join(attrValues(n, "rel"), " "))
			if rel == "" {
				break
			}
			switch {
			case strings.Contains(rel, "stylesheet"):
				for _, v := range attrValues(n, "href") {
					c.add(v, model.KindCSS)
				}
			case strings.Contains(rel, "icon"):
				for _, v := range attrValues(n, "href") {
					c.add(v, model.KindImage)
				}
			case strings.Contains(rel, "preload"), strings.Contains(rel, "prefetch"), strings.Contains(rel, "modulepreload"):
				kind := model.KindJS
				switch strings.ToLower(firstAttr(n, "as")) {
				case "image":
					kind = model.KindImage
				case "style":
					kind = model.KindCSS
				case "script":
					kind = model.KindJS
				case "font":
					kind = model.KindFont
				case "video":
					kind = model.KindVideo
				case "audio":
					kind = model.KindAudio
				case "fetch", "":
					if !strings.Contains(rel, "modulepreload") {
						kind = model.KindAsset
					}
				}
				for _, v := range attrValues(n, "href") {
					c.add(v, kind)
				}
			}
		case "script":
			for _, k := range []string{"src", "data-src"} {
				for _, v := range attrValues(n, k) {
					c.add(v, model.KindJS)
				}
			}
		case "input":
			if strings.EqualFold(firstAttr(n, "type"), "image") {
				for _, k := range []string{"src", "data-src"} {
					for _, v := range attrValues(n, k) {
						c.add(v, model.KindImage)
					}
				}
			}
		case "image":
			for _, k := range []string{"href", "xlink:href"} {
				for _, v := range attrValues(n, k) {
					c.add(v, model.KindImage)
				}
			}
		case "use":
			for _, k := range []string{"href", "xlink:href"} {
				for _, v := range attrValues(n, k) {
					if strings.HasPrefix(strings.TrimSpace(v), "#") {
						continue
					}
					c.add(v, "")
				}
			}
		case "meta":
			key := strings.ToLower(firstAttr(n, "property"))
			if key == "" {
				key = strings.ToLower(firstAttr(n, "name"))
			}
			if strings.Contains(key, "image") {
				for _, v := range attrValues(n, "content") {
					if strings.Contains(v, "://") || strings.HasPrefix(v, "/") {
						c.add(v, model.KindImage)
					}
				}
			}
		case "a":
			for _, v := range attrValues(n, "href") {
				if urlutil.LooksLikeImageURL(v) {
					c.add(v, model.KindImage)
					continue
				}
				if abs, ok := urlutil.Resolve(c.base, v); ok {
					u, err := url.Parse(abs)
					if err == nil {
						p := strings.ToLower(u.Path)
						if strings.HasPrefix(p, "/local--files/") || strings.HasPrefix(p, "/local--file--") {
							c.add(v, urlutil.KindFromURL(abs))
							continue
						}
					}
				}
				c.maybeAddOffset(v)
			}
		case "iframe", "frame":
			for _, k := range []string{"src", "data-src"} {
				for _, v := range attrValues(n, k) {
					c.add(v, model.KindFrame)
				}
			}
			for _, v := range attrValues(n, "srcdoc") {
				if frag, err := html.ParseFragment(strings.NewReader(v), &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}); err == nil {
					for _, fn := range frag {
						walk(fn, handle)
					}
				}
			}
		case "object":
			for _, k := range []string{"data", "src"} {
				for _, v := range attrValues(n, k) {
					if urlutil.LooksLikeImageURL(v) {
						c.add(v, model.KindImage)
					} else {
						c.add(v, "")
					}
				}
			}
		case "embed":
			for _, v := range attrValues(n, "src") {
				c.add(v, "")
			}
		}
	}
	walk(root, handle)
	return c.out
}

// FromCSS extracts url()/@import references from a stylesheet.
func FromCSS(cssURL string, body []byte) []Discovered {
	norm, ok := urlutil.Normalize(cssURL)
	if !ok {
		return nil
	}
	base, _ := url.Parse(norm)
	c := &collector{base: base, page: norm, pageHost: base.Hostname(), seen: map[string]int{}}
	c.addCSS(string(body))
	return c.out
}

// FromJS scans a JavaScript file for quoted URLs (assets, media, offset pages).
func FromJS(jsURL string, body []byte) []Discovered {
	norm, ok := urlutil.Normalize(jsURL)
	if !ok {
		return nil
	}
	base, _ := url.Parse(norm)
	c := &collector{base: base, page: norm, pageHost: base.Hostname(), seen: map[string]int{}}
	c.scanJS(string(body))
	return c.out
}

func urlFromCSSToken(tok string) string {
	tok = strings.TrimSpace(tok)
	if len(tok) >= 4 && strings.EqualFold(tok[:4], "url(") {
		tok = tok[4:]
		tok = strings.TrimSuffix(tok, ")")
	}
	return unquoteCSS(tok)
}

func unquoteCSS(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		s = s[1 : len(s)-1]
	}
	replacer := strings.NewReplacer(`\"`, `"`, `\'`, `'`, `\\`, `\`)
	return replacer.Replace(s)
}

func decodeDataURLCSS(raw string) (string, bool) {
	comma := strings.IndexByte(raw, ',')
	if comma < 0 {
		return "", false
	}
	meta := strings.ToLower(raw[:comma])
	if !strings.HasPrefix(meta, "data:text/css") {
		return "", false
	}
	payload := raw[comma+1:]
	if strings.Contains(meta, ";base64") {
		dec, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return "", false
		}
		return string(dec), true
	}
	dec, err := url.PathUnescape(payload)
	if err != nil {
		return payload, true
	}
	return dec, true
}

func walk(n *html.Node, fn func(*html.Node)) {
	fn(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c, fn)
	}
}

func attrValues(n *html.Node, key string) []string {
	var out []string
	for _, a := range n.Attr {
		k := a.Key
		if a.Namespace != "" {
			k = a.Namespace + ":" + a.Key
		}
		if strings.EqualFold(k, key) {
			out = append(out, a.Val)
		}
	}
	return out
}

func firstAttr(n *html.Node, key string) string {
	vals := attrValues(n, key)
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

func hasAncestor(n *html.Node, tag string) bool {
	for p := n.Parent; p != nil; p = p.Parent {
		if p.Type == html.ElementNode && p.Data == tag {
			return true
		}
	}
	return false
}
