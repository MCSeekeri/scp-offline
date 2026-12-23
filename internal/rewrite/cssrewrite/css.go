// Package cssrewrite ports the CSS rewriting semantics of warc2zim 2.4.0
// (zimscraperlib/rewriting/css.py, on top of tinycss2 and RxRewriter in
// rx_replacer.py) to a streaming lexer-based rewriter.
package cssrewrite

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/css"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"
)

// CSSRewriter rewrites URLs inside a stylesheet (Rewrite) or an inline
// style attribute / declaration list (RewriteInline). It implements
// [types.CSSRewriter].
type CSSRewriter struct {
	urlRewriter types.URLRewriter
	baseHref    *string
}

var _ types.CSSRewriter = (*CSSRewriter)(nil)

// New creates a CSSRewriter. baseHref, when non-nil, is passed through to
// every URL rewrite (inline CSS found under a <base href>), mirroring the
// Python CssRewriter(url_rewriter, base_href) constructor.
func New(urlRewriter types.URLRewriter, baseHref *string) *CSSRewriter {
	return &CSSRewriter{urlRewriter: urlRewriter, baseHref: baseHref}
}

// Rewrite rewrites a standalone stylesheet. On any lexing/serialization
// problem it falls back to the regex-equivalent scanner over the whole
// document, exactly like Python: the exception path never drops rules
// (remove_errors=False is the warc2zim default and the only mode ported).
func (r *CSSRewriter) Rewrite(content []byte) ([]byte, error) {
	return []byte(r.rewrite(string(content))), nil
}

// RewriteInline rewrites an inline declaration list (a style attribute).
func (r *CSSRewriter) RewriteInline(content string) string {
	return r.rewrite(content)
}

func (r *CSSRewriter) rewrite(content string) string {
	if out, ok := r.rewriteViaLexer(content); ok {
		return out
	}
	return r.fallbackRewrite(content)
}

// rewriteURL is the single URL transformation boundary. Python's
// ArticleUrlRewriter defaults to rewrite_all_url=True and CSS always uses
// that default, so we pass true.
func (r *CSSRewriter) rewriteURL(itemURL string) string {
	if r.urlRewriter == nil {
		return itemURL
	}
	return r.urlRewriter.Rewrite(itemURL, r.baseHref, true).RewrittenURL
}

// --- streaming lexer path -------------------------------------------------

const (
	urlFuncNone = iota
	urlFuncExpectArg
	urlFuncAfterArg
)

// rewriteViaLexer streams tokens from the tdewolff CSS lexer, copying
// tokens verbatim except for URLToken, a StringToken directly inside a
// url() function, and standalone StringTokens (quote normalization).
//
// The second result is false on any parse/serialization problem (bad
// string/URL token, unterminated string, empty url(), dangling url(), ...);
// the caller then discards the partial output and reprocesses the whole
// input with the fallback scanner, mirroring Python's try/except around the
// tinycss2 parse + serialize round trip.
func (r *CSSRewriter) rewriteViaLexer(content string) (string, bool) {
	lexer := css.NewLexer(parse.NewInputString(content))
	var buf bytes.Buffer
	buf.Grow(len(content) + 16)

	urlFunc := urlFuncNone
	for {
		tt, data := lexer.Next()
		if tt == css.ErrorToken {
			// End of input is the only benign source of ErrorToken; in
			// the middle of a url() function it means a dangling url(.
			if lexer.Err() != nil && urlFunc == urlFuncNone {
				if isEOF(lexer.Err()) {
					return buf.String(), true
				}
			}
			return "", false
		}

		switch tt {
		case css.BadStringToken, css.BadURLToken:
			return "", false

		case css.StringToken:
			raw := string(data)
			if !isTerminatedString(raw) {
				return "", false
			}
			decoded, ok := decodeJSONString(raw)
			if !ok {
				return "", false
			}
			if urlFunc == urlFuncExpectArg {
				if decoded == "" {
					return "", false // empty url("") -> fallback
				}
				// Python FunctionBlock url path: the string argument's
				// representation becomes '"' + serialize_url(new) + '"'.
				buf.WriteByte('"')
				buf.WriteString(serializeURL(r.rewriteURL(decoded)))
				buf.WriteByte('"')
				urlFunc = urlFuncAfterArg
			} else {
				// Python quirk: standalone StringTokens are normalized
				// to double-quoted form but their value is NOT passed
				// through the URL rewriter. In particular a bare-string
				// @import ("@import 'x.css';") is therefore left
				// pointing at x.css, exactly as in Python; only
				// @import url(x.css) gets rewritten.
				buf.WriteByte('"')
				buf.WriteString(escapeStringValue(decoded))
				buf.WriteByte('"')
			}

		case css.URLToken:
			// tdewolff folds both url(x) and url("x") into a single
			// URLToken (tinycss2 splits them into URLToken /
			// FunctionBlock-with-StringToken), so both Python shapes
			// are handled here in rewriteURLToken.
			out, ok := r.rewriteURLToken(string(data))
			if !ok {
				return "", false
			}
			buf.WriteString(out)
			urlFunc = urlFuncNone

		case css.FunctionToken:
			// Kept for tokenizations where url( arrives as a FunctionToken
			// followed by a StringToken (the Python FunctionBlock shape):
			// rewrite that inner string. Function names are matched
			// case-insensitively, like tinycss2's lower_name.
			name := strings.TrimSuffix(string(data), "(")
			if strings.EqualFold(decodeEscapes(name), "url") {
				urlFunc = urlFuncExpectArg
			} else {
				urlFunc = urlFuncNone
			}
			buf.Write(data)

		case css.RightParenthesisToken:
			if urlFunc == urlFuncExpectArg {
				return "", false // url() with no argument -> fallback
			}
			buf.Write(data)
			urlFunc = urlFuncNone

		default:
			if urlFunc != urlFuncNone &&
				tt != css.WhitespaceToken && tt != css.CommentToken {
				// Something unexpected inside url(...): only
				// whitespace/comments may surround the string
				// argument. Mirror Python bailing out to fallback.
				return "", false
			}
			buf.Write(data)
		}
	}
}

