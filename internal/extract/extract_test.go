package extract

import (
	"testing"

	"github.com/MCSeekeri/scp-offline/internal/model"
)

func indexFound(list []Discovered) map[string]string {
	m := make(map[string]string, len(list))
	for _, d := range list {
		m[d.URL] = d.Kind
	}
	return m
}

func TestFromHTMLExternalImagesAndAssets(t *testing.T) {
	page := "https://scp-wiki-cn.wikidot.com/scp-173"
	html := `<!doctype html><html><head>
<link rel="stylesheet" href="https://fonts.googleapis.com/earlyaccess/nanumgothic.css">
<script src="https://d3g0gp89917ko0.cloudfront.net/v--x/common.js"></script>
<style>.hero{background-image:url("/local--files/scp-173/bg.png")}</style>
</head><body>
<img src="https://cdn.example.net/photo.jpg">
<img data-src="//img.example.org/lazy.png" srcset="https://cdn.example.net/a.webp 1x, https://cdn.example.net/b.png 2x">
<img data-bg="https://ext.example/bg-lazy.jpg">
<picture><source srcset="https://cdn.example.net/c.avif 1x"></picture>
<div style="background:url(https://ext.example/bg.gif)"></div>
<svg><use href="/icons/sprite.svg#icon"></use></svg>
<video src="https://media.example/clip.mp4" poster="https://cdn.example.net/poster.jpg"><source src="https://media.example/clip.webm"></video>
<audio src="https://media.example/sound.mp3"></audio>
<noscript><img src="https://cdn.example.net/noscript.png"></noscript>
<a href="https://scp-wiki-cn.wikidot.com/local--files/scp-173/original.jpg">full</a>
<a href="http://scp-wiki-cn.wikidot.com/scp-173/offset/1">next iteration (http upgraded)</a>
<a href="/scp-173/offset/1/page2_limit/1">multi-arg iteration</a>
<a href="https://other.example/scp-173/offset/2">external offset page</a>
<a href="https://scp-wiki-cn.wikidot.com/scp-174">another page (not a resource)</a>
<script>
window.banner = "https://giphy.example/anim.gif";
var eff = "/effects/particles.json";
var lib = "https://cdn.example.net/effect.js";
var snd = "./sound.mp3";
ga.src = ('https:' == document.location.protocol ? 'https://' : 'http://') + 'stats.g.doubleclick.net/dc.js';
</script>
<iframe src="https://video.example/embed/1"></iframe>
</body></html>`
	got := indexFound(FromHTML(page, []byte(html)))

	want := map[string]string{
		"https://fonts.googleapis.com/earlyaccess/nanumgothic.css":          model.KindCSS,
		"https://d3g0gp89917ko0.cloudfront.net/v--x/common.js":              model.KindJS,
		"https://scp-wiki-cn.wikidot.com/local--files/scp-173/bg.png":       model.KindImage,
		"https://cdn.example.net/photo.jpg":                                 model.KindImage,
		"https://img.example.org/lazy.png":                                  model.KindImage,
		"https://ext.example/bg-lazy.jpg":                                   model.KindImage,
		"https://cdn.example.net/a.webp":                                    model.KindImage,
		"https://cdn.example.net/b.png":                                     model.KindImage,
		"https://cdn.example.net/c.avif":                                    model.KindImage,
		"https://ext.example/bg.gif":                                        model.KindImage,
		"https://scp-wiki-cn.wikidot.com/icons/sprite.svg":                  model.KindImage,
		"https://media.example/clip.mp4":                                    model.KindVideo,
		"https://media.example/clip.webm":                                   model.KindVideo,
		"https://cdn.example.net/poster.jpg":                                model.KindImage,
		"https://media.example/sound.mp3":                                   model.KindAudio,
		"https://cdn.example.net/noscript.png":                              model.KindImage,
		"https://scp-wiki-cn.wikidot.com/local--files/scp-173/original.jpg": model.KindImage,
		"https://scp-wiki-cn.wikidot.com/scp-173/offset/1":                  model.KindPage,
		"https://scp-wiki-cn.wikidot.com/scp-173/offset/1/page2_limit/1":    model.KindPage,
		"https://giphy.example/anim.gif":                                    model.KindImage,
		"https://scp-wiki-cn.wikidot.com/effects/particles.json":            model.KindAsset,
		"https://cdn.example.net/effect.js":                                 model.KindJS,
		"https://scp-wiki-cn.wikidot.com/sound.mp3":                         model.KindAudio,
		"https://video.example/embed/1":                                     model.KindFrame,
	}
	for u, kind := range want {
		gotKind, ok := got[u]
		if !ok {
			t.Errorf("missing discovered URL %s", u)
			continue
		}
		if gotKind != kind {
			t.Errorf("URL %s kind = %q, want %q", u, gotKind, kind)
		}
	}
	for _, absent := range []string{
		"https://scp-wiki-cn.wikidot.com/scp-174",
		"https://other.example/scp-173/offset/2",
		"https://scp-wiki-cn.wikidot.com/stats.g.doubleclick.net/dc.js",
	} {
		if _, ok := got[absent]; ok {
			t.Errorf("URL %s must not be queued", absent)
		}
	}
}

