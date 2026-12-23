// Package jsrewrite ports zimscraperlib's JS rewriting (js.py, js_ast.py,
// rx_replacer.py) to Go.
//
// Like the Python RxRewriter, rewriting is a single left-to-right pass:
// at each position the rules are tried in order, the first rule matching
// at that position wins, its replacement is emitted and scanning resumes
// after the match (replacements are never rescanned). Python's combined
// regex lookahead/lookbehind assertions are implemented as explicit
// context checks. Matching is deliberately not token-aware: as in Python,
// patterns also fire inside strings and comments.
package jsrewrite

import (
	"bytes"
	"errors"
	"io"
	"net/url"
	"regexp"
	"strings"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"

	parsev2 "github.com/tdewolff/parse/v2"
	jslex "github.com/tdewolff/parse/v2/js"
)

var _ types.JSRewriter = (*JSRewriter)(nil)

// globalOverrides is Python's GLOBAL_OVERRIDES, in order.
var globalOverrides = []string{
	"window", "globalThis", "self", "document", "location",
	"top", "parent", "frames", "opener",
}

// workerGlobalOverrides is defined by Python but unused by JsRewriter.
var workerGlobalOverrides = []string{"globalThis", "self", "location"}

const assignFunc = "_____WB$wombat$assign$function_____"

const thisRW = "_____WB$wombat$check$this$function_____(this)"

const checkLoc = "((self.__WB_check_loc && self.__WB_check_loc(location, arguments)) || {}).maybeHref = "

const evalStr = "WB_wombat_runEval2((_______eval_arg, isGlobal) => { var ge = eval; return isGlobal ? ge(_______eval_arg) : eval(_______eval_arg); }).eval(this, (function() { return arguments })(),"

const wsClass = `[ \t\n\v\f\r]`

// wsChars is wsClass without brackets, for embedding inside another
// character class (Go RE2 has no nested character classes).
const wsChars = ` \t\n\v\f\r`

var (
	// IMPORT_RX: no (?m) flag in Python — anchored to the start of the
	// whole text (^), though \s*? may consume leading newlines.
	importDetectRx = regexp.MustCompile(`\A` + wsClass + `*?import` + wsClass + `*?[{"'*]`)
	// EXPORT_RX: Python compiles it with re.MULTILINE.
	exportDetectRx = regexp.MustCompile(`(?m)` + wsClass + `*?export` + wsClass + `*?(?:{[` + wsChars + `\w,$\n]+?}[` + wsChars + `;]*|default|\*|class|const|let|var|(?:async` + wsClass + `+)?function)` + wsClass + `+`)
)

// SiteJsPatch is one host-gated raw-text patch (see SiteJSPatches).
type SiteJsPatch struct {
	Marker      string
	Pattern     *regexp.Regexp
	Replacement string // Go $-expandable template, e.g. "<x permalink$1"
}

// SiteJSPatches mirrors Python's SITE_JS_PATCHES, keyed by exact hostname.
var SiteJSPatches = map[string][]SiteJsPatch{
	"developer.mozilla.org": {
		{
			Marker:      `customElements.define("interactive-example"`,
			Pattern:     regexp.MustCompile(`<mdn-play-runner(` + wsClass + `)`),
			Replacement: `<mdn-play-runner permalink$1`,
		},
	},
}

func applySiteJsPatches(text, host string) string {
	for _, p := range SiteJSPatches[host] {
		if strings.Contains(text, p.Marker) {
			text = p.Pattern.ReplaceAllString(text, p.Replacement)
		}
	}
	return text
}

// JSRewriter rewrites JavaScript for replay through wombat.
type JSRewriter struct {
	urlRewriter types.URLRewriter
	baseHref    *string
	notify      func(types.ZimPath)
	host        string
	firstBuff   string
}

// New creates a JSRewriter. notify may be nil.
func New(urlRewriter types.URLRewriter, baseHref *string, notify func(types.ZimPath)) *JSRewriter {
	r := &JSRewriter{
		urlRewriter: urlRewriter,
		baseHref:    baseHref,
		notify:      notify,
		firstBuff:   initLocalDeclaration(globalOverrides),
	}
	if urlRewriter != nil {
		if u, err := url.Parse(urlRewriter.ArticleURL()); err == nil {
			r.host = strings.ToLower(u.Hostname())
		}
	}
	return r
}

func initLocalDeclaration(decls []string) string {
	var b strings.Builder
	b.WriteString("var " + assignFunc + " = function(name) " +
		"{return (self._wb_wombat && self._wb_wombat.local_init && " +
		"self._wb_wombat.local_init(name)) || self[name]; };\n")
	b.WriteString("if (!self.__WB_pmw) { self.__WB_pmw = function(obj) " +
		"{ this.__WB_source = obj; return this; } }\n{\n")
	for _, d := range decls {
		b.WriteString("let " + d + " = " + assignFunc + "(\"" + d + "\");\n")
	}
	b.WriteString("let arguments;\n")
	return b.String() + "\n"
}

func (r *JSRewriter) moduleDecl() string {
	u := ""
	if r.urlRewriter != nil {
		u = r.urlRewriter.GetDocumentURI("_zim_static/__wb_module_decl.js", "")
	}
	return "import { " + strings.Join(globalOverrides, ", ") + " } from \"" + u + "\";\n"
}

// detectModuleOrStrict mirrors JsRewriter._detect_module_or_strict,
// including its quirks: IMPORT_RX has no (?m) so an import only counts at
// the very start of the text (after whitespace), only the exact substring
// `"use strict";` counts as strict, and that check runs before EXPORT_RX.
func detectModuleOrStrict(text string) string {
	if strings.Contains(text, "import") && importDetectRx.MatchString(text) {
		return "module"
	}
	if strings.Contains(text, `"use strict";`) {
		return "strict"
	}
	if strings.Contains(text, "export") && exportDetectRx.MatchString(text) {
		return "module"
	}
	return "lax"
}

// Rewrite implements types.JSRewriter.
//
// isModule mirrors Python's opts["isModule"]: when true the script is a
// module (and strict); when false detection is skipped entirely — in
// Python that corresponds to opts explicitly carrying isModule=False, as
// opposed to opts without the key, which triggers auto-detection. The Go
// bool cannot distinguish "absent" from false, so callers must pass true
// for scripts Python would auto-detect as modules. detectModuleOrStrict
// is kept (and tested) for parity.
func (r *JSRewriter) rewritePrepared(text string, isModule, isStrict bool) ([]byte, error) {
	st := &rewriteState{}
	if isModule || isStrict {
		st.strictSet, st.strictVal = true, true
	}
	newText, err := r.applyRules(text, isModule, st)
	if err != nil {
		return nil, err
	}

	if isModule {
		return []byte(r.moduleDecl() + newText), nil
	}
	if !globalsUsed(text) {
		return []byte(newText), nil
	}
	return []byte(r.wrap(newText)), nil
}

