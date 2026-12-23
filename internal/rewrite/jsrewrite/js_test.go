package jsrewrite

import (
	"strings"
	"testing"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"
)

type fakeRewriter struct {
	article string
	docURI  string
	mapping map[string]string
}

func (f *fakeRewriter) Rewrite(itemURL string, _ *string, _ bool) types.RewriteResult {
	if v, ok := f.mapping[itemURL]; ok {
		return types.RewriteResult{RewrittenURL: v}
	}
	return types.RewriteResult{RewrittenURL: itemURL}
}
func (f *fakeRewriter) GetItemPath(itemURL string, _ *string) (types.ZimPath, error) {
	return types.ZimPath("-/" + strings.TrimPrefix(itemURL, "./")), nil
}
func (f *fakeRewriter) GetDocumentURI(path types.ZimPath, fragment string) string {
	return f.docURI + string(path) + fragment
}
func (f *fakeRewriter) ArticleURL() string { return f.article }

func newTest(article string, mapping map[string]string, notify func(types.ZimPath)) *JSRewriter {
	return New(&fakeRewriter{
		article: article,
		docURI:  "../",
		mapping: mapping,
	}, nil, notify)
}

func applyRules(t *testing.T, in string, isModule bool) string {
	t.Helper()
	r := newTest("https://example.com/page", nil, nil)
	st := &rewriteState{}
	if isModule {
		st.strictSet, st.strictVal = true, true
	}
	out, err := r.applyRules(in, isModule, st)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCoreRules(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		// r1 eval invocation
		{"eval invoke", "x(eval(y))", "x(eval(y))"}, // '(' before eval: no ws/^, parity
		{"eval invoke ws", " eval(y)", " " + evalStr + "y)"},
		{"eval invoke after newline ws", "a\n eval(y)", "a\n " + evalStr + "y)"},
		{"eval invoke static blocked", "static eval(y)", "static eval(y)"},
		{"eval invoke function blocked", "function eval(y)", "function eval(y)"},
		{"eval invoke not eval name", " evaluate(y)", " evaluate(y)"},
		// r2 (x, eval)(
		{"eval arg", "(foo, eval)(y)", " " + evalStr + "y)"},
		{"eval arg neg", "(foo, bar)(y)", "(foo, bar)(y)"},
		// r3 x = eval
		{"assign eval", "x = eval;", "x = self.eval;"},
		{"assign eval invoke goes r1", "x = eval(y)", "x = " + evalStr + "y)"},
		{"assign eval prop neg", "x = eval.y", "x = eval.y"},
		{"assign eval longer name neg", "x = evaluate;", "x = evaluate;"},
		// r4 var self
		{"var self", "var self = 1;", "let self = 1;"},
		{"var self neg", "var xself = 1;", "var xself = 1;"},
		// r5 postMessage
		{"postMessage", "a.postMessage(m);", "a.__WB_pmw(self).postMessage(m);"},
		{"postMessage no call neg", "a.postMessage;", "a.postMessage;"},
		{"postMessage no dot neg", "postMessage(m);", "postMessage(m);"},
		// r6/r7 location
		{"let location passthrough", "let location = href;", "let location = href;"},
		{"const location passthrough", "const location = href;", "const location = href;"},
		{"location assign", " location = href;", " location = " + checkLoc + "href;"},
		{"location assign newline", "\nlocation = href;", "\nlocation = " + checkLoc + "href;"},
		{"location assign semicolon space", "; location = href;", "; location = " + checkLoc + "href;"},
		{"location assign semicolon nospace", ";location = href;", ";location = " + checkLoc + "href;"},
		{"location assign hyphen before neg", "-location = href;", "-location = href;"},
		{"location eqeq neg", " location == href;", " location == href;"},
		{"location digit neg", " location = 5;", " location = 5;"},
		{"location arrow neg", " location => 5;", " location => 5;"},
		{"location dot neg", "x.location = href;", "x.location = href;"},
		{"location dollar neg", "$location = href;", "$location = href;"},
		{"location strict class before", "class A{} location = href;",
			"class A{} location = " + strings.ReplaceAll(checkLoc, "arguments", "[]") + "href;"},
		// r8 return this
		{"return this", "return this;", "return " + thisRW + ";"},
		{"return this prop neg", "return this.href;", "return this.href;"},
		{"return thisx neg", "return thisx;", "return thisx;"},
		// r9 this.<global>
		{"this.window", "this.window;", thisRW + ".window;"},
		{"this.top at start", "this.top;", thisRW + ".top;"},
		{"this non-global neg", "this.foo;", "this.foo;"},
		{"this.window obj dot before", "obj. this.window;", "obj. this.window;"},
		{"this.window dollar adjacent", "$this.window;", "$this.window;"},
		{"this.window dollar spaced", "$ this.window;", "$ " + thisRW + ".window;"},
		{"this.window ASI newline", "a = 5\nthis.location;", "a = 5\n;" + thisRW + ".location;"},
		{"this.window no newline no ASI", "a = 5 this.window;", "a = 5 " + thisRW + ".window;"},
		// r10 = /, this
		{"assign this", "x = this;", "x = " + thisRW + ";"},
		{"comma this", "f(a, this);", "f(a, " + thisRW + ");"},
		{"assign this colon neg", "x = this: 1;", "x = this: 1;"},
		{"assign this prop neg", "x = this.href;", "x = this.href;"},
		// r11 })(this)
		{"call this paren group", "}) (this)", "}) (" + thisRW + ")"},
		{"call this plain", "}(this)", "}(" + thisRW + ")"},
		{"call this neg", "}(that)", "}(that)"},
		// r12 &&/|| this
		{"and this", "a && this;", "a && " + thisRW + ";"},
		{"or this", "a || this)", "a || " + thisRW + ")"},
		{"mixed pipe amp this", "a |& this;", "a |& " + thisRW + ";"},
		{"and this prop neg", "a && this.href;", "a && this.href;"},
		// r13/r14/r15 import
		{"async import passthrough", "async import(x);", "async import(x);"},
		{"import brace passthrough", " import(x) {", " import(x) {"},
		{"dynamic import", " import(foo);", " ____wb_rewrite_import__(\"\", foo);"},
		{"dynamic import obj neg", "obj.import(x);", "obj.import(x);"},
		{"dynamic import dollar neg", "$import(x);", "$import(x);"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := applyRules(t, c.in, false); got != c.want {
				t.Errorf("in:  %q\ngot: %q\nwant:%q", c.in, got, c.want)
			}
		})
	}
}