func TestFromCSSCSS(t *testing.T) {
	cssURL := "https://fonts.googleapis.com/earlyaccess/nanumgothic.css"
	css := `@import url("https://fonts.googleapis.com/css2?family=Noto+Sans+SC");
@import url("data:text/css,%40font-face%7Bfont-family%3A%22ZSFT-hk%22%3Bsrc%3Aurl(%22https%3A%2F%2Ffonts.example%2Fhk.woff2%22)%20format(%22woff2%22)%7D");
@font-face{font-family:'Nanum Gothic';src:url(https://fonts.gstatic.com/s/nanumgothic/v26/a.woff) format('woff'),url(../fonts/b.woff2?v=1) format('woff2')}
.x{background:url('/local--files/page/bg.png')}`
	got := indexFound(FromCSS(cssURL, []byte(css)))
	for _, u := range []string{
		"https://fonts.googleapis.com/css2?family=Noto+Sans+SC",
		"https://fonts.gstatic.com/s/nanumgothic/v26/a.woff",
		"https://fonts.googleapis.com/fonts/b.woff2?v=1",
		"https://fonts.googleapis.com/local--files/page/bg.png",
		"https://fonts.example/hk.woff2",
	} {
		if _, ok := got[u]; !ok {
			t.Errorf("missing CSS-discovered URL %s (got %v)", u, got)
		}
	}
	if got["https://fonts.gstatic.com/s/nanumgothic/v26/a.woff"] != model.KindFont {
		t.Errorf("woff should be KindFont, got %q", got["https://fonts.gstatic.com/s/nanumgothic/v26/a.woff"])
	}
}

