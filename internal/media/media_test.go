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

func TestProcessStaticPNGToWebPAndContentCache(t *testing.T) {
	svc := newTestService(t, nil)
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
	if res.ContentType != "image/webp" {
		t.Fatalf("content type = %q", res.ContentType)
	}
	if res.Size >= origSize {
		t.Fatalf("converted size %d not smaller than original %d", res.Size, origSize)
	}
	assertWebP(t, mustRead(t, res.OutputPath))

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

func TestProcessStaticPNGWithCWebP(t *testing.T) {
	cwebp, err := exec.LookPath("cwebp")
	if err != nil {
		t.Skip("cwebp not installed")
	}
	svc := newTestService(t, func(c *Config) {
		c.CWebP = cwebp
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

func TestProcessAnimatedGIFToAnimatedWebP(t *testing.T) {
	svc := newTestService(t, func(c *Config) { c.MinSavings = 0.001 })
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
		t.Fatalf("expected wav->aac/m4a transcode, kept original: %s", res.Note)
	}
	if res.ContentType != "audio/mp4" || res.Ext != "m4a" {
		t.Fatalf("unexpected audio result: %+v", res)
	}
	if size := fileSize(t, res.OutputPath); size >= fileSize(t, wav) {
		t.Fatalf("converted audio size %d not smaller than wav %d", size, fileSize(t, wav))
	}
	if ftyp := mustRead(t, res.OutputPath); len(ftyp) < 12 || string(ftyp[4:8]) != "ftyp" {
		t.Fatalf("audio output is not MP4/M4A")
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name", "-of", "default=nw=1:nk=1", res.OutputPath).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "aac" {
		t.Fatalf("expected aac codec, got %q (%v)", strings.TrimSpace(string(out)), err)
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