// Rewrite implements types.JSRewriter.
//
// isModule mirrors Python's opts["isModule"]: when true the script is a
// module (and strict); when false detection is skipped entirely — in
// Python that corresponds to opts explicitly carrying isModule=False, as
// opposed to opts without the key, which triggers auto-detection.
func (r *JSRewriter) Rewrite(content []byte, isModule bool) ([]byte, error) {
	text := applySiteJsPatches(string(content), r.host)
	return r.rewritePrepared(text, isModule, isModule)
}

// DetectModule reports whether content would be auto-detected as an ES
// module for host after applying site patches.
func DetectModule(content []byte, host string) bool {
	text := applySiteJsPatches(string(content), host)
	return detectModuleOrStrict(text) == "module"
}

// DetectModule reports whether content would be auto-detected as an ES
// module (after site patches), matching RewriteAuto's detection step.
func (r *JSRewriter) DetectModule(content []byte) bool {
	return DetectModule(content, r.host)
}

// RewriteAuto mirrors Python's rewrite(content, {}) behavior: apply site
// patches, auto-detect module/strict mode, then rewrite.
func (r *JSRewriter) RewriteAuto(content []byte) ([]byte, error) {
	text := applySiteJsPatches(string(content), r.host)
	mode := detectModuleOrStrict(text)
	isModule := mode == "module"
	isStrict := mode == "strict" || isModule
	return r.rewritePrepared(text, isModule, isStrict)
}

// globalsUsed mirrors GLOBALS_RX.search: some global preceded by start of
// text or a char other than $/. (and a word boundary) and followed by end
// of text or a char other than $ (and a word boundary).
func globalsUsed(s string) bool {
	for _, g := range globalOverrides {
		for off := 0; ; {
			i := strings.Index(s[off:], g)
			if i < 0 {
				break
			}
			pos := off + i
			off = pos + 1
			if !boundaryAt(s, pos) || !boundaryAt(s, pos+len(g)) {
				continue
			}
			if pos > 0 && (s[pos-1] == '$' || s[pos-1] == '.') {
				continue
			}
			if end := pos + len(g); end < len(s) && s[end] == '$' {
				continue
			}
			return true
		}
	}
	return false
}

// ---------- small helpers ----------

func isSpaceByte(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}

func isWordByte(b byte) bool {
	return b == '_' || ('0' <= b && b <= '9') || ('A' <= b && b <= 'Z') ||
		('a' <= b && b <= 'z') || b >= 0x80
}

func isDigitByte(b byte) bool { return '0' <= b && b <= '9' }

// boundaryAt reports whether a \b assertion holds at byte offset pos.
func boundaryAt(s string, pos int) bool {
	left := pos > 0 && isWordByte(s[pos-1])
	right := pos < len(s) && isWordByte(s[pos])
	return left != right
}

func hasPrefixAt(s string, pos int, lit string) bool {
	return pos >= 0 && pos+len(lit) <= len(s) && s[pos:pos+len(lit)] == lit
}

func skipSpaces(s string, pos int) int {
	for pos < len(s) && isSpaceByte(s[pos]) {
		pos++
	}
	return pos
}

func hasSuffixEndingAt(s string, pos int, lit string) bool {
	return pos >= len(lit) && s[pos-len(lit):pos] == lit
}

func lineStart(s string, pos int) bool {
	return pos == 0 || s[pos-1] == '\n'
}

// trailingWS implements `\s*(?!...)` with regex backtracking: the trailing
// whitespace is consumed greedily, but may be given back one char at a
// time while the negative lookahead keeps failing. negFails reports
// failure of the lookahead at a candidate end position.
func trailingWS(s string, pos int, negFails func(j int) bool) (int, bool) {
	max := skipSpaces(s, pos)
	for end := max; end >= pos; end-- {
		if !negFails(end) {
			return end, true
		}
	}
	return 0, false
}

func inSet(s string, j int, set string) bool {
	if j < 0 || j >= len(s) {
		return false
	}
	return strings.IndexByte(set, s[j]) >= 0
}

// ---------- rewrite state ----------

type rewriteState struct {
	strictSet bool
	strictVal bool
	err       error
}

// removeArgsIfStrict mirrors remove_args_if_strict, including the
// mutation of opts: isStrict is computed (from a "class " before offset)
// on first use and then cached for the rest of this rewrite.
func (st *rewriteState) removeArgsIfStrict(target string, offset int, full string) string {
	if !st.strictSet {
		st.strictVal = strings.Contains(full[:offset], "class ")
		st.strictSet = true
	}
	if st.strictVal {
		return strings.ReplaceAll(target, "arguments", "[]")
	}
	return target
}

type ruleMatch struct {
	end  int
	repl string
	ok   bool
}

func replaceAllThis(match string) string {
	return strings.ReplaceAll(match, "this", thisRW)
}

// applyRules is the single-pass rule engine (RxRewriter.rewrite).
func (r *JSRewriter) applyRules(s string, isModule bool, st *rewriteState) (string, error) {
	var out strings.Builder
	out.Grow(len(s))
	mark := 0
	for i := 0; i < len(s); {
		m := r.matchAt(s, i, isModule, st)
		if st.err != nil {
			return "", st.err
		}
		if m.end <= i { // zero ruleMatch{} has end==0; real matches end>i
			i++
			continue
		}
		out.WriteString(s[mark:i])
		out.WriteString(m.repl)
		i = m.end
		mark = i
	}
	out.WriteString(s[mark:])
	return out.String(), nil
}

// matchAt tries the rules in their Python order at position i.
func (r *JSRewriter) matchAt(s string, i int, isModule bool, st *rewriteState) ruleMatch {
	if m, ok := matchEvalInvoke(s, i); ok {
		return m
	}
	if m, ok := matchEvalArg(s, i); ok {
		return m
	}
	if m, ok := matchAssignEval(s, i); ok {
		return m
	}
	if m, ok := matchVarSelf(s, i); ok {
		return m
	}
	if m, ok := matchPostMessage(s, i); ok {
		return m
	}
	if m, ok := matchLetConstLocation(s, i); ok {
		return m
	}
	if m, ok := matchLocationAssign(s, i, st); ok {
		return m
	}
	if m, ok := matchReturnThis(s, i); ok {
		return m
	}
	if m, ok := matchThisProp(s, i); ok {
		return m
	}
	if m, ok := matchAssignThis(s, i); ok {
		return m
	}
	if m, ok := matchCallThis(s, i); ok {
		return m
	}
	if m, ok := matchAndOrThis(s, i); ok {
		return m
	}
	if m, ok := matchAsyncImport(s, i); ok {
		return m
	}
	if m, ok := matchImportBlock(s, i); ok {
		return m
	}
	if m, ok := matchDynamicImport(s, i, isModule); ok {
		return m
	}
	if isModule {
		if m, ok := r.matchModuleImport(s, i, st); ok {
			return m
		}
	}
	return ruleMatch{}
}

