package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/MCSeekeri/scp-offline/internal/crawler"
	"github.com/MCSeekeri/scp-offline/internal/media"
	"github.com/MCSeekeri/scp-offline/internal/optimize"
)

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "crawl":
		handleErr(runCrawl(os.Args[2:]))
	case "optimize":
		handleErr(runOptimize(os.Args[2:]))
	case "status":
		handleErr(runStatus(os.Args[2:]))
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func handleErr(err error) {
	if err == nil {
		return
	}
	if errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "interrupted: state saved; rerun the same command to resume")
		os.Exit(130)
	}
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

func usage() {
	fmt.Fprint(os.Stderr, `scpcrawl - offline archiver for SCP Wiki (Wikidot)

Usage:
  scpcrawl crawl     [flags]   crawl sitemap pages + all discovered assets into WARC
  scpcrawl optimize  [flags]   rewrite WARC for warc2zim + transcode images/gifs/videos
  scpcrawl status    [flags]   show crawl state summary

Pipeline:
  scpcrawl crawl -data ./data
  scpcrawl optimize -data ./data
  warc2zim ./data/zim-warcs -u https://scp-wiki-cn.wikidot.com/ \
    --name scp-wiki-cn --title "SCP 基金会 中文分部 Wiki" --lang zh --custom-css custom.css

Homepage depth sample (pages only):
  scpcrawl crawl -data ./data-depth3 -seed-url https://scp-wiki-cn.wikidot.com/ -max-depth 3 -pages-only
`)
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func runCrawl(args []string) error {
	fs := flag.NewFlagSet("crawl", flag.ContinueOnError)
	data := fs.String("data", "./data", "state + WARC directory")
	sitemapURL := fs.String("sitemap", "https://scp-wiki-cn.wikidot.com/sitemap.xml", "sitemap index URL")
	urlFile := fs.String("url-file", "", "optional file of page URLs (overrides -sitemap)")
	seedURL := fs.String("seed-url", "", "start from this page instead of -sitemap/-url-file")
	maxDepth := fs.Int("max-depth", 0, "follow same-site page links up to N hops (0 = off; requires -seed-url or -url-file for a useful seed)")
	pagesOnly := fs.Bool("pages-only", false, "crawl only wiki pages, skip images/fonts/CSS/JS assets")
	includeThreads := fs.Bool("include-threads", false, "include forum thread sitemaps")
	googleFonts := fs.String("google-fonts", "compact", "Google Fonts CSS mode: compact (legacy UA, few whole WOFF files) or sliced (modern UA, all unicode-range woff2 subsets)")
	respectRobots := fs.Bool("respect-robots", false, "opt-in: respect robots.txt for wiki page URLs (default: ignored, no robots.txt requests)")
	retryFailed := fs.Bool("retry-failed", false, "retry URLs that previously failed")
	retrySkipped := fs.Bool("retry-skipped", false, "retry URLs that were previously skipped (e.g. changed robots/block policy)")
	incremental := fs.Bool("incremental", false, "with sitemap: refetch pages whose <lastmod> is newer than the last crawl; new sitemap pages are still added")
	userAgent := fs.String("ua", "", "User-Agent override")
	pageConc := fs.Int("page-concurrency", 10, "page workers")
	assetConc := fs.Int("asset-concurrency", 10, "asset workers")
	pageRPS := fs.Float64("page-rps", 10, "global page requests per second")
	assetRPS := fs.Float64("asset-rps", 16, "global asset requests per second")
	hostConc := fs.Int("asset-host-concurrency", 4, "max concurrent requests per asset host")
	maxAttempts := fs.Int("max-attempts", 4, "max attempts per URL")
	attemptTimeout := fs.Duration("attempt-timeout", 60*time.Second, "timeout per attempt")
	maxBody := fs.Int64("max-body-bytes", 512<<20, "max response body bytes")
	maxParse := fs.Int64("max-parse-bytes", 32<<20, "max HTML/CSS/JS bytes parsed for discovery")
	warcMax := fs.Int64("warc-max-bytes", 1<<30, "WARC rotation size")
	blockHosts := fs.String("block-script-hosts", "", "comma-separated script host blocklist; 'none' disables; empty uses built-in ad list")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var blocked []string
	if *blockHosts == "none" {
		blocked = []string{}
	} else if strings.TrimSpace(*blockHosts) != "" {
		for _, h := range strings.Split(*blockHosts, ",") {
			if h = strings.TrimSpace(h); h != "" {
				blocked = append(blocked, h)
			}
		}
	}
	ctx, stop := signalContext()
	defer stop()
	c := crawler.New(crawler.Config{
		DataDir:              *data,
		SitemapURL:           *sitemapURL,
		URLFile:              *urlFile,
		SeedURL:              *seedURL,
		MaxDepth:             *maxDepth,
		PagesOnly:            *pagesOnly,
		IncludeThreads:       *includeThreads,
		GoogleFonts:          *googleFonts,
		RespectRobots:        *respectRobots,
		RetryFailed:          *retryFailed,
		RetrySkipped:         *retrySkipped,
		Incremental:          *incremental,
		UserAgent:            *userAgent,
		PageConcurrency:      *pageConc,
		AssetConcurrency:     *assetConc,
		PageRPS:              *pageRPS,
		AssetRPS:             *assetRPS,
		AssetHostConcurrency: *hostConc,
		MaxAttempts:          *maxAttempts,
		AttemptTimeout:       *attemptTimeout,
		MaxBodyBytes:         *maxBody,
		MaxParseBytes:        *maxParse,
		WarcMaxFileSize:      *warcMax,
		BlockScriptHosts:     blocked,
		Logger:               log.New(os.Stderr, "", log.LstdFlags),
	})
	return c.Run(ctx)
}

func runOptimize(args []string) error {
	fs := flag.NewFlagSet("optimize", flag.ContinueOnError)
	data := fs.String("data", "./data", "data directory")
	inDir := fs.String("in", "", "input WARC directory (default <data>/warcs)")
	outDir := fs.String("out", "", "output WARC directory (default <data>/zim-warcs)")
	jobs := fs.Int("jobs", 0, "parallel WARC files (0 = all CPUs)")
	mediaThreads := fs.Int("media-threads", 0, "FFmpeg threads per media encode (0 = auto: CPUs / active WARC jobs)")
	clean := fs.Bool("clean", false, "remove existing *.warc.gz in output dir first")
	noTranscode := fs.Bool("no-transcode", false, "skip media transcoding (rewrite WARC only)")
	minSavings := fs.Float64("min-savings", 0.02, "minimum size saving required to replace an original")
	imageQ := fs.Int("image-quality", 80, "image quality (0-100; WebP quality / AVIF CRF mapping)")
	imageCodec := fs.String("image-codec", "auto", "image codec: auto (encode AVIF+WebP, pick smaller; default), avif, or webp")
	imagePreset := fs.String("image-preset", "4", "AVIF speed preset 0-8 (0 slowest/smallest, 8 fastest); libaom cpu-used, fallback SVT preset")
	audioCodec := fs.String("audio-codec", "opus", "audio codec for pure audio: opus (default) or aac")
	videoCodec := fs.String("video-codec", "av1", "video codec: h264, hevc, or av1 (default, software SVT-AV1)")
	videoContainer := fs.String("video-container", "", "video container: webm (default for av1, uses Opus) or mp4 (default for h264/hevc)")
	videoEncoder := fs.String("video-encoder", "auto", "video encoder: auto (software SVT-AV1 for av1; NVENC if available for legacy codecs), software, or nvenc")
	videoPreset := fs.String("video-preset", "", "encoder preset: x264/x265 name (default veryslow) or SVT-AV1 number 0-13 (default 3)")
	videoCRF := fs.Int("video-crf", 28, "video CRF (x264/x265/SVT-AV1)")
	videoMin := fs.Int64("video-min-bytes", 256<<10, "skip video transcode below this size")
	maxMedia := fs.Int64("max-media-bytes", 2<<30, "skip transcode for media larger than this")
	ffmpeg := fs.String("ffmpeg", "ffmpeg", "ffmpeg binary")
	ffprobe := fs.String("ffprobe", "ffprobe", "ffprobe binary")
	cwebp := fs.String("cwebp", "", "path to cwebp binary (default: auto-detect in PATH; falls back to ffmpeg if unavailable)")
	avifenc := fs.String("avifenc", "", "path to avifenc binary (default: auto-detect in PATH) for animated AVIF")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *inDir == "" {
		*inDir = filepath.Join(*data, "warcs")
	}
	if *outDir == "" {
		*outDir = filepath.Join(*data, "zim-warcs")
	}
	ctx, stop := signalContext()
	defer stop()
	return optimize.Run(ctx, optimize.Config{
		DataDir:       *data,
		InDir:         *inDir,
		OutDir:        *outDir,
		Jobs:          *jobs,
		Clean:         *clean,
		MaxMediaBytes: *maxMedia,
		Logger:        log.New(os.Stderr, "", log.LstdFlags),
		Media: media.Config{
			FFmpeg:         *ffmpeg,
			FFprobe:        *ffprobe,
			CWebP:          *cwebp,
			AvifEnc:        *avifenc,
			CacheDir:       filepath.Join(*data, "media-cache"),
			Disabled:       *noTranscode,
			MinSavings:     *minSavings,
			ImageQuality:   *imageQ,
			ImageCodec:     *imageCodec,
			ImagePreset:    *imagePreset,
			AudioCodec:     *audioCodec,
			VideoCodec:     *videoCodec,
			VideoContainer: *videoContainer,
			VideoEncoder:   *videoEncoder,
			VideoPreset:    *videoPreset,
			VideoCRF:       *videoCRF,
			VideoMinBytes:  *videoMin,
			Threads:        *mediaThreads,
		},
	})
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	data := fs.String("data", "./data", "data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return crawler.Status(*data, os.Stdout)
}