func TestStrictStateCachedAcrossMatches(t *testing.T) {
	// remove_args_if_strict computes isStrict once (from text before the
	// first location assignment) and caches it in opts.
	in := " location = a; class C{} location = b;"
	want := " location = " + checkLoc + "a; class C{} location = " + checkLoc + "b;"
	if got := applyRules(t, in, false); got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestDynamicImportModuleSuffix(t *testing.T) {
	got := applyRules(t, " import(foo);", true)
	want := " ____wb_rewrite_import__(import.meta.url, foo);"
	if got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestModuleStaticImportExport(t *testing.T) {
	var notified []types.ZimPath
	r := newTest("https://example.com/page", map[string]string{
		"./a.js":              "b.js",
		"https://ex.com/m.js": "m.js",
		"./side.js":           "side.js",
	}, func(p types.ZimPath) { notified = append(notified, p) })
	st := &rewriteState{strictSet: true, strictVal: true}

	cases := []struct{ in, want string }{
		{`import foo from "./a.js";`, `import foo from "./b.js";`},
		{`import "./side.js";`, `import "./side.js";`},
		{`export {x} from "https://ex.com/m.js";`, `export {x} from "./m.js";`},
		{`import foo from "bare.js";`, `import foo from "bare.js";`}, // no http/[./] prefix: untouched
		{"x();import \"./side.js\";", "x();import \"./side.js\";"},
		{`const s = "./a.js";`, `const s = "./a.js";`}, // not import/export
	}
	for _, c := range cases {
		got, err := r.applyRules(c.in, true, st)
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("in %q: got %q want %q", c.in, got, c.want)
		}
	}
	// notify fires for ./a.js, ./side.js x2, https m.js
	if len(notified) != 4 {
		t.Errorf("notified %v, want 4 entries", notified)
	}
}

func TestDetectModuleOrStrict(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"import at start", `import "./x.js";`, "module"},
		{"import after leading ws/newlines", "\n\n  import \"./x.js\";", "module"},
		{"import star", `import * as ns from "./x.js";`, "module"},
		{"import brace", `import {a} from "./x.js";`, "module"},
		{"import singlequote brace", `import {a} from './x.js';`, "module"},
		{"import mid-code quirk", "x();\nimport \"./x.js\";", "lax"},
		{"import bare word no quote", "imported;", "lax"},
		{"use strict exact", `"use strict";`, "strict"},
		{"use strict mid-code", `x(); "use strict"; y();`, "strict"},
		{"use strict no semicolon", `"use strict"`, "lax"},
		{"use strict single quotes", `'use strict';`, "lax"},
		{"import start beats strict", "import \"./x.js\";\n\"use strict\";", "module"},
		{"strict beats export", "x(); \"use strict\";\nexport const y = 1;", "strict"},
		{"export const mid-code", "x();\nexport const y = 1;", "module"},
		{"export function", "export function f() {}", "module"},
		{"export async function", "export async function f() {}", "module"},
		{"export default", "export default foo;", "module"},
		{"export brace from", "export {a, b} from \"./x.js\";", "module"},
		{"export brace semicolon quirk", "export {a, b};", "lax"}, // [\s;]* eats ;, then \s+ required
		{"export prefix word neg", "exportfoo;", "lax"},
		{"plain code", "var x = 1;", "lax"},
	}
	for _, c := range cases {
		if got := detectModuleOrStrict(c.in); got != c.want {
			t.Errorf("%s: detect(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func rewrite(t *testing.T, r *JSRewriter, in string, isModule bool) string {
	t.Helper()
	out, err := r.Rewrite([]byte(in), isModule)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestPublicModuleAndDetectionSkip(t *testing.T) {
	mapping := map[string]string{"./a.js": "b.js"}
	r := newTest("https://example.com/page", mapping, nil)
	decl := `import { window, globalThis, self, document, location, top, parent, frames, opener } from "../_zim_static/__wb_module_decl.js";` + "\n"

	// isModule=true: decl prepended, static import rewritten, strict on.
	got := rewrite(t, r, `import "./a.js";`, true)
	want := decl + `import "./b.js";`
	if got != want {
		t.Errorf("module:\ngot  %q\nwant %q", got, want)
	}
	// strict via isModule=true turns location arguments into []
	got = rewrite(t, r, " location = x;", true)
	want = decl + " location = " + strings.ReplaceAll(checkLoc, "arguments", "[]") + "x;"
	if got != want {
		t.Errorf("module strict:\ngot  %q\nwant %q", got, want)
	}
	// isModule=false skips detection: no decl, static import untouched.
	got = rewrite(t, r, `import "./a.js";`, false)
	if got != `import "./a.js";` {
		t.Errorf("non-module detection skipped: got %q", got)
	}
	// "use strict" does not force strict when isModule=false is explicit:
	// location keeps `arguments` (class heuristic only). Tested at rule
	// level because the public path would also wrap `location`.
	got = applyRules(t, `"use strict"; location = x;`, false)
	want = `"use strict"; location = ` + checkLoc + "x;"
	if got != want {
		t.Errorf("explicit false:\ngot  %q\nwant %q", got, want)
	}
}

func TestSitePatch(t *testing.T) {
	in := `customElements.define("interactive-example", X); var t = "<mdn-play-runner id=1>";`
	mdn := newTest("https://developer.mozilla.org/en-US/docs", nil, nil)
	got := rewrite(t, mdn, in, false)
	want := `customElements.define("interactive-example", X); var t = "<mdn-play-runner permalink id=1>";`
	if got != want {
		t.Errorf("mdn:\ngot  %q\nwant %q", got, want)
	}
	other := newTest("https://example.com/", nil, nil)
	if got := rewrite(t, other, in, false); got != in {
		t.Errorf("other host:\ngot %q want unchanged %q", got, in)
	}
	// Marker absent: no patch even on MDN.
	in2 := `var t = "<mdn-play-runner id=1>";`
	if got := rewrite(t, mdn, in2, false); got != in2 {
		t.Errorf("no marker: got %q", got)
	}
}

func TestWrapGlobals(t *testing.T) {
	r := newTest("https://example.com/", nil, nil)
	full := initLocalDeclaration(globalOverrides)
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"no globals no wrap", "var x = 1;", "var x = 1;"},
		{"document wraps", `document.title = "x";`, full + `document.title = "x";` + "\n\n}"},
		{"window at start", "window;", full + "window;" + "\n\n}"},
		{"dollar window no wrap", "$window;", "$window;"},
		{"window dollar no wrap", "window$;", "window$;"},
		{"xwindow no wrap", "xwindow;", "xwindow;"},
		{"obj.window no wrap", "obj.window;", "obj.window;"},
		{"paren window wraps", "(window);", full + "(window);" + "\n\n}"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := rewrite(t, r, c.in, false); got != c.want {
				t.Errorf("got %q want %q", got, c.want)
			}
		})
	}
}