// r1: (?<!static)(?<!function)(?<!})(?:^|\s)\beval\s*\(
func matchEvalInvoke(s string, i int) (ruleMatch, bool) {
	if hasSuffixEndingAt(s, i, "static") || hasSuffixEndingAt(s, i, "function") ||
		(i > 0 && s[i-1] == '}') {
		return ruleMatch{}, false
	}
	var cands []int
	if lineStart(s, i) {
		cands = append(cands, i)
	}
	if i < len(s) && isSpaceByte(s[i]) {
		cands = append(cands, i+1)
	}
	for _, p := range cands {
		if !boundaryAt(s, p) || !hasPrefixAt(s, p, "eval") {
			continue
		}
		q := skipSpaces(s, p+4)
		if q < len(s) && s[q] == '(' {
			match := s[i : q+1]
			idx := strings.Index(match, "eval")
			return ruleMatch{end: q + 1, repl: match[:idx] + evalStr}, true
		}
	}
	return ruleMatch{}, false
}

// r2: \([\w]+,\s*eval\)\(
func matchEvalArg(s string, i int) (ruleMatch, bool) {
	if s[i] != '(' {
		return ruleMatch{}, false
	}
	p := i + 1
	start := p
	for p < len(s) && isWordByte(s[p]) {
		p++
	}
	if p == start || p >= len(s) || s[p] != ',' {
		return ruleMatch{}, false
	}
	p = skipSpaces(s, p+1)
	if !hasPrefixAt(s, p, "eval") {
		return ruleMatch{}, false
	}
	p += 4
	if p+1 < len(s) && s[p] == ')' && s[p+1] == '(' {
		return ruleMatch{end: p + 2, repl: " " + evalStr}, true
	}
	return ruleMatch{}, false
}

// r3: [=]\s*\beval\b(?![(:.$])
func matchAssignEval(s string, i int) (ruleMatch, bool) {
	if s[i] != '=' {
		return ruleMatch{}, false
	}
	p := skipSpaces(s, i+1)
	if !boundaryAt(s, p) || !hasPrefixAt(s, p, "eval") {
		return ruleMatch{}, false
	}
	end := p + 4
	if !boundaryAt(s, end) || inSet(s, end, "(:.$") {
		return ruleMatch{}, false
	}
	return ruleMatch{end: end, repl: s[i:p] + "self.eval"}, true
}

// r4: var\s+self
func matchVarSelf(s string, i int) (ruleMatch, bool) {
	if !hasPrefixAt(s, i, "var") {
		return ruleMatch{}, false
	}
	q := skipSpaces(s, i+3)
	if q == i+3 || !hasPrefixAt(s, q, "self") {
		return ruleMatch{}, false
	}
	end := q + 4
	return ruleMatch{end: end, repl: strings.ReplaceAll(s[i:end], "var", "let")}, true
}

// r5: \.postMessage\b\(
func matchPostMessage(s string, i int) (ruleMatch, bool) {
	const lit = ".postMessage"
	if !hasPrefixAt(s, i, lit) {
		return ruleMatch{}, false
	}
	end := i + len(lit)
	if !boundaryAt(s, end) || end >= len(s) || s[end] != '(' {
		return ruleMatch{}, false
	}
	return ruleMatch{end: end + 1, repl: ".__WB_pmw(self)" + s[i:end+1]}, true
}

// r6: (?:let|const)\s+location\s*=  (identity passthrough)
func matchLetConstLocation(s string, i int) (ruleMatch, bool) {
	var kw string
	switch {
	case hasPrefixAt(s, i, "let"):
		kw = "let"
	case hasPrefixAt(s, i, "const"):
		kw = "const"
	default:
		return ruleMatch{}, false
	}
	p := skipSpaces(s, i+len(kw))
	if p == i+len(kw) || !hasPrefixAt(s, p, "location") {
		return ruleMatch{}, false
	}
	p = skipSpaces(s, p+len("location"))
	if p < len(s) && s[p] == '=' {
		return ruleMatch{end: p + 1, repl: s[i : p+1]}, true
	}
	return ruleMatch{}, false
}

// r7: (?:^|[^$.+*/%^-])\s?\blocation\b\s*[=]\s*(?![\s\d=>])
//
// The trailing "-" in the Python class sits just before "]", so it is a
// literal hyphen, not a range: the excluded set is {$, ., +, *, /, %, ^, -}.
func locPrevExcluded(b byte) bool {
	switch b {
	case '$', '.', '+', '*', '/', '%', '^', '-':
		return true
	}
	return false
}

func matchLocationAssign(s string, i int, st *rewriteState) (ruleMatch, bool) {
	type branch struct{ p0 int }
	var branches []branch
	if lineStart(s, i) {
		branches = append(branches, branch{i})
	}
	if i < len(s) && !locPrevExcluded(s[i]) {
		branches = append(branches, branch{i + 1})
	}
	for _, br := range branches {
		var cands []int
		if br.p0 < len(s) && isSpaceByte(s[br.p0]) {
			cands = append(cands, br.p0+1)
		}
		cands = append(cands, br.p0)
		for _, lp := range cands {
			if !boundaryAt(s, lp) || !hasPrefixAt(s, lp, "location") {
				continue
			}
			after := lp + len("location")
			if !boundaryAt(s, after) {
				continue
			}
			q := skipSpaces(s, after)
			if q >= len(s) || s[q] != '=' {
				continue
			}
			end := skipSpaces(s, q+1)
			if end < len(s) && (isSpaceByte(s[end]) || isDigitByte(s[end]) || s[end] == '=' || s[end] == '>') {
				continue
			}
			match := s[i:end]
			if i > 0 && (s[i-1] == '.' || s[i-1] == '$') {
				return ruleMatch{end: end, repl: match}, true
			}
			return ruleMatch{end: end, repl: match + st.removeArgsIfStrict(checkLoc, i, s)}, true
		}
	}
	return ruleMatch{}, false
}

// trailingForbid builds the negFails predicate for `\s*(?![...])` rules:
// at candidate end j the lookahead fails if s[j] is whitespace, a word
// char, or in extra.
func trailingForbid(s string, extra string) func(int) bool {
	return func(j int) bool {
		if j >= len(s) {
			return false
		}
		b := s[j]
		return isSpaceByte(b) || isWordByte(b) || strings.IndexByte(extra, b) >= 0
	}
}

