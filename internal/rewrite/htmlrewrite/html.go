// Package htmlrewrite is a streaming port of zimscraperlib's
// rewriting/html.py (as used by warc2zim/rewriting.py).
//
// The document is processed with a hand-written tokenizer that mirrors
// CPython's html.parser.HTMLParser(convert_charrefs=False) semantics:
// events are emitted in source order, data is chunked at '&'/'<'
// boundaries (and, in RCDATA elements, at entity references), attribute
// order/duplicates are preserved, and no tree is built or re-rendered.
package htmlrewrite

import (
	"bytes"
	"errors"
	stdhtml "html"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"
)

// CSSFactory creates the CSS rewriter bound to the document's base href
// (nil when the document has no usable <base href> in <head>).
type CSSFactory func(baseHref *string) types.CSSRewriter

// JSFactory creates the JS rewriter bound to the document's base href.
type JSFactory func(baseHref *string) types.JSRewriter

// HTMLRewriter rewrites one HTML document. It is safe to call Rewrite
// repeatedly (all per-document state is local to the call).
type HTMLRewriter struct {
	urlRewriter types.URLRewriter
	cssFactory  CSSFactory
	jsFactory   JSFactory
	preHead     string
	postHead    string
	notify      func(types.ZimPath)
}

// New returns an HTMLRewriter. preHead is inserted verbatim right after
// every <head> start tag, postHead right before every </head> end tag
// (empty strings disable the respective insertion, as in Python where
// the insert is only sent when truthy). notify, when non-nil, is called
// with the ZIM path of every JS module referenced via href/src/poster.
func New(urlRewriter types.URLRewriter, cssFactory CSSFactory, jsFactory JSFactory, preHead, postHead string, notify func(types.ZimPath)) *HTMLRewriter {
	return &HTMLRewriter{
		urlRewriter: urlRewriter,
		cssFactory:  cssFactory,
		jsFactory:   jsFactory,
		preHead:     preHead,
		postHead:    postHead,
		notify:      notify,
	}
}

// Rewrite rewrites content and returns the document title (first data
// chunk inside <title>, stripped, or "" when none; entity references
// truncate it, exactly as with convert_charrefs=False) and the rewritten
// document.
func (h *HTMLRewriter) Rewrite(content []byte) (string, []byte, error) {
	s := string(content)
	baseHref := extractBaseHref(s)

	st := &rewriteState{r: h, baseHref: baseHref}
	if h.cssFactory != nil {
		st.css = h.cssFactory(baseHref)
	}
	if h.jsFactory != nil {
		st.js = h.jsFactory(baseHref)
	}
	if err := newScanner(s, st).run(); err != nil {
		return "", nil, err
	}
	title := ""
	if st.titleSet {
		title = st.title
	}
	return title, st.out.Bytes(), nil
}

// ---------------------------------------------------------------------------
// Attributes
// ---------------------------------------------------------------------------

type attr struct {
	name  string
	value *string // nil means a valueless attribute (Python None)
}

func getAttrValue(attrs []attr, name string) *string {
	for _, a := range attrs {
		if a.name == name {
			return a.value
		}
	}
	return nil
}

func findAttr(attrs []attr, name string) (attr, bool) {
	for _, a := range attrs {
		if a.name == name {
			return a, true
		}
	}
	return attr{}, false
}

// formatAttr mirrors Python's format_attr: a valueless attribute is the
// bare name, otherwise name="..." with html.escape(quote=True) applied
// (& < > " ' become &amp; &lt; &gt; &quot; &#x27;).
func formatAttr(a attr) string {
	if a.value == nil {
		return a.name
	}
	return a.name + "=\"" + escapeAttrValue(*a.value) + "\""
}

var attrEscaper = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	"\"", "&quot;",
	"'", "&#x27;",
)

func escapeAttrValue(s string) string { return attrEscaper.Replace(s) }

// getOriginalAttrValues mirrors get_original_attr_values: for src, href
// and xlink:href (in that fixed order) record the pre-rewrite value when
// rewriting actually changed it, the original was non-empty, and no
// __wb_orig_<name> with a (non-None) value already exists.
func getOriginalAttrValues(attrs, rewritten []attr) []attr {
	var recorded []attr
	for _, name := range []string{"src", "href", "xlink:href"} {
		origName := "__wb_orig_" + name
		if getAttrValue(attrs, origName) != nil {
			continue
		}
		original := getAttrValue(attrs, name)
		if original == nil || *original == "" {
			continue
		}
		rewrittenVal := getAttrValue(rewritten, name)
		if rewrittenVal == nil || *rewrittenVal == *original {
			continue
		}
		recorded = append(recorded, attr{name: origName, value: original})
	}
	return recorded
}

// getHTMLRewriteContext mirrors get_html_rewrite_context. The "" context
// is used internally for Python's None ("no current context").
func getHTMLRewriteContext(tag string, attrs []attr) string {
	switch tag {
	case "script":
		scriptType := ""
		if v := getAttrValue(attrs, "type"); v != nil {
			scriptType = *v
		}
		switch scriptType {
		case "application/json", "json":
			return "json"
		case "module":
			return "js-module"
		case "application/javascript", "text/javascript", "":
			return "js-classic"
		default:
			return "unknown"
		}
	case "link":
		rel := getAttrValue(attrs, "rel")
		if rel != nil && *rel == "modulepreload" {
			return "js-module"
		}
		if rel != nil && *rel == "preload" {
			if as := getAttrValue(attrs, "as"); as != nil && *as == "script" {
				return "js-classic"
			}
		}
	}
	return tag
}

