package rewrite

import (
	"strings"
	"testing"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"
)

func TestRewriteRecordHTMLAndAssets(t *testing.T) {
	existing := map[types.ZimPath]struct{}{
		"-/example.com/img.png": {},
		"-/example.com/page":    {},
	}
	html := `<!doctype html><html><head><title>Test Page</title></head><body><a href="/page">p</a><a href="/missing">m</a><img src="/img.png"></body></html>`
	out, err := RewriteRecord(RecordInput{
		URL: "https://example.com/page", Method: "GET", ContentType: "text/html; charset=utf-8",
		Content: []byte(html),
	}, RewriteOptions{
		ExistingZimPaths: existing, CharsetsToTry: []string{"UTF-8"}, ContentHeaderBytesLength: 1024, CustomCSS: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Mode != "html" || out.MIMEType != "text/html" || out.Title != "Test Page" {
		t.Fatalf("unexpected output meta: %+v", out)
	}
	body := string(out.Content)
	for _, want := range []string{
		"wombat.js", "wombatSetup.js", "custom.css",
		`__wb_orig_href="/page"`,
		`href="https://example.com/missing"`,
		`__wb_orig_src="/img.png"`,
		"img.png",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("output missing %q", want)
		}
	}
}

func TestRewriteRecordJSONP(t *testing.T) {
	out, err := RewriteRecord(RecordInput{
		URL: "https://example.com/api?callback=?", Method: "GET",
		ContentType: "text/javascript", Content: []byte(`/*x*/ cb({ "a": 1 });`),
	}, RewriteOptions{CharsetsToTry: []string{"UTF-8"}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Mode != "javascript" || !strings.HasPrefix(string(out.Content), "/*x*/ cb(") {
		t.Fatalf("placeholder callback should fall back to javascript: mode=%s content=%q", out.Mode, out.Content)
	}

	out, err = RewriteRecord(RecordInput{
		URL: "https://example.com/api?callback=other", Method: "GET",
		ContentType: "text/javascript", Content: []byte(`/*x*/ cb({ "a": 1 });`),
	}, RewriteOptions{CharsetsToTry: []string{"UTF-8"}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Mode != "jsonp" || !strings.HasPrefix(string(out.Content), "/*x*/ other(") {
		t.Fatalf("jsonp callback rewrite failed: %q", out.Content)
	}
}

func TestRewriteRecordJSAutoModule(t *testing.T) {
	out, err := RewriteRecord(RecordInput{
		URL: "https://example.com/m.js", Method: "GET",
		ContentType: "text/javascript", Content: []byte(`import x from "./x.js"; export default x;`),
	}, RewriteOptions{CharsetsToTry: []string{"UTF-8"}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Mode != "javascript" || !strings.Contains(string(out.Content), "__wb_module_decl.js") {
		t.Fatalf("expected module rewrite, mode=%s content=%q", out.Mode, out.Content)
	}
}