// r8: \breturn\s+this\b\s*(?![\s\w.$])
func matchReturnThis(s string, i int) (ruleMatch, bool) {
	if !boundaryAt(s, i) || !hasPrefixAt(s, i, "return") {
		return ruleMatch{}, false
	}
	p := skipSpaces(s, i+6)
	if p == i+6 || !hasPrefixAt(s, p, "this") || !boundaryAt(s, p+4) {
		return ruleMatch{}, false
	}
	end, ok := trailingWS(s, p+4, trailingForbid(s, ".$"))
	if !ok {
		return ruleMatch{}, false
	}
	return ruleMatch{end: end, repl: replaceAllThis(s[i:end])}, true
}

// r9: \bthis\b(?=\.(?:window|...|opener)\b) with replace_this_prop.
func matchThisProp(s string, i int) (ruleMatch, bool) {
	if !boundaryAt(s, i) || !hasPrefixAt(s, i, "this") || !boundaryAt(s, i+4) {
		return ruleMatch{}, false
	}
	if i+4 >= len(s) || s[i+4] != '.' {
		return ruleMatch{}, false
	}
	matched := false
	for _, g := range globalOverrides {
		if hasPrefixAt(s, i+5, g) && boundaryAt(s, i+5+len(g)) {
			matched = true
			break
		}
	}
	if !matched {
		return ruleMatch{}, false
	}
	// replace_this_prop: look back over whitespace in the full string.
	pos := i - 1
	wsStart := pos
	for wsStart >= 0 && isSpaceByte(s[wsStart]) {
		wsStart--
	}
	if wsStart >= 0 {
		prev := s[wsStart]
		isAdjacent := wsStart == pos
		if prev == '.' || (prev == '$' && isAdjacent) {
			return ruleMatch{end: i + 4, repl: "this"}, true
		}
	}
	if strings.Contains(s[wsStart+1:pos+1], "\n") {
		return ruleMatch{end: i + 4, repl: ";" + thisRW}, true
	}
	return ruleMatch{end: i + 4, repl: thisRW}, true
}

// r10: [=,]\s*\bthis\b\s*(?![\s\w:.$])
func matchAssignThis(s string, i int) (ruleMatch, bool) {
	if s[i] != '=' && s[i] != ',' {
		return ruleMatch{}, false
	}
	p := skipSpaces(s, i+1)
	if !boundaryAt(s, p) || !hasPrefixAt(s, p, "this") || !boundaryAt(s, p+4) {
		return ruleMatch{}, false
	}
	end, ok := trailingWS(s, p+4, trailingForbid(s, ":.$"))
	if !ok {
		return ruleMatch{}, false
	}
	return ruleMatch{end: end, repl: replaceAllThis(s[i:end])}, true
}

// r11: \}(?:\s*\))?\s*\(this\)
func matchCallThis(s string, i int) (ruleMatch, bool) {
	if s[i] != '}' {
		return ruleMatch{}, false
	}
	// Greedy optional group first.
	q := skipSpaces(s, i+1)
	if q < len(s) && s[q] == ')' {
		r := skipSpaces(s, q+1)
		if hasPrefixAt(s, r, "(this)") {
			end := r + 6
			return ruleMatch{end: end, repl: replaceAllThis(s[i:end])}, true
		}
	}
	r := skipSpaces(s, i+1)
	if hasPrefixAt(s, r, "(this)") {
		end := r + 6
		return ruleMatch{end: end, repl: replaceAllThis(s[i:end])}, true
	}
	return ruleMatch{}, false
}

// r12: [^|&][|&]{2}\s*this\b\s*(?![|\s&.$](?:[^|&]|$))
func matchAndOrThis(s string, i int) (ruleMatch, bool) {
	if s[i] == '|' || s[i] == '&' || i+2 >= len(s) {
		return ruleMatch{}, false
	}
	if !inSet(s, i+1, "|&") || !inSet(s, i+2, "|&") {
		return ruleMatch{}, false
	}
	p := skipSpaces(s, i+3)
	if !hasPrefixAt(s, p, "this") || !boundaryAt(s, p+4) {
		return ruleMatch{}, false
	}
	negFails := func(j int) bool {
		if j >= len(s) {
			return false
		}
		b := s[j]
		if !(b == '|' || b == '&' || b == '.' || b == '$' || isSpaceByte(b)) {
			return false
		}
		return j+1 >= len(s) || (s[j+1] != '|' && s[j+1] != '&')
	}
	end, ok := trailingWS(s, p+4, negFails)
	if !ok {
		return ruleMatch{}, false
	}
	return ruleMatch{end: end, repl: replaceAllThis(s[i:end])}, true
}

// r13: async\s+import\s*\(  (identity passthrough)
func matchAsyncImport(s string, i int) (ruleMatch, bool) {
	if !hasPrefixAt(s, i, "async") {
		return ruleMatch{}, false
	}
	p := skipSpaces(s, i+5)
	if p == i+5 || !hasPrefixAt(s, p, "import") {
		return ruleMatch{}, false
	}
	q := skipSpaces(s, p+6)
	if q < len(s) && s[q] == '(' {
		return ruleMatch{end: q + 1, repl: s[i : q+1]}, true
	}
	return ruleMatch{}, false
}

// importPrefix matches `[^$.]\bimport\s*\(` and returns the index of '('.
func importPrefix(s string, i int) (int, bool) {
	if s[i] == '$' || s[i] == '.' {
		return 0, false
	}
	p := i + 1
	if !boundaryAt(s, p) || !hasPrefixAt(s, p, "import") {
		return 0, false
	}
	q := skipSpaces(s, p+6)
	if q >= len(s) || s[q] != '(' {
		return 0, false
	}
	return q, true
}

// r14: [^$.]\bimport\s*\([^)]*\)\s*\{  (identity passthrough)
func matchImportBlock(s string, i int) (ruleMatch, bool) {
	q, ok := importPrefix(s, i)
	if !ok {
		return ruleMatch{}, false
	}
	p := q + 1
	for p < len(s) && s[p] != ')' {
		p++
	}
	if p >= len(s) {
		return ruleMatch{}, false
	}
	t := skipSpaces(s, p+1)
	if t < len(s) && s[t] == '{' {
		return ruleMatch{end: t + 1, repl: s[i : t+1]}, true
	}
	return ruleMatch{}, false
}

