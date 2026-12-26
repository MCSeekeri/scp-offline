package urlutil

import (
	"net/url"
	"path"
	"strings"

	"github.com/MCSeekeri/scp-offline/internal/model"
)

var imageExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".svg": true, ".avif": true, ".bmp": true, ".ico": true, ".apng": true,
	".tif": true, ".tiff": true,
}

var fontExts = map[string]bool{
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
}

var videoExts = map[string]bool{
	".mp4": true, ".m4v": true, ".webm": true, ".mov": true, ".ogv": true, ".mkv": true,
}

var audioExts = map[string]bool{
	".mp3": true, ".ogg": true, ".oga": true, ".wav": true, ".flac": true,
	".m4a": true, ".aac": true, ".opus": true,
}

// Normalize canonicalizes an HTTP(S) URL for deduplication.
func Normalize(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(u.Host)
	if (scheme == "http" && strings.HasSuffix(host, ":80")) || (scheme == "https" && strings.HasSuffix(host, ":443")) {
		host = host[:strings.LastIndex(host, ":")]
	}
	// Wikidot site hostnames are canonical without www (and the www
	// subdomain fails TLS certificate verification).
	if strings.HasPrefix(host, "www.") && strings.HasSuffix(host, ".wikidot.com") {
		rest := strings.TrimPrefix(host, "www.")
		if rest != "wikidot.com" {
			host = rest
		}
	}
	u.Scheme = scheme
	u.Host = host
	u.Fragment = ""
	if u.RawQuery == "" {
		// "https://host/path?" and "https://host/path" are the same resource;
		// drop the dangling '?' so dedup has one canonical form.
		u.ForceQuery = false
	}
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), true
}

// Resolve resolves ref against base and returns a normalized HTTP(S) URL.
// Non-HTTP schemes (data, javascript, mailto, ...) are rejected.
func Resolve(base *url.URL, ref string) (string, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "#") {
		return "", false
	}
	lower := strings.ToLower(ref)
	for _, p := range []string{"data:", "javascript:", "mailto:", "blob:", "about:", "tel:"} {
		if strings.HasPrefix(lower, p) {
			return "", false
		}
	}
	u, err := url.Parse(ref)
	if err != nil {
		return "", false
	}
	if base != nil {
		u = base.ResolveReference(u)
		if base.Scheme == "https" && u.Scheme == "http" &&
			strings.EqualFold(strings.TrimPrefix(strings.ToLower(u.Hostname()), "www."), strings.TrimPrefix(strings.ToLower(base.Hostname()), "www.")) {
			u.Scheme = "https"
		}
	}
	return Normalize(u.String())
}

func Parse(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	return u
}

func Host(raw string) string {
	u := Parse(raw)
	if u == nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func Ext(raw string) string {
	u := Parse(raw)
	if u == nil {
		return ""
	}
	return strings.ToLower(path.Ext(u.Path))
}

// KindFromURL guesses the resource kind from its extension.
func KindFromURL(raw string) string {
	ext := Ext(raw)
	switch {
	case imageExts[ext]:
		return model.KindImage
	case fontExts[ext]:
		return model.KindFont
	case videoExts[ext]:
		return model.KindVideo
	case audioExts[ext]:
		return model.KindAudio
	case ext == ".css":
		return model.KindCSS
	case ext == ".js" || ext == ".mjs":
		return model.KindJS
	default:
		return model.KindAsset
	}
}

func IsImageExt(ext string) bool { return imageExts[strings.ToLower(ext)] }

// LooksLikeImageURL reports whether a link is a direct image (used for <a href>).
func LooksLikeImageURL(raw string) bool {
	if ext := Ext(raw); imageExts[ext] {
		return true
	}
	u := Parse(raw)
	if u == nil {
		return false
	}
	if strings.Contains(u.Path, "/local--files/") && imageExts[strings.ToLower(path.Ext(u.Path))] {
		return true
	}
	return false
}
