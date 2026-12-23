// Package urlrewrite is a line-by-line port of zimscraperlib's
// rewriting/url_rewriting.py (plus rewriting/rules.py) to Go.
//
// It deliberately does NOT reuse internal/urlutil: the crawler's
// normalization rules differ from the Python rewriter's. The Python
// semantics preserved here include:
//
//   - ZIM paths are fully decoded (except %2F in the path, kept encoded
//     uppercase) and prefixed with REPLAY_MARKER ("-/").
//   - "." / ".." segments in a normalized path are escaped by prefixing
//     "_" (escapeDotSegments), recursively for already-escaped segments.
//   - Fuzzy rules (FUZZY_RULES) are applied to "host/path?query" during
//     normalization; DEFUZZY_RULES reverse them best-effort in denormalize.
//   - _urljoin mirrors the Python custom join (not urllib.parse.urljoin
//     and not net/url ResolveReference): consecutive slashes are kept,
//     dot-segments are removed only on the merged-path branch, an empty
//     query inherits the base query, and a scheme mismatch returns the
//     reference unchanged.
//   - Document URIs are relative paths quoted with safe="/=," plus an
//     optional "#fragment" appended unquoted.
package urlrewrite

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"
)

// ReplayMarker is prepended to every ZIM path produced by NormalizeURL.
// Python name: REPLAY_MARKER.
const ReplayMarker = "-/"

// REPLAY_MARKER is the Python spelling, kept as an alias for parity with
// the source and callers ported from it.
const REPLAY_MARKER = ReplayMarker

// ---------------------------------------------------------------------------
// Rules table (rewriting/rules.py, automatically generated upstream).
// Pattern/Replace are the original Python re patterns/replacements;
// compilation translates the two constructs RE2 lacks (see compileRule).
// ---------------------------------------------------------------------------

// FuzzyRule is one entry of FUZZY_RULES / DEFUZZY_RULES.
type FuzzyRule struct {
	Pattern string
	Replace string
}

// FuzzyRules is the complete FUZZY_RULES table.
var FuzzyRules = []FuzzyRule{
	{`.*googlevideo.com/(videoplayback(?=\?)).*[?&](id=[^&]+).*`, `youtube.fuzzy.replayweb.page/\1?\2`},
	{`(?:www\.)?youtube(?:-nocookie)?\.com/(get_video_info\?).*(video_id=[^&]+).*`, `youtube.fuzzy.replayweb.page/\1\2`},
	{`i\.ytimg\.com\/vi\/(.*?)\/.*?\.(\w*?)(?:\?.*|$)`, `i.ytimg.com.fuzzy.replayweb.page/vi/\1/thumbnail.\2`},
	{`([^?]+)\?[\d]+$`, `\1`},
	{`(?:www\.)?youtube(?:-nocookie)?\.com\/(youtubei\/[^?]+).*(videoId[^&]+).*`, `youtube.fuzzy.replayweb.page/\1?\2`},
	{`(?:www\.)?youtube(?:-nocookie)?\.com/embed/([^?]+).*`, `youtube.fuzzy.replayweb.page/embed/\1`},
	{`.*(?:gcs-vimeo|vod|vod-progressive|vod-adaptive)\.akamaized\.net.*\/(.+?.mp4)\?.*range=(.*?)(?:&.*|$)`, `vimeo-cdn.fuzzy.replayweb.page/\1?range=\2`},
	{`.*(?:gcs-vimeo|vod|vod-progressive)\.akamaized\.net.*?\/([\d/]+.mp4)$`, `vimeo-cdn.fuzzy.replayweb.page/\1`},
	{`.*player.vimeo.com\/(video\/[\d]+)\?.*`, `vimeo.fuzzy.replayweb.page/\1`},
	{`.*i\.vimeocdn\.com\/(.*)\?.*`, `i.vimeocdn.fuzzy.replayweb.page/\1`},
	{`cheatography\.com\/scripts\/(.*).js.*[?&](v=[^&]+).*`, `cheatography.com.fuzzy.replayweb.page/scripts/\1.js?\2`},
	{`blogger\.googleusercontent\.com\/img\/(.*\.jpg)=.*`, `blogger.googleusercontent.com.fuzzy.replayweb.page/img/\1.resized`},
	{`(iranwire\.com\/questions\/detail\/.*)\?.*`, `\1`},
	{`((?:www\.)?lesbases\.anct\.gouv\.fr\/[^?]*(?:\?[^#]*?)?)_rsc=[^&]+(.*)`, `\1_rsc=1\2`},
}