// ---------------------------------------------------------------------------
// Rewriting state (token handler)
// ---------------------------------------------------------------------------

type rewriteState struct {
	r        *HTMLRewriter
	css      types.CSSRewriter
	js       types.JSRewriter
	baseHref *string
	out      bytes.Buffer

	context  string // "" == None
	title    string
	titleSet bool
}

func (st *rewriteState) rewriteURL(itemURL string, rewriteAllURL bool) string {
	if st.r.urlRewriter == nil {
		return itemURL
	}
	return st.r.urlRewriter.Rewrite(itemURL, st.baseHref, rewriteAllURL).RewrittenURL
}

func (st *rewriteState) startTag(tag string, attrs []attr, autoClose bool) error {
	err := st.startTagInner(tag, attrs, autoClose)
	if autoClose {
		st.context = ""
	}
	return err
}

func (st *rewriteState) startTagInner(tag string, attrs []attr, autoClose bool) error {
	st.context = getHTMLRewriteContext(tag, attrs)

	// rewrite_base_tag: a <base> carrying an href value is rebuilt from
	// its remaining attributes (attribute rules do not run), or dropped
	// entirely when nothing remains. Note the missing space before "/>".
	if tag == "base" && getAttrValue(attrs, "href") != nil {
		var kept []string
		for _, a := range attrs {
			if a.name != "href" {
				kept = append(kept, formatAttr(a))
			}
		}
		if values := strings.Join(kept, " "); values != "" {
			st.out.WriteString("<base " + values)
			if autoClose {
				st.out.WriteString("/>")
			} else {
				st.out.WriteString(">")
			}
		}
		return nil
	}

	st.out.WriteString("<" + tag)
	if len(attrs) > 0 {
		st.out.WriteString(" ")
	}
	rewritten := make([]attr, 0, len(attrs))
	for _, a := range attrs {
		if (tag == "script" || tag == "link") && a.name == "integrity" {
			continue
		}
		ra, err := st.rewriteAttribute(tag, a, attrs)
		if err != nil {
			return err
		}
		rewritten = append(rewritten, ra)
	}
	rewritten = append(rewritten, getOriginalAttrValues(attrs, rewritten)...)
	for i, a := range rewritten {
		if i > 0 {
			st.out.WriteString(" ")
		}
		st.out.WriteString(formatAttr(a))
	}
	if autoClose {
		st.out.WriteString(" />")
	} else {
		st.out.WriteString(">")
	}
	if tag == "head" && st.r.preHead != "" {
		st.out.WriteString(st.r.preHead)
	}
	return nil
}

func (st *rewriteState) endTag(tag string) error {
	st.context = ""
	if tag == "head" && st.r.postHead != "" {
		st.out.WriteString(st.r.postHead)
	}
	st.out.WriteString("</" + tag + ">")
	return nil
}

func (st *rewriteState) data(data string) error {
	if st.context == "title" && !st.titleSet {
		st.title = pyStrip(data)
		st.titleSet = true
	}
	if pyStrip(data) != "" {
		if rewritten, handled, err := st.rewriteData(data); err != nil {
			return err
		} else if handled {
			st.out.Write(rewritten)
			return nil
		}
	}
	st.out.WriteString(data)
	return nil
}

func (st *rewriteState) rewriteData(data string) ([]byte, bool, error) {
	switch {
	case st.context == "style":
		if st.css == nil {
			return []byte(data), true, nil
		}
		b, err := st.css.Rewrite([]byte(data))
		return b, true, err
	case st.context == "json":
		return nil, false, nil
	case strings.HasPrefix(st.context, "js-"):
		if st.js == nil {
			return []byte(data), true, nil
		}
		b, err := st.js.Rewrite([]byte(data), st.context == "js-module")
		return b, true, err
	}
	return nil, false, nil
}

func (st *rewriteState) entityRef(name string) error {
	st.out.WriteString("&" + name + ";")
	return nil
}

func (st *rewriteState) charRef(name string) error {
	st.out.WriteString("&#" + name + ";")
	return nil
}

func (st *rewriteState) comment(data string) error {
	st.out.WriteString("<!--" + data + "-->")
	return nil
}

func (st *rewriteState) decl(data string) error {
	st.out.WriteString("<!" + data + ">")
	return nil
}

func (st *rewriteState) pi(data string) error {
	st.out.WriteString("<?" + data + ">")
	return nil
}

func (st *rewriteState) unknownDecl(data string) error {
	return st.decl(data)
}

