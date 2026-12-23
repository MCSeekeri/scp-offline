package cssrewrite

import (
	"strings"
	"testing"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"
)

type rewriteCall struct {
	itemURL    string
	baseHref   *string
	rewriteAll bool
}

// fakeURLRewriter mimics the relevant parts of Python's ArticleUrlRewriter:
// the item URL is stripped, fragment-only and non-http(s) scheme URLs are
// returned unchanged, and everything else is rewritten to a "../-/"-prefixed
// document URI (or baseHref+item when a base href is supplied).
type fakeURLRewriter struct {
	calls []rewriteCall
}

func (f *fakeURLRewriter) Rewrite(itemURL string, baseHref *string, rewriteAllURL bool) types.RewriteResult {
	f.calls = append(f.calls, rewriteCall{itemURL: itemURL, baseHref: baseHref, rewriteAll: rewriteAllURL})
	v := strings.TrimSpace(itemURL)
	if v == "" || strings.HasPrefix(v, "#") || hasNonHTTPSScheme(v) {
		return types.RewriteResult{RewrittenURL: v}
	}
	if baseHref != nil {
		return types.RewriteResult{RewrittenURL: *baseHref + v}
	}
	return types.RewriteResult{RewrittenURL: "../-/" + v}
}

func hasNonHTTPSScheme(v string) bool {
	i := strings.IndexByte(v, ':')
	if i <= 0 {
		return false
	}
	for j, c := range v[:i] {
		isAlpha := ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
		isDigit := '0' <= c && c <= '9'
		if !(isAlpha || (j > 0 && (isDigit || c == '+' || c == '-' || c == '.'))) {
			return false
		}
	}
	scheme := strings.ToLower(v[:i])
	return scheme != "http" && scheme != "https"
}

func (f *fakeURLRewriter) GetItemPath(itemURL string, baseHref *string) (types.ZimPath, error) {
	return types.ZimPath("-/" + itemURL), nil
}

func (f *fakeURLRewriter) GetDocumentURI(path types.ZimPath, fragment string) string {
	if fragment != "" {
		return string(path) + "#" + fragment
	}
	return string(path)
}

func (f *fakeURLRewriter) ArticleURL() string { return "http://example.com/dir/page.html" }

func newRewriter() (*CSSRewriter, *fakeURLRewriter) {
	fake := &fakeURLRewriter{}
	return New(fake, nil), fake
}

