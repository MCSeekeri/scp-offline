package media

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func newTestService(t *testing.T, tweak func(*Config)) *Service {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	cfg := Config{
		CacheDir:       t.TempDir(),
		ImageQuality:   80,
		VideoCodec:     "hevc",
		VideoContainer: "mp4",
		VideoEncoder:   "software",
		VideoPreset:    "veryslow",
		VideoCRF:       28,
		VideoMinBytes:  1024,
		MinSavings:     0.02,
	}
	if tweak != nil {
		tweak(&cfg)
	}
	svc, err := New(cfg)
	if err != nil {
		t.Fatalf("media.New: %v", err)
	}
	return svc
}

func noisePNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	seed := uint64(0x9e3779b97f4a7c15)
	next := func() uint64 {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		return seed
	}
	for y := range 256 {
		for x := range 256 {
			r := next()
			img.SetRGBA(x, y, color.RGBA{uint8(r), uint8(r >> 8), uint8(r >> 16), 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func noiseGIFBytes(t *testing.T) []byte {
	t.Helper()
	pal := make(color.Palette, 0, 256)
	for i := range 256 {
		pal = append(pal, color.RGBA{uint8(i * 7), uint8(i * 13), uint8(i * 29), 255})
	}
	g := &gif.GIF{LoopCount: 0}
	seed := uint64(0x123456789abcdef1)
	next := func() uint64 {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		return seed
	}
	for range 3 {
		img := image.NewPaletted(image.Rect(0, 0, 160, 160), pal)
		for y := range 160 {
			for x := range 160 {
				img.SetColorIndex(x, y, uint8(next()))
			}
		}
		g.Image = append(g.Image, img)
		g.Delay = append(g.Delay, 10)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func deltaOptimizedOpaqueGIFBytes(t *testing.T) []byte {
	t.Helper()
	pal := color.Palette{
		color.RGBA{0, 0, 0, 0},
		color.RGBA{220, 40, 40, 255},
		color.RGBA{40, 80, 220, 255},
	}
	g := &gif.GIF{LoopCount: 0}
	for f := range 2 {
		img := image.NewPaletted(image.Rect(0, 0, 96, 64), pal)
		for y := range 64 {
			for x := range 96 {
				idx := uint8(1 + (x+y+f)%2)
				if f == 1 && x%2 == 0 {
					idx = 0 // delta frame: leave previous opaque pixel
				}
				img.SetColorIndex(x, y, idx)
			}
		}
		g.Image = append(g.Image, img)
		g.Delay = append(g.Delay, 10)
		g.Disposal = append(g.Disposal, gif.DisposalNone)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertWebP(t *testing.T, data []byte) {
	t.Helper()
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		t.Fatalf("output is not RIFF/WEBP (len=%d)", len(data))
	}
}

func assertAVIF(t *testing.T, data []byte) {
	t.Helper()
	if len(data) < 12 || string(data[4:8]) != "ftyp" || (!bytes.Contains(data[:min(len(data), 32)], []byte("avif")) && !bytes.Contains(data[:min(len(data), 32)], []byte("avis"))) {
		t.Fatalf("output is not AVIF (len=%d)", len(data))
	}
}

func TestProcessStaticPNGToAVIFAndContentCache(t *testing.T) {
	svc := newTestService(t, func(c *Config) {
		c.ImageCodec = "avif"
	})
	dir := t.TempDir()
	src := writeFile(t, dir, "in.png", noisePNGBytes(t))
	origSize := fileSize(t, src)
	res, err := svc.Process(context.Background(), src, "image/png", ".png")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("expected conversion, kept original: %s", res.Note)
	}
	if res.ContentType != "image/avif" || res.Ext != "avif" {
		t.Fatalf("content type/ext = %q/%q, want image/avif/avif", res.ContentType, res.Ext)
	}
	if res.Size >= origSize {
		t.Fatalf("converted size %d not smaller than original %d", res.Size, origSize)
	}
	assertAVIF(t, mustRead(t, res.OutputPath))

	// Same bytes under another path must hit the content-addressed cache.
	src2 := writeFile(t, dir, "copy.png", mustRead(t, src))
	res2, err := svc.Process(context.Background(), src2, "image/png", ".png")
	if err != nil {
		t.Fatal(err)
	}
	if res2.UseOriginal || res2.OutputPath != res.OutputPath || res2.Size != res.Size {
		t.Fatalf("expected cache hit, got %+v vs %+v", res2, res)
	}
}

func TestAdaptiveImagePicksSmallerCodec(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "in.png", noisePNGBytes(t))
	cfg := func(codec string) *Service {
		return newTestService(t, func(c *Config) {
			c.ImageCodec = codec
			c.MinSavings = 0.001
		})
	}
	aRes, err := cfg("avif").Process(context.Background(), src, "image/png", ".png")
	if err != nil {
		t.Fatal(err)
	}
	wRes, err := cfg("webp").Process(context.Background(), src, "image/png", ".png")
	if err != nil {
		t.Fatal(err)
	}
	if aRes.UseOriginal || wRes.UseOriginal {
		t.Fatalf("both explicit encoders should beat source for this fixture: avif=%+v webp=%+v", aRes, wRes)
	}
	wantType, wantSize := "image/avif", aRes.Size
	if wRes.Size < aRes.Size {
		wantType, wantSize = "image/webp", wRes.Size
	}
	autoRes, err := cfg("auto").Process(context.Background(), src, "image/png", ".png")
	if err != nil {
		t.Fatal(err)
	}
	if autoRes.UseOriginal || autoRes.ContentType != wantType || autoRes.Size != wantSize {
		t.Fatalf("auto chose %+v, want %s size %d (avif=%d webp=%d)", autoRes, wantType, wantSize, aRes.Size, wRes.Size)
	}
}

func TestProcessStaticPNGWithCWebP(t *testing.T) {
	cwebp, err := exec.LookPath("cwebp")
	if err != nil {
		t.Skip("cwebp not installed")
	}
	svc := newTestService(t, func(c *Config) {
		c.CWebP = cwebp
		c.ImageCodec = "webp"
		c.MinSavings = 0.001
	})
	dir := t.TempDir()
	src := writeFile(t, dir, "in.png", noisePNGBytes(t))
	origSize := fileSize(t, src)
	res, err := svc.Process(context.Background(), src, "image/png", ".png")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("expected cwebp conversion, kept original: %s", res.Note)
	}
	if res.ContentType != "image/webp" || res.Size >= origSize {
		t.Fatalf("unexpected cwebp result: %+v", res)
	}
	assertWebP(t, mustRead(t, res.OutputPath))
}

func transparentGIFBytes(t *testing.T) []byte {
	t.Helper()
	pal := color.Palette{
		color.RGBA{0, 0, 0, 0},
		color.RGBA{220, 40, 40, 255},
		color.RGBA{40, 80, 220, 255},
	}
	g := &gif.GIF{LoopCount: 0}
	for f := range 2 {
		img := image.NewPaletted(image.Rect(0, 0, 96, 64), pal)
		for y := range 64 {
			for x := range 96 {
				if (x+y+f*8)%4 == 0 {
					img.SetColorIndex(x, y, 0)
				} else {
					img.SetColorIndex(x, y, uint8(1+f))
				}
			}
		}
		g.Image = append(g.Image, img)
		g.Delay = append(g.Delay, 10)
		g.Disposal = append(g.Disposal, gif.DisposalBackground)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestProcessTransparentAnimatedGIFKeepsAlphaAndFrames(t *testing.T) {
	svc := newTestService(t, func(c *Config) { c.MinSavings = 0.001 })
	dir := t.TempDir()
	src := writeFile(t, dir, "anim-alpha.gif", transparentGIFBytes(t))
	res, err := svc.Process(context.Background(), src, "image/gif", ".gif")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("transparent animated GIF should convert; kept original: %s", res.Note)
	}
	assertWebP(t, mustRead(t, res.OutputPath))
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name,pix_fmt", "-of", "default=nw=1", res.OutputPath).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe animated alpha: %v (%s)", err, out)
	}
	s := string(out)
	if !strings.Contains(s, "codec_name=webp") && !strings.Contains(s, "codec_name=webp_anim") {
		t.Fatalf("unexpected animated webp codec: %s", s)
	}
	pix := ""
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, "pix_fmt=") {
			pix = strings.TrimPrefix(line, "pix_fmt=")
		}
	}
	if !hasAlphaPixFmt(pix) {
		t.Fatalf("transparent animated GIF lost alpha: pix_fmt=%q (%s)", pix, s)
	}
}

func transparentPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 96, 96))
	for y := range 96 {
		for x := range 96 {
			img.SetRGBA(x, y, color.RGBA{uint8(x * 2), uint8(y * 2), 128, uint8((x + y) % 256)})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestProcessTransparentPNGKeepsAlpha(t *testing.T) {
	svc := newTestService(t, func(c *Config) { c.MinSavings = 0.001 })
	dir := t.TempDir()
	src := writeFile(t, dir, "transparent.png", transparentPNGBytes(t))
	res, err := svc.Process(context.Background(), src, "image/png", ".png")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("transparent PNG should convert; kept original: %s", res.Note)
	}
	if res.ContentType != "image/webp" && res.ContentType != "image/avif" {
		t.Fatalf("transparent PNG target = %q, want image/webp or image/avif", res.ContentType)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=pix_fmt", "-of", "default=nw=1:nk=1", res.OutputPath).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe alpha: %v (%s)", err, out)
	}
	if res.ContentType == "image/webp" && !strings.Contains(strings.ToLower(strings.TrimSpace(string(out))), "a") {
		t.Fatalf("transparent WebP lost alpha: pix_fmt=%q", strings.TrimSpace(string(out)))
	}
}

