package media

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/gif"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"
)

type Config struct {
	FFmpeg         string
	FFprobe        string
	CWebP          string
	AvifEnc        string
	CacheDir       string
	Disabled       bool
	MinSavings     float64
	ImageQuality   int
	ImageCodec     string
	ImagePreset    string
	AudioCodec     string
	VideoCodec     string
	VideoContainer string
	VideoEncoder   string
	VideoPreset    string
	VideoCRF       int
	VideoMinBytes  int64
	Threads        int
}

// Result describes whether a media entity was converted (and where the
// converted bytes live) or should be kept as-is.
type Result struct {
	UseOriginal bool   `json:"use_original"`
	ContentType string `json:"content_type,omitempty"`
	Ext         string `json:"ext,omitempty"`
	Size        int64  `json:"size,omitempty"`
	Note        string `json:"note,omitempty"`
	OutputPath  string `json:"-"`
}

type Service struct {
	cfg     Config
	profile string
	sf      singleflight.Group
}

func nvencEncoderName(codec string) string {
	switch codec {
	case "h264":
		return "h264_nvenc"
	case "av1":
		return "av1_nvenc"
	default:
		return "hevc_nvenc"
	}
}

func hasNVENC(ffmpeg, encoder string) bool {
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=256x256:d=0.1:r=10",
		"-frames:v", "1", "-c:v", encoder, "-f", "null", "-")
	return cmd.Run() == nil
}

