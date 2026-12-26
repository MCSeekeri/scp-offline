package htmlrewrite

// Tests port the observable behaviour of zimscraperlib's HtmlRewriter
// (probed with fake CSS/JS/URL rewriters in Python).
//
// Known deviations from byte-for-byte Python parity:
//
//   - extract_base_href uses BeautifulSoup/lxml tree construction; the
//     pre-scan here approximates it with head-open/head-closed tracking.
//     Exotic cases (formatting elements, framesets, adoption-agency
//     effects inside <head>) may therefore differ.
//   - Named-entity decoding in attribute values is approximated with
//     the stdlib html.UnescapeString plus code-point-count heuristics
//     (see exactNamedEntity) instead of Python's html5 entity table;
//     rare ambiguous references may differ.
//   - Python's rule dispatch iterates a set, so overlapping rules (only
//     reachable via duplicate attributes such as two http-equiv
//     attributes) can apply in any order; here the order is fixed.
//   - Python's JsRewriter.rewrite(value) for on* attributes
//     auto-detects module/strict mode; the Go JSRewriter interface only
//     takes an explicit isModule, so on* attributes pass false.
//   - srcset attributes are parsed with the HTML srcset algorithm
//     (URLs may contain commas, tabs separate descriptors, empty
//     fragments are dropped) instead of Python's split(",") /
//     split(" ", maxsplit=1); descriptor tokens are preserved but
//     whitespace between tokens is normalised.

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"
)

func baseStr(b *string) string {
	if b == nil {
		return "NIL"
	}
	return *b
}

type fakeURL struct {
	identity bool
	errGet   bool
}

func (f *fakeURL) Rewrite(itemURL string, baseHref *string, rewriteAllURL bool) types.RewriteResult {
	u := itemURL
	if !f.identity {
		u = fmt.Sprintf("[%s|all=%v|base=%s]", itemURL, rewriteAllURL, baseStr(baseHref))
	}
	return types.RewriteResult{AbsoluteURL: itemURL, RewrittenURL: u}
}

func (f *fakeURL) GetItemPath(itemURL string, baseHref *string) (types.ZimPath, error) {
	if f.errGet {
		return "", errors.New("boom")
	}
	return types.ZimPath("ZP:" + itemURL + "@" + baseStr(baseHref)), nil
}

func (f *fakeURL) GetDocumentURI(path types.ZimPath, fragment string) string {
	return string(path) + fragment
}

func (f *fakeURL) ArticleURL() string { return "https://example.com/a/b" }

type fakeCSS struct{ err bool }

func (f *fakeCSS) Rewrite(content []byte) ([]byte, error) {
	if f.err {
		return nil, errors.New("css boom")
	}
	return []byte("CSS[" + string(content) + "]"), nil
}

func (f *fakeCSS) RewriteInline(content string) string { return "CSSI[" + content + "]" }

type fakeJS struct{ err bool }

func (f *fakeJS) Rewrite(content []byte, isModule bool) ([]byte, error) {
	if f.err {
		return nil, errors.New("js boom")
	}
	return []byte(fmt.Sprintf("JS[%s|mod=%v]", content, isModule)), nil
}

type harness struct {
	rewriter *HTMLRewriter
	notes    []types.ZimPath
	cssBase  *string
	jsBase   *string
	url      *fakeURL
}

func newHarness(preHead, postHead string) *harness {
	h := &harness{url: &fakeURL{}}
	css := &fakeCSS{}
	js := &fakeJS{}
	h.rewriter = New(h.url,
		func(baseHref *string) types.CSSRewriter {
			h.cssBase = baseHref
			return css
		},
		func(baseHref *string) types.JSRewriter {
			h.jsBase = baseHref
			return js
		},
		preHead, postHead,
		func(zp types.ZimPath) { h.notes = append(h.notes, zp) },
	)
	return h
}

func (h *harness) run(t *testing.T, input string) (string, string) {
	t.Helper()
	title, out, err := h.rewriter.Rewrite([]byte(input))
	if err != nil {
		t.Fatalf("Rewrite(%q): %v", input, err)
	}
	return title, string(out)
}