func isEOF(err error) bool {
	// parse.Input surfaces io.EOF at end of input.
	return errors.Is(err, io.EOF)
}

// rewriteURLToken rewrites one tdewolff URLToken (raw text including the
// url(...) wrapper).
//
//   - Unquoted form: Python URLToken path — output is
//     "url(" + serialize_url(rewritten) + ")" (lowercase, inner whitespace
//     dropped), value passed through CSS unescaping first.
//   - Quoted form: Python FunctionBlock url path — output keeps the
//     original function name spelling plus any whitespace inside the
//     parentheses, with the string replaced by
//     '"' + serialize_url(rewritten) + '"'.
//
// An empty URL (url(), url("") , url(  )) is a failure so the whole
// document falls back, matching the port's contract for empty urls.
func (r *CSSRewriter) rewriteURLToken(raw string) (string, bool) {
	open := strings.IndexByte(raw, '(')
	if open < 0 || !strings.HasSuffix(raw, ")") {
		return "", false
	}
	prefix := raw[:open+1]
	inner := raw[open+1 : len(raw)-1]
	trimmed := trimCSSWhitespace(inner)
	if trimmed == "" {
		return "", false
	}

	if trimmed[0] == '"' || trimmed[0] == '\'' {
		if !isTerminatedString(trimmed) {
			return "", false
		}
		decoded, ok := decodeJSONString(trimmed)
		if !ok || decoded == "" {
			return "", false
		}
		leadLen := len(inner) - len(strings.TrimLeft(inner, " \t\n\r\f"))
		trailLen := len(inner) - len(strings.TrimRight(inner, " \t\n\r\f"))
		var b strings.Builder
		b.Grow(len(prefix) + leadLen + trailLen + 2)
		b.WriteString(prefix)
		b.WriteString(inner[:leadLen])
		b.WriteByte('"')
		b.WriteString(serializeURL(r.rewriteURL(decoded)))
		b.WriteByte('"')
		b.WriteString(inner[len(inner)-trailLen:])
		b.WriteByte(')')
		return b.String(), true
	}

	decoded := decodeEscapes(trimmed)
	if decoded == "" {
		return "", false
	}
	return "url(" + serializeURL(r.rewriteURL(decoded)) + ")", true
}

// --- fallback scanner -----------------------------------------------------