func testAVIFEnc(t *testing.T) string {
	t.Helper()
	avifenc := os.Getenv("AVIFENC")
	if avifenc == "" {
		p, err := exec.LookPath("avifenc")
		if err != nil {
			t.Skip("avifenc not installed (set AVIFENC or PATH)")
		}
		avifenc = p
	}
	return avifenc
}

func assertAVIFHasAlpha(t *testing.T, avifenc, path string) {
	t.Helper()
	avifdec := filepath.Join(filepath.Dir(avifenc), "avifdec")
	if _, err := os.Stat(avifdec); err != nil {
		t.Skipf("avifdec not alongside avifenc: %v", err)
	}
	out, err := exec.Command(avifdec, "--info", path).CombinedOutput()
	if err != nil {
		t.Fatalf("avifdec --info: %v (%s)", err, out)
	}
	s := string(out)
	if !strings.Contains(s, "Alpha          :") || strings.Contains(s, "Alpha          : Absent") {
		t.Fatalf("AVIF lost alpha: %s", s)
	}
}

func TestProcessTransparentPNGToAVIFAlpha(t *testing.T) {
	avifenc := testAVIFEnc(t)
	svc := newTestService(t, func(c *Config) {
		c.AvifEnc = avifenc
		c.ImageCodec = "avif"
		c.MinSavings = 0.001
	})
	dir := t.TempDir()
	src := writeFile(t, dir, "transparent.png", transparentPNGBytes(t))
	res, err := svc.Process(context.Background(), src, "image/png", ".png")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("transparent PNG should become AVIF; kept original: %s", res.Note)
	}
	if res.ContentType != "image/avif" {
		t.Fatalf("content type = %q, want image/avif", res.ContentType)
	}
	assertAVIFHasAlpha(t, avifenc, res.OutputPath)
}