// r15: [^$.]\bimport\s*\(  (dynamic import)
func matchDynamicImport(s string, i int, isModule bool) (ruleMatch, bool) {
	q, ok := importPrefix(s, i)
	if !ok {
		return ruleMatch{}, false
	}
	end := q + 1
	repl := strings.ReplaceAll(s[i:end], "import", "____wb_rewrite_import__")
	if isModule {
		repl += "import.meta.url, "
	} else {
		repl += `"", `
	}
	return ruleMatch{end: end, repl: repl}, true
}

// ---------- module static import/export rule ----------

var (
	moduleImportRest = "(?:im|ex)port" +
		"(?:['\"" + wsChars + "]*(?:[\\w*${}" + wsChars + ",]+from" + wsClass + "*)?['\"" + wsChars + "]?['\"" + wsChars + "])" +
		"(?:.*?)['\"" + wsChars + "]"
	moduleLineRx       = regexp.MustCompile(`\A` + wsClass + `*?` + moduleImportRest)
	moduleSemiRx       = regexp.MustCompile(`\A;` + wsClass + `*?` + moduleImportRest)
	importExportHTTPRx = regexp.MustCompile(
		"((?:im|ex)port" +
			"(?:['\"" + wsChars + "]*(?:[\\w*${}" + wsChars + ",]+from" + wsClass + "*)?['\"" + wsChars + "]?['\"" + wsChars + "])" +
			")" +
			"((?:https?|[./]).*?)" +
			"(['\"" + wsChars + "])")
)

func (r *JSRewriter) rewrittenImportURL(u string) string {
	if r.urlRewriter != nil {
		u = r.urlRewriter.Rewrite(u, r.baseHref, true).RewrittenURL
	}
	if !strings.HasPrefix(u, "/") && !strings.HasPrefix(u, "./") && !strings.HasPrefix(u, "../") {
		u = "./" + u
	}
	return u
}

func (r *JSRewriter) rewriteImportText(match string, st *rewriteState) string {
	locs := importExportHTTPRx.FindAllStringSubmatchIndex(match, -1)
	if locs == nil {
		return match
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		url := match[loc[4]:loc[5]]
		if r.notify != nil && r.urlRewriter != nil {
			p, err := r.urlRewriter.GetItemPath(url, r.baseHref)
			if err != nil {
				st.err = err
				return match
			}
			r.notify(p)
		}
		b.WriteString(match[last:loc[0]])
		b.WriteString(match[loc[2]:loc[3]])
		b.WriteString(r.rewrittenImportURL(url))
		b.WriteString(match[loc[6]:loc[7]])
		last = loc[1]
	}
	b.WriteString(match[last:])
	return b.String()
}

func (r *JSRewriter) matchModuleImport(s string, i int, st *rewriteState) (ruleMatch, bool) {
	// Cheap pre-screen: after optional whitespace (and the ';' or line
	// start) an import/export keyword must follow.
	screen := func(p int) bool {
		p = skipSpaces(s, p)
		return hasPrefixAt(s, p, "import") || hasPrefixAt(s, p, "export")
	}
	try := func(rx *regexp.Regexp) (ruleMatch, bool) {
		loc := rx.FindStringIndex(s[i:])
		if loc == nil || loc[0] != 0 {
			return ruleMatch{}, false
		}
		end := i + loc[1]
		return ruleMatch{end: end, repl: r.rewriteImportText(s[i:end], st)}, true
	}
	if lineStart(s, i) && screen(i) {
		if m, ok := try(moduleLineRx); ok {
			return m, true
		}
	}
	if s[i] == ';' && screen(i+1) {
		if m, ok := try(moduleSemiRx); ok {
			return m, true
		}
	}
	return ruleMatch{}, false
}

// ---------- wrapping / top-level declarations ----------

func (r *JSRewriter) wrap(newText string) string {
	firstBuff := r.firstBuff
	lastBuff := "\n\n}"
	preScope, inScope, postScope := "", "", ""

	if parsed := parseTopLevel(newText); parsed != nil {
		type hoistName struct {
			name, kind string
			hoist      bool
		}
		var names []hoistName
		exclude := map[string]bool{}
		var letOffsets []int
		lastStart := -1
		for _, d := range parsed.declarations {
			if overrideSet[d.name] {
				exclude[d.name] = true
				continue
			}
			switch d.kind {
			case "const":
				names = append(names, hoistName{d.name, "const", true})
			case "let":
				names = append(names, hoistName{d.name, "let", false})
				if lastStart != d.start {
					letOffsets = append([]int{d.start}, letOffsets...)
					lastStart = d.start
				}
			case "class":
				names = append(names, hoistName{d.name, "let", true})
			case "function":
				names = append(names, hoistName{d.name, "var", true})
			} // "var" is intentionally not hoisted
		}
		if len(exclude) > 0 {
			var kept []string
			for _, g := range globalOverrides {
				if !exclude[g] {
					kept = append(kept, g)
				}
			}
			firstBuff = initLocalDeclaration(kept)
		}
		if parsed.hasDocumentWrite {
			lastBuff = ";document.close();" + lastBuff
		}
		data := []byte(newText)
		for _, off := range letOffsets {
			if off+3 <= len(data) {
				data = append(data[:off], data[off+3:]...)
			}
		}
		newText = string(data)

		for _, n := range names {
			if n.hoist {
				varname := "self.___WB_hoist_" + n.name
				inScope += varname + " = " + n.name + ";\n"
				postScope += n.kind + " " + n.name + " = " + varname + "; delete " + varname + ";\n"
			} else {
				preScope += "let " + n.name + ";\n"
			}
		}
		if inScope != "" {
			inScope = "\n;" + inScope
		}
		if postScope != "" {
			postScope = "\n" + postScope
		}
	}
	return preScope + firstBuff + newText + inScope + lastBuff + postScope
}

var overrideSet = func() map[string]bool {
	m := make(map[string]bool, len(globalOverrides))
	for _, g := range globalOverrides {
		m[g] = true
	}
	return m
}()

type declaration struct {
	name  string
	kind  string // const | let | var | class | function
	start int    // byte offset of the declaring statement
}

type topLevel struct {
	declarations     []declaration
	hasDocumentWrite bool
}

type lexToken struct {
	tt    jslex.TokenType
	data  string
	start int // byte offset in source
}