type rewriteCase struct {
	name      string
	input     string
	wantTitle string
	wantOut   string
	preHead   string
	postHead  string
	identity  bool
}

func TestRewriteTable(t *testing.T) {
	cases := []rewriteCase{
		{
			name:      "basic document, head injection, a vs img",
			input:     `<HTML><HEAD><TITLE> Hi &amp; Bye </TITLE></HEAD><BODY><A HREF="x">y</A><IMG SRC="i.png"></BODY></HTML>`,
			preHead:   "PRE",
			postHead:  "POST",
			wantTitle: "Hi",
			wantOut:   `<html><head>PRE<title> Hi &amp; Bye </title>POST</head><body><a href="[x|all=false|base=NIL]" __wb_orig_href="x">y</a><img src="[i.png|all=true|base=NIL]" __wb_orig_src="i.png"></body></html>`,
		},
		{
			name:      "title truncated at first entity",
			input:     `<title>A &amp; B</title>`,
			wantTitle: "A",
			wantOut:   `<title>A &amp; B</title>`,
		},
		{
			name:      "title keeps stray less-than (RCDATA)",
			input:     `<title>A < B</title>`,
			wantTitle: "A < B",
			wantOut:   `<title>A < B</title>`,
		},
		{
			name:      "title content is RCDATA: tags are data",
			input:     `<title>A<b>B</b>C</title>`,
			wantTitle: "A<b>B</b>C",
			wantOut:   `<title>A<b>B</b>C</title>`,
		},
		{
			name:      "whitespace-only first title still wins",
			input:     `<title>  </title><title>Second</title>`,
			wantTitle: "",
			wantOut:   `<title>  </title><title>Second</title>`,
		},
		{
			name:    "base with other attrs kept, href used",
			input:   `<head><base href="/b/" target="_blank"></head><a href="x">`,
			wantOut: `<head><base target="_blank"></head><a href="[x|all=false|base=/b/]" __wb_orig_href="x">`,
		},
		{
			name:    "base with only href dropped",
			input:   `<head><base href="/b/"></head>`,
			wantOut: `<head></head>`,
		},
		{
			name:    "base startend with attrs has no space before close",
			input:   `<head><base href="/b/" target="_blank"/></head>`,
			wantOut: `<head><base target="_blank"/></head>`,
		},
		{
			name:    "base without href kept as-is",
			input:   `<head><base target="_blank"></head>`,
			wantOut: `<head><base target="_blank"></head>`,
		},
		{
			name:    "base bare href kept, prescan yields empty string",
			input:   `<head><base href></head><a href="x">`,
			wantOut: `<head><base href></head><a href="[x|all=false|base=]" __wb_orig_href="x">`,
		},
		{
			name:    "base empty href dropped, prescan yields empty string",
			input:   `<head><base href=""></head><a href="x">`,
			wantOut: `<head></head><a href="[x|all=false|base=]" __wb_orig_href="x">`,
		},
		{
			name:    "duplicate base href attrs all dropped, first wins prescan",
			input:   `<head><base href="/b/" href="/c/"></head><a href="x">`,
			wantOut: `<head></head><a href="[x|all=false|base=/b/]" __wb_orig_href="x">`,
		},
		{
			name:    "implied head: leading base used",
			input:   `<base href="/b/"><a href="x">`,
			wantOut: `<a href="[x|all=false|base=/b/]" __wb_orig_href="x">`,
		},
		{
			name:    "base without href skipped by prescan",
			input:   `<head><base target="_blank"><base href="/b/"><a href="x">`,
			wantOut: `<head><base target="_blank"><a href="[x|all=false|base=/b/]" __wb_orig_href="x">`,
		},
		{
			name:    "base after head close not used but tag still dropped",
			input:   `<head></head><base href="/b/"><a href="x">`,
			wantOut: `<head></head><a href="[x|all=false|base=NIL]" __wb_orig_href="x">`,
		},
		{
			name:    "base in body div not used",
			input:   `<div><base href="/b/"></div><a href="x">`,
			wantOut: `<div></div><a href="[x|all=false|base=NIL]" __wb_orig_href="x">`,
		},
		{
			name:    "text before base closes implied head",
			input:   `text<base href="/b/"><a href="x">`,
			wantOut: `text<a href="[x|all=false|base=NIL]" __wb_orig_href="x">`,
		},
		{
			name:    "text in head before base closes head",
			input:   `<head>hello<base href="/b/"></head><a href="x">`,
			wantOut: `<head>hello</head><a href="[x|all=false|base=NIL]" __wb_orig_href="x">`,
		},
		{
			name:    "base in head noscript used",
			input:   `<head><noscript><base href="/b/"></noscript></head><a href="x">`,
			wantOut: `<head><noscript></noscript></head><a href="[x|all=false|base=/b/]" __wb_orig_href="x">`,
		},
		{
			name:    "base in head template used",
			input:   `<head><template><base href="/b/"></template></head><a href="x">`,
			wantOut: `<head><template></template></head><a href="[x|all=false|base=/b/]" __wb_orig_href="x">`,
		},
		{
			name:    "base after script in head applies to the script too",
			input:   `<head><script src="s.js"></script><base href="/b/"><a href="x">`,
			wantOut: `<head><script src="[s.js|all=true|base=/b/]" __wb_orig_src="s.js"></script><a href="[x|all=false|base=/b/]" __wb_orig_href="x">`,
		},
		{
			name:    "integrity dropped on script and link",
			input:   `<script integrity="x" src="m.js"></script><link integrity="y" href="s.css">`,
			wantOut: `<script src="[m.js|all=true|base=NIL]" __wb_orig_src="m.js"></script><link href="[s.css|all=true|base=NIL]" __wb_orig_href="s.css">`,
		},
		{
			name:    "sole dropped attribute leaves trailing space",
			input:   `<script integrity="only"></script>`,
			wantOut: `<script ></script>`,
		},
		{
			name:    "inline js contexts",
			input:   `<script type="application/json">{"a":1}</script><script type="weird">var x</script><script>var y</script><script type="module">var z</script><script type="text/javascript">var w</script>`,
			wantOut: `<script type="application/json">{"a":1}</script><script type="weird">var x</script><script>JS[var y|mod=false]</script><script type="module">JS[var z|mod=true]</script><script type="text/javascript">JS[var w|mod=false]</script>`,
		},
		{
			name:    "whitespace-only script and style data untouched",
			input:   `<script>   </script><style>  </style>`,
			wantOut: `<script>   </script><style>  </style>`,
		},
		{
			name:    "inline style element goes through CSS rewriter",
			input:   `<style>a{b:url(x)}</style>`,
			wantOut: `<style>CSS[a{b:url(x)}]</style>`,
		},
		{
			name:    "on attributes and style attribute",
			input:   `<p onclick="go()" on-x="keep" style="color:red" data-x="1">t</p>`,
			wantOut: `<p onclick="JS[go()|mod=false]" on-x="keep" style="CSSI[color:red]" data-x="1">t</p>`,
		},
		{
			name:    "empty or bare on attribute untouched",
			input:   `<p onclick="" onmouseover>x</p>`,
			wantOut: `<p onclick="" onmouseover>x</p>`,
		},
		{
			name:    "meta charset and content-type",
			input:   `<meta charset="iso-8859-1"><meta http-equiv="Content-Type" content="text/html; charset=latin1">`,
			wantOut: `<meta charset="UTF-8"><meta http-equiv="Content-Type" content="text/html; charset=UTF-8">`,
		},
		{
			name:    "meta refresh rewritten",
			input:   `<meta http-equiv="refresh" content="5; url=http://x/">`,
			wantOut: `<meta http-equiv="refresh" content="5;url=[http://x/|all=true|base=NIL]">`,
		},
		{
			name:    "meta refresh is case sensitive (URL= and REFRESH)",
			input:   `<meta http-equiv="refresh" content="0;URL=http://x/"><meta http-equiv="REFRESH" content="5; url=http://x/">`,
			wantOut: `<meta http-equiv="refresh" content="0;URL=http://x/"><meta http-equiv="REFRESH" content="5; url=http://x/">`,
		},
		{
			name:    "meta refresh spacing trimmed, empty url still rewritten",
			input:   `<meta http-equiv="refresh" content=" 10 ;  url = http://x/y  "><meta http-equiv="refresh" content="5;url=">`,
			wantOut: `<meta http-equiv="refresh" content="10;url=[http://x/y|all=true|base=NIL]"><meta http-equiv="refresh" content="5;url=[|all=true|base=NIL]">`,
		},
		{
			name:    "href src poster: a is conditional, others rewrite all",
			input:   `<a href="x">a</a><img src="i.png"><video poster="p.jpg" src="v.mp4"></video>`,
			wantOut: `<a href="[x|all=false|base=NIL]" __wb_orig_href="x">a</a><img src="[i.png|all=true|base=NIL]" __wb_orig_src="i.png"><video poster="[p.jpg|all=true|base=NIL]" src="[v.mp4|all=true|base=NIL]" __wb_orig_src="v.mp4"></video>`,
		},
		{
			name:    "data and empty href untouched, no wb_orig",
			input:   `<a href="data:text/plain,x">d</a><a href="">e</a>`,
			wantOut: `<a href="data:text/plain,x">d</a><a href="">e</a>`,
		},
		{
			name:    "duplicate attributes preserved in order",
			input:   `<div a="1" a="2" HREF="x" href="y"></div>`,
			wantOut: `<div a="1" a="2" href="[x|all=true|base=NIL]" href="[y|all=true|base=NIL]" __wb_orig_href="x"></div>`,
		},
		{
			name:    "srcset descriptors and empty fragments dropped",
			input:   `<img srcset="a.jpg 1x, b.jpg 2x,,c.jpg">`,
			wantOut: `<img srcset="[a.jpg|all=true|base=NIL] 1x, [b.jpg|all=true|base=NIL] 2x, [c.jpg|all=true|base=NIL]">`,
		},
		{
			name:    "wb_orig order is src then href",
			input:   `<x href="h" src="s"></x>`,
			wantOut: `<x href="[h|all=true|base=NIL]" src="[s|all=true|base=NIL]" __wb_orig_src="s" __wb_orig_href="h"></x>`,
		},
		{
			name:    "wb_orig not duplicated when already present",
			input:   `<a href="x" __wb_orig_href="orig">y</a>`,
			wantOut: `<a href="[x|all=false|base=NIL]" __wb_orig_href="orig">y</a>`,
		},
		{
			name:    "bare existing wb_orig does not block appending",
			input:   `<a href="x" __wb_orig_href>y</a>`,
			wantOut: `<a href="[x|all=false|base=NIL]" __wb_orig_href __wb_orig_href="x">y</a>`,
		},
		{
			name:    "empty existing wb_orig blocks appending",
			input:   `<a href="x" __wb_orig_href="">y</a>`,
			wantOut: `<a href="[x|all=false|base=NIL]" __wb_orig_href="">y</a>`,
		},
		{
			name:    "xlink:href is not rewritten and gets no wb_orig",
			input:   `<svg><use xlink:href="icon.svg"></use></svg>`,
			wantOut: `<svg><use xlink:href="icon.svg"></use></svg>`,
		},
		{
			name:     "unchanged rewrite records no wb_orig",
			input:    `<a href="x">y</a>`,
			wantOut:  `<a href="x">y</a>`,
			identity: true,
		},
		{
			name:    "format_attr escapes quote angle and ampersand",
			input:   `<p title='single "quotes" & <angle>'>x</p>`,
			wantOut: `<p title="single &quot;quotes&quot; &amp; &lt;angle&gt;">x</p>`,
		},
		{
			name:    "format_attr escapes apostrophe as numeric ref",
			input:   `<p title="it's">x</p>`,
			wantOut: `<p title="it&#x27;s">x</p>`,
		},
		{
			name:    "attribute entity decoding: amp decoded, copy= kept, bare copy decoded",
			input:   `<p title="a &amp; b &copy=1 &copy x">t</p>`,
			wantOut: `<p title="a &amp; b &amp;copy=1 © x">t</p>`,
		},
		{
			name:    "attribute entity decoding edge cases",
			input:   `<p title="&notit; &ampx &fjlig; &#x1f &#0; &#xD800; &#128;">x</p>`,
			wantOut: `<p title="&amp;notit; &amp;ampx fj  � � €">x</p>`,
		},
		{
			name:    "attribute numeric refs without semicolon",
			input:   `<p title="&#65 &#x41 &#65a;">x</p>`,
			wantOut: `<p title="A A Aa;">x</p>`,
		},
		{
			name:    "valueless vs empty attributes",
			input:   `<div disabled empty="" novalue=>x</div><input checked><input checked="">`,
			wantOut: `<div disabled empty="" novalue="">x</div><input checked><input checked="">`,
		},
		{
			name:     "multiple heads each get injections",
			input:    `<head></head><head>second</head>`,
			preHead:  "PRE",
			postHead: "POST",
			wantOut:  `<head>PREPOST</head><head>PREsecondPOST</head>`,
		},
		{
			name:    "self-closing head gets pre injection only",
			input:   `<head/>after`,
			preHead: "PRE",
			wantOut: `<head />PREafter`,
		},
		{
			name:     "no head: no injection",
			input:    `no head at all`,
			preHead:  "PRE",
			postHead: "POST",
			wantOut:  `no head at all`,
		},
		{
			name:     "head start attrs and spaced end tag",
			input:    `<head lang="en"></head >`,
			preHead:  "PRE",
			postHead: "POST",
			wantOut:  `<head lang="en">PREPOST</head>`,
		},
		{
			name:    "comments doctype pi cdata and entities preserved",
			input:   `<!-- hi --><!DOCTYPE html><?pi data?><![CDATA[foo]]><p>&amp &copy &#65; &#x41; &notit;</p>`,
			wantOut: `<!-- hi --><!DOCTYPE html><?pi data?><!CDATA[foo><p>&amp; &copy; &#65; &#x41; &notit;</p>`,
		},
		{
			name:    "charref without valid trailing char swallows rest of document",
			input:   `<p>&#65a <b>bold</b></p>`,
			wantOut: `<p>&#65a <b>bold</b></p>;`,
		},
		{
			name:    "invalid entity-like text preserved",
			input:   `<p>&fakeentity; &amp x &123; &; &#xZZ; &#;</p>`,
			wantOut: `<p>&fakeentity; &amp; x &123; &; &#xZZ; &#;</p>`,
		},
		{
			name:    "abruptly closed comments",
			input:   `<!-->x<!--->y<!-- z --!>w`,
			wantOut: `<!---->x<!---->y<!-- z -->w`,
		},
		{
			name:    "bogus end tags",
			input:   `<p>a</>b</p><p>c</ p>d</p>`,
			wantOut: `<p>ab</p><p>c<!-- p-->d</p>`,
		},
		{
			name:    "unclosed CDATA at EOF",
			input:   `<![CDATA[unclosed`,
			wantOut: `<!CDATA[unclosed>`,
		},
		{
			name:    "incomplete start tag at EOF dropped",
			input:   `<div`,
			wantOut: ``,
		},
		{
			name:    "unclosed element at EOF kept",
			input:   `<p>text`,
			wantOut: `<p>text`,
		},
		{
			name:    "textarea and xmp contents are raw",
			input:   `<textarea><b>not tags</b></textarea><xmp><p>raw</p></xmp>`,
			wantOut: `<textarea><b>not tags</b></textarea><xmp><p>raw</p></xmp>`,
		},
		{
			name:    "script content is raw until matching close",
			input:   `<script>if(a<b){}</script><script>a</scriptx>b</script>`,
			wantOut: `<script>JS[if(a<b){}|mod=false]</script><script>JS[a</scriptx>b|mod=false]</script>`,
		},
		{
			name:    "plaintext swallows the rest",
			input:   `<plaintext><p>x</p>`,
			wantOut: `<plaintext><p>x</p>`,
		},
		{
			name:    "void elements and startend output",
			input:   `<br><br/><hr /><p/>text<span/>more`,
			wantOut: `<br><br /><hr /><p />text<span />more`,
		},
		{
			name:    "bare attribute value swallows trailing slash",
			input:   `<img src=x/><div a="b"/>text`,
			wantOut: `<img src="[x/|all=true|base=NIL]" __wb_orig_src="x/"><div a="b" />text`,
		},
		{
			name:    "tag and attribute names lowercased, values untouched",
			input:   `<DIV CLASS=Box>X</DIV>`,
			wantOut: `<div class="Box">X</div>`,
		},
		{
			name:    "attribute spacing normalized",
			input:   "<p \n\tclass =\n \"spaced\" >x</p>",
			wantOut: `<p class="spaced">x</p>`,
		},
		{
			name:    "quoted greater-than inside attribute",
			input:   `<div title="a>b">x</div>`,
			wantOut: `<div title="a&gt;b">x</div>`,
		},
		{
			name:    "script type matching is case sensitive",
			input:   `<script type="MODULE">var c</script>`,
			wantOut: `<script type="MODULE">var c</script>`,
		},
		{
			name:    "entity without semicolon before end tag gains one",
			input:   `<p>&amp</p>tail`,
			wantOut: `<p>&amp;</p>tail`,
		},
		{
			name:    "meta refresh url may contain semicolons",
			input:   `<meta http-equiv="refresh" content="5; url=http://x/;foo=bar">`,
			wantOut: `<meta http-equiv="refresh" content="5;url=[http://x/;foo=bar|all=true|base=NIL]">`,
		},
		{
			name:     "end head tag with quoted greater-than still injects post head",
			input:    `</head foo="a>b">x`,
			postHead: "POST",
			wantOut:  `POST</head>x`,
		},
		{
			name:    "unquoted attribute value and custom element name",
			input:   `<x-custom DATA-X="Y"></x-custom><input value=unquoted>`,
			wantOut: `<x-custom data-x="Y"></x-custom><input value="unquoted">`,
		},
		{
			name:    "href entity decoded for rewrite and wb_orig",
			input:   `<a href="a?x=1&amp;y=2">l</a>`,
			wantOut: `<a href="[a?x=1&amp;y=2|all=false|base=NIL]" __wb_orig_href="a?x=1&amp;y=2">l</a>`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(tc.preHead, tc.postHead)
			h.url.identity = tc.identity
			title, out := h.run(t, tc.input)
			if title != tc.wantTitle {
				t.Errorf("title = %q, want %q", title, tc.wantTitle)
			}
			if out != tc.wantOut {
				t.Errorf("out =\n%q\nwant\n%q", out, tc.wantOut)
			}
		})
	}
}