func transparentNoiseGIFBytes(t *testing.T) []byte {
	t.Helper()
	pal := make(color.Palette, 0, 256)
	pal = append(pal, color.RGBA{0, 0, 0, 0})
	for i := 1; i < 256; i++ {
		pal = append(pal, color.RGBA{uint8(i * 7), uint8(i * 13), uint8(i * 29), 255})
	}
	g := &gif.GIF{LoopCount: 0}
	for f := range 12 {
		img := image.NewPaletted(image.Rect(0, 0, 192, 192), pal)
		for y := range 192 {
			for x := range 192 {
				if x < 8 || y < 8 {
					img.SetColorIndex(x, y, 0)
				} else {
					idx := uint8((x*255/192 + y*255/192 + f*17) % 255)
					img.SetColorIndex(x, y, 1+idx)
				}
			}
		}
		g.Image = append(g.Image, img)
		g.Delay = append(g.Delay, 10)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestProcessTransparentAnimatedGIFToAVIFAlpha(t *testing.T) {
	avifenc := testAVIFEnc(t)
	svc := newTestService(t, func(c *Config) {
		c.AvifEnc = avifenc
		c.ImageCodec = "avif"
		c.MinSavings = 0.001
	})
	dir := t.TempDir()
	src := writeFile(t, dir, "anim-alpha.gif", transparentNoiseGIFBytes(t))
	res, err := svc.Process(context.Background(), src, "image/gif", ".gif")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("transparent animated GIF should become AVIF; kept original: %s", res.Note)
	}
	if res.ContentType != "image/avif" {
		t.Fatalf("content type = %q, want image/avif (note=%s)", res.ContentType, res.Note)
	}
	assertAVIFHasAlpha(t, avifenc, res.OutputPath)
}

func TestWrongSuffixAndGenericMIMEStillConvert(t *testing.T) {
	dir := t.TempDir()
	svg := func(codec string) *Service {
		return newTestService(t, func(c *Config) {
			c.ImageCodec = codec
			c.MinSavings = 0.001
		})
	}
	// PNG bytes with a misleading .webp suffix must not short-circuit.
	wrongExt := writeFile(t, dir, "in.webp", noisePNGBytes(t))
	res, err := svg("webp").Process(context.Background(), wrongExt, "image/png", ".webp")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal || res.ContentType != "image/webp" {
		t.Fatalf("PNG with .webp suffix was skipped: %+v", res)
	}
	// Generic MIME with an unhelpful suffix must be sniffed by magic bytes.
	generic := writeFile(t, dir, "payload.bin", noisePNGBytes(t))
	res2, err := svg("webp").Process(context.Background(), generic, "application/octet-stream", ".bin")
	if err != nil {
		t.Fatal(err)
	}
	if res2.UseOriginal || res2.ContentType != "image/webp" {
		t.Fatalf("generic-MIME PNG was not sniffed/converted: %+v", res2)
	}
	if !Candidate("application/octet-stream", ".bin") {
		t.Fatal("generic MIME must be passed to Process for magic sniffing")
	}
}

func TestAnimatedImageDetection(t *testing.T) {
	cases := []struct {
		name string
		vs   *probeStream
		want bool
	}{
		{"gif-many", &probeStream{CodecName: "gif", NbFrames: 3}, true},
		{"gif-unknown-frames", &probeStream{CodecName: "gif", NbFrames: 0}, true},
		{"gif-single", &probeStream{CodecName: "gif", NbFrames: 1}, false},
		{"apng-unknown", &probeStream{CodecName: "apng", NbFrames: 0}, true},
		{"webp-anim", &probeStream{CodecName: "webp_anim"}, true},
		{"webp-static", &probeStream{CodecName: "webp"}, false},
	}
	for _, tc := range cases {
		if got := isAnimatedImage(tc.vs); got != tc.want {
			t.Errorf("%s: isAnimatedImage=%v want %v", tc.name, got, tc.want)
		}
	}
}

func TestProcessAnimatedGIFToAnimatedWebP(t *testing.T) {
	svc := newTestService(t, func(c *Config) {
		c.ImageCodec = "webp"
		c.MinSavings = 0.001
	})
	dir := t.TempDir()
	src := writeFile(t, dir, "anim.gif", noiseGIFBytes(t))
	res, err := svc.Process(context.Background(), src, "image/gif", ".gif")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("expected animated webp conversion, kept original: %s", res.Note)
	}
	if res.ContentType != "image/webp" {
		t.Fatalf("content type = %q", res.ContentType)
	}
	assertWebP(t, mustRead(t, res.OutputPath))
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name", "-of", "default=nw=1:nk=1", res.OutputPath).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe output: %v (%s)", err, out)
	}
	if strings.TrimSpace(string(out)) != "webp_anim" {
		t.Fatalf("expected animated webp codec, got %q", strings.TrimSpace(string(out)))
	}
}

