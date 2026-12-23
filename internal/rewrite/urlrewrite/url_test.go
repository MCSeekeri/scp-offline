package urlrewrite

import (
	"testing"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"
)

func mustRewriter(t *testing.T, article string, existing, missing map[types.ZimPath]struct{}) *ArticleURLRewriter {
	t.Helper()
	r, err := NewArticleURLRewriter(article, existing, missing)
	if err != nil {
		t.Fatalf("NewArticleURLRewriter(%q): %v", article, err)
	}
	return r
}

func TestNormalizeURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://example.com", "-/example.com/"},
		{"https://example.com/", "-/example.com/"},
		{"http://example.com/a", "-/example.com/a"},
		// %2F kept encoded (uppercased), %20 decoded, "+" in query = space,
		// %2B in query = literal "+", %26 = literal "&".
		{"https://example.com/foo%2fbar/baz%20qux?x=a+b&y=%2B%26", "-/example.com/foo%2Fbar/baz qux?x=a b&y=+&"},
		// %252F decodes to literal %2F text (Python quirk, preserved).
		{"https://example.com/foo%252Fbar", "-/example.com/foo%2Fbar"},
		// Dot-segments from decoding are escaped, not resolved.
		{"https://example.com/a/./b/../c", "-/example.com/a/_./b/_../c"},
		{"https://example.com/%2e%2e/%2e/x", "-/example.com/_../_./x"},
		{"https://example.com/a/%2e/b", "-/example.com/a/_./b"},
		// Consecutive slashes kept.
		{"https://example.com/a//b", "-/example.com/a//b"},
		// Scheme / userinfo / port / fragment dropped.
		{"https://user:pw@example.com:8080/p?q=1#fr", "-/example.com/p?q=1"},
		// Punycode hostname decoded (only when whole host starts xn--).
		{"https://xn--mnchen-3ya.de/path", "-/münchen.de/path"},
		// Fuzzy rule 4: bare numeric query dropped.
		{"https://example.com/foo?12345", "-/example.com/foo"},
		// Fuzzy rules.
		{"https://i.ytimg.com/vi/XYZ/hqdefault.jpg?sqp=foo&x=1", "-/i.ytimg.com.fuzzy.replayweb.page/vi/XYZ/thumbnail.jpg"},
		{"https://www.youtube.com/youtubei/v1/foo?key=1&videoId=xyz&other=2", "-/youtube.fuzzy.replayweb.page/youtubei/v1/foo?videoId=xyz"},
		{"https://blogger.googleusercontent.com/img/a/b.jpg=w800-h600", "-/blogger.googleusercontent.com.fuzzy.replayweb.page/img/a/b.jpg.resized"},
		{"https://www.youtube.com/watch?v=abc&list=zz", "-/www.youtube.com/watch?v=abc&list=zz"},
		{"https://r1.googlevideo.com/videoplayback?expire=1&id=ABC123&foo=bar", "-/youtube.fuzzy.replayweb.page/videoplayback?id=ABC123"},
		{"https://www.youtube.com/get_video_info?el=detail&video_id=XYZ&ps=default", "-/youtube.fuzzy.replayweb.page/get_video_info?video_id=XYZ"},
		{"https://www.youtube.com/embed/abc123?rel=0", "-/youtube.fuzzy.replayweb.page/embed/abc123"},
		{"https://www.youtube-nocookie.com/embed/dQw4w9WgXcQ", "-/youtube.fuzzy.replayweb.page/embed/dQw4w9WgXcQ"},
		{"https://player.vimeo.com/video/123456?h=abc", "-/vimeo.fuzzy.replayweb.page/video/123456"},
		{"https://i.vimeocdn.com/video/789/image.jpg?foo=bar", "-/i.vimeocdn.fuzzy.replayweb.page/video/789/image.jpg"},
		{"https://cheatography.com/scripts/xyz.js?v=42&other=1", "-/cheatography.com.fuzzy.replayweb.page/scripts/xyz.js?v=42"},
		{"https://iranwire.com/questions/detail/12345?foo=bar", "-/iranwire.com/questions/detail/12345"},
		{"https://lesbases.anct.gouv.fr/path/page?_rsc=abc123&x=1", "-/lesbases.anct.gouv.fr/path/page?_rsc=1&x=1"},
		{"https://vod-progressive.akamaized.net/abc/123/video.mp4?range=0-100&x=1", "-/vimeo-cdn.fuzzy.replayweb.page/video.mp4?range=0-100"},
	}
	for _, tc := range cases {
		got, err := NormalizeURL(tc.in)
		if err != nil {
			t.Errorf("NormalizeURL(%q): %v", tc.in, err)
			continue
		}
		if string(got) != tc.want {
			t.Errorf("NormalizeURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeURLErrors(t *testing.T) {
	for _, in := range []string{
		"https://EXAMPLE.com/", // upper-case hostname
		"ftp://example.com/a",  // scheme
		"example.com/a",        // no scheme
		"https:///a",           // empty hostname
		"",
		"mailto:a@b.com",
	} {
		if _, err := NormalizeURL(in); err == nil {
			t.Errorf("NormalizeURL(%q): want error", in)
		}
	}
}

func TestUnquoteRequotePath(t *testing.T) {
	if got, want := unquotePath("/a%2fb%252fc%20d"), "/a%2Fb%2fc d"; got != want {
		t.Errorf("unquotePath = %q, want %q", got, want)
	}
	if got, want := requotePath("/a%2Fb%c/d e"), "/a%2Fb%25c/d%20e"; got != want {
		t.Errorf("requotePath = %q, want %q", got, want)
	}
	// Round trip with a real %2F and a space.
	if got := requotePath(unquotePath("/x%2Fy/z%20w")); got != "/x%2Fy/z%20w" {
		t.Errorf("round trip = %q", got)
	}
}

func TestRemoveDotSegments(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/a/b/c/./../../g", "/a/g"},
		{"/a//b", "/a//b"}, // empty segments kept
		{"/x/../y", "/y"},
		{"/../../x", "/x"},
		{"/.", "/"},
		{"/..", "/"},
		{"/a/b/.", "/a/b/"},
		{"/a/b/..", "/a/"},
	}
	for _, tc := range cases {
		got, err := removeDotSegments(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("removeDotSegments(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	if _, err := removeDotSegments("a/b"); err == nil {
		t.Error("removeDotSegments(relative): want error")
	}
}

func TestURLJoin(t *testing.T) {
	cases := []struct{ base, ref, want string }{
		{"https://example.com/a//b/page", "c//d", "https://example.com/a//b/c//d"},
		{"https://example.com/a/b?old=1", "?new=2", "https://example.com/a/b?new=2"},
		{"https://example.com/a/b?old=1", "", "https://example.com/a/b?old=1"},
		{"https://example.com/a/b?old=1", "#frag", "https://example.com/a/b?old=1#frag"},
		{"https://example.com/a/b", "http://other.com/x", "http://other.com/x"},
		// Netloc branch: dot-segments NOT removed (Python behaviour).
		{"https://example.com/a/b", "https://other.com/x/../y", "https://other.com/x/../y"},
		{"https://example.com/a/b/../c", "d", "https://example.com/a/d"},
		{"https://example.com/a/b", "/x/../y", "https://example.com/y"},
		{"https://example.com/a", "../../x", "https://example.com/x"},
		{"https://example.com/a/b", "//cdn.example.com/y.js", "https://cdn.example.com/y.js"},
		{"https://example.com/a/b", "mailto:a@b.com", "mailto:a@b.com"},
		{"https://example.com/dir/page.html", "img.png", "https://example.com/dir/img.png"},
		{"https://example.com/dir/page.html", "../up.png", "https://example.com/up.png"},
	}
	for _, tc := range cases {
		got, err := urlJoin(tc.base, tc.ref)
		if err != nil || got != tc.want {
			t.Errorf("urlJoin(%q, %q) = %q, %v; want %q", tc.base, tc.ref, got, err, tc.want)
		}
	}
	if _, err := urlJoin("", "x"); err == nil {
		t.Error("urlJoin(empty base): want error")
	}
}

func TestDotSegmentEscaping(t *testing.T) {
	// Expectations checked against Python's escape_dot_segments.
	if got, want := EscapeDotSegments("a/./../_./..foo/.../_."), "a/_./_../__./..foo/.../__."; got != want {
		t.Errorf("EscapeDotSegments = %q, want %q", got, want)
	}
	if got, want := UnescapeDotSegments("a/_./_../.../..foo"), "a/./../.../..foo"; got != want {
		t.Errorf("UnescapeDotSegments = %q, want %q", got, want)
	}
	// Round trip through normalize for a literal _. segment.
	p, err := NormalizeURL("https://example.com/_./x")
	if err != nil || p != "-/example.com/__./x" {
		t.Errorf("NormalizeURL literal _. = %q, %v", p, err)
	}
}

func TestFuzzyAndDefuzzy(t *testing.T) {
	if len(FuzzyRules) != 14 || len(DefuzzyRules) != 14 {
		t.Fatalf("rule counts = %d/%d, want 14/14", len(FuzzyRules), len(DefuzzyRules))
	}
	cases := []struct{ in, want string }{
		{"www.youtube.com/embed/abc123?rel=0", "youtube.fuzzy.replayweb.page/embed/abc123"},
		{"example.com/foo?12345", "example.com/foo"},
		{"example.com/no-match", "example.com/no-match"},
	}
	for _, tc := range cases {
		if got := ApplyAdditionalRules(tc.in); got != tc.want {
			t.Errorf("ApplyAdditionalRules(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	def := []struct{ in, want string }{
		{"youtube.fuzzy.replayweb.page/embed/abc123", "www.youtube.com/embed/abc123"},
		{"i.ytimg.com.fuzzy.replayweb.page/vi/XYZ/thumbnail.jpg", "i.ytimg.com/vi/XYZ/thumbnail.jpg"},
		{"youtube.fuzzy.replayweb.page/videoplayback?id=ABC123", "googlevideo.com/videoplayback?id=ABC123"},
		{"youtube.fuzzy.replayweb.page/get_video_info?video_id=XYZ", "www.youtube.com/get_video_info?video_id=XYZ"},
		{"youtube.fuzzy.replayweb.page/youtubei/v1/foo?videoId=xyz", "www.youtube.com/youtubei/v1/foo?videoId=xyz"},
		{"vimeo-cdn.fuzzy.replayweb.page/path/to/file.mp4?range=0-100", "vod.akamaized.net/path/to/file.mp4?range=0-100"},
		{"vimeo-cdn.fuzzy.replayweb.page/123/456/file.mp4", "vod.akamaized.net/123/456/file.mp4"},
		{"vimeo.fuzzy.replayweb.page/video/123456", "player.vimeo.com/video/123456"},
		{"i.vimeocdn.fuzzy.replayweb.page/video/789/image.jpg", "i.vimeocdn.com/video/789/image.jpg"},
		{"cheatography.com.fuzzy.replayweb.page/scripts/xyz.js?v=42", "cheatography.com/scripts/xyz.js?v=42"},
		{"blogger.googleusercontent.com.fuzzy.replayweb.page/img/a/b.jpg.resized", "blogger.googleusercontent.com/img/a/b.jpg"},
		{"example.com/no-match", "example.com/no-match"},
	}
	for _, tc := range def {
		if got := Defuzzify(tc.in); got != tc.want {
			t.Errorf("Defuzzify(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDenormalizeURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"-/youtube.fuzzy.replayweb.page/embed/abc123", "https://www.youtube.com/embed/abc123"},
		{"-/example.com/foo%2Fbar?x=a+b", "https://example.com/foo%2Fbar?x=a%2Bb"},
		{"-/example.com/_../x", "https://example.com/../x"},
		{"-/example.com/", "https://example.com/"},
	}
	for _, tc := range cases {
		got, err := DenormalizeURL(types.ZimPath(tc.in))
		if err != nil || string(got) != tc.want {
			t.Errorf("DenormalizeURL(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	if _, err := DenormalizeURL(types.ZimPath("_zim_static/wombat.js")); err == nil {
		t.Error("DenormalizeURL(unmarked): want error")
	}
}

func TestValidity(t *testing.T) {
	if err := CheckHttpUrlValidity("https://example.com/a"); err != nil {
		t.Errorf("valid HttpUrl: %v", err)
	}
	for _, bad := range []string{"https://EXAMPLE.com/", "ftp://example.com/", "https:///x", "/relative"} {
		if err := CheckHttpUrlValidity(bad); err == nil {
			t.Errorf("CheckHttpUrlValidity(%q): want error", bad)
		}
	}
	for _, good := range []string{"-/example.com/a", "example.com/a", "_zim_static/wombat.js", "-/"} {
		if err := CheckZimPathValidity(good); err != nil {
			t.Errorf("CheckZimPathValidity(%q): %v", good, err)
		}
	}
	for _, bad := range []string{"https://example.com/a", "//example.com/a", "//user@example.com/a", "//user:pw@example.com/a"} {
		if err := CheckZimPathValidity(bad); err == nil {
			t.Errorf("CheckZimPathValidity(%q): want error", bad)
		}
	}
}

func TestConstructor(t *testing.T) {
	r := mustRewriter(t, "https://example.com/dir/page.html", nil, nil)
	if r.ArticleURL() != "https://example.com/dir/page.html" {
		t.Errorf("ArticleURL = %q", r.ArticleURL())
	}
	if r.ArticlePath() != "-/example.com/dir/page.html" {
		t.Errorf("ArticlePath = %q", r.ArticlePath())
	}
	if _, err := NewArticleURLRewriter("https://EXAMPLE.com/", nil, nil); err == nil {
		t.Error("bad article URL: want error")
	}
	if _, err := NewArticleURLRewriter("/relative", nil, nil); err == nil {
		t.Error("relative article URL: want error")
	}
}

func TestRewrite(t *testing.T) {
	existing := map[types.ZimPath]struct{}{"-/example.com/dir/img.png": {}}
	missing := map[types.ZimPath]struct{}{}
	r := mustRewriter(t, "https://example.com/dir/page.html", existing, missing)

	cases := []struct {
		name       string
		item       string
		base       *string
		all        bool
		wantAbs    string
		wantRew    string
		wantZim    string
		wantHasZim bool
	}{
		{"relative up", "../up.png", nil, true, "https://example.com/up.png", "../up.png", "-/example.com/up.png", true},
		{"absolute path", "/abs.png", nil, true, "https://example.com/abs.png", "../abs.png", "-/example.com/abs.png", true},
		{"cross host with query+fragment", "https://cdn.example.com/x.css?v=1#s", nil, true,
			"https://cdn.example.com/x.css?v=1#s", "../../cdn.example.com/x.css%3Fv=1#s", "-/cdn.example.com/x.css?v=1", true},
		{"protocol relative", "//cdn.example.com/y.js", nil, true,
			"https://cdn.example.com/y.js", "../../cdn.example.com/y.js", "-/cdn.example.com/y.js", true},
		{"empty", "", nil, true, "https://example.com/dir/page.html", "page.html", "-/example.com/dir/page.html", true},
		{"query only", "?q=2", nil, true, "https://example.com/dir/page.html?q=2", "page.html%3Fq=2", "-/example.com/dir/page.html?q=2", true},
		{"trailing slash", "sub/", nil, true, "https://example.com/dir/sub/", "sub/", "-/example.com/dir/sub/", true},
		{"article dir itself", "https://example.com/dir/", nil, true, "https://example.com/dir/", "./", "-/example.com/dir/", true},
		{"existing, rewriteAll=false", "img.png", nil, false, "https://example.com/dir/img.png", "img.png", "-/example.com/dir/img.png", true},
		{"missing, rewriteAll=false", "other.png", nil, false, "https://example.com/dir/other.png", "https://example.com/dir/other.png", "-/example.com/dir/other.png", true},
		{"standalone fragment", "#frag", nil, true, "https://example.com/dir/page.html#frag", "#frag", "", false},
		{"mailto scheme", "mailto:a@b.com", nil, true, "mailto:a@b.com", "mailto:a@b.com", "", false},
		{"data scheme", "data:image/png;base64,AAA", nil, true, "data:image/png;base64,AAA", "data:image/png;base64,AAA", "", false},
		{"absolute base href", "img.png", new("https://example.com/base/"), true,
			"https://example.com/base/img.png", "../base/img.png", "-/example.com/base/img.png", true},
		{"relative base href", "a.png", new("sub/"), true,
			"https://example.com/dir/sub/a.png", "sub/a.png", "-/example.com/dir/sub/a.png", true},
		// Fail-open: upper-case host fails HttpUrl validation, stripped
		// original is kept, absolute URL was already computed.
		{"fail open uppercase host", "  https://EXAMPLE.com/bad  ", nil, true,
			"https://EXAMPLE.com/bad", "https://EXAMPLE.com/bad", "", false},
	}
	for _, tc := range cases {
		res := r.Rewrite(tc.item, tc.base, tc.all)
		if res.AbsoluteURL != tc.wantAbs || res.RewrittenURL != tc.wantRew ||
			string(res.ZimPath) != tc.wantZim || res.HasZimPath != tc.wantHasZim {
			t.Errorf("%s: Rewrite(%q) = {Abs:%q Rew:%q Zim:%q Has:%v}, want {%q %q %q %v}",
				tc.name, tc.item, res.AbsoluteURL, res.RewrittenURL, res.ZimPath, res.HasZimPath,
				tc.wantAbs, tc.wantRew, tc.wantZim, tc.wantHasZim)
		}
	}
	// The missing entry was recorded exactly once.
	if _, ok := missing["-/example.com/dir/other.png"]; !ok {
		t.Errorf("missing set = %v, want other.png recorded", missing)
	}
	if _, ok := missing["-/example.com/dir/img.png"]; ok {
		t.Errorf("missing set must not contain existing img.png: %v", missing)
	}
	// Rewriting the same missing URL again does not duplicate/error.
	r.Rewrite("other.png", nil, false)
	if len(missing) != 1 {
		t.Errorf("missing set size = %d, want 1", len(missing))
	}
}

func TestRewriteNilSets(t *testing.T) {
	r := mustRewriter(t, "https://example.com/dir/page.html", nil, nil)
	// rewriteAll=false with nil existing: Python's `existing and ...` is
	// false, so the absolute URL is kept and nothing is recorded.
	res := r.Rewrite("img.png", nil, false)
	if res.RewrittenURL != "https://example.com/dir/img.png" || !res.HasZimPath {
		t.Errorf("nil existing Rewrite = %+v", res)
	}
	res = r.Rewrite("img.png", nil, true)
	if res.RewrittenURL != "img.png" {
		t.Errorf("rewriteAll Rewrite = %+v", res)
	}
}

func TestGetItemPath(t *testing.T) {
	r := mustRewriter(t, "https://example.com/dir/page.html", nil, nil)
	cases := []struct {
		item string
		base *string
		want string
	}{
		{"img.png", nil, "-/example.com/dir/img.png"},
		{"../up.png", nil, "-/example.com/up.png"},
		{"a.png", new("sub/"), "-/example.com/dir/sub/a.png"},
		{"https://cdn.example.com/x.css?v=1#s", nil, "-/cdn.example.com/x.css?v=1"},
	}
	for _, tc := range cases {
		got, err := r.GetItemPath(tc.item, tc.base)
		if err != nil || string(got) != tc.want {
			t.Errorf("GetItemPath(%q) = %q, %v; want %q", tc.item, got, err, tc.want)
		}
	}
	if _, err := r.GetItemPath("https://EXAMPLE.com/x", nil); err == nil {
		t.Error("GetItemPath uppercase host: want error")
	}
}

func TestGetDocumentURI(t *testing.T) {
	r := mustRewriter(t, "https://example.com/dir/page.html", nil, nil)
	cases := []struct {
		path     string
		fragment string
		want     string
	}{
		// safe="/=," — "?", "&", " " quoted; "=", "," kept.
		{"-/example.com/x y/z?a=b,c=d&e=f", "frag", "../x%20y/z%3Fa=b,c=d%26e=f#frag"},
		{"-/example.com/dir/", "", "./"},
		{"-/", "", "../../"},
		{"-/example.com/dir/page.html", "", "page.html"},
		// A literal "#" inside a ZIM path is data, not a delimiter.
		{"-/example.com/a#b", "", "../a%23b"},
	}
	for _, tc := range cases {
		if got := r.GetDocumentURI(types.ZimPath(tc.path), tc.fragment); got != tc.want {
			t.Errorf("GetDocumentURI(%q, %q) = %q, want %q", tc.path, tc.fragment, got, tc.want)
		}
	}
}