func TestSrcsetSpaceSemantics(t *testing.T) {
	h := newHarness("", "")
	// HTML srcset parsing: any ASCII whitespace (space/tab) separates
	// URL from descriptors; runs of whitespace are normalised to one
	// separator space in the output.
	input := "<img srcset=\"a.jpg  480w, b.jpg\t2x\">"
	_, out := h.run(t, input)
	want := "<img srcset=\"[a.jpg|all=true|base=NIL] 480w, [b.jpg|all=true|base=NIL] 2x\">"
	if out != want {
		t.Errorf("out = %q, want %q", out, want)
	}
}

func TestSrcsetCommaURLAndDescriptors(t *testing.T) {
	cases := []struct{ name, input, want string }{
		{
			name:  "comma inside URL query preserved",
			input: `<img srcset="a.jpg?x=1,2 480w, b.jpg 2x">`,
			want:  `<img srcset="[a.jpg?x=1,2|all=true|base=NIL] 480w, [b.jpg|all=true|base=NIL] 2x">`,
		},
		{
			name:  "URL directly terminated by comma has no descriptor",
			input: `<img srcset="a.jpg, b.jpg 1x">`,
			want:  `<img srcset="[a.jpg|all=true|base=NIL], [b.jpg|all=true|base=NIL] 1x">`,
		},
		{
			name:  "comma URL directly terminated by comma",
			input: `<img srcset="a.jpg?x=1,2, b.jpg 1x">`,
			want:  `<img srcset="[a.jpg?x=1,2|all=true|base=NIL], [b.jpg|all=true|base=NIL] 1x">`,
		},
		{
			name:  "multiple descriptors preserved in order",
			input: `<img srcset="a.jpg 480w 2x, b.jpg 1x 600w">`,
			want:  `<img srcset="[a.jpg|all=true|base=NIL] 480w 2x, [b.jpg|all=true|base=NIL] 1x 600w">`,
		},
		{
			name:  "descriptor directly followed by comma",
			input: `<img srcset="a.jpg 480w,b.jpg 600w">`,
			want:  `<img srcset="[a.jpg|all=true|base=NIL] 480w, [b.jpg|all=true|base=NIL] 600w">`,
		},
		{
			name:  "empty fragments and stray whitespace dropped",
			input: "<img srcset=\"  , a.jpg\n1x,, b.jpg\t480w , \">",
			want:  `<img srcset="[a.jpg|all=true|base=NIL] 1x, [b.jpg|all=true|base=NIL] 480w">`,
		},
		{
			name:  "only commas and whitespace yields empty srcset",
			input: `<img srcset=" , ,">`,
			want:  `<img srcset="">`,
		},
		{
			name:  "1x 2x candidates keep order and descriptors",
			input: `<img srcset="b.jpg 2x, a.jpg 1x">`,
			want:  `<img srcset="[b.jpg|all=true|base=NIL] 2x, [a.jpg|all=true|base=NIL] 1x">`,
		},
		{
			// Only the literal srcset attribute is rewritten; data-srcset
			// is left untouched, matching prior behaviour.
			name:  "data-srcset untouched",
			input: `<img data-srcset="a.jpg?x=1,2 1x" srcset="b.jpg 1x">`,
			want:  `<img data-srcset="a.jpg?x=1,2 1x" srcset="[b.jpg|all=true|base=NIL] 1x">`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness("", "")
			_, out := h.run(t, tc.input)
			if out != tc.want {
				t.Errorf("out =\n%q\nwant\n%q", out, tc.want)
			}
		})
	}
}