// DefuzzyRules is the complete DEFUZZY_RULES table.
var DefuzzyRules = []FuzzyRule{
	{`youtube\.fuzzy\.replayweb\.page/(videoplayback)\?(id=[^&]+)`, `googlevideo.com/\1?\2`},
	{`youtube\.fuzzy\.replayweb\.page/(get_video_info\?)(video_id=[^&]+)`, `www.youtube.com/\1\2`},
	{`i\.ytimg\.com\.fuzzy\.replayweb\.page/vi/(.*?)/thumbnail\.(\w*)`, `i.ytimg.com/vi/\1/thumbnail.\2`},
	{`(?!)`, `\1`},
	{`youtube\.fuzzy\.replayweb\.page/(youtubei/[^?]+)\?(videoId[^&]+)`, `www.youtube.com/\1?\2`},
	{`youtube\.fuzzy\.replayweb\.page/embed/(.+)`, `www.youtube.com/embed/\1`},
	{`vimeo-cdn\.fuzzy\.replayweb\.page/(.+?\.mp4)\?range=(.*)`, `vod.akamaized.net/\1?range=\2`},
	{`vimeo-cdn\.fuzzy\.replayweb\.page/(.+)`, `vod.akamaized.net/\1`},
	{`vimeo\.fuzzy\.replayweb\.page/(.+)`, `player.vimeo.com/\1`},
	{`i\.vimeocdn\.fuzzy\.replayweb\.page/(.+)`, `i.vimeocdn.com/\1`},
	{`cheatography\.com\.fuzzy\.replayweb\.page/scripts/(.+)\.js\?(v=[^&]+)`, `cheatography.com/scripts/\1.js?\2`},
	{`blogger\.googleusercontent\.com\.fuzzy\.replayweb\.page/img/(.+)\.resized`, `blogger.googleusercontent.com/img/\1`},
	{`(?!)`, `\1`},
	{`(?!)`, `\1`},
}

// FUZZY_RULES / DEFUZZY_RULES are the Python spellings of FuzzyRules /
// DefuzzyRules.
var (
	FUZZY_RULES   = FuzzyRules
	DEFUZZY_RULES = DefuzzyRules
)

type compiledRule struct {
	re      *regexp.Regexp
	replace string
}

// compileRule translates a Python re pattern to RE2:
//   - "(?!)from" never-match (used for the no-op defuzzy rules) becomes
//     the impossible "a^".
//   - "(videoplayback(?=\?))" (lookahead inside the capture) becomes
//     "(videoplayback)\?": the "?" is consumed here and the following
//     ".*[?&]" still matches the query parameter, so group numbering
//     (\1=videoplayback, \2=id=...) is unchanged.
func compileRule(r FuzzyRule) compiledRule {
	pat := r.Pattern
	if pat == "(?!)" {
		pat = `a^`
	} else {
		pat = strings.Replace(pat, `(videoplayback(?=\?))`, `(videoplayback)\?`, 1)
	}
	return compiledRule{re: regexp.MustCompile(`^(?:` + pat + `)`), replace: r.Replace}
}

var compiledFuzzyRules = compileRules(FuzzyRules)
var compiledDefuzzyRules = compileRules(DefuzzyRules)

func compileRules(rules []FuzzyRule) []compiledRule {
	out := make([]compiledRule, len(rules))
	for i, r := range rules {
		out[i] = compileRule(r)
	}
	return out
}