// rewriteAttribute applies the attribute rules sequentially, each rule
// seeing the value produced by the previous one (Python's do_* loop over
// its rule set; the rules are effectively disjoint except for the meta
// content rules on duplicate http-equiv attributes).
func (st *rewriteState) rewriteAttribute(tag string, a attr, attrs []attr) (attr, error) {
	if a.value == nil {
		return a, nil
	}
	name := a.name
	value := *a.value

	// rewrite_meta_charset_content
	if tag == "meta" {
		if name == "charset" {
			value = "UTF-8"
		} else if name == "content" {
			for _, oa := range attrs {
				if oa.name == "http-equiv" && oa.value != nil && *oa.value != "" && pyLower(*oa.value) == "content-type" {
					value = "text/html; charset=UTF-8"
					break
				}
			}
		}
	}

	// rewrite_onxxx_tags. Python calls JsRewriter.rewrite(value) with no
	// opts (auto-detecting module/strict). Use RewriteAuto when the
	// concrete rewriter provides it, falling back to classic mode for
	// minimal test doubles implementing only the base interface.
	if value != "" && strings.HasPrefix(name, "on") && !strings.HasPrefix(name, "on-") {
		if st.js != nil {
			var b []byte
			var err error
			if auto, ok := st.js.(interface {
				RewriteAuto([]byte) ([]byte, error)
			}); ok {
				b, err = auto.RewriteAuto([]byte(value))
			} else {
				b, err = st.js.Rewrite([]byte(value), false)
			}
			if err != nil {
				return a, err
			}
			value = string(b)
		}
	}

	// rewrite_style_tags
	if value != "" && name == "style" && st.css != nil {
		value = st.css.RewriteInline(value)
	}

	// rewrite_href_src_attributes
	if (name == "href" || name == "src" || name == "poster") && value != "" && !strings.HasPrefix(value, "data:") {
		if st.r.notify != nil && st.r.urlRewriter != nil && getHTMLRewriteContext(tag, attrs) == "js-module" {
			zp, err := st.r.urlRewriter.GetItemPath(value, st.baseHref)
			if err != nil {
				return a, err
			}
			st.r.notify(zp)
		}
		value = st.rewriteURL(value, tag != "a")
	}

	// rewrite_srcset_attribute: parse candidates per the HTML srcset
	// algorithm (URLs may contain commas; trailing commas are
	// separators), rewrite each URL with all=true, and preserve its
	// descriptor tokens. Empty fragments produce no candidate.
	if name == "srcset" && value != "" {
		cands := parseSrcset(value)
		newPieces := make([]string, 0, len(cands))
		for _, cand := range cands {
			newVal := st.rewriteURL(cand.url, true)
			if len(cand.descriptors) > 0 {
				newVal += " " + strings.Join(cand.descriptors, " ")
			}
			newPieces = append(newPieces, newVal)
		}
		value = strings.Join(newPieces, ", ")
	}

	// rewrite_meta_http_equiv_redirect
	if tag == "meta" && name == "content" && value != "" {
		if he := getAttrValue(attrs, "http-equiv"); he != nil && *he == "refresh" {
			if interval, urlStr, ok := parseMetaRefresh(value); ok {
				value = interval + ";url=" + st.rewriteURL(urlStr, true)
			}
		}
	}

	return attr{name: name, value: new(value)}, nil
}