func TestNotifyJSModule(t *testing.T) {
	h := newHarness("", "")
	input := `<script type="module" src="m.js"></script><link rel="modulepreload" href="p.js"><link rel="preload" as="script" href="c.js"><script src="d.js"></script>`
	h.run(t, input)
	want := []types.ZimPath{"ZP:m.js@NIL", "ZP:p.js@NIL"}
	if len(h.notes) != len(want) {
		t.Fatalf("notes = %v, want %v", h.notes, want)
	}
	for i := range want {
		if h.notes[i] != want[i] {
			t.Errorf("notes[%d] = %q, want %q", i, h.notes[i], want[i])
		}
	}
}

func TestNotifyJSModuleWithBaseAndDataURL(t *testing.T) {
	h := newHarness("", "")
	h.run(t, `<head><base href="/b/"></head><script type="module" src="m.js"></script>`)
	if len(h.notes) != 1 || h.notes[0] != "ZP:m.js@/b/" {
		t.Fatalf("notes = %v, want [ZP:m.js@/b/]", h.notes)
	}

	h2 := newHarness("", "")
	_, out := h2.run(t, `<script type="module" src="data:text/javascript,x"></script>`)
	if len(h2.notes) != 0 {
		t.Errorf("data: module src must not notify, got %v", h2.notes)
	}
	if !strings.Contains(out, `src="data:text/javascript,x"`) {
		t.Errorf("data src rewritten: %q", out)
	}
}