func TestGIFTransparencyDetection(t *testing.T) {
	dir := t.TempDir()
	opaque := writeFile(t, dir, "opaque.gif", noiseGIFBytes(t))
	if gifHasVisibleTransparency(opaque) {
		t.Fatal("opaque GIF falsely detected as transparent")
	}
	alpha := writeFile(t, dir, "alpha.gif", transparentGIFBytes(t))
	if !gifHasVisibleTransparency(alpha) {
		t.Fatal("transparent GIF not detected")
	}
	delta := writeFile(t, dir, "delta.gif", deltaOptimizedOpaqueGIFBytes(t))
	if gifHasVisibleTransparency(delta) {
		t.Fatal("opaque delta-optimized GIF falsely treated as transparent")
	}
}

func TestAnimatedOpaqueGIFPrefersAVIFWhenAvailable(t *testing.T) {
	avifenc := os.Getenv("AVIFENC")
	if avifenc == "" {
		p, err := exec.LookPath("avifenc")
		if err != nil {
			t.Skip("avifenc not installed (set AVIFENC or PATH)")
		}
		avifenc = p
	}
	svc := newTestService(t, func(c *Config) {
		c.AvifEnc = avifenc
		c.ImageCodec = "auto"
		c.MinSavings = 0.001
	})
	dir := t.TempDir()
	src := writeFile(t, dir, "anim.gif", noiseGIFBytes(t))
	res, err := svc.Process(context.Background(), src, "image/gif", ".gif")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("opaque animated GIF should become AVIF; kept original: %s", res.Note)
	}
	if res.ContentType != "image/avif" || res.Ext != "avif" {
		t.Fatalf("content type/ext = %q/%q, want image/avif/avif (note=%s)",
			res.ContentType, res.Ext, res.Note)
	}
	output := mustRead(t, res.OutputPath)
	assertAVIF(t, output)
	if !bytes.Contains(output[:min(len(output), 64)], []byte("avis")) {
		t.Fatalf("animated AVIF lacks avis brand")
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name", "-of", "default=nw=1", res.OutputPath).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe animated avif: %v (%s)", err, out)
	}
	if !strings.Contains(string(out), "codec_name=av1") {
		t.Fatalf("unexpected animated avif codec: %s", out)
	}
}