// lexAll tokenizes with tdewolff's lexer (which correctly skips strings,
// comments, regexps and template literals), locating each token's byte
// offset by sequential search. On any lexer error it falls back to
// fallbackLexAll: tdewolff's lexer used without its parser cannot decide
// regex-vs-division from context alone and rejects valid code such as
// `q.replace(/16$/,"48")` ("unexpected identifier after number"). The
// fallback scanner applies the usual previous-token heuristic for regex
// literals and is error-tolerant like Python's tree-sitter, so scripts
// tdewolff rejects still get their top-level declarations hoisted.
func lexAll(source string) []lexToken {
	data := []byte(source)
	lx := jslex.NewLexer(parsev2.NewInputBytes(bytes.Clone(data)))
	var toks []lexToken
	cursor := 0
	for iter := 0; iter <= len(data)+16; iter++ {
		tt, raw := lx.Next()
		if tt == jslex.ErrorToken {
			if errors.Is(lx.Err(), io.EOF) {
				break
			}
			return fallbackLexAll(source)
		}
		if len(raw) == 0 {
			return fallbackLexAll(source)
		}
		idx := bytes.Index(data[cursor:], raw)
		if idx < 0 {
			return fallbackLexAll(source)
		}
		start := cursor + idx
		toks = append(toks, lexToken{tt: tt, data: string(raw), start: start})
		cursor = start + len(raw)
	}
	return toks
}

// ---------- fallback lexer (regex-literal tolerant) ----------

func isIdentStartByte(b byte) bool {
	return b == '$' || b == '_' || ('A' <= b && b <= 'Z') || ('a' <= b && b <= 'z') || b >= 0x80
}

func isIdentContinueByte(b byte) bool {
	return isIdentStartByte(b) || ('0' <= b && b <= '9')
}

func fallbackKeywordToken(word string) jslex.TokenType {
	switch word {
	case "var":
		return jslex.VarToken
	case "const":
		return jslex.ConstToken
	case "let":
		return jslex.LetToken
	case "class":
		return jslex.ClassToken
	case "function":
		return jslex.FunctionToken
	case "async":
		return jslex.AsyncToken
	case "export":
		return jslex.ExportToken
	case "this":
		return jslex.ThisToken
	}
	return jslex.IdentifierToken
}

// regexAllowedAfter reports whether a "/" following prev starts a regex
// literal rather than division, using the standard heuristic: division
// follows a value (identifier, number, string, `)`, `]`, postfix ++/--),
// a regex follows operators, punctuation, keywords like `return`, or
// nothing. `}` is treated as a value (division), matching the common
// `({...}) / x` shape; a regex starting a statement right after a block
// is the accepted casualty of this fallback path.
func regexAllowedAfter(toks []lexToken) bool {
	if len(toks) == 0 {
		return true
	}
	prev := toks[len(toks)-1]
	switch prev.tt {
	case jslex.IdentifierToken:
		switch prev.data {
		case "return", "typeof", "case", "delete", "void", "in",
			"instanceof", "new", "throw", "do", "else", "yield", "await":
			return true
		}
		return false
	case jslex.LetToken, jslex.AsyncToken, jslex.ThisToken,
		jslex.NumericToken, jslex.DecimalToken, jslex.BinaryToken,
		jslex.OctalToken, jslex.HexadecimalToken, jslex.IntegerToken,
		jslex.StringToken, jslex.TemplateToken, jslex.TemplateEndToken,
		jslex.RegExpToken, jslex.PrivateIdentifierToken,
		jslex.CloseParenToken, jslex.CloseBracketToken, jslex.CloseBraceToken,
		jslex.IncrToken, jslex.DecrToken:
		return false
	}
	return true
}

var fallbackOps = []struct {
	op string
	tt jslex.TokenType
}{
	{"...", jslex.EllipsisToken},
	{">>>=", jslex.GtGtGtEqToken},
	{"===", jslex.EqEqEqToken}, {"!==", jslex.NotEqEqToken},
	{"**=", jslex.ExpEqToken}, {"<<=", jslex.LtLtEqToken},
	{">>=", jslex.GtGtEqToken}, {"&&=", jslex.AndEqToken},
	{"||=", jslex.OrEqToken}, {"??=", jslex.NullishEqToken},
	{"=>", jslex.ArrowToken}, {"?.", jslex.OptChainToken},
	{"**", jslex.ExpToken}, {"<<", jslex.LtLtToken}, {">>", jslex.GtGtToken},
	{">>>", jslex.GtGtGtToken}, {"&&", jslex.AndToken}, {"||", jslex.OrToken},
	{"??", jslex.NullishToken}, {"==", jslex.EqEqToken}, {"!=", jslex.NotEqToken},
	{"<=", jslex.LtEqToken}, {">=", jslex.GtEqToken},
	{"++", jslex.IncrToken}, {"--", jslex.DecrToken},
	{"+=", jslex.AddEqToken}, {"-=", jslex.SubEqToken},
	{"*=", jslex.MulEqToken}, {"/=", jslex.DivEqToken},
	{"%=", jslex.ModEqToken}, {"&=", jslex.BitAndEqToken},
	{"|=", jslex.BitOrEqToken}, {"^=", jslex.BitXorEqToken},
	{"+", jslex.AddToken}, {"-", jslex.SubToken}, {"*", jslex.MulToken},
	{"/", jslex.DivToken}, {"%", jslex.ModToken}, {"&", jslex.BitAndToken},
	{"|", jslex.BitOrToken}, {"^", jslex.BitXorToken}, {"~", jslex.BitNotToken},
	{"!", jslex.NotToken}, {"=", jslex.EqToken}, {"<", jslex.LtToken},
	{">", jslex.GtToken}, {"?", jslex.QuestionToken},
}

var fallbackPunct = map[byte]jslex.TokenType{
	'{': jslex.OpenBraceToken, '}': jslex.CloseBraceToken,
	'(': jslex.OpenParenToken, ')': jslex.CloseParenToken,
	'[': jslex.OpenBracketToken, ']': jslex.CloseBracketToken,
	';': jslex.SemicolonToken, ',': jslex.CommaToken,
	':': jslex.ColonToken, '.': jslex.DotToken,
}

// skipQuoted returns the index just past the string starting at i
// (src[i] is the quote), stopping at an unescaped newline if unterminated.
func skipQuoted(src string, i int) int {
	q := src[i]
	i++
	for i < len(src) {
		switch src[i] {
		case '\\':
			i += 2
			continue
		case q:
			return i + 1
		case '\n':
			return i
		}
		i++
	}
	return i
}

// skipTemplate returns the index just past the template literal starting
// at src[i]=='`', skipping ${...} interpolations (with nested strings,
// comments and templates) by brace counting.
func skipTemplate(src string, i int) int {
	i++
	for i < len(src) {
		switch src[i] {
		case '\\':
			i += 2
		case '`':
			return i + 1
		case '$':
			if i+1 < len(src) && src[i+1] == '{' {
				i = skipTemplateExpr(src, i+2)
			} else {
				i++
			}
		default:
			i++
		}
	}
	return i
}