func TestFactoriesReceiveBaseHref(t *testing.T) {
	h := newHarness("", "")
	h.run(t, `<head><base href="/b/"></head><style>x{}</style><script>var a</script>`)
	if baseStr(h.cssBase) != "/b/" || baseStr(h.jsBase) != "/b/" {
		t.Errorf("factory bases = %q / %q, want /b/ for both", baseStr(h.cssBase), baseStr(h.jsBase))
	}

	h2 := newHarness("", "")
	h2.run(t, `<p>x</p>`)
	if h2.cssBase != nil || h2.jsBase != nil {
		t.Errorf("factory bases without <base> = %v / %v, want nil", h2.cssBase, h2.jsBase)
	}
}

func TestGetItemPathErrorPropagates(t *testing.T) {
	h := newHarness("", "")
	h.url.errGet = true
	_, _, err := h.rewriter.Rewrite([]byte(`<script type="module" src="m.js"></script>`))
	if err == nil {
		t.Fatal("expected error from GetItemPath")
	}
}

func TestCSSJSRewriteErrorPropagates(t *testing.T) {
	h := newHarness("", "")
	h.rewriter = New(h.url,
		func(*string) types.CSSRewriter { return &fakeCSS{err: true} },
		func(*string) types.JSRewriter { return &fakeJS{} },
		"", "", nil)
	if _, _, err := h.rewriter.Rewrite([]byte(`<style>x{}</style>`)); err == nil {
		t.Fatal("expected CSS error")
	}

	h.rewriter = New(h.url,
		func(*string) types.CSSRewriter { return &fakeCSS{} },
		func(*string) types.JSRewriter { return &fakeJS{err: true} },
		"", "", nil)
	if _, _, err := h.rewriter.Rewrite([]byte(`<script>var a</script>`)); err == nil {
		t.Fatal("expected JS error")
	}
}