// expandReplace mirrors Python's Match.expand for the replacement syntax
// used in the rules tables: \1..\99 and \g<N>, with "\\" for a literal
// backslash. Any other escaped char is kept literally (backslash + char),
// matching expand's behaviour for e.g. "\?" is never present in replaces.
func expandReplace(repl string, groups []string) string {
	var b strings.Builder
	for i := 0; i < len(repl); i++ {
		c := repl[i]
		if c != '\\' || i+1 >= len(repl) {
			b.WriteByte(c)
			continue
		}
		n := repl[i+1]
		switch {
		case n >= '0' && n <= '9':
			// Python consumes up to two digits for a group reference.
			j := i + 1
			num := int(n - '0')
			if j+1 < len(repl) && repl[j+1] >= '0' && repl[j+1] <= '9' {
				num = num*10 + int(repl[j+1]-'0')
				j++
			}
			if num < len(groups) {
				b.WriteString(groups[num])
			}
			i = j
		case n == 'g' && i+2 < len(repl) && repl[i+2] == '<':
			end := strings.IndexByte(repl[i+3:], '>')
			if end < 0 {
				b.WriteByte(c)
				continue
			}
			num, err := strconv.Atoi(repl[i+3 : i+3+end])
			if err == nil && num < len(groups) {
				b.WriteString(groups[num])
			}
			i = i + 3 + end
		case n == '\\':
			b.WriteByte('\\')
			i++
		default:
			b.WriteByte(n)
			i++
		}
	}
	return b.String()
}

func applyCompiledRules(rules []compiledRule, value string) string {
	for _, rule := range rules {
		m := rule.re.FindStringSubmatch(value)
		if m != nil {
			return expandReplace(rule.replace, m)
		}
	}
	return value
}

// ApplyAdditionalRules applies the first matching FUZZY_RULE.
func ApplyAdditionalRules(uri string) string {
	return applyCompiledRules(compiledFuzzyRules, uri)
}

// Defuzzify applies the first matching DEFUZZY_RULE (best-effort reverse
// of ApplyAdditionalRules).
func Defuzzify(value string) string {
	return applyCompiledRules(compiledDefuzzyRules, value)
}

// ---------------------------------------------------------------------------
// Low-level path quoting helpers (Python: _unquote_path / _requote_path /
// quote / unquote).
// ---------------------------------------------------------------------------

var encodedSlashRX = regexp.MustCompile(`(?i)%2f`)

// unquote is urllib.parse.unquote: %XX decoded as UTF-8 (invalid bytes
// become U+FFFD), invalid % sequences kept literally, "+" untouched.
func unquote(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b = append(b, byte(v))
				i += 2
				continue
			}
		}
		b = append(b, s[i])
	}
	out := string(b)
	if utf8.ValidString(out) {
		return out
	}
	// Mirror errors="replace": one U+FFFD per invalid byte.
	var sb strings.Builder
	for _, r := range out {
		sb.WriteRune(r)
	}
	return sb.String()
}

// _unquote_path: unquote keeping %2F encoded (normalized uppercase).
func unquotePath(path string) string {
	parts := encodedSlashRX.Split(path, -1)
	for i, p := range parts {
		parts[i] = unquote(p)
	}
	return strings.Join(parts, "%2F")
}

// _unquote_path is the Python spelling of unquotePath.
var _unquote_path = unquotePath