// fallbackRewrite is a hand-written scanner reproducing Python's fallback
// rule (FallbackRegexCssRewriter via RxRewriter, compiled with re.M only):
//
//	url\((?P<quote>['"])?(?P<url>.+?)(?P=quote)(?<!\\)\)
//
// RE2 has no backreferences or lookbehind, hence the manual scan. The
// replicated semantics are:
//
//   - case-sensitive: only lowercase "url(" matches (URL( does not);
//   - "." does not cross "\n";
//   - lazy .+?: the URL ends at the first position satisfying the tail,
//     and must contain at least one character (so url() / url("") never
//     match);
//   - the closing quote, when present, must sit immediately before ')'
//     (url("a" ) does not match);
//   - the ')' must not be preceded by a backslash (an escaped "\)" is part
//     of the URL, not the terminator).
//
// The replacement is "url(" + quote + url_rewriter(url) + quote + ")",
// where url is the raw matched text (no CSS unescaping, no serialize_url).
func (r *CSSRewriter) fallbackRewrite(content string) string {
	data := []byte(content)
	var buf bytes.Buffer
	buf.Grow(len(data) + 16)

	copied := 0 // data[:copied] already emitted
	pos := 0    // search resumes here
	for pos < len(data) {
		idx := bytes.Index(data[pos:], []byte("url("))
		if idx < 0 {
			break
		}
		idx += pos
		end, rawURL, quote, ok := matchFallbackURL(data, idx)
		if !ok {
			pos = idx + 1
			continue
		}
		buf.Write(data[copied:idx])
		buf.WriteString("url(")
		if quote != 0 {
			buf.WriteByte(quote)
		}
		buf.WriteString(r.rewriteURL(rawURL))
		if quote != 0 {
			buf.WriteByte(quote)
		}
		buf.WriteByte(')')
		copied = end
		pos = end
	}
	buf.Write(data[copied:])
	return buf.String()
}

// matchFallbackURL attempts the fallback pattern anchored at data[idx:],
// where data[idx:] starts with "url(". It returns the match end (index
// just past ')'), the raw URL group, and the quote byte (0 when unquoted).
func matchFallbackURL(data []byte, idx int) (end int, rawURL string, quote byte, ok bool) {
	start := idx + len("url(")
	if start >= len(data) {
		return 0, "", 0, false
	}
	urlStart := start
	if data[start] == '\'' || data[start] == '"' {
		quote = data[start]
		urlStart = start + 1
	}
	// "." does not cross '\n': nothing at or past the next newline can be
	// part of this match.
	limit := len(data)
	if nl := bytes.IndexByte(data[urlStart:], '\n'); nl >= 0 {
		limit = urlStart + nl
	}
	if quote != 0 {
		// Lazy .+? followed by the same quote immediately before ')':
		// first quote at position >= urlStart+1 whose next byte is ')'.
		for e := urlStart + 1; e < limit; e++ {
			if data[e] == quote && e+1 < len(data) && data[e+1] == ')' {
				return e + 2, string(data[urlStart:e]), quote, true
			}
		}
		return 0, "", 0, false
	}
	// Unquoted: lazy .+? up to the first ')' not preceded by '\'.
	for e := urlStart + 1; e < limit; e++ {
		if data[e] == ')' && data[e-1] != '\\' {
			return e + 1, string(data[urlStart:e]), 0, true
		}
	}
	return 0, "", 0, false
}

// --- CSS string / URL serialization (port of tinycss2 + css.py helpers) ---