func TestNilFactoriesAreIdentity(t *testing.T) {
	r := New(&fakeURL{}, nil, nil, "", "", nil)
	input := `<style>a{}</style><script>var a</script><p style="color:red" onclick="go()">x</p>`
	_, out, err := r.Rewrite([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != input {
		t.Errorf("out = %q, want unchanged %q", out, input)
	}
}

func TestRewriterReusable(t *testing.T) {
	h := newHarness("", "")
	title1, out1 := h.run(t, `<title>One</title><p>a</p>`)
	title2, out2 := h.run(t, `<p>b</p>`)
	if title1 != "One" || out1 != `<title>One</title><p>a</p>` {
		t.Errorf("first rewrite = %q / %q", title1, out1)
	}
	if title2 != "" || out2 != `<p>b</p>` {
		t.Errorf("second rewrite = %q / %q", title2, out2)
	}
}

type autoDetectJS struct{ autoCalls int }

func (a *autoDetectJS) Rewrite(content []byte, isModule bool) ([]byte, error) {
	return []byte(fmt.Sprintf("CLASSIC[%s]", content)), nil
}

func (a *autoDetectJS) RewriteAuto(content []byte) ([]byte, error) {
	a.autoCalls++
	return []byte(fmt.Sprintf("AUTO[%s]", content)), nil
}

func TestOnAttributeUsesAutoDetect(t *testing.T) {
	js := &autoDetectJS{}
	r := New(&fakeURL{}, nil, func(*string) types.JSRewriter { return js }, "", "", nil)
	_, out, err := r.Rewrite([]byte(`<p onclick="go()">x</p>`))
	if err != nil {
		t.Fatal(err)
	}
	if js.autoCalls != 1 || string(out) != `<p onclick="AUTO[go()]">x</p>` {
		t.Fatalf("on* attribute did not use RewriteAuto: calls=%d out=%q", js.autoCalls, out)
	}
}