func TestProcessVideo(t *testing.T) {
	svc := newTestService(t, func(c *Config) { c.MinSavings = 0.01 })
	dir := t.TempDir()

	mp4 := genVideo(t, dir, "in.mp4",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=10:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:v", "libx264", "-crf", "16", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest")
	res, err := svc.Process(context.Background(), mp4, "video/mp4", ".mp4")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("expected mp4 transcode, kept original: %s", res.Note)
	}
	if res.ContentType != "video/mp4" || fileSize(t, res.OutputPath) >= fileSize(t, mp4) {
		t.Fatalf("unexpected mp4 result: %+v", res)
	}
	if ftyp := mustRead(t, res.OutputPath); len(ftyp) < 12 || string(ftyp[4:8]) != "ftyp" {
		t.Fatalf("output is not MP4")
	}
	if w, h := videoDims(t, res.OutputPath); w != 640 || h != 360 {
		t.Fatalf("mp4 resolution changed: %dx%d, want 640x360", w, h)
	}
	if codec, tag := videoCodecTag(t, res.OutputPath); codec != "hevc" || tag != "hvc1" {
		t.Fatalf("mp4 output codec/tag = %s/%s, want hevc/hvc1", codec, tag)
	}

	// WebM/VP9 is converted to HEVC/AAC MP4 for Kiwix/Apple compatibility,
	// preserving the original 320x240 resolution.
	webm := genVideo(t, dir, "in.webm",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=1",
		"-c:v", "libvpx-vp9", "-crf", "30", "-b:v", "0", "-deadline", "realtime", "-cpu-used", "8", "-an")
	res2, err := svc.Process(context.Background(), webm, "video/webm", ".webm")
	if err != nil {
		t.Fatal(err)
	}
	if res2.UseOriginal {
		t.Fatalf("expected webm->mp4 transcode, kept original: %s", res2.Note)
	}
	if res2.ContentType != "video/mp4" || res2.Ext != "mp4" {
		t.Fatalf("unexpected webm result: %+v", res2)
	}
	if ftyp := mustRead(t, res2.OutputPath); len(ftyp) < 12 || string(ftyp[4:8]) != "ftyp" {
		t.Fatalf("webm output is not MP4")
	}
	if w, h := videoDims(t, res2.OutputPath); w != 320 || h != 240 {
		t.Fatalf("webm resolution changed: %dx%d, want 320x240", w, h)
	}
	if codec, tag := videoCodecTag(t, res2.OutputPath); codec != "hevc" || tag != "hvc1" {
		t.Fatalf("webm output codec/tag = %s/%s, want hevc/hvc1", codec, tag)
	}
}

func TestProcessVideoCodecs(t *testing.T) {
	dir := t.TempDir()
	src := genVideo(t, dir, "in.mp4",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=0.6",
		"-c:v", "libx264", "-crf", "16", "-pix_fmt", "yuv420p", "-an")
	for _, tc := range []struct{ codec, preset, wantCodec, wantTag string }{
		{"h264", "veryfast", "h264", "avc1"},
		{"hevc", "veryfast", "hevc", "hvc1"},
		{"av1", "8", "av1", "av01"},
	} {
		t.Run(tc.codec, func(t *testing.T) {
			svc := newTestService(t, func(c *Config) {
				c.VideoCodec = tc.codec
				c.VideoPreset = tc.preset
				c.MinSavings = 0.001
			})
			res, err := svc.Process(context.Background(), src, "video/mp4", ".mp4")
			if err != nil {
				t.Fatal(err)
			}
			if tc.codec == "h264" {
				if !res.UseOriginal || res.Note != "already compatible" {
					t.Fatalf("h264 source should be kept (already compatible), got %+v", res)
				}
				return
			}
			if res.UseOriginal {
				t.Fatalf("expected %s conversion, kept original: %s", tc.codec, res.Note)
			}
			if codec, tag := videoCodecTag(t, res.OutputPath); codec != tc.wantCodec || tag != tc.wantTag {
				t.Fatalf("codec/tag = %s/%s, want %s/%s", codec, tag, tc.wantCodec, tc.wantTag)
			}
			if w, h := videoDims(t, res.OutputPath); w != 320 || h != 240 {
				t.Fatalf("resolution changed: %dx%d", w, h)
			}
		})
	}
}