func TestWrapHoisting(t *testing.T) {
	r := newTest("https://example.com/", nil, nil)
	full := initLocalDeclaration(globalOverrides)

	// let: declared before block, keyword removed inside.
	got := rewrite(t, r, "let x = 1;\nwindow.y = x;", false)
	want := "let x;\n" + full + " x = 1;\nwindow.y = x;" + "\n\n}"
	if got != want {
		t.Errorf("let:\ngot  %q\nwant %q", got, want)
	}

	// const + document.write: hoisted carrier, document.close() appended.
	got = rewrite(t, r, "const c = 2;\ndocument.write(c);", false)
	want = full + "const c = 2;\ndocument.write(c);" +
		"\n;self.___WB_hoist_c = c;\n" +
		";document.close();\n\n}" +
		"\nconst c = self.___WB_hoist_c; delete self.___WB_hoist_c;\n"
	if got != want {
		t.Errorf("const+docwrite:\ngot  %q\nwant %q", got, want)
	}

	// function: redeclared as var after block.
	got = rewrite(t, r, "function f() {}\nwindow.f();", false)
	want = full + "function f() {}\nwindow.f();" +
		"\n;self.___WB_hoist_f = f;\n" + "\n\n}" +
		"\nvar f = self.___WB_hoist_f; delete self.___WB_hoist_f;\n"
	if got != want {
		t.Errorf("function:\ngot  %q\nwant %q", got, want)
	}

	// class: redeclared as let after block.
	got = rewrite(t, r, "class A {}\nwindow.A;", false)
	want = full + "class A {}\nwindow.A;" +
		"\n;self.___WB_hoist_A = A;\n" + "\n\n}" +
		"\nlet A = self.___WB_hoist_A; delete self.___WB_hoist_A;\n"
	if got != want {
		t.Errorf("class:\ngot  %q\nwant %q", got, want)
	}

	// generator function.
	got = rewrite(t, r, "function* g() {}\nwindow.g();", false)
	if !strings.Contains(got, "var g = self.___WB_hoist_g;") {
		t.Errorf("generator not hoisted: %q", got)
	}
	// async function.
	got = rewrite(t, r, "async function h() {}\nwindow.h();", false)
	if !strings.Contains(got, "var h = self.___WB_hoist_h;") {
		t.Errorf("async function not hoisted: %q", got)
	}

	// multiple let declarators: both pre-declared, keyword removed once.
	got = rewrite(t, r, "let a = 1, b = 2;\nwindow.b;", false)
	want = "let a;\nlet b;\n" + full + " a = 1, b = 2;\nwindow.b;" + "\n\n}"
	if got != want {
		t.Errorf("multi let:\ngot  %q\nwant %q", got, want)
	}

	// let without semicolons (ASI): second declaration still found.
	got = rewrite(t, r, "let a = 1\nlet b = 2\nwindow.b;", false)
	want = "let a;\nlet b;\n" + full + " a = 1\n b = 2\nwindow.b;" + "\n\n}"
	if got != want {
		t.Errorf("let ASI:\ngot  %q\nwant %q", got, want)
	}

	// var is not hoisted.
	got = rewrite(t, r, "var v = 1;\nwindow.v;", false)
	want = full + "var v = 1;\nwindow.v;" + "\n\n}"
	if got != want {
		t.Errorf("var:\ngot  %q\nwant %q", got, want)
	}

	// destructuring is skipped (Python parity).
	got = rewrite(t, r, "const {a} = obj;\nwindow.a;", false)
	want = full + "const {a} = obj;\nwindow.a;" + "\n\n}"
	if got != want {
		t.Errorf("destructuring:\ngot  %q\nwant %q", got, want)
	}

	// nested declarations are not hoisted, but the outer function is.
	got = rewrite(t, r, "function f() { let inner = 1; return inner; }\nwindow.f();", false)
	if strings.Contains(got, "hoist_inner") || strings.Contains(got, "let inner;\nvar ") {
		t.Errorf("nested let hoisted: %q", got)
	}
	if !strings.Contains(got, "var f = self.___WB_hoist_f;") {
		t.Errorf("outer function not hoisted: %q", got)
	}

	// nested document.write does not add document.close().
	got = rewrite(t, r, "function f() { document.write(x); }\nwindow.f();", false)
	if strings.Contains(got, "document.close()") {
		t.Errorf("nested document.write triggered close: %q", got)
	}

	// a declaration shadowing a wombat global drops that global from the
	// wrapper and is itself left alone (let keyword kept).
	got = rewrite(t, r, "let window = {};\nwindow.x;", false)
	withoutWindow := initLocalDeclaration([]string{
		"globalThis", "self", "document", "location", "top", "parent", "frames", "opener",
	})
	want = withoutWindow + "let window = {};\nwindow.x;" + "\n\n}"
	if got != want {
		t.Errorf("shadow global:\ngot  %q\nwant %q", got, want)
	}
}