func TestPageLinks(t *testing.T) {
	page := "https://scp-wiki-cn.wikidot.com/"
	html := `<html><head><base href="https://scp-wiki-cn.wikidot.com/"></head><body>
<a href="/scp-series-cn">series</a>
<a href="http://scp-wiki-cn.wikidot.com/scp-173">scp (http upgraded)</a>
<a href="/scp-173">dup</a>
<a href="/random:random-scp">random</a>
<a href="/search:site?q=x">search</a>
<a href="/forum:start">forum</a>
<a href="/system:join">system</a>
<a href="/local--files/scp-173/original.jpg">image file</a>
<a href="https://other.example/scp-174">external</a>
<a href="/local--files/scp-173/file.txt">other file</a>
<a href="#frag">frag</a>
</body></html>`
	got := PageLinks(page, []byte(html))
	want := map[string]bool{
		"https://scp-wiki-cn.wikidot.com/scp-series-cn":     true,
		"https://scp-wiki-cn.wikidot.com/scp-173":           true,
		"https://scp-wiki-cn.wikidot.com/random:random-scp": true,
		"https://scp-wiki-cn.wikidot.com/search:site?q=x":   true,
		"https://scp-wiki-cn.wikidot.com/forum:start":       true,
		"https://scp-wiki-cn.wikidot.com/system:join":       true,
	}
	seen := map[string]bool{}
	for _, u := range got {
		seen[u] = true
		if !want[u] {
			t.Errorf("unexpected page link %s", u)
		}
	}
	for u := range want {
		if !seen[u] {
			t.Errorf("missing page link %s", u)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d links (%v), want %d", len(got), got, len(want))
	}
}

func TestFromHTMLAttachments(t *testing.T) {
	page := "https://scp-wiki-cn.wikidot.com/scp-173"
	html := `<html><body>
<a href="https://scp-wiki-cn.wdfiles.com/local--files/scp-173/report.pdf">pdf</a>
<a href="/local--files/scp-173/archive.zip">zip</a>
<a href="https://scp-wiki-cn.wdfiles.com/local--files/scp-173/photo.png">img</a>
<a href="/scp-174">page</a>
</body></html>`
	got := indexFound(FromHTML(page, []byte(html)))
	for u, kind := range map[string]string{
		"https://scp-wiki-cn.wdfiles.com/local--files/scp-173/report.pdf":  model.KindAsset,
		"https://scp-wiki-cn.wikidot.com/local--files/scp-173/archive.zip": model.KindAsset,
		"https://scp-wiki-cn.wdfiles.com/local--files/scp-173/photo.png":   model.KindImage,
	} {
		if got[u] != kind {
			t.Errorf("%s kind=%q want %q (all=%v)", u, got[u], kind, got)
		}
	}
	if _, ok := got["https://scp-wiki-cn.wikidot.com/scp-174"]; ok {
		t.Errorf("plain page link must not be treated as resource")
	}
}

func TestFromHTMLSrcsetParsing(t *testing.T) {
	page := "https://scp-wiki-cn.wikidot.com/scp-173"
	html := `<html><body>` +
		// Comma inside URL query must not split the candidate; 1x/2x order kept, duplicate deduplicated.
		`<img srcset="https://cdn.example.net/a.jpg?x=1,2 480w, https://cdn.example.net/b.jpg 1x, https://cdn.example.net/b.jpg 2x">` +
		// Empty fragments, stray commas and mixed whitespace (incl. tab/newline).
		"<img data-srcset=\" , , https://cdn.example.net/c.png\t1x,, https://cdn.example.net/d.png\n2x ,\">" +
		// URL terminated directly by a comma has no descriptor.
		`<img data-lazy-srcset="https://cdn.example.net/e.jpg, https://cdn.example.net/f.jpg 1x">` +
		`<picture><source srcset="https://cdn.example.net/g.avif?y=3,4 1x, https://cdn.example.net/h.avif 2x"></picture>` +
		`<img data-srcset="https://cdn.example.net/i.jpg?x=1,2 1x">` +
		// A data: candidate is skipped, but ordinary candidates in the same
		// srcset must still be discovered.
		`<img srcset="data:image/png;base64,AAAA 1x, https://cdn.example.net/after-data.jpg 2x">` +
		`</body></html>`
	gotList := FromHTML(page, []byte(html))
	got := indexFound(gotList)
	for _, u := range []string{
		"https://cdn.example.net/a.jpg?x=1,2",
		"https://cdn.example.net/b.jpg",
		"https://cdn.example.net/c.png",
		"https://cdn.example.net/d.png",
		"https://cdn.example.net/e.jpg",
		"https://cdn.example.net/f.jpg",
		"https://cdn.example.net/g.avif?y=3,4",
		"https://cdn.example.net/h.avif",
		"https://cdn.example.net/i.jpg?x=1,2",
		"https://cdn.example.net/after-data.jpg",
	} {
		if got[u] != model.KindImage {
			t.Errorf("%s kind=%q want %q (all=%v)", u, got[u], model.KindImage, got)
		}
	}
	// Duplicates (b.jpg at 1x and 2x) must be discovered once.
	count := 0
	for _, d := range gotList {
		if d.URL == "https://cdn.example.net/b.jpg" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("b.jpg discovered %d times, want 1 (all=%v)", count, gotList)
	}
	if len(gotList) != 10 {
		t.Errorf("got %d discovered, want 10 (%v)", len(gotList), gotList)
	}
}