func skipTemplateExpr(src string, i int) int {
	depth := 1
	for i < len(src) && depth > 0 {
		switch src[i] {
		case '{':
			depth++
			i++
		case '}':
			depth--
			i++
		case '"', '\'':
			i = skipQuoted(src, i)
		case '`':
			i = skipTemplate(src, i)
		case '/':
			if i+1 < len(src) && src[i+1] == '/' {
				i = skipLineComment(src, i)
			} else if i+1 < len(src) && src[i+1] == '*' {
				i = skipBlockComment(src, i)
			} else {
				i++
			}
		default:
			i++
		}
	}
	return i
}

func skipLineComment(src string, i int) int {
	for i < len(src) && src[i] != '\n' {
		i++
	}
	return i
}

func skipBlockComment(src string, i int) int {
	i += 2
	for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
		i++
	}
	if i+1 < len(src) {
		return i + 2
	}
	return len(src)
}

// skipRegex returns the index just past the regex literal starting at
// src[i]=='/' (caller has decided this is not division), including flags.
func skipRegex(src string, i int) int {
	i++
	inClass := false
	for i < len(src) {
		switch src[i] {
		case '\\':
			i += 2
			continue
		case '\n':
			return i
		case '[':
			inClass = true
		case ']':
			inClass = false
		case '/':
			if !inClass {
				i++
				for i < len(src) && isIdentContinueByte(src[i]) {
					i++
				}
				return i
			}
		}
		i++
	}
	return i
}

// fallbackLexAll is a tolerant hand scanner producing significant tokens
// only. It never fails: unterminated strings/templates/regexps simply run
// to the next line or EOF. Whole template literals are single tokens, so
// declarations inside ${...} are invisible (they cannot be top-level
// statements anyway).
func fallbackLexAll(src string) []lexToken {
	var toks []lexToken
	emit := func(tt jslex.TokenType, start, end int) {
		if end > start {
			toks = append(toks, lexToken{tt: tt, data: src[start:end], start: start})
		}
	}
	i := 0
	if strings.HasPrefix(src, "#!") {
		i = skipLineComment(src, 0)
	}
	for i < len(src) {
		c := src[i]
		switch {
		case isSpaceByte(c):
			i++
		case c == '/' && i+1 < len(src) && src[i+1] == '/':
			i = skipLineComment(src, i)
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			i = skipBlockComment(src, i)
		case c == '"' || c == '\'':
			end := skipQuoted(src, i)
			emit(jslex.StringToken, i, end)
			i = end
		case c == '`':
			end := skipTemplate(src, i)
			emit(jslex.TemplateToken, i, end)
			i = end
		case c == '/' && regexAllowedAfter(toks):
			end := skipRegex(src, i)
			emit(jslex.RegExpToken, i, end)
			i = end
		case c == '#' && i+1 < len(src) && isIdentStartByte(src[i+1]):
			end := i + 1
			for end < len(src) && isIdentContinueByte(src[end]) {
				end++
			}
			emit(jslex.PrivateIdentifierToken, i, end)
			i = end
		case isIdentStartByte(c) || (c == '\\' && i+1 < len(src) && src[i+1] == 'u'):
			end := i
			for end < len(src) {
				if src[end] == '\\' && end+1 < len(src) && src[end+1] == 'u' {
					end += 2
					for end < len(src) && isIdentContinueByte(src[end]) {
						end++
					}
					continue
				}
				if !isIdentContinueByte(src[end]) {
					break
				}
				end++
			}
			emit(fallbackKeywordToken(src[i:end]), i, end)
			i = end
		case isDigitByte(c) || (c == '.' && i+1 < len(src) && isDigitByte(src[i+1])):
			end := i
			for end < len(src) && (isIdentContinueByte(src[end]) || src[end] == '.') {
				end++
			}
			emit(jslex.DecimalToken, i, end)
			i = end
		default:
			if tt, isPunct := fallbackPunct[c]; isPunct {
				// `...` and `?.` are matched as operators below, before
				// single-char '.' can claim them: handled by op check first.
				if c == '.' {
					if tt, n := matchFallbackOp(src, i); n > 0 {
						emit(tt, i, i+n)
						i += n
						continue
					}
				}
				emit(tt, i, i+1)
				i++
				continue
			}
			if tt, n := matchFallbackOp(src, i); n > 0 {
				emit(tt, i, i+n)
				i += n
				continue
			}
			i++ // unknown byte: skip it rather than failing
		}
	}
	return toks
}

func matchFallbackOp(src string, i int) (jslex.TokenType, int) {
	for _, op := range fallbackOps {
		if !strings.HasPrefix(src[i:], op.op) {
			continue
		}
		if op.op == "?." && i+2 < len(src) && isDigitByte(src[i+2]) {
			continue // conditional `?` followed by `.5` fraction
		}
		return op.tt, len(op.op)
	}
	return 0, 0
}

func isSignificant(tt jslex.TokenType) bool {
	switch tt {
	case jslex.WhitespaceToken, jslex.LineTerminatorToken,
		jslex.CommentToken, jslex.CommentLineTerminatorToken:
		return false
	}
	return true
}

func isIdentNameTok(t lexToken) bool {
	return jslex.IsIdentifierName(t.tt)
}