func TestProcessVideoContainerWebM(t *testing.T) {
	dir := t.TempDir()
	src := genVideo(t, dir, "in.mp4",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=0.6",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.6",
		"-c:v", "libx264", "-crf", "16", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest")
	svc := newTestService(t, func(c *Config) {
		c.VideoCodec = "av1"
		c.VideoContainer = "webm"
		c.VideoPreset = "8"
		c.MinSavings = 0.001
	})
	res, err := svc.Process(context.Background(), src, "video/mp4", ".mp4")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("expected av1/webm conversion, kept original: %s", res.Note)
	}
	if res.ContentType != "video/webm" || res.Ext != "webm" {
		t.Fatalf("unexpected webm result: %+v", res)
	}
	if data := mustRead(t, res.OutputPath); len(data) < 4 || data[0] != 0x1a || data[1] != 0x45 || data[2] != 0xdf || data[3] != 0xa3 {
		t.Fatalf("output is not WebM (missing EBML header)")
	}
	if codec, _ := videoCodecTag(t, res.OutputPath); codec != "av1" {
		t.Fatalf("webm video codec = %q, want av1", codec)
	}
	if w, h := videoDims(t, res.OutputPath); w != 320 || h != 240 {
		t.Fatalf("resolution changed: %dx%d", w, h)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name", "-of", "default=nw=1:nk=1", res.OutputPath).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "opus" {
		t.Fatalf("webm audio codec = %q, want opus (%v)", strings.TrimSpace(string(out)), err)
	}
}

func TestProcessVideoOddDimensionsPad(t *testing.T) {
	dir := t.TempDir()
	src := genVideo(t, dir, "odd.mp4",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=0.6",
		"-vf", "scale=321:241:flags=neighbor,format=yuv444p",
		"-c:v", "libx264", "-pix_fmt", "yuv444p", "-crf", "10", "-an")
	svc := newTestService(t, func(c *Config) {
		c.VideoCodec = "hevc"
		c.VideoContainer = "mp4"
		c.VideoEncoder = "software"
		c.VideoPreset = "veryfast"
		c.MinSavings = 0.001
	})
	res, err := svc.Process(context.Background(), src, "video/mp4", ".mp4")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("expected odd-resolution video transcoded with padding, kept original: %s", res.Note)
	}
	if w, h := videoDims(t, res.OutputPath); w != 322 || h != 242 {
		t.Fatalf("padded dims = %dx%d, want 322x242", w, h)
	}
	if !strings.Contains(res.Note, "padded 321x241->322x242") {
		t.Fatalf("unexpected note: %s", res.Note)
	}
}

func TestProcessVideoAlreadyCompatibleSkips(t *testing.T) {
	dir := t.TempDir()
	src := genVideo(t, dir, "already.webm",
		"-f", "lavfi", "-i", "testsrc2=size=160x120:rate=10:duration=0.4",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.4",
		"-c:v", "libsvtav1", "-preset", "12", "-crf", "45", "-pix_fmt", "yuv420p",
		"-c:a", "libopus", "-b:a", "32k", "-shortest")
	svc := newTestService(t, func(c *Config) {
		c.VideoCodec = "av1"
		c.VideoContainer = "webm"
		c.VideoEncoder = "software"
		c.VideoPreset = "8"
		c.VideoMinBytes = 1
		c.MinSavings = 0.001
	})
	res, err := svc.Process(context.Background(), src, "video/webm", ".webm")
	if err != nil {
		t.Fatal(err)
	}
	if !res.UseOriginal || res.Note != "already compatible" {
		t.Fatalf("compatible AV1/WebM/Opus was re-encoded: %+v", res)
	}
}