func New(cfg Config) (*Service, error) {
	if cfg.FFmpeg == "" {
		cfg.FFmpeg = "ffmpeg"
	}
	if cfg.FFprobe == "" {
		cfg.FFprobe = "ffprobe"
	}
	if cfg.ImageQuality <= 0 {
		cfg.ImageQuality = 80
	}
	if cfg.ImageQuality > 100 {
		cfg.ImageQuality = 100
	}
	if cfg.ImageCodec == "" {
		cfg.ImageCodec = "auto"
	}
	cfg.ImageCodec = strings.ToLower(strings.TrimSpace(cfg.ImageCodec))
	switch cfg.ImageCodec {
	case "auto", "avif", "webp":
	default:
		return nil, fmt.Errorf("invalid image codec %q (want auto, avif or webp)", cfg.ImageCodec)
	}
	if cfg.ImagePreset == "" {
		cfg.ImagePreset = "4"
	}
	cfg.ImagePreset = strings.TrimSpace(cfg.ImagePreset)
	if n, err := strconv.Atoi(cfg.ImagePreset); err != nil || n < 0 || n > 8 {
		return nil, fmt.Errorf("invalid image preset %q (want libaom cpu-used 0-8)", cfg.ImagePreset)
	}
	if cfg.AudioCodec == "" {
		cfg.AudioCodec = "opus"
	}
	cfg.AudioCodec = strings.ToLower(strings.TrimSpace(cfg.AudioCodec))
	switch cfg.AudioCodec {
	case "opus", "aac":
	default:
		return nil, fmt.Errorf("invalid audio codec %q (want opus or aac)", cfg.AudioCodec)
	}
	if cfg.VideoCRF <= 0 {
		cfg.VideoCRF = 28
	}
	if cfg.VideoCodec == "" {
		cfg.VideoCodec = "av1"
	}
	cfg.VideoCodec = strings.ToLower(strings.TrimSpace(cfg.VideoCodec))
	switch cfg.VideoCodec {
	case "h264", "hevc", "av1":
	default:
		return nil, fmt.Errorf("invalid video codec %q (want h264, hevc or av1)", cfg.VideoCodec)
	}
	if cfg.VideoContainer == "" {
		// Next-gen AV1 defaults to WebM/Opus; legacy codecs keep MP4/AAC
		// unless the caller explicitly asks for another container.
		if cfg.VideoCodec == "av1" {
			cfg.VideoContainer = "webm"
		} else {
			cfg.VideoContainer = "mp4"
		}
	}
	cfg.VideoContainer = strings.ToLower(strings.TrimSpace(cfg.VideoContainer))
	switch cfg.VideoContainer {
	case "mp4":
	case "webm":
		if cfg.VideoCodec != "av1" {
			return nil, fmt.Errorf("video container webm requires -video-codec av1 (got %q)", cfg.VideoCodec)
		}
	default:
		return nil, fmt.Errorf("invalid video container %q (want mp4 or webm)", cfg.VideoContainer)
	}
	if cfg.VideoEncoder == "" {
		if cfg.VideoCodec == "av1" {
			cfg.VideoEncoder = "software"
		} else {
			cfg.VideoEncoder = "auto"
		}
	}
	cfg.VideoEncoder = strings.ToLower(strings.TrimSpace(cfg.VideoEncoder))
	switch cfg.VideoEncoder {
	case "auto", "software", "nvenc":
	default:
		return nil, fmt.Errorf("invalid video encoder %q (want auto, software or nvenc)", cfg.VideoEncoder)
	}
	if !cfg.Disabled {
		nvencName := nvencEncoderName(cfg.VideoCodec)
		if cfg.VideoEncoder == "auto" {
			if cfg.VideoCodec == "av1" {
				// AV1 is intentionally encoded with software SVT-AV1 for
				// quality/compression; NVENC AV1 requires an explicit choice.
				cfg.VideoEncoder = "software"
			} else if hasNVENC(cfg.FFmpeg, nvencName) {
				cfg.VideoEncoder = "nvenc"
			} else {
				cfg.VideoEncoder = "software"
			}
		} else if cfg.VideoEncoder == "nvenc" {
			if !hasNVENC(cfg.FFmpeg, nvencName) {
				return nil, fmt.Errorf("NVENC encoder %s is not available", nvencName)
			}
		}
	}
	if cfg.VideoPreset == "" {
		switch cfg.VideoEncoder {
		case "nvenc":
			cfg.VideoPreset = "p7"
		default:
			if cfg.VideoCodec == "av1" {
				cfg.VideoPreset = "3"
			} else {
				cfg.VideoPreset = "veryslow"
			}
		}
	}
	if cfg.VideoEncoder == "nvenc" {
		if len(cfg.VideoPreset) != 2 || cfg.VideoPreset[0] != 'p' || cfg.VideoPreset[1] < '1' || cfg.VideoPreset[1] > '7' {
			return nil, fmt.Errorf("invalid NVENC preset %q (want p1-p7)", cfg.VideoPreset)
		}
	} else if cfg.VideoCodec == "av1" {
		n, err := strconv.Atoi(cfg.VideoPreset)
		if err != nil || n < 0 || n > 13 {
			return nil, fmt.Errorf("invalid SVT-AV1 preset %q (want 0-13)", cfg.VideoPreset)
		}
	} else {
		switch cfg.VideoPreset {
		case "ultrafast", "superfast", "veryfast", "faster", "fast", "medium", "slow", "slower", "veryslow", "placebo":
		default:
			return nil, fmt.Errorf("invalid x264/x265 preset %q", cfg.VideoPreset)
		}
	}
	if cfg.VideoMinBytes <= 0 {
		cfg.VideoMinBytes = 256 << 10
	}
	if cfg.MinSavings <= 0 {
		cfg.MinSavings = 0.02
	}
	if cfg.CacheDir == "" {
		return nil, fmt.Errorf("media cache dir is required")
	}
	if err := os.MkdirAll(filepath.Join(cfg.CacheDir, "media"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(cfg.CacheDir, "tmp"), 0o755); err != nil {
		return nil, err
	}
	cwebpOn := 0
	if cfg.CWebP != "" {
		cwebpOn = 1
	}
	avifencOn := 0
	if cfg.AvifEnc != "" {
		avifencOn = 1
	}
	profile := fmt.Sprintf("v12;imgq=%d;imgcodec=%s;imgpreset=%s;cwebp=%d;avifenc=%d;acodec=%s;vcodec=%s;vcontainer=%s;vencoder=%s;vpreset=%s;crf=%d;save=%.4f",
		cfg.ImageQuality, cfg.ImageCodec, cfg.ImagePreset, cwebpOn, avifencOn, cfg.AudioCodec, cfg.VideoCodec, cfg.VideoContainer, cfg.VideoEncoder, cfg.VideoPreset, cfg.VideoCRF, cfg.MinSavings)
	if !cfg.Disabled {
		if _, err := exec.LookPath(cfg.FFmpeg); err != nil {
			return nil, fmt.Errorf("ffmpeg not found (%q): install ffmpeg or pass -ffmpeg", cfg.FFmpeg)
		}
		if _, err := exec.LookPath(cfg.FFprobe); err != nil {
			return nil, fmt.Errorf("ffprobe not found (%q): install ffmpeg or pass -ffprobe", cfg.FFprobe)
		}
		if cfg.CWebP != "" {
			p, err := exec.LookPath(cfg.CWebP)
			if err != nil {
				return nil, fmt.Errorf("cwebp not found (%q): %w", cfg.CWebP, err)
			}
			cfg.CWebP = p
		} else if p, err := exec.LookPath("cwebp"); err == nil {
			cfg.CWebP = p
		}
		if cfg.AvifEnc != "" {
			p, err := exec.LookPath(cfg.AvifEnc)
			if err != nil {
				if _, statErr := os.Stat(cfg.AvifEnc); statErr != nil {
					return nil, fmt.Errorf("avifenc not found (%q): %w", cfg.AvifEnc, err)
				}
			} else {
				cfg.AvifEnc = p
			}
		} else if p, err := exec.LookPath("avifenc"); err == nil {
			cfg.AvifEnc = p
		}
	}
	return &Service{cfg: cfg, profile: profile}, nil
}

// Process returns a cached or newly transcoded representation of srcPath.
// Errors are only returned on fatal context cancellation; ordinary transcode
// failures fall back to keeping the original bytes.
func (s *Service) Process(ctx context.Context, srcPath, origMIME, origExt string) (Result, error) {
	if s.cfg.Disabled {
		return Result{UseOriginal: true, Note: "transcode disabled"}, nil
	}
	class := classify(origMIME, origExt)
	if class == "" {
		if sniffed := sniffImageMIME(srcPath); sniffed != "" {
			origMIME = sniffed
			class = "image"
		}
	}
	if class == "" {
		return Result{UseOriginal: true, Note: "unsupported media type"}, nil
	}
	st, err := os.Stat(srcPath)
	if err != nil {
		return Result{}, err
	}
	if st.Size() == 0 {
		return Result{UseOriginal: true, Note: "empty file"}, nil
	}
	sum, err := fileSHA256(srcPath)
	if err != nil {
		return Result{}, err
	}
	cacheProfile := s.profile
	switch sniffImageFormat(srcPath) {
	case "gif":
		// v12 caches treated any GIF transparency flag as visible alpha;
		// gifvis=2 also enables alpha AVIF via yuva444p Y4M.
		cacheProfile += ";gifvis=2"
	case "png":
		// Enable static PNG alpha/tall-image AVIF via avifenc.
		cacheProfile += ";pngalpha=1"
	}
	key := hashHex(cacheProfile + "|" + sum)
	mediaDir := filepath.Join(s.cfg.CacheDir, "media")
	if res, ok := readCache(mediaDir, key); ok {
		// Re-validate video savings against the current source size so cached
		// results produced by older rules also fall back to the original.
		if class == "video" && !res.UseOriginal && float64(res.Size) >= float64(st.Size())*(1-s.cfg.MinSavings) {
			res = Result{UseOriginal: true, Note: "no size benefit"}
			_ = writeCache(mediaDir, key, res)
		}
		return res, nil
	}
	v, _, _ := s.sf.Do(key, func() (any, error) {
		if res, ok := readCache(mediaDir, key); ok {
			return res, nil
		}
		res, terr := s.transcode(ctx, srcPath, st.Size(), class, strings.ToLower(strings.TrimSpace(strings.Split(origMIME, ";")[0])), strings.ToLower(origExt), srcPath, key, mediaDir)
		if terr != nil {
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			res = Result{UseOriginal: true, Note: truncate(terr.Error(), 300)}
		}
		if err := writeCache(mediaDir, key, res); err != nil {
			return Result{}, err
		}
		return res, nil
	})
	if err != nil {
		return Result{}, err
	}
	res := v.(Result)
	if !res.UseOriginal && res.Ext != "" {
		res.OutputPath = filepath.Join(mediaDir, key+"."+res.Ext)
	}
	return res, nil
}

// Candidate reports whether a media entity is eligible for transcoding.
func Candidate(mime, ext string) bool {
	if classify(mime, ext) != "" {
		return true
	}
	mime = strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	switch mime {
	case "", "application/octet-stream", "binary/octet-stream":
		// Let Process sniff magic bytes: an image can be served without a
		// helpful suffix or with a wrong content type.
		return true
	}
	return false
}

func classify(mime, ext string) string {
	mime = strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	ext = strings.ToLower(ext)
	if mime == "image/svg+xml" {
		return ""
	}
	if strings.HasPrefix(mime, "image/") {
		return "image"
	}
	switch mime {
	case "image/jpeg", "image/jpg", "image/pjpeg", "image/png", "image/gif",
		"image/webp", "image/bmp", "image/x-ms-bmp", "image/tiff", "image/avif", "image/apng":
		return "image"
	case "video/mp4", "video/x-m4v", "video/webm", "video/quicktime", "video/x-matroska", "video/ogg":
		return "video"
	case "application/ogg", "audio/mpeg", "audio/mp3", "audio/ogg", "audio/opus", "audio/wav", "audio/x-wav", "audio/wave",
		"audio/flac", "audio/x-flac", "audio/mp4", "audio/m4a", "audio/x-m4a", "audio/aac", "audio/webm", "audio/x-hx-aac-adts":
		return "audio"
	case "image/svg+xml":
		return ""
	}
	if mime == "" || mime == "application/octet-stream" || mime == "binary/octet-stream" {
		switch ext {
		case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".tif", ".tiff", ".avif", ".apng":
			return "image"
		case ".mp4", ".m4v", ".webm", ".mov", ".mkv", ".ogv":
			return "video"
		case ".mp3", ".ogg", ".oga", ".opus", ".wav", ".flac", ".m4a", ".aac":
			return "audio"
		}
	}
	return ""
}

type probeOut struct {
	Streams []probeStream `json:"streams"`
}

type probeStream struct {
	CodecType   string  `json:"codec_type"`
	CodecName   string  `json:"codec_name"`
	CodecTag    string  `json:"codec_tag_string"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	PixFmt      string  `json:"pix_fmt"`
	NbFrames    flexInt `json:"nb_frames"`
	Channels    int     `json:"channels"`
	BitRate     flexInt `json:"bit_rate"`
	Disposition struct {
		AttachedPic int `json:"attached_pic"`
	} `json:"disposition"`
}

type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" || s == "N/A" {
		*f = 0
		return nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		*f = flexInt(n)
		return nil
	}
	if fl, err := strconv.ParseFloat(s, 64); err == nil {
		*f = flexInt(int(fl))
		return nil
	}
	*f = 0
	return nil
}

func (s *Service) probe(ctx context.Context, path string) (probeOut, error) {
	pctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(pctx, s.cfg.FFprobe, "-v", "error", "-show_entries",
		"stream=codec_type,codec_name,codec_tag_string,width,height,pix_fmt,nb_frames,channels,bit_rate:stream_disposition=attached_pic", "-of", "json", path)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return probeOut{}, fmt.Errorf("ffprobe %v: %s", err, truncate(strings.TrimSpace(stderr.String()), 200))
	}
	var out probeOut
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return probeOut{}, err
	}
	return out, nil
}

func (s *Service) transcode(ctx context.Context, srcPath string, srcSize int64, class, origMIME, origExt, origKey, key, mediaDir string) (Result, error) {
	probe, err := s.probe(ctx, srcPath)
	if err != nil {
		return Result{}, err
	}
	var vs, as *probeStream
	for i := range probe.Streams {
		st := &probe.Streams[i]
		if st.CodecType == "video" && vs == nil {
			if class == "video" || st.Disposition.AttachedPic == 0 {
				vs = st
			}
		}
		if st.CodecType == "audio" && as == nil {
			as = st
		}
	}
	if class == "video" && vs == nil && as != nil {
		class = "audio"
	}
	switch class {
	case "image":
		if vs == nil || vs.Width <= 0 || vs.Height <= 0 {
			return Result{}, fmt.Errorf("no usable image stream in %s", origKey)
		}
		return s.transcodeImage(ctx, srcPath, srcSize, origMIME, origExt, vs, key, mediaDir)
	case "video":
		if vs == nil || vs.Width <= 0 || vs.Height <= 0 {
			return Result{}, fmt.Errorf("no usable video stream in %s", origKey)
		}
		return s.transcodeVideo(ctx, srcPath, srcSize, origMIME, origExt, vs, as, key, mediaDir)
	case "audio":
		if as == nil {
			return Result{}, fmt.Errorf("no usable audio stream in %s", origKey)
		}
		return s.transcodeAudio(ctx, srcPath, srcSize, origMIME, origExt, as, key, mediaDir)
	default:
		return Result{}, fmt.Errorf("unsupported class %s", class)
	}
}

func (s *Service) ffmpegThreads(fallback int) int {
	if s.cfg.Threads > 0 {
		return s.cfg.Threads
	}
	return fallback
}

func (s *Service) transcodeImage(ctx context.Context, srcPath string, srcSize int64, origMIME, origExt string, vs *probeStream, key, mediaDir string) (Result, error) {
	target := s.cfg.ImageCodec
	if target == "" {
		target = "auto"
	}
	animated := isAnimatedImage(vs)
	sourceFormat := imageSourceFormat(srcPath, origMIME, vs)
	sourceAVIF := sourceFormat == "avif"
	sourceWebP := sourceFormat == "webp"
	if target == "webp" && sourceWebP {
		return Result{UseOriginal: true, Note: "already webp"}, nil
	}
	if target == "avif" && sourceAVIF {
		return Result{UseOriginal: true, Note: "already avif"}, nil
	}
	// Animation: prefer animated AVIF (AV1 inter-frame), including alpha
	// through yuva444p Y4M where supported, then fall back to animated WebP.
	if animated {
		if target != "webp" && s.cfg.AvifEnc != "" {
			res, err := s.transcodeImageAnimatedAVIF(ctx, srcPath, srcSize, origMIME, origExt, vs, key, mediaDir)
			if err == nil && !res.UseOriginal {
				return res, nil
			}
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
		}
		res, err := s.transcodeImageWebP(ctx, srcPath, srcSize, origMIME, origExt, vs, key, mediaDir)
		if err == nil && !res.UseOriginal {
			if s.cfg.AvifEnc != "" && target != "webp" {
				res.Note = "webp fallback (" + res.Note + ")"
			}
		}
		return res, err
	}
	if target == "webp" {
		return s.transcodeImageWebP(ctx, srcPath, srcSize, origMIME, origExt, vs, key, mediaDir)
	}
	if target == "avif" {
		res, err := s.transcodeImageAVIF(ctx, srcPath, srcSize, origMIME, origExt, vs, key, mediaDir)
		if err == nil || ctx.Err() != nil {
			return res, err
		}
		// Fall back to WebP for builds/configurations where avif encoding is
		// unavailable.
		wres, werr := s.transcodeImageWebP(ctx, srcPath, srcSize, origMIME, origExt, vs, key, mediaDir)
		if werr != nil {
			return Result{}, fmt.Errorf("avif failed (%v); webp fallback: %w", err, werr)
		}
		if !wres.UseOriginal {
			wres.Note = "webp fallback (avif failed)"
		}
		return wres, nil
	}
	return s.transcodeImageAuto(ctx, srcPath, srcSize, origMIME, origExt, vs, sourceAVIF, sourceWebP, key, mediaDir)
}

func (s *Service) tempImagePath(pattern string) (string, error) {
	f, err := os.CreateTemp(filepath.Join(s.cfg.CacheDir, "tmp"), pattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", err
	}
	os.Remove(name)
	return name, nil
}

func (s *Service) encodeImageWebP(ctx context.Context, srcPath, origMIME, origExt string, vs *probeStream, dstPath string) (string, error) {
	animated := isAnimatedImage(vs)
	if !animated && s.cfg.CWebP != "" && cwebpSupported(origMIME, origExt) {
		if err := s.runCWebP(ctx, srcPath, dstPath); err == nil {
			return fmt.Sprintf("%s->webp", vs.CodecName), nil
		} else if ctx.Err() != nil {
			return "", ctx.Err()
		}
		_ = os.Remove(dstPath)
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-threads", strconv.Itoa(s.ffmpegThreads(2)), "-i", srcPath}
	if animated {
		args = append(args, "-c:v", "libwebp_anim", "-loop", "0", "-quality", strconv.Itoa(s.cfg.ImageQuality), "-compression_level", "6")
	} else {
		args = append(args, "-c:v", "libwebp", "-quality", strconv.Itoa(s.cfg.ImageQuality), "-compression_level", "6")
	}
	if sourceHasAlpha(srcPath, vs) {
		// Keep transparency explicit for both animated GIF/APNG and RGBA PNG.
		args = append(args, "-pix_fmt", "yuva420p")
	}
	args = append(args, dstPath)
	timeout := imageEncodeTimeout
	if animated {
		timeout = animatedImageEncodeTimeout
	}
	if err := s.runFFmpeg(ctx, timeout, args); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s->webp", vs.CodecName), nil
}

// animatedAVIFQuality maps the shared 0-100 ImageQuality onto avifenc's
// qcolor scale (100 = lossless). imageCRF(q) uses the 0-63 libaom quantizer
// scale, so invert it to avoid a surprising large file for q80.
func animatedAVIFQuality(quality int) int {
	crf := imageCRF(quality)
	q := 100 - (crf*100+31)/63
	if q < 1 {
		q = 1
	}
	if q > 100 {
		q = 100
	}
	return q
}

// encodeAnimatedAVIF decodes the animation to Y4M via ffmpeg and streams it
// into avifenc. Opaque frames use yuv420p; transparent animations use
// yuva444p Y4M (C444alpha), which libavif reads as an alpha plane.
func (s *Service) encodeAnimatedAVIF(ctx context.Context, srcPath, dstPath string, vs *probeStream) (string, error) {
	if s.cfg.AvifEnc == "" {
		return "", fmt.Errorf("avifenc is not configured")
	}
	cctx, cancel := context.WithTimeout(ctx, animatedImageEncodeTimeout)
	defer cancel()
	alpha := sourceHasAlpha(srcPath, vs)
	pixFmt := "yuv420p"
	if alpha {
		pixFmt = "yuva444p"
	}
	ffArgs := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-threads", strconv.Itoa(s.ffmpegThreads(2)),
		"-i", srcPath,
		"-an", "-pix_fmt", pixFmt,
		"-fps_mode", "passthrough",
	}
	if alpha {
		ffArgs = append(ffArgs, "-strict", "-1")
	}
	ffArgs = append(ffArgs, "-f", "yuv4mpegpipe", "pipe:1")
	ffCmd := exec.CommandContext(cctx, s.cfg.FFmpeg, ffArgs...)
	pipe, err := ffCmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	preset, err := strconv.Atoi(s.cfg.ImagePreset)
	if err != nil {
		preset = 4
	}
	speed := 10 - preset
	if speed < 0 {
		speed = 0
	}
	if speed > 10 {
		speed = 10
	}
	avifJobs := "all"
	if s.cfg.Threads > 0 {
		avifJobs = strconv.Itoa(s.cfg.Threads)
	}
	avifArgs := []string{
		"--stdin", "--input-format", "y4m",
		"--qcolor", strconv.Itoa(animatedAVIFQuality(s.cfg.ImageQuality)),
	}
	if alpha {
		avifArgs = append(avifArgs, "--qalpha", strconv.Itoa(s.cfg.ImageQuality))
	}
	avifArgs = append(avifArgs,
		"-s", strconv.Itoa(speed),
		"-j", avifJobs,
		"--repetition-count", "infinite",
		dstPath,
	)
	avifCmd := exec.CommandContext(cctx, s.cfg.AvifEnc, avifArgs...)
	avifCmd.Stdin = pipe
	avifCmd.Stdout = io.Discard
	var ffStderr, avifStderr bytes.Buffer
	ffCmd.Stderr = &ffStderr
	avifCmd.Stderr = &avifStderr
	if err := avifCmd.Start(); err != nil {
		return "", fmt.Errorf("start avifenc: %w", err)
	}
	// The parent copy of the read end must be closed after the consumer
	// starts; otherwise ffmpeg never sees EPIPE when avifenc exits early,
	// and ffCmd.Wait can deadlock on a full pipe.
	_ = pipe.Close()
	if err := ffCmd.Start(); err != nil {
		_ = avifCmd.Process.Kill()
		_ = avifCmd.Wait()
		return "", fmt.Errorf("start ffmpeg decode: %w", err)
	}
	ffErr := ffCmd.Wait()
	avifErr := avifCmd.Wait()
	if cctx.Err() != nil {
		return "", cctx.Err()
	}
	if ffErr != nil {
		return "", fmt.Errorf("ffmpeg decode for avif: %v: %s", ffErr, truncate(strings.TrimSpace(ffStderr.String()), 200))
	}
	if avifErr != nil {
		return "", fmt.Errorf("avifenc %v: %s", avifErr, truncate(strings.TrimSpace(avifStderr.String()), 200))
	}
	return fmt.Sprintf("%s->avif", vs.CodecName), nil
}

func (s *Service) transcodeImageAnimatedAVIF(ctx context.Context, srcPath string, srcSize int64, origMIME, origExt string, vs *probeStream, key, mediaDir string) (Result, error) {
	if imageSourceFormat(srcPath, origMIME, vs) == "avif" {
		return Result{UseOriginal: true, Note: "already avif"}, nil
	}
	tmpPath, err := s.tempImagePath("img-*.avif")
	if err != nil {
		return Result{}, err
	}
	defer os.Remove(tmpPath)
	note, err := s.encodeAnimatedAVIF(ctx, srcPath, tmpPath, vs)
	if err != nil {
		return Result{}, err
	}
	outStat, err := os.Stat(tmpPath)
	if err != nil || outStat.Size() == 0 {
		return Result{UseOriginal: true, Note: "empty transcode output"}, nil
	}
	if float64(outStat.Size()) >= float64(srcSize)*(1-s.cfg.MinSavings) {
		return Result{UseOriginal: true, Note: "no size benefit"}, nil
	}
	finalPath := filepath.Join(mediaDir, key+".avif")
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return Result{}, err
	}
	return Result{UseOriginal: false, ContentType: "image/avif", Ext: "avif", Size: outStat.Size(), Note: note}, nil
}

func (s *Service) encodeImageAVIFStatic(ctx context.Context, srcPath, dstPath string, vs *probeStream) (string, error) {
	if sniffImageFormat(srcPath) == "png" && s.cfg.AvifEnc != "" {
		return s.encodeImageAVIFWithAvifEnc(ctx, srcPath, dstPath)
	}
	if sourceHasAlpha(srcPath, vs) {
		return "", fmt.Errorf("alpha AVIF requires PNG input and avifenc")
	}
	return s.encodeImageAVIF(ctx, srcPath, dstPath)
}

// encodeImageAVIFWithAvifEnc encodes a PNG directly with libavif so alpha
// planes survive and image heights beyond WebP's 16383px limit still work.
func (s *Service) encodeImageAVIFWithAvifEnc(ctx context.Context, srcPath, dstPath string) (string, error) {
	preset, err := strconv.Atoi(s.cfg.ImagePreset)
	if err != nil {
		preset = 4
	}
	speed := 10 - preset
	if speed < 0 {
		speed = 0
	}
	if speed > 10 {
		speed = 10
	}
	avifJobs := "all"
	if s.cfg.Threads > 0 {
		avifJobs = strconv.Itoa(s.cfg.Threads)
	}
	args := []string{
		"--qcolor", strconv.Itoa(animatedAVIFQuality(s.cfg.ImageQuality)),
		"--qalpha", strconv.Itoa(s.cfg.ImageQuality),
		"-s", strconv.Itoa(speed),
		"-j", avifJobs,
		srcPath,
		dstPath,
	}
	cctx, cancel := context.WithTimeout(ctx, imageEncodeTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, s.cfg.AvifEnc, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if cctx.Err() != nil {
			return "", cctx.Err()
		}
		return "", fmt.Errorf("avifenc %v: %s", err, truncate(strings.TrimSpace(stderr.String()), 200))
	}
	return "png->avif", nil
}

func (s *Service) encodeImageAVIF(ctx context.Context, srcPath string, dstPath string) (string, error) {
	args := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-threads", strconv.Itoa(s.ffmpegThreads(2)),
		"-i", srcPath, "-frames:v", "1",
		"-c:v", "libaom-av1", "-cpu-used", s.cfg.ImagePreset, "-crf", strconv.Itoa(imageCRF(s.cfg.ImageQuality)),
		"-pix_fmt", "yuv420p", "-f", "avif", dstPath,
	}
	if err := s.runFFmpeg(ctx, imageEncodeTimeout, args); err == nil {
		return "avif", nil
	} else if ctx.Err() != nil {
		return "", ctx.Err()
	}
	// Fall back to SVT-AV1 for builds where libaom-av1 is unavailable.
	_ = os.Remove(dstPath)
	svtArgs := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-threads", strconv.Itoa(s.ffmpegThreads(2)),
		"-i", srcPath, "-frames:v", "1",
		"-c:v", "libsvtav1", "-preset", s.cfg.ImagePreset, "-crf", strconv.Itoa(imageCRF(s.cfg.ImageQuality)),
		"-pix_fmt", "yuv420p", "-f", "avif", dstPath,
	}
	if err := s.runFFmpeg(ctx, imageEncodeTimeout, svtArgs); err != nil {
		return "", fmt.Errorf("avif encoding failed (libaom and libsvtav1): %w", err)
	}
	return "avif", nil
}

func (s *Service) transcodeImageAVIF(ctx context.Context, srcPath string, srcSize int64, origMIME, origExt string, vs *probeStream, key, mediaDir string) (Result, error) {
	if imageSourceFormat(srcPath, origMIME, vs) == "avif" {
		return Result{UseOriginal: true, Note: "already avif"}, nil
	}
	tmpPath, err := s.tempImagePath("img-*.avif")
	if err != nil {
		return Result{}, err
	}
	defer os.Remove(tmpPath)
	if _, err := s.encodeImageAVIFStatic(ctx, srcPath, tmpPath, vs); err != nil {
		return Result{}, err
	}
	outStat, err := os.Stat(tmpPath)
	if err != nil || outStat.Size() == 0 {
		return Result{UseOriginal: true, Note: "empty transcode output"}, nil
	}
	if float64(outStat.Size()) >= float64(srcSize)*(1-s.cfg.MinSavings) {
		return Result{UseOriginal: true, Note: "no size benefit"}, nil
	}
	finalPath := filepath.Join(mediaDir, key+".avif")
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return Result{}, err
	}
	return Result{UseOriginal: false, ContentType: "image/avif", Ext: "avif", Size: outStat.Size(), Note: fmt.Sprintf("%s->avif", vs.CodecName)}, nil
}

func (s *Service) transcodeImageWebP(ctx context.Context, srcPath string, srcSize int64, origMIME, origExt string, vs *probeStream, key, mediaDir string) (Result, error) {
	if imageSourceFormat(srcPath, origMIME, vs) == "webp" {
		return Result{UseOriginal: true, Note: "already webp"}, nil
	}
	tmpPath, err := s.tempImagePath("img-*.webp")
	if err != nil {
		return Result{}, err
	}
	defer os.Remove(tmpPath)
	note, err := s.encodeImageWebP(ctx, srcPath, origMIME, origExt, vs, tmpPath)
	if err != nil {
		return Result{}, err
	}
	outStat, err := os.Stat(tmpPath)
	if err != nil || outStat.Size() == 0 {
		return Result{UseOriginal: true, Note: "empty transcode output"}, nil
	}
	if float64(outStat.Size()) >= float64(srcSize)*(1-s.cfg.MinSavings) {
		return Result{UseOriginal: true, Note: "no size benefit"}, nil
	}
	finalPath := filepath.Join(mediaDir, key+".webp")
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return Result{}, err
	}
	return Result{UseOriginal: false, ContentType: "image/webp", Ext: "webp", Size: outStat.Size(), Note: note}, nil
}

// transcodeImageAuto encodes both AVIF and WebP (unless the source is
// already one of them) and keeps whichever is smaller. This makes "best
// codec" per image rather than assuming AVIF always wins.
func (s *Service) transcodeImageAuto(ctx context.Context, srcPath string, srcSize int64, origMIME, origExt string, vs *probeStream, sourceAVIF, sourceWebP bool, key, mediaDir string) (Result, error) {
	type candidate struct {
		path        string
		ext         string
		contentType string
		note        string
		size        int64
	}
	var candidates []candidate
	var temps []string
	defer func() {
		for _, p := range temps {
			_ = os.Remove(p)
		}
	}()
	try := func(ext, contentType, pattern string, enc func(string) (string, error)) {
		p, err := s.tempImagePath(pattern)
		if err != nil {
			return
		}
		temps = append(temps, p)
		note, err := enc(p)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			return
		}
		st, err := os.Stat(p)
		if err != nil || st.Size() == 0 {
			return
		}
		candidates = append(candidates, candidate{p, ext, contentType, note, st.Size()})
	}
	if !sourceAVIF {
		alpha := sourceHasAlpha(srcPath, vs)
		if !alpha || (sniffImageFormat(srcPath) == "png" && s.cfg.AvifEnc != "") {
			try("avif", "image/avif", "img-*.avif", func(p string) (string, error) {
				if _, err := s.encodeImageAVIFStatic(ctx, srcPath, p, vs); err != nil {
					return "", err
				}
				return fmt.Sprintf("%s->avif", vs.CodecName), nil
			})
		}
	}
	if !sourceWebP {
		try("webp", "image/webp", "img-*.webp", func(p string) (string, error) {
			return s.encodeImageWebP(ctx, srcPath, origMIME, origExt, vs, p)
		})
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if len(candidates) == 0 {
		if sourceAVIF {
			return Result{UseOriginal: true, Note: "already avif"}, nil
		}
		if sourceWebP {
			return Result{UseOriginal: true, Note: "already webp"}, nil
		}
		return Result{UseOriginal: true, Note: "no usable image candidate"}, nil
	}
	best := candidates[0]
	for _, c := range candidates[1:] {
		if c.size < best.size {
			best = c
		}
	}
	if float64(best.size) >= float64(srcSize)*(1-s.cfg.MinSavings) {
		return Result{UseOriginal: true, Note: "no size benefit"}, nil
	}
	finalPath := filepath.Join(mediaDir, key+"."+best.ext)
	if err := os.Rename(best.path, finalPath); err != nil {
		return Result{}, err
	}
	return Result{UseOriginal: false, ContentType: best.contentType, Ext: best.ext, Size: best.size,
		Note: fmt.Sprintf("%s (auto: %s)", best.note, best.ext)}, nil
}

func imageCRF(quality int) int {
	if quality <= 0 {
		quality = 80
	}
	if quality > 100 {
		quality = 100
	}
	// Map the shared 0-100 quality knob to AVIF CRF (0 best .. 63 worst):
	// q80 -> CRF 31, q100 -> CRF 23, q50 -> CRF 43.
	crf := 63 - (quality*40+50)/100
	if crf < 0 {
		crf = 0
	}
	return crf
}

const imageEncodeTimeout = 15 * time.Minute
const animatedImageEncodeTimeout = 45 * time.Minute

func isAnimatedImage(vs *probeStream) bool {
	if vs == nil {
		return false
	}
	switch vs.CodecName {
	case "webp_anim":
		return true
	case "gif", "apng":
		// GIF/APNG are frame sequences; ffprobe may omit nb_frames (0) on
		// some files, so only treat an explicitly single-frame image as static.
		return vs.NbFrames != 1
	}
	return false
}

func sniffImageFormat(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var b [32]byte
	n, _ := io.ReadFull(f, b[:])
	d := b[:n]
	switch {
	case len(d) >= 8 && bytes.Equal(d[:8], []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case len(d) >= 3 && d[0] == 0xff && d[1] == 0xd8 && d[2] == 0xff:
		return "jpeg"
	case len(d) >= 6 && (bytes.HasPrefix(d, []byte("GIF87a")) || bytes.HasPrefix(d, []byte("GIF89a"))):
		return "gif"
	case len(d) >= 12 && bytes.Equal(d[:4], []byte("RIFF")) && bytes.Equal(d[8:12], []byte("WEBP")):
		return "webp"
	case len(d) >= 12 && bytes.Equal(d[4:8], []byte("ftyp")):
		brand := d[8:min(len(d), 32)]
		if bytes.Contains(brand, []byte("avif")) || bytes.Contains(brand, []byte("avis")) {
			return "avif"
		}
	case len(d) >= 2 && bytes.Equal(d[:2], []byte("BM")):
		return "bmp"
	case len(d) >= 4 && (bytes.Equal(d[:4], []byte("II*\x00")) || bytes.Equal(d[:4], []byte("MM\x00*"))):
		return "tiff"
	}
	return ""
}

func sniffImageMIME(path string) string {
	switch sniffImageFormat(path) {
	case "png":
		return "image/png"
	case "jpeg":
		return "image/jpeg"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	case "avif":
		return "image/avif"
	case "bmp":
		return "image/bmp"
	case "tiff":
		return "image/tiff"
	}
	return ""
}

func imageSourceFormat(path, origMIME string, vs *probeStream) string {
	// Magic bytes are authoritative: a URL/Content-Type suffix can lie.
	if f := sniffImageFormat(path); f != "" {
		return f
	}
	mime := strings.ToLower(strings.TrimSpace(strings.Split(origMIME, ";")[0]))
	if mime == "image/webp" {
		return "webp"
	}
	if mime == "image/avif" {
		return "avif"
	}
	if vs != nil && (vs.CodecName == "webp" || vs.CodecName == "webp_anim") {
		return "webp"
	}
	return ""
}

func hasAlphaPixFmt(pixFmt string) bool {
	p := strings.ToLower(strings.TrimSpace(pixFmt))
	if p == "" {
		return false
	}
	for _, marker := range []string{"rgba", "bgra", "argb", "abgr", "yuva", "ya8", "ya16", "gbrap", "pal8"} {
		if strings.Contains(p, marker) {
			return true
		}
	}
	return false
}

func sourceHasAlpha(srcPath string, vs *probeStream) bool {
	if vs != nil && vs.CodecName == "gif" {
		return gifHasVisibleTransparency(srcPath)
	}
	return hasAlphaPixFmt(vs.PixFmt)
}

// gifHasVisibleTransparency reports whether the composited GIF can contain
// transparent pixels. Most animated GIFs set the transparency flag on delta
// frames and rely on "leave previous pixel" semantics; when the first frame is
// fully opaque, covers the whole canvas, and no frame restores to background,
// those transparent pixels never expose transparency. Such animations can
// safely use opaque animated AVIF instead of falling back to larger WebP.
func gifHasVisibleTransparency(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	br := bufio.NewReader(f)
	var header [6]byte
	if _, err := io.ReadFull(br, header[:]); err != nil ||
		(string(header[:]) != "GIF87a" && string(header[:]) != "GIF89a") {
		return true
	}
	var screen [7]byte
	if _, err := io.ReadFull(br, screen[:]); err != nil {
		return true
	}
	logicalW := int(screen[0]) | int(screen[1])<<8
	logicalH := int(screen[2]) | int(screen[3])<<8
	if logicalW <= 0 || logicalH <= 0 {
		return true
	}
	packed := screen[4]
	if packed&0x80 != 0 {
		tableSize := 3 * (1 << ((packed & 0x07) + 1))
		if _, err := br.Discard(tableSize); err != nil {
			return true
		}
	}
	skipSubBlocks := func() bool {
		for {
			n, err := br.ReadByte()
			if err != nil {
				return false
			}
			if n == 0 {
				return true
			}
			if _, err := br.Discard(int(n)); err != nil {
				return false
			}
		}
	}
	var pendingDisposal byte
	pendingTrans := false
	haveGCE := false
	frames := 0
	firstFull := false
	firstHasTransparentFlag := false
	for {
		marker, err := br.ReadByte()
		if err != nil {
			return true
		}
		if marker == 0x3b { // trailer
			break
		}
		switch marker {
		case 0x21: // extension
			label, err := br.ReadByte()
			if err != nil {
				return true
			}
			if label == 0xf9 { // Graphic Control Extension
				size, err := br.ReadByte()
				if err != nil || size != 4 {
					return true
				}
				var gce [4]byte
				if _, err := io.ReadFull(br, gce[:]); err != nil {
					return true
				}
				term, err := br.ReadByte()
				if err != nil || term != 0 {
					return true
				}
				pendingDisposal = (gce[0] >> 2) & 0x07
				pendingTrans = gce[0]&0x01 != 0
				haveGCE = true
			} else if !skipSubBlocks() {
				return true
			}
		case 0x2c: // image descriptor
			var desc [9]byte
			if _, err := io.ReadFull(br, desc[:]); err != nil {
				return true
			}
			x := int(desc[0]) | int(desc[1])<<8
			y := int(desc[2]) | int(desc[3])<<8
			w := int(desc[4]) | int(desc[5])<<8
			h := int(desc[6]) | int(desc[7])<<8
			imgPacked := desc[8]
			if imgPacked&0x80 != 0 {
				tableSize := 3 * (1 << ((imgPacked & 0x07) + 1))
				if _, err := br.Discard(tableSize); err != nil {
					return true
				}
			}
			if _, err := br.ReadByte(); err != nil { // LZW minimum code size
				return true
			}
			if !skipSubBlocks() {
				return true
			}
			if frames == 0 {
				firstFull = x == 0 && y == 0 && w == logicalW && h == logicalH
				firstHasTransparentFlag = haveGCE && pendingTrans
			}
			if pendingDisposal == 2 {
				return true
			}
			frames++
			pendingDisposal = 0
			pendingTrans = false
			haveGCE = false
		default:
			return true
		}
	}
	if frames == 0 || !firstFull {
		return true
	}
	if !firstHasTransparentFlag {
		return false
	}
	return !gifFirstFrameOpaque(path)
}

func gifFirstFrameOpaque(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	img, err := gif.Decode(f)
	if err != nil {
		return false
	}
	pi, ok := img.(*image.Paletted)
	if !ok {
		return false
	}
	b := pi.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := pi.Palette[pi.ColorIndexAt(x, y)].RGBA()
			if a == 0 {
				return false
			}
		}
	}
	return true
}

func (s *Service) transcodeVideo(ctx context.Context, srcPath string, srcSize int64, origMIME, origExt string, vs *probeStream, as *probeStream, key, mediaDir string) (Result, error) {
	// All supported codecs use 4:2:0 and require even dimensions. Odd-sized
	// videos are encoded with a 1px black pad on the right/bottom instead of
	// being skipped; the visible content keeps its original resolution.
	padOdd := vs.Width%2 != 0 || vs.Height%2 != 0
	container := s.cfg.VideoContainer
	codec := s.cfg.VideoCodec
	hasAudio := as != nil
	containerCompat := false
	if container == "mp4" {
		containerCompat = origMIME == "video/mp4" || origMIME == "video/x-m4v" || origMIME == "video/quicktime" ||
			origExt == ".mp4" || origExt == ".m4v" || origExt == ".mov"
	} else { // webm
		containerCompat = origMIME == "video/webm" || origExt == ".webm"
	}
	compatible := containerCompat && (!hasAudio || (container == "mp4" && as.CodecName == "aac") || (container == "webm" && as.CodecName == "opus"))
	if compatible {
		tag := strings.ToLower(strings.TrimSpace(vs.CodecTag))
		if tag == "[0][0][0][0]" {
			tag = ""
		}
		switch codec {
		case "h264":
			compatible = vs.CodecName == "h264" && (tag == "" || tag == "avc1" || tag == "avc3")
		case "hevc":
			compatible = vs.CodecName == "hevc" && (tag == "" || tag == "hvc1")
		case "av1":
			compatible = vs.CodecName == "av1" && (tag == "" || tag == "av01")
		}
	}
	if compatible {
		// Already in the target codec/container (and audio): don't recompress
		// already compressed media.
		return Result{UseOriginal: true, Note: "already compatible"}, nil
	}
	ext, contentType := "mp4", "video/mp4"
	if container == "webm" {
		ext, contentType = "webm", "video/webm"
	}
	tmp, err := os.CreateTemp(filepath.Join(s.cfg.CacheDir, "tmp"), "vid-*."+ext)
	if err != nil {
		return Result{}, err
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-threads", strconv.Itoa(s.ffmpegThreads(2)), "-i", srcPath}
	if padOdd {
		// Body must remain aligned for the 4:2:0 encoder; only odd edges get
		// a one-pixel black border.
		args = append(args, "-vf", "pad=ceil(iw/2)*2:ceil(ih/2)*2:0:0:black")
	}
	crf := strconv.Itoa(s.cfg.VideoCRF)
	if s.cfg.VideoEncoder == "nvenc" {
		args = append(args, "-c:v", nvencEncoderName(codec), "-preset", s.cfg.VideoPreset,
			"-tune", "hq", "-rc", "vbr", "-cq", crf, "-b:v", "0", "-pix_fmt", "yuv420p")
		if codec == "hevc" {
			args = append(args, "-tag:v", "hvc1")
		}
	} else {
		switch codec {
		case "h264":
			args = append(args, "-c:v", "libx264", "-preset", s.cfg.VideoPreset, "-crf", crf, "-pix_fmt", "yuv420p")
		case "hevc":
			args = append(args, "-c:v", "libx265", "-preset", s.cfg.VideoPreset, "-crf", crf, "-pix_fmt", "yuv420p", "-tag:v", "hvc1")
		case "av1":
			args = append(args, "-c:v", "libsvtav1", "-preset", s.cfg.VideoPreset, "-crf", crf, "-pix_fmt", "yuv420p")
		}
	}
	if hasAudio {
		if container == "webm" {
			if as.CodecName == "opus" {
				// Never re-encode an existing Opus track into Opus.
				args = append(args, "-c:a", "copy")
			} else {
				args = append(args, "-c:a", "libopus", "-b:a", opusBitrate(as.Channels, int(as.BitRate)), "-vbr", "on")
			}
		} else {
			if as.CodecName == "aac" {
				args = append(args, "-c:a", "copy")
			} else {
				args = append(args, "-c:a", "aac", "-b:a", "96k")
			}
		}
	} else {
		args = append(args, "-an")
	}
	if container == "mp4" {
		args = append(args, "-movflags", "+faststart")
	}
	args = append(args, tmpPath)
	if err := s.runFFmpeg(ctx, 30*time.Minute, args); err != nil {
		return Result{}, err
	}
	outStat, err := os.Stat(tmpPath)
	if err != nil || outStat.Size() == 0 {
		return Result{UseOriginal: true, Note: "empty transcode output"}, nil
	}
	if float64(outStat.Size()) >= float64(srcSize)*(1-s.cfg.MinSavings) {
		return Result{UseOriginal: true, Note: "no size benefit"}, nil
	}
	finalPath := filepath.Join(mediaDir, key+"."+ext)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return Result{}, err
	}
	note := fmt.Sprintf("%s->%s/%s", vs.CodecName, codec, container)
	if padOdd {
		note += fmt.Sprintf(" (padded %dx%d->%dx%d)", vs.Width, vs.Height, vs.Width+vs.Width%2, vs.Height+vs.Height%2)
	}
	return Result{UseOriginal: false, ContentType: contentType, Ext: ext, Size: outStat.Size(), Note: note}, nil
}

func (s *Service) transcodeAudio(ctx context.Context, srcPath string, srcSize int64, origMIME, origExt string, as *probeStream, key, mediaDir string) (Result, error) {
	if s.cfg.AudioCodec == "opus" {
		if as.CodecName == "opus" {
			return Result{UseOriginal: true, Note: "already opus"}, nil
		}
		tmp, err := os.CreateTemp(filepath.Join(s.cfg.CacheDir, "tmp"), "aud-*.opus")
		if err != nil {
			return Result{}, err
		}
		tmpPath := tmp.Name()
		tmp.Close()
		defer os.Remove(tmpPath)
		args := []string{
			"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-i", srcPath,
			"-vn", "-map", "0:a:0", "-c:a", "libopus", "-b:a", opusBitrate(as.Channels, int(as.BitRate)),
			"-vbr", "on", "-f", "opus", tmpPath,
		}
		if err := s.runFFmpeg(ctx, 5*time.Minute, args); err != nil {
			return Result{}, err
		}
		outStat, err := os.Stat(tmpPath)
		if err != nil || outStat.Size() == 0 {
			return Result{UseOriginal: true, Note: "empty transcode output"}, nil
		}
		// Never let Opus (or container overhead) make an audio file larger
		// than the original; lossy sources stay untouched when not smaller.
		if float64(outStat.Size()) >= float64(srcSize)*(1-s.cfg.MinSavings) {
			return Result{UseOriginal: true, Note: "no size benefit"}, nil
		}
		finalPath := filepath.Join(mediaDir, key+".opus")
		if err := os.Rename(tmpPath, finalPath); err != nil {
			return Result{}, err
		}
		return Result{UseOriginal: false, ContentType: "audio/ogg", Ext: "opus", Size: outStat.Size(), Note: fmt.Sprintf("%s->opus", as.CodecName)}, nil
	}
	containerCompat := origMIME == "audio/mp4" || origMIME == "audio/m4a" || origMIME == "audio/x-m4a" ||
		origExt == ".m4a" || origExt == ".mp4"
	if containerCompat && as.CodecName == "aac" {
		return Result{UseOriginal: true, Note: "already aac/m4a"}, nil
	}
	bitrate := audioBitrate(as.Channels)
	tmp, err := os.CreateTemp(filepath.Join(s.cfg.CacheDir, "tmp"), "aud-*.m4a")
	if err != nil {
		return Result{}, err
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-i", srcPath,
		"-vn", "-map", "0:a:0", "-c:a", "aac", "-b:a", bitrate, "-movflags", "+faststart", tmpPath}
	if err := s.runFFmpeg(ctx, 5*time.Minute, args); err != nil {
		return Result{}, err
	}
	outStat, err := os.Stat(tmpPath)
	if err != nil || outStat.Size() == 0 {
		return Result{UseOriginal: true, Note: "empty transcode output"}, nil
	}
	// MP3 is already universally supported; only replace it when AAC is
	// meaningfully smaller. Opus/Vorbis/FLAC/PCM are converted for Kiwix
	// compatibility even when the result is not smaller.
	if as.CodecName == "mp3" && float64(outStat.Size()) >= float64(srcSize)*(1-s.cfg.MinSavings) {
		return Result{UseOriginal: true, Note: "no size benefit"}, nil
	}
	finalPath := filepath.Join(mediaDir, key+".m4a")
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return Result{}, err
	}
	return Result{UseOriginal: false, ContentType: "audio/mp4", Ext: "m4a", Size: outStat.Size(), Note: fmt.Sprintf("%s->aac/m4a", as.CodecName)}, nil
}

func opusBitrate(channels, sourceBitRate int) string {
	target := 96000
	switch {
	case channels == 1:
		target = 64000
	case channels > 2:
		target = 128000
	}
	// A low-bitrate source must not be re-encoded at a much higher Opus
	// bitrate (that would make the "optimized" file larger).
	if sourceBitRate > 0 && sourceBitRate < target {
		target = sourceBitRate
	}
	kbps := (target + 500) / 1000
	if kbps < 16 {
		kbps = 16
	}
	return strconv.Itoa(kbps) + "k"
}

func cwebpSupported(mime, ext string) bool {
	mime = strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	ext = strings.ToLower(ext)
	if mime != "" {
		switch mime {
		case "image/jpeg", "image/jpg", "image/pjpeg", "image/png", "image/tiff":
		default:
			return false
		}
		return true
	}
	switch ext {
	case ".jpg", ".jpeg", ".png", ".tif", ".tiff":
		return true
	}
	return false
}

func (s *Service) runCWebP(ctx context.Context, srcPath, dstPath string) error {
	cctx, cancel := context.WithTimeout(ctx, imageEncodeTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, s.cfg.CWebP,
		"-quiet", "-q", strconv.Itoa(s.cfg.ImageQuality), "-m", "6", srcPath, "-o", dstPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("cwebp %v: %s", err, truncate(strings.TrimSpace(stderr.String()), 200))
	}
	return nil
}

func audioBitrate(channels int) string {
	switch {
	case channels == 1:
		return "64k"
	case channels > 2:
		return "128k"
	default:
		return "96k"
	}
}

func (s *Service) runFFmpeg(ctx context.Context, timeout time.Duration, args []string) error {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, s.cfg.FFmpeg, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg %v: %s", err, truncate(strings.TrimSpace(stderr.String()), 200))
	}
	return nil
}

func readCache(dir, key string) (Result, bool) {
	data, err := os.ReadFile(filepath.Join(dir, key+".json"))
	if err != nil {
		return Result{}, false
	}
	var r Result
	if err := json.Unmarshal(data, &r); err != nil {
		return Result{}, false
	}
	if !r.UseOriginal {
		if r.Ext == "" {
			return Result{}, false
		}
		p := filepath.Join(dir, key+"."+r.Ext)
		st, err := os.Stat(p)
		if err != nil || st.Size() == 0 {
			return Result{}, false
		}
		r.OutputPath = p
		r.Size = st.Size()
	}
	return r, true
}

func writeCache(dir, key string, r Result) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".cache-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, filepath.Join(dir, key+".json"))
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
