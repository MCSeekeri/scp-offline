package urlutil

import "testing"

func TestNormalizeWikidotWWW(t *testing.T) {
	got, ok := Normalize("http://www.scp-wiki-cn.wikidot.com/scp-cn-4734")
	if !ok {
		t.Fatal("normalize failed")
	}
	if want := "http://scp-wiki-cn.wikidot.com/scp-cn-4734"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	got, ok = Resolve(Parse("https://scp-wiki-cn.wikidot.com/"), "http://www.scp-wiki-cn.wikidot.com/scp-cn-4269")
	if !ok {
		t.Fatal("resolve failed")
	}
	if want := "https://scp-wiki-cn.wikidot.com/scp-cn-4269"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	// Do not strip www from unrelated hosts or the Wikidot service host.
	got, ok = Normalize("https://www.napyfab.com/a.gif")
	if !ok || got != "https://www.napyfab.com/a.gif" {
		t.Fatalf("unrelated host changed: %q", got)
	}
	got, ok = Normalize("https://www.wikidot.com/avatar.php")
	if !ok || got != "https://www.wikidot.com/avatar.php" {
		t.Fatalf("wikidot service host changed: %q", got)
	}
	got, ok = Normalize("HTTPS://SCP-WIKI-CN.WIKIDOT.COM:443/scp-173/?#frag")
	if !ok || got != "https://scp-wiki-cn.wikidot.com/scp-173/" {
		t.Fatalf("query/fragment/default-port normalization failed: %q", got)
	}
}
