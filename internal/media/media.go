package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	CacheDir       string
	Disabled       bool
	MinSavings     float64
	ImageQuality   int
	VideoCodec     string
	VideoContainer string
	VideoEncoder   string
	VideoPreset    string
	VideoCRF       int
	VideoMinBytes  int64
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
	if cfg.VideoCRF <= 0 {
		cfg.VideoCRF = 28
	}
	if cfg.VideoCodec == "" {
		cfg.VideoCodec = "hevc"
	}
	cfg.VideoCodec = strings.ToLower(strings.TrimSpace(cfg.VideoCodec))
	switch cfg.VideoCodec {
	case "h264", "hevc", "av1":
	default:
		return nil, fmt.Errorf("invalid video codec %q (want h264, hevc or av1)", cfg.VideoCodec)
	}
	if cfg.VideoContainer == "" {
		cfg.VideoContainer = "mp4"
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
		cfg.VideoEncoder = "auto"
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
			if hasNVENC(cfg.FFmpeg, nvencName) {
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
				cfg.VideoPreset = "4"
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
	profile := fmt.Sprintf("v7;imgq=%d;cwebp=%d;vcodec=%s;vcontainer=%s;vencoder=%s;vpreset=%s;crf=%d;save=%.4f",
		cfg.ImageQuality, cwebpOn, cfg.VideoCodec, cfg.VideoContainer, cfg.VideoEncoder, cfg.VideoPreset, cfg.VideoCRF, cfg.MinSavings)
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
	key := hashHex(s.profile + "|" + sum)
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
	return classify(mime, ext) != ""
}

func classify(mime, ext string) string {
	mime = strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	ext = strings.ToLower(ext)
	switch mime {
	case "image/jpeg", "image/jpg", "image/pjpeg", "image/png", "image/gif",
		"image/webp", "image/bmp", "image/x-ms-bmp", "image/tiff", "image/avif", "image/apng":
		return "image"
	case "video/mp4", "video/x-m4v", "video/webm", "video/quicktime":
		return "video"
	case "audio/mpeg", "audio/mp3", "audio/ogg", "audio/opus", "audio/wav", "audio/x-wav", "audio/wave",
		"audio/flac", "audio/x-flac", "audio/mp4", "audio/m4a", "audio/x-m4a", "audio/aac", "audio/webm":
		return "audio"
	case "image/svg+xml":
		return ""
	}
	if mime == "" || mime == "application/octet-stream" || mime == "binary/octet-stream" {
		switch ext {
		case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".tif", ".tiff", ".avif", ".apng":
			return "image"
		case ".mp4", ".m4v", ".webm", ".mov":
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
	NbFrames    flexInt `json:"nb_frames"`
	Channels    int     `json:"channels"`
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
		"stream=codec_type,codec_name,codec_tag_string,width,height,nb_frames,channels:stream_disposition=attached_pic", "-of", "json", path)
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

func (s *Service) transcodeImage(ctx context.Context, srcPath string, srcSize int64, origMIME, origExt string, vs *probeStream, key, mediaDir string) (Result, error) {
	if origMIME == "image/webp" || origExt == ".webp" {
		return Result{UseOriginal: true, Note: "already webp"}, nil
	}
	animated := (vs.CodecName == "gif" || vs.CodecName == "apng") && vs.NbFrames > 1
	if vs.CodecName == "webp_anim" {
		animated = true
	}
	tmp, err := os.CreateTemp(filepath.Join(s.cfg.CacheDir, "tmp"), "img-*.webp")
	if err != nil {
		return Result{}, err
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)
	usedCWebP := false
	if !animated && s.cfg.CWebP != "" && cwebpSupported(origMIME, origExt) {
		os.Remove(tmpPath)
		if err := s.runCWebP(ctx, srcPath, tmpPath); err == nil {
			usedCWebP = true
		} else if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
	}
	if !usedCWebP {
		args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-threads", "1", "-i", srcPath}
		if animated {
			args = append(args, "-c:v", "libwebp_anim", "-loop", "0", "-quality", strconv.Itoa(s.cfg.ImageQuality), "-compression_level", "6")
		} else {
			args = append(args, "-c:v", "libwebp", "-quality", strconv.Itoa(s.cfg.ImageQuality), "-compression_level", "6")
		}
		args = append(args, tmpPath)
		if err := s.runFFmpeg(ctx, 3*time.Minute, args); err != nil {
			return Result{}, err
		}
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
	return Result{UseOriginal: false, ContentType: "image/webp", Ext: "webp", Size: outStat.Size(), Note: fmt.Sprintf("%s->webp", vs.CodecName)}, nil
}

func (s *Service) transcodeVideo(ctx context.Context, srcPath string, srcSize int64, origMIME, origExt string, vs *probeStream, as *probeStream, key, mediaDir string) (Result, error) {
	// Preserve the original frame size. All supported codecs use 4:2:0 and
	// require even dimensions; odd-sized videos are left untouched rather
	// than changing resolution.
	if vs.Width%2 != 0 || vs.Height%2 != 0 {
		return Result{UseOriginal: true, Note: "odd dimensions preserved; not transcoded"}, nil
	}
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
		switch codec {
		case "h264":
			compatible = vs.CodecName == "h264" && (vs.CodecTag == "" || vs.CodecTag == "avc1" || vs.CodecTag == "avc3")
		case "hevc":
			compatible = vs.CodecName == "hevc" && vs.CodecTag == "hvc1"
		case "av1":
			compatible = vs.CodecName == "av1" && (vs.CodecTag == "" || vs.CodecTag == "av01")
		}
	}
	if compatible && srcSize < s.cfg.VideoMinBytes {
		return Result{UseOriginal: true, Note: "video below min size"}, nil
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
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-threads", "2", "-i", srcPath}
	// No -vf scale: keep original resolution.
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
			args = append(args, "-c:a", "libopus", "-b:a", audioBitrate(as.Channels))
		} else {
			args = append(args, "-c:a", "aac", "-b:a", "96k")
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
	return Result{UseOriginal: false, ContentType: contentType, Ext: ext, Size: outStat.Size(), Note: fmt.Sprintf("%s->%s/%s", vs.CodecName, codec, container)}, nil
}

func (s *Service) transcodeAudio(ctx context.Context, srcPath string, srcSize int64, origMIME, origExt string, as *probeStream, key, mediaDir string) (Result, error) {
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
	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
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