func TestWrapMultibyteOffsets(t *testing.T) {
	r := newTest("https://example.com/", nil, nil)
	full := initLocalDeclaration(globalOverrides)
	// Byte offsets (not runes) must be used when stripping `let`:
	// "éé" is 4 bytes. A rune-offset bug would corrupt the output.
	got := rewrite(t, r, "const s = \"éé\";\nlet x = s;\nwindow.x;", false)
	want := "let x;\n" + full + "const s = \"éé\";\n x = s;\nwindow.x;" +
		"\n;self.___WB_hoist_s = s;\n" + "\n\n}" +
		"\nconst s = self.___WB_hoist_s; delete self.___WB_hoist_s;\n"
	if got != want {
		t.Errorf("multibyte:\ngot  %q\nwant %q", got, want)
	}
}

func TestWrapFallbackOnUnparseable(t *testing.T) {
	// tdewolff's lexer rejects this unterminated string, so lexAll falls
	// back to the tolerant hand scanner (like Python's error-tolerant
	// tree-sitter) and the top-level `let x` is still hoisted.
	r := newTest("https://example.com/", nil, nil)
	in := "let x = \"abc;\nwindow.x;"
	got := rewrite(t, r, in, false)
	want := "let x;\n" + initLocalDeclaration(globalOverrides) + " x = \"abc;\nwindow.x;" + "\n\n}"
	if got != want {
		t.Errorf("fallback hoist:\ngot  %q\nwant %q", got, want)
	}
}