// serializeURL ports tinycss2.serializer.serialize_url exactly:
//
//	' -> \'   " -> \"   \ -> \\   space -> \<space>
//	tab -> \9<space>   \n -> \A<space>   \r -> \D<space>   \f -> \C<space>
//	( -> \(   ) -> \)
func serializeURL(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for _, c := range value {
		switch c {
		case '\'':
			b.WriteString(`\'`)
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case ' ':
			b.WriteString(`\ `)
		case '\t':
			b.WriteString(`\9 `)
		case '\n':
			b.WriteString(`\A `)
		case '\r':
			b.WriteString(`\D `)
		case '\f':
			b.WriteString(`\C `)
		case '(':
			b.WriteString(`\(`)
		case ')':
			b.WriteString(`\)`)
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

var (
	categoryCc = unicode.Categories["Cc"]
	categoryCo = unicode.Categories["Co"]
	categoryCs = unicode.Categories["Cs"]
	categoryCn = unicode.Categories["Cn"]
)

func isHexDigit(c rune) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

func isCSSWhitespaceByte(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\f':
		return true
	}
	return false
}

func trimCSSWhitespace(s string) string {
	return strings.Trim(s, " \t\n\r\f")
}

// escapeStringValue ports css.py _escape_string_value, applied to the
// already-decoded string value:
//
//	" -> \"   \ -> \\   \n -> \A<space>   \r -> \D<space>   \f -> \C<space>
//	runes in Unicode categories Cc, Co, Cs, Cn ->\<lowercase hex>, plus a
//	  terminating space when the next character is a hex digit or CSS
//	  whitespace (so the escape cannot swallow it on re-read).
//
// Everything else (including ') is passed through unchanged.
func escapeStringValue(value string) string {
	runes := []rune(value)
	var b strings.Builder
	b.Grow(len(value))
	for i, c := range runes {
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\A `)
		case '\r':
			b.WriteString(`\D `)
		case '\f':
			b.WriteString(`\C `)
		default:
			if unicode.In(c, categoryCc, categoryCo, categoryCs, categoryCn) {
				fmt.Fprintf(&b, `\%x`, c)
				if i+1 < len(runes) {
					nxt := runes[i+1]
					if isHexDigit(nxt) || nxt == ' ' || nxt == '\t' || nxt == '\n' || nxt == '\r' || nxt == '\f' {
						b.WriteByte(' ')
					}
				}
			} else {
				b.WriteRune(c)
			}
		}
	}
	return b.String()
}

// isTerminatedString ports css.py _is_terminated_string: the representation
// has length > 1, ends with the same quote it starts with, and that closing
// quote is not escaped (even number of trailing backslashes before it).
func isTerminatedString(representation string) bool {
	if len(representation) <= 1 || representation[len(representation)-1] != representation[0] {
		return false
	}
	numBackslashes := 0
	for i := len(representation) - 2; i >= 0 && representation[i] == '\\'; i-- {
		numBackslashes++
	}
	return numBackslashes%2 == 0
}

// decodeJSONString decodes a quoted CSS string token (raw includes the
// surrounding quotes) to its value: CSS escapes are resolved.
func decodeJSONString(raw string) (string, bool) {
	if len(raw) < 2 || (raw[0] != '"' && raw[0] != '\'') || raw[len(raw)-1] != raw[0] {
		return "", false
	}
	return decodeEscapes(raw[1 : len(raw)-1]), true
}

// decodeEscapes resolves CSS backslash escapes in s:
//
//   - \<newline> is a line continuation and disappears;
//   - \HHHHHH (1-6 hex digits, optionally terminated by one whitespace
//     character — CRLF counts as one) becomes that code point, with NUL,
//     surrogates and values above U+10FFFF replaced by U+FFFD;
//   - \<anything else> is that character itself (so \) is ')', \\ is '\',
//     and a trailing lone backslash becomes U+FFFD).
func decodeEscapes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		if s[i] != '\\' {
			r, size := utf8.DecodeRuneInString(s[i:])
			b.WriteRune(r)
			i += size
			continue
		}
		i++
		if i >= len(s) {
			b.WriteRune(utf8.RuneError)
			break
		}
		switch s[i] {
		case '\n', '\f':
			i++
		case '\r':
			i++
			if i < len(s) && s[i] == '\n' {
				i++
			}
		default:
			if isHexByte(s[i]) {
				val := 0
				for n := 0; n < 6 && i < len(s) && isHexByte(s[i]); n++ {
					val = val*16 + hexValue(s[i])
					i++
				}
				if i < len(s) && isCSSWhitespaceByte(s[i]) {
					if s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n' {
						i += 2
					} else {
						i++
					}
				}
				if val == 0 || val > 0x10FFFF || (val >= 0xD800 && val <= 0xDFFF) {
					val = utf8.RuneError
				}
				b.WriteRune(rune(val))
			} else {
				r, size := utf8.DecodeRuneInString(s[i:])
				b.WriteRune(r)
				i += size
			}
		}
	}
	return b.String()
}

func isHexByte(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

func hexValue(c byte) int {
	switch {
	case '0' <= c && c <= '9':
		return int(c - '0')
	case 'a' <= c && c <= 'f':
		return int(c-'a') + 10
	default:
		return int(c-'A') + 10
	}
}