// parseTopLevel mirrors js_ast.parse_top_level using a lightweight
// token scan instead of tree-sitter: only tokens at brace/paren/bracket
// depth 0 and at a statement start count, destructuring declarators are
// skipped; lexer errors fall back to fallbackLexAll (see lexAll).
func parseTopLevel(text string) *topLevel {
	all := lexAll(text)
	if all == nil {
		return nil
	}
	var toks []lexToken
	for _, t := range all {
		if isSignificant(t.tt) {
			toks = append(toks, t)
		}
	}
	res := &topLevel{}
	brace, paren, bracket := 0, 0, 0
	stmtStart := true
	suppress := false // declaration directly under `export`
	for idx := 0; idx < len(toks); idx++ {
		t := toks[idx]
		top := brace == 0 && paren == 0 && bracket == 0
		atStart := stmtStart
		if top && !atStart && idx > 0 && (isDeclKeyword(t) || t.data == "document" || t.tt == jslex.AsyncToken) {
			// ASI: declaration keyword / document.write after a newline
			// following a token that can end an expression starts a new
			// statement even without a semicolon.
			prev := toks[idx-1]
			gap := text[prev.start+len(prev.data) : t.start]
			if strings.Contains(gap, "\n") && prevEndsExpr(toks, idx) {
				atStart = true
			}
		}
		if top && atStart {
			// document.write(...) as a whole top-level statement
			if t.data == "document" && idx+3 < len(toks) &&
				toks[idx+1].tt == jslex.DotToken && toks[idx+2].data == "write" &&
				toks[idx+3].tt == jslex.OpenParenToken {
				res.hasDocumentWrite = true
			}
			switch {
			case t.tt == jslex.ExportToken:
				suppress = true // keep stmtStart for the following token
			case t.tt == jslex.ConstToken:
				if !suppress {
					for _, n := range declaratorNames(toks, idx) {
						res.declarations = append(res.declarations, declaration{n, "const", t.start})
					}
				}
			case t.tt == jslex.LetToken && t.data == "let":
				if !suppress {
					for _, n := range declaratorNames(toks, idx) {
						res.declarations = append(res.declarations, declaration{n, "let", t.start})
					}
				}
			case t.tt == jslex.VarToken:
				if !suppress {
					for _, n := range declaratorNames(toks, idx) {
						res.declarations = append(res.declarations, declaration{n, "var", t.start})
					}
				}
			case t.tt == jslex.ClassToken:
				if !suppress && idx+1 < len(toks) && isIdentNameTok(toks[idx+1]) {
					res.declarations = append(res.declarations, declaration{toks[idx+1].data, "class", t.start})
				}
			case t.tt == jslex.FunctionToken:
				if !suppress {
					if n := functionDeclName(toks, idx); n != "" {
						res.declarations = append(res.declarations, declaration{n, "function", t.start})
					}
				}
			case t.tt == jslex.AsyncToken && t.data == "async" &&
				idx+1 < len(toks) && toks[idx+1].tt == jslex.FunctionToken:
				if !suppress {
					if n := functionDeclName(toks, idx+1); n != "" {
						res.declarations = append(res.declarations, declaration{n, "function", t.start})
					}
				}
			}
			if t.tt == jslex.ExportToken {
				continue // stmtStart/suppress handling above; no depth change
			}
		}
		switch t.tt {
		case jslex.OpenBraceToken, jslex.TemplateStartToken:
			brace++
			stmtStart = false
		case jslex.CloseBraceToken, jslex.TemplateEndToken:
			brace--
			if brace == 0 && paren == 0 && bracket == 0 {
				stmtStart, suppress = true, false
			} else {
				stmtStart = false
			}
		case jslex.OpenParenToken:
			paren++
			stmtStart = false
		case jslex.CloseParenToken:
			paren--
			stmtStart = false
		case jslex.OpenBracketToken:
			bracket++
			stmtStart = false
		case jslex.CloseBracketToken:
			bracket--
			stmtStart = false
		case jslex.SemicolonToken:
			if top {
				stmtStart, suppress = true, false
			} else {
				stmtStart = false
			}
		default:
			if top {
				stmtStart = false
			}
		}
	}
	return res
}

func functionDeclName(toks []lexToken, fnIdx int) string {
	j := fnIdx + 1
	if j < len(toks) && toks[j].tt == jslex.MulToken { // generator
		j++
	}
	if j < len(toks) && isIdentNameTok(toks[j]) {
		return toks[j].data
	}
	return ""
}

// declaratorNames returns the plain identifier names bound by a
// let/const/var token at kwIdx. Destructuring patterns are skipped.
func declaratorNames(toks []lexToken, kwIdx int) []string {
	var names []string
	j := kwIdx + 1
	for j < len(toks) {
		t := toks[j]
		switch {
		case isIdentNameTok(t):
			names = append(names, t.data)
			j++
		case t.tt == jslex.OpenBraceToken || t.tt == jslex.OpenBracketToken:
			j = skipBalanced(toks, j)
		default:
			return names
		}
		// Skip the initializer up to a depth-0 comma or semicolon.
		brace, paren, bracket := 0, 0, 0
		next := false
		for j < len(toks) {
			tk := toks[j]
			depth0 := brace == 0 && paren == 0 && bracket == 0
			if depth0 && tk.tt == jslex.CommaToken {
				j++
				next = true
				break
			}
			if depth0 && tk.tt == jslex.SemicolonToken {
				return names
			}
			if depth0 && paren == 0 && isDeclKeyword(tk) && j > kwIdx+1 &&
				prevEndsExpr(toks, j) {
				return names // ASI boundary: a new statement keyword
			}
			switch tk.tt {
			case jslex.OpenBraceToken, jslex.TemplateStartToken:
				brace++
			case jslex.CloseBraceToken, jslex.TemplateEndToken:
				brace--
			case jslex.OpenParenToken:
				paren++
			case jslex.CloseParenToken:
				paren--
			case jslex.OpenBracketToken:
				bracket++
			case jslex.CloseBracketToken:
				bracket--
			}
			j++
		}
		if !next {
			return names
		}
	}
	return names
}

func isDeclKeyword(t lexToken) bool {
	switch t.tt {
	case jslex.ConstToken, jslex.VarToken, jslex.ClassToken, jslex.FunctionToken:
		return true
	case jslex.LetToken:
		return t.data == "let"
	}
	return false
}

// prevEndsExpr reports whether the token before j plausibly ends an
// expression (so a following declaration keyword starts a new statement
// via ASI rather than continuing an initializer).
func prevEndsExpr(toks []lexToken, j int) bool {
	if j == 0 {
		return false
	}
	p := toks[j-1]
	switch p.tt {
	case jslex.CommaToken, jslex.DotToken, jslex.EqToken, jslex.ColonToken,
		jslex.QuestionToken, jslex.OpenParenToken, jslex.OpenBracketToken,
		jslex.OpenBraceToken, jslex.TemplateStartToken, jslex.ArrowToken,
		jslex.ExpToken, jslex.AddToken, jslex.SubToken, jslex.MulToken,
		jslex.DivToken, jslex.ModToken, jslex.AndToken, jslex.OrToken,
		jslex.NullishToken:
		return false
	}
	if jslex.IsOperator(p.tt) && !jslex.IsNumeric(p.tt) {
		// Incr/Decr are postfix-able; other operators continue the expr.
		switch p.tt {
		case jslex.IncrToken, jslex.DecrToken:
			return true
		}
		return false
	}
	return true
}

func skipBalanced(toks []lexToken, j int) int {
	brace, paren, bracket := 0, 0, 0
	for j < len(toks) {
		switch toks[j].tt {
		case jslex.OpenBraceToken, jslex.TemplateStartToken:
			brace++
		case jslex.CloseBraceToken, jslex.TemplateEndToken:
			brace--
			j++
			if brace == 0 && paren == 0 && bracket == 0 {
				return j
			}
			continue
		case jslex.OpenParenToken:
			paren++
		case jslex.CloseParenToken:
			paren--
		case jslex.OpenBracketToken:
			bracket++
		case jslex.CloseBracketToken:
			bracket--
		}
		j++
		if brace == 0 && paren == 0 && bracket == 0 {
			return j
		}
	}
	return j
}