func TestParseTopLevelRegexLiteralFallback(t *testing.T) {
	// Minimal repro of the WIKIDOT.combined.js failure: tdewolff's lexer
	// without its parser cannot tell `/16$/` in `replace(/16$/,"48")`
	// from division and errors. The fallback scanner must still find the
	// top-level function declaration after it.
	src := "var q = h.src.replace(/16$/, \"48\");\n" +
		"function keyBindSavePage() { return q; }\n" +
		"window.q = q;"
	p := parseTopLevel(src)
	if p == nil {
		t.Fatal("parseTopLevel returned nil")
	}
	found := false
	for _, d := range p.declarations {
		if d.kind == "function" && d.name == "keyBindSavePage" {
			found = true
		}
	}
	if !found {
		t.Errorf("keyBindSavePage not found in declarations %+v", p.declarations)
	}
	// And through the public Rewrite path it is hoisted like Python.
	r := newTest("https://example.com/", nil, nil)
	got := rewrite(t, r, src, false)
	if !strings.Contains(got, "var keyBindSavePage = self.___WB_hoist_keyBindSavePage;") {
		t.Errorf("keyBindSavePage not hoisted:\n%q", got)
	}
}

func TestWikidotStyleCombinedJsHoisting(t *testing.T) {
	// Self-contained regression: a regex literal containing a slash-shaped
	// replacement must not stop top-level function hoisting.
	src := `var w = window;q=q.replace(/16$/,"48");` + "\n" +
		"function keyBindSavePage(){return 1}\n" +
		"function keyBindNewPost(){return 2}\n" +
		"function keyBindEditPost(){return 3}\n" +
		"function keyBindNewThread(){return 4}\n" +
		"function keyBindEditThread(){return 5}\n" +
		"function keyBindSendPM(){return 6}\n"
	p := parseTopLevel(src)
	if p == nil {
		t.Fatal("parseTopLevel returned nil for synthetic wikidot-style script")
	}
	want := map[string]bool{
		"keyBindSavePage": false, "keyBindNewPost": false,
		"keyBindEditPost": false, "keyBindNewThread": false,
		"keyBindEditThread": false, "keyBindSendPM": false,
	}
	for _, d := range p.declarations {
		if _, ok := want[d.name]; ok && d.kind == "function" {
			want[d.name] = true
		}
	}
	for name, ok := range want {
		if !ok {
			t.Errorf("top-level function %s not parsed", name)
		}
	}
	r := newTest("https://example.com/", nil, nil)
	got := rewrite(t, r, src, false)
	for name := range want {
		if !strings.Contains(got, "var "+name+" = self.___WB_hoist_"+name+";") {
			t.Errorf("%s not hoisted", name)
		}
	}
}

func TestNilNotifyModule(t *testing.T) {
	r := newTest("https://example.com/", nil, nil)
	got := rewrite(t, r, `import "./a.js";`, true)
	if !strings.HasPrefix(got, "import { window,") {
		t.Errorf("module decl missing: %q", got)
	}
}

func TestEmpty(t *testing.T) {
	r := newTest("https://example.com/", nil, nil)
	if got := rewrite(t, r, "", false); got != "" {
		t.Errorf("empty: %q", got)
	}
}