func TestNextGenDefaults(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	svc, err := New(Config{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if svc.cfg.ImageCodec != "auto" || svc.cfg.AudioCodec != "opus" ||
		svc.cfg.VideoCodec != "av1" || svc.cfg.VideoContainer != "webm" ||
		svc.cfg.VideoEncoder != "software" {
		t.Fatalf("unexpected next-gen defaults: %+v", svc.cfg)
	}
	if svc.cfg.VideoPreset != "3" {
		t.Fatalf("SVT-AV1 default preset = %q, want 3", svc.cfg.VideoPreset)
	}
	if svc.cfg.ImagePreset != "4" {
		t.Fatalf("AVIF default preset = %q, want 4", svc.cfg.ImagePreset)
	}
	if got := imageCRF(80); got != 31 {
		t.Fatalf("imageCRF(80) = %d, want 31", got)
	}
	// Legacy codecs still default to MP4/AAC-compatible container.
	legacy, err := New(Config{CacheDir: t.TempDir(), VideoCodec: "hevc", Disabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if legacy.cfg.VideoContainer != "mp4" {
		t.Fatalf("hevc default container = %q, want mp4", legacy.cfg.VideoContainer)
	}
}

func TestInvalidVideoOptions(t *testing.T) {
	if _, err := New(Config{CacheDir: t.TempDir(), VideoCodec: "hevc", VideoContainer: "webm"}); err == nil {
		t.Fatal("webm with hevc must be rejected")
	}
	if _, err := New(Config{CacheDir: t.TempDir(), VideoCodec: "av1", VideoContainer: "mkv"}); err == nil {
		t.Fatal("mkv container must be rejected")
	}
	if _, err := New(Config{CacheDir: t.TempDir(), VideoCodec: "hevc", VideoEncoder: "nvenc", VideoPreset: "veryslow"}); err == nil {
		t.Fatal("nvenc with x265 preset must be rejected")
	}
}

func TestProcessVideoNVENC(t *testing.T) {
	svc, err := New(Config{
		CacheDir:       t.TempDir(),
		ImageQuality:   80,
		VideoCodec:     "hevc",
		VideoContainer: "mp4",
		VideoEncoder:   "nvenc",
		VideoPreset:    "p7",
		VideoCRF:       28,
		VideoMinBytes:  1024,
		MinSavings:     0.02,
	})
	if err != nil {
		t.Skipf("NVENC unavailable: %v", err)
	}
	dir := t.TempDir()
	src := genVideo(t, dir, "in.mp4",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=0.6",
		"-c:v", "libx264", "-crf", "16", "-pix_fmt", "yuv420p", "-an")
	res, err := svc.Process(context.Background(), src, "video/mp4", ".mp4")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("expected NVENC conversion, kept original: %s", res.Note)
	}
	if codec, tag := videoCodecTag(t, res.OutputPath); codec != "hevc" || tag != "hvc1" {
		t.Fatalf("codec/tag = %s/%s, want hevc/hvc1", codec, tag)
	}
	if w, h := videoDims(t, res.OutputPath); w != 320 || h != 240 {
		t.Fatalf("resolution changed: %dx%d", w, h)
	}
}

func TestVideoKeepsOriginalWhenLarger(t *testing.T) {
	svc := newTestService(t, func(c *Config) {
		c.VideoCodec = "hevc"
		c.VideoPreset = "veryfast"
		c.MinSavings = 0.02
	})
	dir := t.TempDir()
	// Already tiny/low-bitrate H.264 video: HEVC re-encode is expected to be
	// larger, so the original must be kept.
	src := genVideo(t, dir, "tiny.mp4",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=0.6",
		"-c:v", "libx264", "-crf", "45", "-pix_fmt", "yuv420p", "-an")
	res, err := svc.Process(context.Background(), src, "video/mp4", ".mp4")
	if err != nil {
		t.Fatal(err)
	}
	if !res.UseOriginal {
		t.Fatalf("expected original to be kept when conversion is not smaller: %+v", res)
	}
}

func TestProcessAudio(t *testing.T) {
	svc := newTestService(t, nil)
	dir := t.TempDir()
	wav := genVideo(t, dir, "in.wav",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2:sample_rate=44100",
		"-c:a", "pcm_s16le")
	res, err := svc.Process(context.Background(), wav, "audio/wav", ".wav")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal {
		t.Fatalf("expected wav->opus transcode, kept original: %s", res.Note)
	}
	if res.ContentType != "audio/ogg" || res.Ext != "opus" {
		t.Fatalf("unexpected audio result: %+v", res)
	}
	if size := fileSize(t, res.OutputPath); size >= fileSize(t, wav) {
		t.Fatalf("converted audio size %d not smaller than wav %d", size, fileSize(t, wav))
	}
	if data := mustRead(t, res.OutputPath); len(data) < 4 || !bytes.HasPrefix(data, []byte("OggS")) {
		t.Fatalf("audio output is not Ogg Opus")
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name", "-of", "default=nw=1:nk=1", res.OutputPath).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "opus" {
		t.Fatalf("expected opus codec, got %q (%v)", strings.TrimSpace(string(out)), err)
	}
}

func TestProcessAudioDoesNotExpandOpus(t *testing.T) {
	svc := newTestService(t, nil)
	dir := t.TempDir()
	// Low-bitrate MP3 with container overhead; Opus at a capped bitrate must
	// never enlarge it. If conversion is not beneficial it stays original.
	mp3 := genVideo(t, dir, "in.mp3",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1:sample_rate=44100",
		"-c:a", "libmp3lame", "-b:a", "32k")
	origSize := fileSize(t, mp3)
	res, err := svc.Process(context.Background(), mp3, "audio/mpeg", ".mp3")
	if err != nil {
		t.Fatal(err)
	}
	if !res.UseOriginal {
		if res.ContentType != "audio/ogg" || res.Ext != "opus" || res.Size >= origSize {
			t.Fatalf("opus inflated mp3: %+v (orig=%d)", res, origSize)
		}
	}

	// Already-Opus input must be left untouched.
	opus := genVideo(t, dir, "already.opus",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.5:sample_rate=48000",
		"-c:a", "libopus", "-b:a", "32k")
	res2, err := svc.Process(context.Background(), opus, "audio/ogg", ".opus")
	if err != nil {
		t.Fatal(err)
	}
	if !res2.UseOriginal || res2.Note != "already opus" {
		t.Fatalf("already-opus input was re-encoded: %+v", res2)
	}
}

func TestProcessAudioAACOption(t *testing.T) {
	svc := newTestService(t, func(c *Config) { c.AudioCodec = "aac" })
	dir := t.TempDir()
	wav := genVideo(t, dir, "in.wav",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1:sample_rate=44100",
		"-c:a", "pcm_s16le")
	res, err := svc.Process(context.Background(), wav, "audio/wav", ".wav")
	if err != nil {
		t.Fatal(err)
	}
	if res.UseOriginal || res.ContentType != "audio/mp4" || res.Ext != "m4a" {
		t.Fatalf("unexpected aac result: %+v", res)
	}
}

func TestProcessUnsupportedKeepsOriginal(t *testing.T) {
	svc := newTestService(t, nil)
	dir := t.TempDir()
	src := writeFile(t, dir, "x.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))
	res, err := svc.Process(context.Background(), src, "image/svg+xml", ".svg")
	if err != nil {
		t.Fatal(err)
	}
	if !res.UseOriginal {
		t.Fatalf("SVG must be kept as original: %+v", res)
	}
}

func TestCandidate(t *testing.T) {
	cases := []struct {
		mime, ext string
		want      bool
	}{
		{"image/png", ".png", true},
		{"image/gif", ".gif", true},
		{"video/mp4", ".mp4", true},
		{"", ".webp", true},
		{"image/svg+xml", ".svg", false},
		{"text/css", ".css", false},
		{"application/pdf", ".pdf", false},
		{"audio/mpeg", ".mp3", true},
		{"audio/ogg", ".ogg", true},
		{"application/ogg", ".ogg", true},
		{"video/x-matroska", ".mkv", true},
		{"audio/x-hx-aac-adts", ".aac", true},
		{"video/ogg", ".ogv", true},
		{"", ".m4a", true},
	}
	for _, c := range cases {
		if got := Candidate(c.mime, c.ext); got != c.want {
			t.Errorf("Candidate(%q,%q)=%v, want %v", c.mime, c.ext, got, c.want)
		}
	}
}

func videoCodecTag(t *testing.T, path string) (string, string) {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name,codec_tag_string", "-of", "csv=p=0:s=,", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe codec: %v (%s)", err, out)
	}
	parts := strings.Split(strings.TrimSpace(string(out)), ",")
	if len(parts) < 2 {
		t.Fatalf("unexpected ffprobe codec output %q", out)
	}
	return parts[0], parts[1]
}

func videoDims(t *testing.T, path string) (int, int) {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height", "-of", "csv=p=0:s=x", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe dims: %v (%s)", err, out)
	}
	var w, h int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%dx%d", &w, &h); err != nil {
		t.Fatalf("parse dims %q: %v", out, err)
	}
	return w, h
}

func genVideo(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	cmd := exec.Command("ffmpeg", append(append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...), p)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg could not generate test video %s: %v: %s", name, err, out)
	}
	return p
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
