package cleanhtml

import (
	"strings"
	"testing"
)

func TestStripSearchUI(t *testing.T) {
	in := `<!doctype html><html><head><title>t</title></head><body>
<div id="header">
  <div id="search-top-box" class="form-search">
    <form id="search-top-box-form" action="dummy" class="input-append">
      <input id="search-top-box-input" type="text" name="query" value="搜索网站">
      <input type="submit" value="搜索">
    </form>
  </div>
  <div id="top-bar"><ul>
    <li><a href="/scp-series">系列</a></li>
    <li><a href="/tag-search">标签搜索</a></li>
  </ul></div>
</div>
<div id="side-bar">
  <div class="menu-item"><img src="/i.png"><a href="/">主页</a></div>
  <div class="menu-item"><img src="/r.png"><a href="/random:random-scp">随机SCP</a> | <a href="/random:random-tale">故事</a></div>
  <div class="menu-item"><img src="/s.png"><a href="/tag-search">标签搜索</a></div>
  <div class="menu-item"><img src="/x.png"><a href="/random:random-scp-cn">随机原创SCP</a> | <a href="/keep">保留链接</a></div>
</div>
<div id="page-content">
  <form action="dummy.html" method="get" onsubmit="WIKIDOT.modules.NewPageHelperModule.listeners.create(event);">
    <input type="text" name="title"><input type="submit" value="创建">
  </form>
  <form action="/search:site" method="get"><input type="text" name="q"></form>
  <p>正文 <a href="/search:site?q=x">搜索</a> 保留</p>
  <a href="/scp-173">SCP-173</a>
</div>
</body></html>`

	out, changed, err := StripSearchUI([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected changed=true")
	}
	s := string(out)
	for _, absent := range []string{
		`id="search-top-box"`,
		`id="search-top-box-form"`,
		`href="/random:`,
		`href="/search:`,
		`href="/tag-search"`,
		`随机SCP`,
		`标签搜索`,
	} {
		if strings.Contains(s, absent) {
			t.Errorf("output still contains %q", absent)
		}
	}
	for _, present := range []string{
		`href="/"`,
		`href="/keep"`,
		`href="/scp-series"`,
		`href="/scp-173"`,
		`NewPageHelperModule`,
		`<title>t</title>`,
	} {
		if !strings.Contains(s, present) {
			t.Errorf("output lost %q", present)
		}
	}
}

func TestStripSearchUINoChange(t *testing.T) {
	in := []byte(`<html><body><p>hello <a href="/scp-173">SCP</a></p></body></html>`)
	out, changed, err := StripSearchUI(in)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatalf("changed=true for unrelated HTML")
	}
	if string(out) != string(in) {
		t.Fatalf("unchanged bytes must be returned verbatim")
	}
}
