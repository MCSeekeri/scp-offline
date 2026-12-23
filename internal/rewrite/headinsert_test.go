package rewrite

import (
	"strings"
	"testing"
)

func TestRenderHeadInsertEscapesJSStrings(t *testing.T) {
	out := renderHeadInsert("-/example.com/a", "https://example.com/'</script><script>alert(1)</script>", "../../")
	if strings.Contains(out, "</script><script>") {
		t.Fatalf("unescaped script terminator survived in head insert")
	}
	if !strings.Contains(out, `\x3c/script`) || !strings.Contains(out, `\'`) {
		t.Fatalf("expected escaped JS string content in head insert: %q", out)
	}
}

func TestRenderHeadInsertLeavesNormalURLUnchanged(t *testing.T) {
	out := renderHeadInsert("-/example.com/a", "https://example.com/a?b=1&c=2", "../../")
	if !strings.Contains(out, "https://example.com/a?b=1&c=2") {
		t.Fatalf("normal URL was unexpectedly altered: %q", out)
	}
}