// parseMetaRefresh mirrors HTTP_EQUIV_REDIRECT_RE
// (^\s*(?P<interval>.*?)\s*;\s*url\s*=\s*(?P<url>.*?)\s*$) where '.'
// excludes '\n' and \s is Unicode whitespace.
func parseMetaRefresh(s string) (interval string, urlStr string, ok bool) {
	pos := skipPySpace(s, 0)
	for semi := pos; semi < len(s); {
		idx := strings.IndexByte(s[semi:], ';')
		if idx < 0 {
			return "", "", false
		}
		semi += idx
		iv := pyStrip(s[pos:semi])
		if !strings.ContainsRune(iv, '\n') {
			p := skipPySpace(s, semi+1)
			if strings.HasPrefix(s[p:], "url") {
				if q := skipPySpace(s, p+3); q < len(s) && s[q] == '=' {
					u := pyStripRight(s[skipPySpace(s, q+1):])
					if !strings.ContainsRune(u, '\n') {
						return iv, u, true
					}
				}
			}
		}
		semi++
	}
	return "", "", false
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

// ---------------------------------------------------------------------------
// extract_base_href pre-scan
// ---------------------------------------------------------------------------

var errStopScan = errors.New("htmlrewrite: stop scan")

// extractBaseHref mirrors extract_base_href (BeautifulSoup/lxml): the
// href of the first <base> with an href attribute inside <head>, where
// head may be implied by a leading <base>. A bare href yields "".
// The lxml tree construction is approximated: the (possibly implied)
// head stays open for head elements (base/link/meta/title/script/
// style/noscript/template), whitespace text and their contents, and is
// closed by </head>, a body-content start tag, or non-whitespace text
// outside those elements. Once closed it never reopens.
func extractBaseHref(content string) *string {
	ex := &baseExtractor{inHead: true}
	_ = newScanner(content, ex).run()
	return ex.result
}

type baseExtractor struct {
	result   *string
	inHead   bool
	headDone bool
	depth    int // inside title/script/style/noscript/template in head
}

var headContentTags = map[string]bool{
	"title": true, "script": true, "style": true, "noscript": true, "template": true,
}

func (ex *baseExtractor) startTag(tag string, attrs []attr, autoClose bool) error {
	if ex.headDone {
		return errStopScan
	}
	if tag == "base" && ex.inHead {
		if a, found := findAttr(attrs, "href"); found {
			v := ""
			if a.value != nil {
				v = *a.value
			}
			ex.result = new(v)
			return errStopScan
		}
	}
	if ex.depth > 0 {
		if !autoClose && headContentTags[tag] {
			ex.depth++
		}
		return nil
	}
	if tag == "head" {
		if autoClose {
			ex.headDone = true
			ex.inHead = false
			return errStopScan
		}
		ex.inHead = true
		return nil
	}
	if !ex.inHead {
		return nil
	}
	switch tag {
	case "html", "base", "link", "meta":
		return nil
	case "title", "script", "style", "noscript", "template":
		if !autoClose {
			ex.depth++
		}
		return nil
	default:
		ex.headDone = true
		ex.inHead = false
		return errStopScan
	}
}

func (ex *baseExtractor) endTag(tag string) error {
	if ex.headDone {
		return errStopScan
	}
	if tag == "head" {
		ex.headDone = true
		ex.inHead = false
		return errStopScan
	}
	if ex.depth > 0 && headContentTags[tag] {
		ex.depth--
	}
	return nil
}

func (ex *baseExtractor) data(data string) error {
	if ex.headDone {
		return errStopScan
	}
	if ex.inHead && ex.depth == 0 && pyStrip(data) != "" {
		ex.headDone = true
		ex.inHead = false
		return errStopScan
	}
	return nil
}

func (ex *baseExtractor) entityRef(string) error   { return ex.data("\x00") }
func (ex *baseExtractor) charRef(string) error     { return ex.data("\x00") }
func (ex *baseExtractor) comment(string) error     { return nil }
func (ex *baseExtractor) decl(string) error        { return nil }
func (ex *baseExtractor) pi(string) error          { return nil }
func (ex *baseExtractor) unknownDecl(string) error { return nil }

// ---------------------------------------------------------------------------
// Tokenizer (mirrors CPython html.parser with convert_charrefs=False,
// fed the whole document and closed at EOF)
// ---------------------------------------------------------------------------

type tokenHandler interface {
	data(string) error
	startTag(tag string, attrs []attr, autoClose bool) error
	endTag(tag string) error
	entityRef(name string) error
	charRef(name string) error
	comment(data string) error
	decl(data string) error
	pi(data string) error
	unknownDecl(data string) error
}

var cdataElements = map[string]bool{
	"script": true, "style": true, "xmp": true,
	"iframe": true, "noembed": true, "noframes": true,
}

var rcdataElements = map[string]bool{
	"textarea": true, "title": true,
}

type scanner struct {
	s         string
	lower     string // ASCII-lowercased copy, for close-tag searches
	h         tokenHandler
	cdataTag  string
	escapable bool
}

func newScanner(s string, h tokenHandler) *scanner {
	return &scanner{s: s, lower: asciiLower(s), h: h, escapable: true}
}

func (sc *scanner) run() error {
	s := sc.s
	n := len(s)
	i := 0
	for i < n {
		if sc.cdataTag != "" {
			if sc.cdataTag == "plaintext" {
				return sc.h.data(s[i:])
			}
			if sc.escapable {
				j := sc.findEscapableStop(i)
				if j < 0 {
					return sc.h.data(s[i:])
				}
				if j > i {
					if err := sc.h.data(s[i:j]); err != nil {
						return err
					}
					i = j
					continue
				}
			} else {
				j := sc.findCloseTag(i, sc.cdataTag)
				if j < 0 {
					return sc.h.data(s[i:])
				}
				if j > i {
					if err := sc.h.data(s[i:j]); err != nil {
						return err
					}
					i = j
					continue
				}
			}
		} else {
			j := sc.findNormalStop(i)
			if j < 0 {
				return sc.h.data(s[i:])
			}
			if j > i {
				if err := sc.h.data(s[i:j]); err != nil {
					return err
				}
				i = j
				continue
			}
		}

		var err error
		if s[i] == '&' {
			i, err = sc.handleAmp(i)
		} else {
			i, err = sc.handleLt(i)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (sc *scanner) findNormalStop(from int) int {
	s := sc.s[from:]
	lt := strings.IndexByte(s, '<')
	amp := strings.IndexByte(s, '&')
	switch {
	case lt < 0:
		if amp < 0 {
			return -1
		}
		return from + amp
	case amp < 0:
		return from + lt
	default:
		if lt < amp {
			return from + lt
		}
		return from + amp
	}
}

func (sc *scanner) findEscapableStop(from int) int {
	amp := strings.IndexByte(sc.s[from:], '&')
	closePos := sc.findCloseTag(from, sc.cdataTag)
	switch {
	case amp < 0:
		return closePos
	case closePos < 0:
		return from + amp
	default:
		if from+amp < closePos {
			return from + amp
		}
		return closePos
	}
}

// findCloseTag finds "</tag" (case-insensitive) followed by one of
// [\t\n\r\f />], as in set_cdata_mode's interesting pattern.
func (sc *scanner) findCloseTag(from int, tag string) int {
	needle := "</" + tag
	for pos := from; pos < len(sc.s); {
		idx := strings.Index(sc.lower[pos:], needle)
		if idx < 0 {
			return -1
		}
		p := pos + idx
		after := p + len(needle)
		if after >= len(sc.s) {
			return -1
		}
		if isCloseDelim(sc.s[after]) {
			return p
		}
		pos = p + 1
	}
	return -1
}

func isCloseDelim(c byte) bool {
	return c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == ' ' || c == '/' || c == '>'
}

func (sc *scanner) handleLt(i int) (int, error) {
	s := sc.s
	if i+1 < len(s) && isAlpha(s[i+1]) {
		return sc.parseStartTag(i)
	}
	if strings.HasPrefix(s[i:], "</") {
		return sc.parseEndTag(i)
	}
	if strings.HasPrefix(s[i:], "<!--") {
		return sc.parseComment(i)
	}
	if strings.HasPrefix(s[i:], "<?") {
		return sc.parsePI(i)
	}
	if strings.HasPrefix(s[i:], "<!") {
		return sc.parseHTMLDecl(i)
	}
	if err := sc.h.data("<"); err != nil {
		return i, err
	}
	return i + 1, nil
}

func (sc *scanner) handleAmp(i int) (int, error) {
	s := sc.s
	n := len(s)
	if strings.HasPrefix(s[i:], "&#") {
		if name, next, ok := matchCharRef(s, i); ok {
			if err := sc.h.charRef(name); err != nil {
				return i, err
			}
			return next, nil
		}
		if incompleteCharRefAt(s, i) {
			// Python goahead(end=1): the whole rest is the ref name.
			if err := sc.h.charRef(s[i+2:]); err != nil {
				return i, err
			}
			return n, nil
		}
		if i+3 < n {
			if err := sc.h.data("&#"); err != nil {
				return i, err
			}
			return i + 2, nil
		}
		if err := sc.h.data(s[i:]); err != nil {
			return i, err
		}
		return n, nil
	}
	if name, next, ok := matchEntityRef(s, i); ok {
		if err := sc.h.entityRef(name); err != nil {
			return i, err
		}
		return next, nil
	}
	if i+1 < n && (isAlpha(s[i+1]) || s[i+1] == '#') {
		if err := sc.h.entityRef(s[i+1:]); err != nil {
			return i, err
		}
		return n, nil
	}
	if i+1 < n {
		if err := sc.h.data("&"); err != nil {
			return i, err
		}
		return i + 1, nil
	}
	if err := sc.h.data(s[i:]); err != nil {
		return i, err
	}
	return n, nil
}

// matchCharRef matches &#(?:[0-9]+|[xX][0-9a-fA-F]+)[^0-9a-fA-F] at i.
// It returns the ref name and the position to continue from (the
// trailing character is consumed only when it is ';').
func matchCharRef(s string, i int) (string, int, bool) {
	n := len(s)
	p := i + 2
	if p >= n {
		return "", 0, false
	}
	if isDigit(s[p]) {
		for p < n && isDigit(s[p]) {
			p++
		}
	} else if s[p] == 'x' || s[p] == 'X' {
		p++
		start := p
		for p < n && isHexDigit(s[p]) {
			p++
		}
		if p == start {
			return "", 0, false
		}
	} else {
		return "", 0, false
	}
	if p >= n || isHexDigit(s[p]) {
		return "", 0, false
	}
	next := p
	if s[p] == ';' {
		next = p + 1
	}
	return s[i+2 : p], next, true
}

func incompleteCharRefAt(s string, i int) bool {
	if i+2 >= len(s) {
		return false
	}
	c := s[i+2]
	if isDigit(c) {
		return true
	}
	return (c == 'x' || c == 'X') && i+3 < len(s) && isHexDigit(s[i+3])
}

// matchEntityRef matches &([a-zA-Z][-.a-zA-Z0-9]*)[^a-zA-Z0-9] at i.
func matchEntityRef(s string, i int) (string, int, bool) {
	n := len(s)
	p := i + 1
	if p >= n || !isAlpha(s[p]) {
		return "", 0, false
	}
	p++
	for p < n && (isAlnum(s[p]) || s[p] == '-' || s[p] == '.') {
		p++
	}
	if p >= n || isAlnum(s[p]) {
		return "", 0, false
	}
	next := p
	if s[p] == ';' {
		next = p + 1
	}
	return s[i+1 : p], next, true
}

func (sc *scanner) parseStartTag(i int) (int, error) {
	endpos := sc.locateTagEnd(i + 1)
	if endpos < 0 {
		return len(sc.s), nil // incomplete at EOF: dropped silently
	}
	tag, attrs, k := sc.parseTagNameAttrs(i+1, endpos)
	end := pyStrip(sc.s[k:endpos])
	if end != ">" && end != "/>" {
		if err := sc.h.data(sc.s[i:endpos]); err != nil {
			return i, err
		}
		return endpos, nil
	}
	if end == "/>" {
		if err := sc.h.startTag(tag, attrs, true); err != nil {
			return i, err
		}
		return endpos, nil
	}
	if err := sc.h.startTag(tag, attrs, false); err != nil {
		return i, err
	}
	switch {
	case cdataElements[tag]:
		sc.cdataTag, sc.escapable = tag, false
	case rcdataElements[tag]:
		sc.cdataTag, sc.escapable = tag, true
	case tag == "plaintext":
		sc.cdataTag, sc.escapable = "plaintext", false
	}
	return endpos, nil
}

func (sc *scanner) parseEndTag(i int) (int, error) {
	s := sc.s
	n := len(s)
	if !strings.Contains(s[i+2:], ">") {
		if i+2 == n {
			if err := sc.h.data("</"); err != nil {
				return i, err
			}
			return n, nil
		}
		if isAlpha(s[i+2]) {
			return n, nil // dropped silently
		}
		if err := sc.h.comment(s[i+2:]); err != nil {
			return i, err
		}
		return n, nil
	}
	if !(i+2 < n && isAlpha(s[i+2])) {
		if s[i+2] == '>' {
			return i + 3, nil // "</>" is ignored
		}
		gt := strings.IndexByte(s[i+2:], '>')
		if err := sc.h.comment(s[i+2 : i+2+gt]); err != nil {
			return i, err
		}
		return i + 2 + gt + 1, nil
	}
	endpos := sc.locateTagEnd(i + 2)
	if endpos < 0 {
		return n, nil
	}
	p := i + 2
	start := p
	p++
	for p < n && !isTagNameStop(s[p]) {
		p++
	}
	tag := lowerName(s[start:p])
	if err := sc.h.endTag(tag); err != nil {
		return i, err
	}
	sc.cdataTag, sc.escapable = "", true
	return endpos, nil
}

func (sc *scanner) parseComment(i int) (int, error) {
	s := sc.s
	n := len(s)
	rest := i + 4
	// Abrupt close takes priority: <!--> and <!--->.
	if rest < n && s[rest] == '>' {
		if err := sc.h.comment(""); err != nil {
			return i, err
		}
		return rest + 1, nil
	}
	if rest+1 < n && s[rest] == '-' && s[rest+1] == '>' {
		if err := sc.h.comment(""); err != nil {
			return i, err
		}
		return rest + 2, nil
	}
	j, closeLen := findCommentClose(s, rest)
	if j < 0 {
		end := n
		for _, suf := range []string{"--!", "--", "-"} {
			if strings.HasSuffix(s[rest:], suf) {
				end = n - len(suf)
				break
			}
		}
		if err := sc.h.comment(s[rest:end]); err != nil {
			return i, err
		}
		return n, nil
	}
	if err := sc.h.comment(s[rest:j]); err != nil {
		return i, err
	}
	return j + closeLen, nil
}

func findCommentClose(s string, from int) (int, int) {
	for pos := from; pos < len(s); {
		idx := strings.Index(s[pos:], "--")
		if idx < 0 {
			return -1, 0
		}
		p := pos + idx
		if p+2 < len(s) && s[p+2] == '>' {
			return p, 3
		}
		if p+3 < len(s) && s[p+2] == '!' && s[p+3] == '>' {
			return p, 4
		}
		pos = p + 1
	}
	return -1, 0
}

func (sc *scanner) parsePI(i int) (int, error) {
	gt := strings.IndexByte(sc.s[i+2:], '>')
	if gt < 0 {
		if err := sc.h.pi(sc.s[i+2:]); err != nil {
			return i, err
		}
		return len(sc.s), nil
	}
	if err := sc.h.pi(sc.s[i+2 : i+2+gt]); err != nil {
		return i, err
	}
	return i + 2 + gt + 1, nil
}

func (sc *scanner) parseHTMLDecl(i int) (int, error) {
	s := sc.s
	n := len(s)
	if strings.HasPrefix(s[i:], "<![CDATA[") {
		idx := strings.Index(s[i+9:], "]]>")
		if idx < 0 {
			if err := sc.h.unknownDecl(s[i+3:]); err != nil {
				return i, err
			}
			return n, nil
		}
		j := i + 9 + idx
		if err := sc.h.unknownDecl(s[i+3 : j]); err != nil {
			return i, err
		}
		return j + 3, nil
	}
	if n-i >= 9 && asciiLower(s[i:i+9]) == "<!doctype" {
		gt := strings.IndexByte(s[i+9:], '>')
		if gt < 0 {
			if err := sc.h.decl(s[i+2:]); err != nil {
				return i, err
			}
			return n, nil
		}
		if err := sc.h.decl(s[i+2 : i+9+gt]); err != nil {
			return i, err
		}
		return i + 9 + gt + 1, nil
	}
	// Bogus comment.
	gt := strings.IndexByte(s[i+2:], '>')
	if gt < 0 {
		if err := sc.h.comment(s[i+2:]); err != nil {
			return i, err
		}
		return n, nil
	}
	if err := sc.h.comment(s[i+2 : i+2+gt]); err != nil {
		return i, err
	}
	return i + 2 + gt + 1, nil
}

// ---------------------------------------------------------------------------
// Tag-internal scanning (locatetagend / tagfind_tolerant / attrfind_tolerant)
// ---------------------------------------------------------------------------

func isAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isHexDigit(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isAlnum(c byte) bool { return isAlpha(c) || isDigit(c) }

// isTagWS is the [\t\n\r\f] class used by CPython's tag regexes
// (note: \v and ' ' are not in this class).
func isTagWS(c byte) bool {
	return c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func isTagNameStop(c byte) bool {
	return isTagWS(c) || c == ' ' || c == '/' || c == '>'
}

func isAttrRestStop(c byte) bool {
	return isTagWS(c) || c == ' ' || c == '/' || c == '=' || c == '>'
}

func isAttrNameFirstStop(c byte) bool {
	return isTagWS(c) || c == ' ' || c == '/' || c == '>'
}

func inAttrLookbehind(c byte) bool {
	return c == '\'' || c == '"' || isTagWS(c) || c == ' ' || c == '/'
}

// locateTagEnd mirrors locatetagend.match starting at the tag name:
// it returns the index just past the closing '>', or -1 when the match
// does not end with '>' (incomplete tag).
func (sc *scanner) locateTagEnd(start int) int {
	s := sc.s
	n := len(s)
	p := start
	if p >= n || !isAlpha(s[p]) {
		return -1
	}
	p++
	for p < n && !isTagNameStop(s[p]) {
		p++
	}
	for p < n && (isTagWS(s[p]) || s[p] == ' ' || s[p] == '/') {
		p++
	}
	for p < n {
		if !inAttrLookbehind(s[p-1]) || isAttrNameFirstStop(s[p]) {
			break
		}
		p++ // attribute name, first char
		for p < n && !isAttrRestStop(s[p]) {
			p++
		}
		// Optional value group, with regex-style backtracking when a
		// quoted value is unterminated.
		save := p
		q := p
		for q < n && (isTagWS(s[q]) || s[q] == ' ') {
			q++
		}
		if q < n && s[q] == '=' {
			q++
			for q < n && (isTagWS(s[q]) || s[q] == ' ') {
				q++
			}
			if q < n && (s[q] == '\'' || s[q] == '"') {
				if idx := strings.IndexByte(s[q+1:], s[q]); idx >= 0 {
					p = q + 1 + idx + 1
				} else {
					p = save
				}
			} else {
				for q < n && s[q] != '>' && !isTagWS(s[q]) && s[q] != ' ' {
					q++
				}
				p = q
			}
		}
		for p < n && (isTagWS(s[p]) || s[p] == ' ' || s[p] == '/') {
			p++
		}
	}
	if p < n && s[p] == '>' {
		return p + 1
	}
	return -1
}

// parseTagNameAttrs mirrors parse_starttag's tagfind_tolerant +
// attrfind_tolerant loop between start (tag name) and limit (endpos).
// It returns the lowercased tag, the attributes, and the position where
// attribute parsing stopped.
func (sc *scanner) parseTagNameAttrs(start, limit int) (string, []attr, int) {
	s := sc.s
	p := start
	p++ // first char is a letter (checked by caller)
	for p < limit && !isTagNameStop(s[p]) {
		p++
	}
	tag := lowerName(s[start:p])
	// tagfind trailing: (?:[\t\n\r\f ]|/(?!>))*
	for p < limit {
		c := s[p]
		if isTagWS(c) || c == ' ' {
			p++
			continue
		}
		if c == '/' && (p+1 >= len(s) || s[p+1] != '>') {
			p++
			continue
		}
		break
	}
	k := p
	var attrs []attr
	for k < limit {
		a, next, ok := matchAttrFind(s, k, limit)
		if !ok {
			break
		}
		attrs = append(attrs, a)
		k = next
	}
	return tag, attrs, k
}

func matchAttrFind(s string, k, limit int) (attr, int, bool) {
	if k <= 0 || k >= limit || !inAttrLookbehind(s[k-1]) || isAttrNameFirstStop(s[k]) {
		return attr{}, 0, false
	}
	nameStart := k
	k++
	for k < limit && !isAttrRestStop(s[k]) {
		k++
	}
	name := lowerName(s[nameStart:k])

	var value *string
	end := k
	// Optional ([\t\n\r\f ]*=[\t\n\r\f ]*value) group.
	p := k
	for p < limit && (isTagWS(s[p]) || s[p] == ' ') {
		p++
	}
	if p < limit && s[p] == '=' {
		p++
		for p < limit && (isTagWS(s[p]) || s[p] == ' ') {
			p++
		}
		if p < limit && (s[p] == '\'' || s[p] == '"') {
			if idx := strings.IndexByte(s[p+1:limit], s[p]); idx >= 0 {
				value = new(unescapeAttrValue(s[p+1 : p+1+idx]))
				end = p + 1 + idx + 1
			}
			// Unterminated quote: the optional group does not match;
			// the attribute stays valueless and parsing resumes
			// right after the name.
		} else {
			// Bare value: (?!['"])[^>\t\n\r\f ]*
			start := p
			for p < limit && s[p] != '>' && !isTagWS(s[p]) && s[p] != ' ' {
				p++
			}
			value = new(unescapeAttrValue(s[start:p]))
			end = p
		}
	}
	// Trailing (?:[\t\n\r\f ]|/(?!>))*
	p = end
	for p < limit {
		c := s[p]
		if isTagWS(c) || c == ' ' {
			p++
			continue
		}
		if c == '/' && (p+1 >= len(s) || s[p+1] != '>') {
			p++
			continue
		}
		break
	}
	return attr{name: name, value: value}, p, true
}

// ---------------------------------------------------------------------------
// Attribute value unescaping (Python _unescape_attrvalue + html.unescape)
// ---------------------------------------------------------------------------

func unescapeAttrValue(s string) string {
	if !strings.Contains(s, "&") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		if s[i] != '&' {
			b.WriteByte(s[i])
			i++
			continue
		}
		ref, consumed, repl, ok := matchAttrCharRef(s, i)
		if !ok {
			b.WriteByte('&')
			i++
			continue
		}
		_ = ref
		b.WriteString(repl)
		i += consumed
	}
	return b.String()
}

// matchAttrCharRef matches &(#[0-9]+|#[xX][0-9a-fA-F]+|[a-zA-Z][a-zA-Z0-9]*)[;=]?
// and applies _replace_attr_charref's rules.
func matchAttrCharRef(s string, i int) (string, int, string, bool) {
	n := len(s)
	p := i + 1
	if p >= n {
		return "", 0, "", false
	}
	if s[p] == '#' {
		q := p + 1
		if q < n && (s[q] == 'x' || s[q] == 'X') {
			q++
			start := q
			for q < n && isHexDigit(s[q]) {
				q++
			}
			if q == start {
				return "", 0, "", false
			}
		} else {
			start := q
			for q < n && isDigit(s[q]) {
				q++
			}
			if q == start {
				return "", 0, "", false
			}
		}
		end := q
		suffix := byte(0)
		if end < n && (s[end] == ';' || s[end] == '=') {
			suffix = s[end]
			end++
		}
		ref := s[i:end]
		repl := decodeNumericCharRef(ref)
		if suffix == '=' {
			repl += "="
		}
		return ref, end - i, repl, true
	}
	if !isAlpha(s[p]) {
		return "", 0, "", false
	}
	q := p + 1
	for q < n && isAlnum(s[q]) {
		q++
	}
	end := q
	suffix := byte(0)
	if end < n && (s[end] == ';' || s[end] == '=') {
		suffix = s[end]
		end++
	}
	ref := s[i:end]
	repl := ref
	if suffix != '=' {
		if decoded, ok := exactNamedEntity(ref); ok {
			repl = decoded
		}
	}
	return ref, end - i, repl, true
}

// exactNamedEntity reports whether ref ("&name" or "&name;") is exactly
// a named entity in the HTML5 table, and its expansion. Go's stdlib
// unescaper additionally decodes legacy prefixes (e.g. "&not" inside
// "&notit;"); those are rejected by requiring the expansion to be at
// most two code points (one for a semicolon-less legacy reference),
// which no prefix-plus-leftover decoding can satisfy. Residual risk
// remains for exotic names whose legacy-prefix expansion is a single
// rune — see the parity note in html_test.go.
func exactNamedEntity(ref string) (string, bool) {
	decoded := stdhtml.UnescapeString(ref)
	if decoded == ref {
		return "", false
	}
	rc := utf8.RuneCountInString(decoded)
	if strings.HasSuffix(ref, ";") {
		if rc < 1 || rc > 2 {
			return "", false
		}
		return decoded, true
	}
	if rc != 1 {
		return "", false
	}
	r, _ := utf8.DecodeRuneInString(decoded)
	if isAlnumByte(r) {
		return "", false
	}
	return decoded, true
}

func isAlnumByte(r rune) bool {
	return r < 128 && isAlnum(byte(r))
}

// decodeNumericCharRef applies html.unescape's numeric rules to a ref
// like "&#65;", "&#x41" or "&#65=" (a trailing '=' is kept by the
// caller-visible suffix handling in matchAttrCharRef's replacement).
func decodeNumericCharRef(ref string) string {
	body := strings.TrimPrefix(ref, "&")
	body = strings.TrimPrefix(body, "#")
	suffixEq := strings.HasSuffix(body, "=")
	body = strings.TrimSuffix(body, ";")
	body = strings.TrimSuffix(body, "=")
	_ = suffixEq

	var num uint64
	hex := false
	digits := body
	if strings.HasPrefix(body, "x") || strings.HasPrefix(body, "X") {
		hex = true
		digits = body[1:]
	}
	overflow := false
	for i := range len(digits) {
		c := digits[i]
		var d uint64
		switch {
		case isDigit(c):
			d = uint64(c - '0')
		case hex && c >= 'a' && c <= 'f':
			d = uint64(c-'a') + 10
		case hex && c >= 'A' && c <= 'F':
			d = uint64(c-'A') + 10
		default:
			d = 0
		}
		base := uint64(10)
		if hex {
			base = 16
		}
		if num > (1 << 60) {
			overflow = true
		} else {
			num = num*base + d
		}
	}
	if !overflow {
		if repl, ok := invalidCharrefs[uint32(num)]; ok {
			return string(repl)
		}
	}
	if overflow || num > 0x10FFFF || (num >= 0xD800 && num <= 0xDFFF) {
		return "\uFFFD"
	}
	if isInvalidCodepoint(uint32(num)) {
		return ""
	}
	return string(rune(num))
}

var invalidCharrefs = map[uint32]rune{
	0x00: '\uFFFD',
	0x0D: '\r',
	0x80: '\u20AC', 0x81: '\u0081', 0x82: '\u201A', 0x83: '\u0192',
	0x84: '\u201E', 0x85: '\u2026', 0x86: '\u2020', 0x87: '\u2021',
	0x88: '\u02C6', 0x89: '\u2030', 0x8A: '\u0160', 0x8B: '\u2039',
	0x8C: '\u0152', 0x8D: '\u008D', 0x8E: '\u017D', 0x8F: '\u008F',
	0x90: '\u0090', 0x91: '\u2018', 0x92: '\u2019', 0x93: '\u201C',
	0x94: '\u201D', 0x95: '\u2022', 0x96: '\u2013', 0x97: '\u2014',
	0x98: '\u02DC', 0x99: '\u2122', 0x9A: '\u0161', 0x9B: '\u203A',
	0x9C: '\u0153', 0x9D: '\u009D', 0x9E: '\u017E', 0x9F: '\u0178',
}

func isInvalidCodepoint(n uint32) bool {
	switch {
	case n >= 0x01 && n <= 0x08:
		return true
	case n == 0x0B:
		return true
	case n >= 0x0E && n <= 0x1F:
		return true
	case n >= 0x7F && n <= 0x9F:
		return true
	case n >= 0xFDD0 && n <= 0xFDEF:
		return true
	case n&0xFFFF >= 0xFFFE:
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// Small helpers
// ---------------------------------------------------------------------------

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// lowerName lowercases a tag/attribute name the way Python's str.lower
// would for valid UTF-8, preserving arbitrary bytes otherwise.
func lowerName(s string) string {
	if utf8.ValidString(s) {
		return strings.ToLower(s)
	}
	return asciiLower(s)
}

func pyLower(s string) string {
	if utf8.ValidString(s) {
		return strings.ToLower(s)
	}
	return asciiLower(s)
}

func isPySpaceRune(r rune) bool {
	if r < 128 {
		return r == ' ' || (r >= '\t' && r <= '\r') || (r >= 0x1C && r <= 0x1F)
	}
	return r == 0x85 || unicode.IsSpace(r)
}

// pyStrip mirrors Python str.strip() (no arguments).
func pyStrip(s string) string {
	start := 0
	for start < len(s) {
		r, size := utf8.DecodeRuneInString(s[start:])
		if !isPySpaceRune(r) {
			break
		}
		start += size
	}
	end := len(s)
	for end > start {
		r, size := utf8.DecodeLastRuneInString(s[start:end])
		if !isPySpaceRune(r) {
			break
		}
		end -= size
	}
	return s[start:end]
}

func pyStripRight(s string) string {
	end := len(s)
	for end > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:end])
		if !isPySpaceRune(r) {
			break
		}
		end -= size
	}
	return s[:end]
}

func skipPySpace(s string, i int) int {
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !isPySpaceRune(r) {
			break
		}
		i += size
	}
	return i
}