func TestRewrite(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "unquoted url",
			in:   `a{background:url(foo.png)}`,
			want: `a{background:url(../-/foo.png)}`,
		},
		{
			name: "uppercase URL unquoted lowercased like Python URLToken",
			in:   `a{background:URL(FOO.PNG)}`,
			want: `a{background:url(../-/FOO.PNG)}`,
		},
		{
			name: "single-quoted url normalized to double quotes",
			in:   `a{background:url('foo.png')}`,
			want: `a{background:url("../-/foo.png")}`,
		},
		{
			name: "double-quoted url",
			in:   `a{background:url("foo.png")}`,
			want: `a{background:url("../-/foo.png")}`,
		},
		{
			name: "uppercase URL quoted keeps name spelling",
			in:   `a{background:URL("FOO.PNG")}`,
			want: `a{background:URL("../-/FOO.PNG")}`,
		},
		{
			name: "unquoted url with surrounding whitespace drops it",
			in:   `a{background:url( foo.png )}`,
			want: `a{background:url(../-/foo.png)}`,
		},
		{
			name: "quoted url with surrounding whitespace keeps it",
			in:   `a{background:url( "foo.png" )}`,
			want: `a{background:url( "../-/foo.png" )}`,
		},
		{
			name: "@import url() rewritten",
			in:   `@import url(foo.css);`,
			want: `@import url(../-/foo.css);`,
		},
		{
			name: `@import quoted url() rewritten`,
			in:   `@import url("foo.css");`,
			want: `@import url("../-/foo.css");`,
		},
		{
			// Python quirk: a bare-string @import goes through the
			// StringToken path, which only normalizes quotes; the URL
			// itself is NOT rewritten.
			name: "@import bare string not rewritten (Python quirk)",
			in:   `@import 'foo.css' screen;`,
			want: `@import "foo.css" screen;`,
		},
		{
			name: "@font-face src rewritten, format string untouched",
			in:   `@font-face{src:url(font.woff2) format("woff2")}`,
			want: `@font-face{src:url(../-/font.woff2) format("woff2")}`,
		},
		{
			name: "data URL unchanged",
			in:   `a{background:url(data:image/png;base64,AAA)}`,
			want: `a{background:url(data:image/png;base64,AAA)}`,
		},
		{
			name: "fragment-only URL unchanged",
			in:   `a{background:url(#icon)}`,
			want: `a{background:url(#icon)}`,
		},
		{
			name: "blob URL unchanged",
			in:   `a{background:url(blob:xyz)}`,
			want: `a{background:url(blob:xyz)}`,
		},
		{
			name: "escaped right parenthesis in unquoted url",
			in:   `a{background:url(foo\).png)}`,
			// Value is decoded to "foo).png", the fake returns
			// "../-/foo).png" and serialize_url re-escapes ')'.
			want: `a{background:url(../-/foo\).png)}`,
		},
		{
			name: "space in quoted url serialized escaped",
			in:   `a{background:url("a b.png")}`,
			want: `a{background:url("../-/a\ b.png")}`,
		},
		{
			name: "CSS escape in quoted url decoded then serialize_url escapes quote",
			in:   `a{background:url("a\22 b.png")}`,
			// \22<space> decodes to a literal '"'; serialize_url -> \".
			want: `a{background:url("../-/a\"b.png")}`,
		},
		{
			name: "single-quoted string token normalized",
			in:   `a{content:'hi'}`,
			want: `a{content:"hi"}`,
		},
		{
			name: "hex escape in string token decoded",
			in:   `a::before{content:"\41 bc"}`,
			want: `a::before{content:"Abc"}`,
		},
		{
			name: "control char in string token re-escaped with terminator space",
			in:   `a::before{content:"\01 binary"}`,
			// Decoded value is "\x01binary"; \x01 is Cc and the next
			// char ('b') is a hex digit, so a space terminates the
			// escape: "\1 binary" — as Python produces.
			want: `a::before{content:"\1 binary"}`,
		},
		{
			name: "private-use char in string token re-escaped",
			in:   `a::before{content:"\E000x"}`,
			// U+E000 is category Co -> \e000; next char 'x' is not hex
			// or whitespace, so no terminating space.
			want: `a::before{content:"\e000x"}`,
		},
		{
			name: "escaped quote inside string token",
			in:   `a{content:"a\"b"}`,
			want: `a{content:"a\"b"}`,
		},
		{
			name: "nested rule url rewritten",
			in:   `@media screen{a{background:url(nested.png)}}`,
			want: `@media screen{a{background:url(../-/nested.png)}}`,
		},
		{
			name: "unterminated string triggers whole-document fallback",
			in:   `a{content:"unterminated} b{background:url(x.png)}`,
			want: `a{content:"unterminated} b{background:url(../-/x.png)}`,
		},
		{
			name: "empty url() triggers fallback, other urls still rewritten",
			in:   "a{background:url()}\nb{background:url(x.png)}",
			want: "a{background:url()}\nb{background:url(../-/x.png)}",
		},
		{
			name: "empty quoted url triggers fallback and is left alone",
			in:   "a{background:url(\"\")}\nb{background:url(x.png)}",
			want: "a{background:url(\"\")}\nb{background:url(../-/x.png)}",
		},
		{
			name: "empty single-quoted url triggers fallback",
			in:   "a{background:url('')}\nb{background:url(x.png)}",
			want: "a{background:url('')}\nb{background:url(../-/x.png)}",
		},
		{
			name: "fallback: multiline url() does not match (dot excludes newline)",
			in:   "a{background:url()} b{background:url(\ny.png)} c{background:url(z.png)}",
			want: "a{background:url()} b{background:url(\ny.png)} c{background:url(../-/z.png)}",
		},
		{
			name: "fallback: uppercase URL( does not match (case-sensitive)",
			in:   "a{background:url()}\nb{background:URL(\"up.png\")} c{background:url(ok.png)}",
			want: "a{background:url()}\nb{background:URL(\"up.png\")} c{background:url(../-/ok.png)}",
		},
		{
			name: "fallback: closing quote must be tight against )",
			in:   "a{background:url()}\nb{background:url(\"sp.png\" )} c{background:url(ok.png)}",
			want: "a{background:url()}\nb{background:url(\"sp.png\" )} c{background:url(../-/ok.png)}",
		},
		{
			name: "fallback: escaped right parenthesis does not terminate",
			in:   "a{background:url()}\nb{background:url(a\\)b.png)}",
			// Raw (undecoded) group "a\)b.png" goes to the rewriter and
			// is re-emitted verbatim by the fallback replacement.
			want: "a{background:url()}\nb{background:url(../-/a\\)b.png)}",
		},
		{
			name: "fallback: lazy match stops at first valid )",
			in:   "a{background:url()}\nb{background:url('a)b.png')}",
			want: "a{background:url()}\nb{background:url('../-/a)b.png')}",
		},
		{
			name: "fallback: quoted url with space inside is rewritten raw",
			in:   "a{background:url()}\nb{background:url(\"a b.png\")}",
			want: "a{background:url()}\nb{background:url(\"../-/a b.png\")}",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rw, _ := newRewriter()
			got, err := rw.Rewrite([]byte(tc.in))
			if err != nil {
				t.Fatalf("Rewrite(%q) error: %v", tc.in, err)
			}
			if string(got) != tc.want {
				t.Errorf("Rewrite(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRewriteInline(t *testing.T) {
	rw, _ := newRewriter()
	in := `background-image:url(bg.png); color:red`
	want := `background-image:url(../-/bg.png); color:red`
	if got := rw.RewriteInline(in); got != want {
		t.Errorf("RewriteInline(%q)\n got: %q\nwant: %q", in, got, want)
	}
}

func TestRewriteInlineFallbackOnUnterminated(t *testing.T) {
	rw, _ := newRewriter()
	in := `background:url(x.png); content:"oops`
	want := `background:url(../-/x.png); content:"oops`
	if got := rw.RewriteInline(in); got != want {
		t.Errorf("RewriteInline(%q)\n got: %q\nwant: %q", in, got, want)
	}
}

func TestBaseHrefPassedToURLRewriter(t *testing.T) {
	fake := &fakeURLRewriter{}
	base := "../v2/"
	rw := New(fake, &base)

	got := rw.RewriteInline(`background:url(a.png)`)
	want := `background:url(../v2/a.png)`
	if got != want {
		t.Errorf("RewriteInline with base href\n got: %q\nwant: %q", got, want)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("expected 1 URL rewrite call, got %d (%+v)", len(fake.calls), fake.calls)
	}
	call := fake.calls[0]
	if call.itemURL != "a.png" {
		t.Errorf("itemURL = %q, want %q", call.itemURL, "a.png")
	}
	if call.baseHref == nil || *call.baseHref != "../v2/" {
		t.Errorf("baseHref = %v, want %q", call.baseHref, "../v2/")
	}
	if !call.rewriteAll {
		t.Error("rewriteAllURL = false, want true (Python CSS default)")
	}
}

func TestImportBareStringNotRewrittenCall(t *testing.T) {
	rw, fake := newRewriter()
	got := rw.RewriteInline(`@import 'foo.css'`)
	// Note: declaration-list lexing still returns the string token; it must
	// be quote-normalized only, and the rewriter must not see foo.css.
	if got != `@import "foo.css"` {
		t.Errorf("got %q", got)
	}
	for _, c := range fake.calls {
		if c.itemURL == "foo.css" {
			t.Error("bare-string @import target was passed to the URL rewriter (Python quirk violated)")
		}
	}
}

func TestSerializeURL(t *testing.T) {
	tests := []struct{ in, want string }{
		{"a'b", `a\'b`},
		{`a"b`, `a\"b`},
		{`a\b`, `a\\b`},
		{"a b", `a\ b`},
		{"a\tb", `a\9 b`},
		{"a\nb", `a\A b`},
		{"a\rb", `a\D b`},
		{"a\fb", `a\C b`},
		{"a(b)c", `a\(b\)c`},
		{"plain.png", "plain.png"},
	}
	for _, tc := range tests {
		if got := serializeURL(tc.in); got != tc.want {
			t.Errorf("serializeURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestEscapeStringValue(t *testing.T) {
	tests := []struct{ in, want string }{
		{`a"b`, `a\"b`},
		{`a\b`, `a\\b`},
		{"a'b", "a'b"},
		{"a\nb", `a\A b`},
		{"a\rb", `a\D b`},
		{"a\fb", `a\C b`},
		{"\x01b", `\1 b`},     // Cc, next is hex digit -> terminating space
		{"\x01g", `\1g`},      // Cc, next is not hex/whitespace
		{"\x01 ", `\1  `},     // Cc, next is whitespace -> terminating space plus the space itself
		{"\x7f", `\7f`},       // DEL is Cc
		{"\ue000x", `\e000x`}, // Co private use
		{"\t9", `\9 9`},       // tab is Cc -> \9, next '9' is hex -> space
	}
	for _, tc := range tests {
		if got := escapeStringValue(tc.in); got != tc.want {
			t.Errorf("escapeStringValue(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIsTerminatedString(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{`"abc"`, true},
		{`'abc'`, true},
		{`""`, true},
		{`'`, false},
		{`"abc`, false},
		{`"abc\"`, false}, // closing quote escaped
		{`"abc\\"`, true}, // escaped backslash, then real closing quote
		{`"abc'`, false},  // mismatched quotes
	}
	for _, tc := range tests {
		if got := isTerminatedString(tc.in); got != tc.want {
			t.Errorf("isTerminatedString(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