// quote is urllib.parse.quote(string, safe=safe): unreserved characters
// (letters, digits, "_.-~") and safe are never quoted; everything else is
// percent-encoded from the UTF-8 bytes with uppercase hex.
func quote(s, safe string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '-' || c == '~' || strings.IndexByte(safe, c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// _requote_path: inverse of _unquote_path; splits on literal "%2F" runs
// and quotes each part with safe="/".
func requotePath(path string) string {
	parts := strings.Split(path, "%2F")
	for i, p := range parts {
		parts[i] = quote(p, "/")
	}
	return strings.Join(parts, "%2F")
}

// _requote_path is the Python spelling of requotePath.
var _requote_path = requotePath

// ---------------------------------------------------------------------------
// URL splitting / joining (Python: urlsplit/urlunsplit/_remove_dot_segments/
// _urljoin). Hand-rolled to keep raw (still-encoded) components exactly as
// Python's urllib.parse keeps them.
// ---------------------------------------------------------------------------

type urlParts struct {
	scheme   string
	netloc   string
	path     string
	query    string
	fragment string
}

// splitURL mirrors urllib.parse.urlsplit(value, scheme=defaultScheme).
// Control characters \t\r\n are removed and leading C0/space stripped,
// as urlsplit does.
func splitURL(value, defaultScheme string, allowFragments bool) urlParts {
	s := strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(value)
	s = strings.TrimLeft(s, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x0b\x0c\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f ")

	var p urlParts
	if allowFragments {
		if idx := strings.IndexByte(s, '#'); idx >= 0 {
			p.fragment = s[idx+1:]
			s = s[:idx]
		}
	}

	// Scheme: ALPHA *( ALPHA / DIGIT / "+" / "-" / "." ) ":" before any
	// "/", "?" (or "#" when fragments disallowed, but scheme scan stops
	// at the first of these anyway).
	rest := s
	p.scheme = defaultScheme
	isSchemeChar := func(c byte, first bool) bool {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
		return !first && ((c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.')
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ':' {
			if i > 0 {
				p.scheme = strings.ToLower(s[:i])
				rest = s[i+1:]
			}
			break
		}
		if c == '/' || c == '?' || c == '#' || !isSchemeChar(c, i == 0) {
			break
		}
	}

	if strings.HasPrefix(rest, "//") {
		author := rest[2:]
		end := len(author)
		for i := 0; i < len(author); i++ {
			if author[i] == '/' || author[i] == '?' || author[i] == '#' {
				end = i
				break
			}
		}
		p.netloc = author[:end]
		rest = author[end:]
	}

	if idx := strings.IndexByte(rest, '?'); idx >= 0 {
		p.path = rest[:idx]
		p.query = rest[idx+1:]
	} else {
		p.path = rest
	}
	return p
}

// hostname mirrors SplitResult.hostname: lowercased, userinfo and port
// stripped, brackets removed for IP-literals.
func (p urlParts) hostname() string {
	host := p.netloc
	if at := strings.LastIndexByte(host, '@'); at >= 0 {
		host = host[at+1:]
	}
	if strings.HasPrefix(host, "[") {
		if end := strings.IndexByte(host, ']'); end >= 0 {
			return strings.ToLower(host[1:end])
		}
		return strings.ToLower(host)
	}
	if idx := strings.IndexByte(host, ':'); idx >= 0 {
		host = host[:idx]
	}
	return strings.ToLower(host)
}

func (p urlParts) username() string {
	if at := strings.LastIndexByte(p.netloc, '@'); at >= 0 {
		userinfo := p.netloc[:at]
		if idx := strings.IndexByte(userinfo, ':'); idx >= 0 {
			return userinfo[:idx]
		}
		return userinfo
	}
	return ""
}

func (p urlParts) password() string {
	if at := strings.LastIndexByte(p.netloc, '@'); at >= 0 {
		userinfo := p.netloc[:at]
		if idx := strings.IndexByte(userinfo, ':'); idx >= 0 {
			return userinfo[idx+1:]
		}
	}
	return ""
}

var usesRelative = map[string]bool{
	"ftp": true, "http": true, "gopher": true, "nntp": true, "imap": true,
	"wais": true, "file": true, "https": true, "shttp": true, "snews": true,
	"prospero": true, "telnet": true, "rwhois": true,
}

var usesNetloc = map[string]bool{
	"ftp": true, "http": true, "gopher": true, "nntp": true, "imap": true,
	"wais": true, "file": true, "https": true, "shttp": true, "snews": true,
	"prospero": true, "telnet": true, "rwhois": true,
}

func unsplitURL(p urlParts) string {
	var b strings.Builder
	if p.scheme != "" {
		b.WriteString(p.scheme)
		b.WriteByte(':')
	}
	if p.netloc != "" || usesNetloc[p.scheme] {
		b.WriteString("//")
		b.WriteString(p.netloc)
	}
	path := p.path
	if p.netloc != "" && path != "" && !strings.HasPrefix(path, "/") {
		// Python urlunsplit inserts "/" between netloc and a
		// non-slash-leading path.
		path = "/" + path
	}
	b.WriteString(path)
	if p.query != "" {
		b.WriteByte('?')
		b.WriteString(p.query)
	}
	if p.fragment != "" {
		b.WriteByte('#')
		b.WriteString(p.fragment)
	}
	return b.String()
}

// _remove_dot_segments: RFC 3986 5.2.4, keeping empty segments.
// path must start with "/".
func removeDotSegments(path string) (string, error) {
	if !strings.HasPrefix(path, "/") {
		return "", fmt.Errorf("path must start with '/'")
	}
	var output []string
	for path != "" {
		switch {
		case path == "/.":
			path = "/"
		case strings.HasPrefix(path, "/./"):
			path = "/" + path[3:]
		case path == "/..":
			path = "/"
			if len(output) > 0 {
				output = output[:len(output)-1]
			}
		case strings.HasPrefix(path, "/../"):
			path = "/" + path[4:]
			if len(output) > 0 {
				output = output[:len(output)-1]
			}
		default:
			end := strings.IndexByte(path[1:], '/')
			if end < 0 {
				output = append(output, path)
				path = ""
			} else {
				end++
				output = append(output, path[:end])
				path = path[end:]
			}
		}
	}
	return strings.Join(output, ""), nil
}

// _remove_dot_segments is the Python spelling of removeDotSegments.
var _remove_dot_segments = removeDotSegments

// _urljoin mirrors the Python custom _urljoin. base must be a non-empty
// absolute URL; an empty ref returns base.
func urlJoin(base, rawURL string) (string, error) {
	if base == "" {
		return "", fmt.Errorf("base must be a non-empty absolute URL")
	}
	if rawURL == "" {
		return base, nil
	}
	b := splitURL(base, "", true)
	p := splitURL(rawURL, b.scheme, true)

	if p.scheme != b.scheme || !usesRelative[p.scheme] {
		return rawURL, nil
	}
	if p.netloc != "" {
		return unsplitURL(p), nil
	}
	p.netloc = b.netloc

	if p.path == "" {
		p.path = b.path
		if p.query == "" {
			p.query = b.query
		}
		return unsplitURL(p), nil
	}

	merged := p.path
	if !strings.HasPrefix(merged, "/") {
		idx := strings.LastIndexByte(b.path, '/')
		prefix := ""
		if idx >= 0 {
			prefix = b.path[:idx]
		}
		merged = prefix + "/" + merged
	}
	cleaned, err := removeDotSegments(merged)
	if err != nil {
		return "", err
	}
	p.path = cleaned
	return unsplitURL(p), nil
}

// _urljoin is the Python spelling of urlJoin.
var _urljoin = urlJoin

// ---------------------------------------------------------------------------
// HttpUrl / ZimPath validation (Python: HttpUrl.check_validity /
// ZimPath.check_validity).
// ---------------------------------------------------------------------------

// HttpUrl is a validated HTTP(S) URL string.
type HttpUrl string

// HTTPUrl is an alias spelling of HttpUrl.
type HTTPUrl = HttpUrl

func (h HttpUrl) String() string { return string(h) }

// CheckValidity mirrors HttpUrl.check_validity.
func (h HttpUrl) CheckValidity() error { return checkHttpURLValidity(string(h)) }

// Validate is an alias for CheckValidity.
func (h HttpUrl) Validate() error { return h.CheckValidity() }

// NewHttpUrl validates value and returns it as an HttpUrl.
func NewHttpUrl(value string) (HttpUrl, error) {
	if err := checkHttpURLValidity(value); err != nil {
		return "", err
	}
	return HttpUrl(value), nil
}

// NewHTTPUrl is an alias for NewHttpUrl.
func NewHTTPUrl(value string) (HTTPUrl, error) { return NewHttpUrl(value) }

func checkHttpURLValidity(value string) error {
	parts := splitURL(value, "", true)
	if parts.scheme != "http" && parts.scheme != "https" {
		return fmt.Errorf("Incorrect HttpUrl scheme in value: %s %s", value, parts.scheme)
	}
	host := parts.hostname()
	if host == "" {
		return fmt.Errorf("Unsupported empty hostname in value: %s", value)
	}
	if !strings.Contains(value, host) {
		// host is already lowercased by hostname(); Python compares
		// hostname.lower() against the raw value, so any upper-case
		// letter actually in the hostname makes this fail.
		return fmt.Errorf("Unsupported upper-case chars in hostname : %s", value)
	}
	return nil
}

// CheckHttpUrlValidity mirrors HttpUrl.check_validity for a raw string.
func CheckHttpUrlValidity(value string) error { return checkHttpURLValidity(value) }

// CheckZimPathValidity mirrors ZimPath.check_validity for a raw string
// (types.ZimPath values and unmarked asset paths are both accepted).
func CheckZimPathValidity(value string) error {
	parts := splitURL(value, "", true)
	if parts.scheme != "" {
		return fmt.Errorf("Unexpected scheme in value: %s %s", value, parts.scheme)
	}
	if h := parts.hostname(); h != "" {
		return fmt.Errorf("Unexpected hostname in value: %s %s", value, h)
	}
	if u := parts.username(); u != "" {
		return fmt.Errorf("Unexpected username in value: %s %s", value, u)
	}
	if pw := parts.password(); pw != "" {
		return fmt.Errorf("Unexpected password in value: %s %s", value, pw)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Dot-segment escaping (Python: escape_dot_segments / unescape_dot_segments).
// ---------------------------------------------------------------------------

var dotSegmentRX = regexp.MustCompile(`^_*\.{1,2}$`)
var escapedDotSegmentRX = regexp.MustCompile(`^_+\.{1,2}$`)

// EscapeDotSegments prefixes segments matching ^_*\.{1,2}$ with "_".
func EscapeDotSegments(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if dotSegmentRX.MatchString(part) {
			parts[i] = "_" + part
		}
	}
	return strings.Join(parts, "/")
}

// UnescapeDotSegments removes one leading "_" from segments matching
// ^_+\.{1,2}$.
func UnescapeDotSegments(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if escapedDotSegmentRX.MatchString(part) {
			parts[i] = part[1:]
		}
	}
	return strings.Join(parts, "/")
}

// ---------------------------------------------------------------------------
// ArticleURLRewriter (Python: ArticleUrlRewriter).
// ---------------------------------------------------------------------------

// ArticleURLRewriter rewrites URLs found in an article against the
// article's own URL. It implements types.URLRewriter.
//
// existing / missing are the caller's known-path sets, kept by reference:
// when rewriteAllURL is false and a path is not in existing, it is added
// to missing (if non-nil) and the absolute URL is kept instead of a
// relative document URI.
type ArticleURLRewriter struct {
	articleURL  string
	articlePath types.ZimPath
	existing    map[types.ZimPath]struct{}
	missing     map[types.ZimPath]struct{}
}

// NewArticleURLRewriter validates articleURL and precomputes its ZIM path.
func NewArticleURLRewriter(articleURL string, existing, missing map[types.ZimPath]struct{}) (*ArticleURLRewriter, error) {
	if _, err := NewHttpUrl(articleURL); err != nil {
		return nil, err
	}
	path, err := NormalizeURL(articleURL)
	if err != nil {
		return nil, err
	}
	return &ArticleURLRewriter{
		articleURL:  articleURL,
		articlePath: path,
		existing:    existing,
		missing:     missing,
	}, nil
}

// ArticleURL returns the original article URL, as stored.
func (r *ArticleURLRewriter) ArticleURL() string { return r.articleURL }

// ArticlePath returns the article's own normalized ZIM path.
func (r *ArticleURLRewriter) ArticlePath() types.ZimPath { return r.articlePath }

// NormalizeURL mirrors ArticleUrlRewriter.normalize for a raw URL string:
// validate as HttpUrl, decode host (punycode) / path (%2F kept) / query
// (+ means space), apply fuzzy rules, escape dot-segments, prefix "-/".
func NormalizeURL(raw string) (types.ZimPath, error) {
	if err := checkHttpURLValidity(raw); err != nil {
		return "", err
	}
	parts := splitURL(raw, "", true)

	hostname := parts.hostname()
	if hostname == "" {
		return "", fmt.Errorf("Hostname is missing")
	}
	if strings.HasPrefix(hostname, "xn--") {
		decoded, err := idna.Lookup.ToUnicode(hostname)
		if err != nil {
			return "", err
		}
		hostname = decoded
	}

	path := parts.path
	if path != "" {
		path = unquotePath(path)
	} else {
		path = "/"
	}

	query := ""
	if parts.query != "" {
		query = "?" + unquote(strings.ReplaceAll(parts.query, "+", " "))
	}

	fuzzified := ApplyAdditionalRules(hostname + path + query)
	zimPath := types.ZimPath(ReplayMarker + EscapeDotSegments(fuzzified))
	if err := CheckZimPathValidity(string(zimPath)); err != nil {
		return "", err
	}
	return zimPath, nil
}

// DenormalizeURL mirrors ArticleUrlRewriter.denormalize: best-effort
// reconstruction of an original URL (scheme always https) from a marked
// ZIM path produced by NormalizeURL.
func DenormalizeURL(path types.ZimPath) (HttpUrl, error) {
	value := string(path)
	if !strings.HasPrefix(value, ReplayMarker) {
		return "", fmt.Errorf("Cannot denormalize an unmarked ZIM path: %s", value)
	}
	value = strings.TrimPrefix(value, ReplayMarker)
	value = UnescapeDotSegments(value)
	value = Defuzzify(value)

	host, rest, _ := strings.Cut(value, "/")
	rest = "/" + rest

	pathPart, queryPart, hasQuery := strings.Cut(rest, "?")
	quotedPath := requotePath(pathPart)
	quotedQuery := ""
	if hasQuery {
		quotedQuery = "?" + strings.ReplaceAll(quote(queryPart, "=&"), "%20", "+")
	}

	if !isASCII(host) {
		ascii, err := idna.Lookup.ToASCII(host)
		if err != nil {
			return "", err
		}
		host = ascii
	}
	return NewHttpUrl("https://" + host + quotedPath + quotedQuery)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// GetItemPath transforms an item URL into a (marked) ZIM path, resolving
// it against the article URL and the optional base href.
func (r *ArticleURLRewriter) GetItemPath(itemURL string, baseHref *string) (types.ZimPath, error) {
	base := r.articleURL
	if baseHref != nil {
		joined, err := urlJoin(base, *baseHref)
		if err != nil {
			return "", err
		}
		base = joined
	}
	absolute, err := urlJoin(base, itemURL)
	if err != nil {
		return "", err
	}
	return NormalizeURL(absolute)
}

// Rewrite rewrites one URL found in the article. It fails open: any error
// yields the stripped itemURL unchanged, with no ZIM path.
//
// rewriteAllURL=false (the a[href] rule): only paths present in the
// existing set are relativized; others keep their absolute URL and are
// recorded in the missing set.
func (r *ArticleURLRewriter) Rewrite(itemURL string, baseHref *string, rewriteAllURL bool) (result types.RewriteResult) {
	itemURL = strings.TrimSpace(itemURL)
	absoluteURL := ""
	defer func() {
		if recover() != nil {
			result = types.RewriteResult{AbsoluteURL: absoluteURL, RewrittenURL: itemURL}
		}
	}()
	// Run the Python logic in a closure so ordinary errors and panics
	// both land on the fail-open path.
	return r.rewrite(itemURL, baseHref, rewriteAllURL, &absoluteURL)
}

func (r *ArticleURLRewriter) rewrite(itemURL string, baseHref *string, rewriteAllURL bool, absoluteURL *string) types.RewriteResult {
	failOpen := func() types.RewriteResult {
		return types.RewriteResult{AbsoluteURL: *absoluteURL, RewrittenURL: itemURL}
	}
	// Two-stage join, exactly as Python: urljoin(urljoin(article, base), item).
	base := r.articleURL
	if baseHref != nil {
		joined, err := urlJoin(base, *baseHref)
		if err != nil {
			return failOpen()
		}
		base = joined
	}
	absolute, err := urlJoin(base, itemURL)
	if err != nil {
		return failOpen()
	}
	*absoluteURL = absolute

	if strings.HasPrefix(itemURL, "#") {
		return types.RewriteResult{AbsoluteURL: absolute, RewrittenURL: itemURL}
	}

	itemScheme := splitURL(itemURL, "", true).scheme
	if itemScheme != "" && itemScheme != "http" && itemScheme != "https" {
		return types.RewriteResult{AbsoluteURL: absolute, RewrittenURL: itemURL}
	}

	itemFragment := splitURL(absolute, "", true).fragment

	itemPath, err := NormalizeURL(absolute)
	if err != nil {
		return failOpen()
	}

	if rewriteAllURL || (len(r.existing) > 0 && hasPath(r.existing, itemPath)) {
		return types.RewriteResult{
			AbsoluteURL:  absolute,
			RewrittenURL: r.GetDocumentURI(itemPath, itemFragment),
			ZimPath:      itemPath,
			HasZimPath:   true,
		}
	}

	if r.missing != nil {
		if _, ok := r.missing[itemPath]; !ok {
			r.missing[itemPath] = struct{}{}
		}
	}
	return types.RewriteResult{
		AbsoluteURL:  absolute,
		RewrittenURL: absolute,
		ZimPath:      itemPath,
		HasZimPath:   true,
	}
}

func hasPath(set map[types.ZimPath]struct{}, p types.ZimPath) bool {
	_, ok := set[p]
	return ok
}

// GetDocumentURI converts a ZIM path plus fragment into the relative URI
// to embed in a document: relative to the article's directory, quoted
// with safe="/=,", with "#fragment" appended unquoted when present.
func (r *ArticleURLRewriter) GetDocumentURI(itemPath types.ZimPath, fragment string) string {
	// allow_fragments=False: a "#" in the ZIM path is a literal char.
	parts := splitURL(string(itemPath), "", false)
	itemURL := parts.path
	if parts.query != "" {
		itemURL += "?" + parts.query
	}

	articlePath := dropDotParts(string(r.articlePath))
	articleDir := ""
	if strings.HasSuffix(articlePath, "/") {
		articleDir = strings.TrimSuffix(articlePath, "/")
	} else if idx := strings.LastIndexByte(articlePath, '/'); idx >= 0 {
		articleDir = articlePath[:idx]
	}

	relative := relativePath(strings.TrimSuffix(itemURL, "/"), articleDir)
	if strings.HasSuffix(string(itemPath), "/") {
		relative += "/"
	}

	out := quote(relative, "/=,")
	if fragment != "" {
		out += "#" + fragment
	}
	return out
}

func dropDotParts(path string) string {
	parts := strings.Split(path, "/")
	kept := parts[:0]
	for _, p := range parts {
		if p != "." {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "/")
}

// relativePath mirrors _relative_path: "." parts dropped, empty parts
// kept, leading "/" made "./"-relative.
func relativePath(path, start string) string {
	pathParts := dropDotSlice(strings.Split(path, "/"))
	var startParts []string
	if start != "" {
		startParts = dropDotSlice(strings.Split(start, "/"))
	}
	common := 0
	for common < len(pathParts) && common < len(startParts) && pathParts[common] == startParts[common] {
		common++
	}
	parts := make([]string, 0, (len(startParts)-common)+len(pathParts)-common)
	for range len(startParts) - common {
		parts = append(parts, "..")
	}
	parts = append(parts, pathParts[common:]...)
	rel := strings.Join(parts, "/")
	if rel == "" {
		rel = "."
	}
	if strings.HasPrefix(rel, "/") {
		rel = "./" + rel
	}
	return rel
}

func dropDotSlice(parts []string) []string {
	out := parts[:0]
	for _, p := range parts {
		if p != "." {
			out = append(out, p)
		}
	}
	return out
}

// Compile-time conformance with the shared interface.
var _ types.URLRewriter = (*ArticleURLRewriter)(nil)
