package rewrite

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/MCSeekeri/scp-offline/internal/rewrite/types"
)

// quoteLikePython implements urllib.parse.quote(s, safe=...) with UTF-8 bytes.
func quoteLikePython(s, safe string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '-' || c == '~' || strings.IndexByte(safe, c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&0x0f])
	}
	return b.String()
}

// renderHeadInsert reproduces zimscraperlib's head_insert.html output for the
// given document path and original URL.
func jsSingleQuoted(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\u2028':
			b.WriteString(`\u2028`)
		case '\u2029':
			b.WriteString(`\u2029`)
		case '<':
			b.WriteString(`\x3c`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func renderHeadInsert(zimPath types.ZimPath, origURL, staticPrefix string) string {
	u, _ := url.Parse(origURL)
	scheme := ""
	host := ""
	if u != nil {
		scheme = u.Scheme
		host = u.Host
	}
	pathQuoted := quoteLikePython(string(zimPath), "/=,")
	return fmt.Sprintf(` 

<!-- WB Insert -->
<script src="%swombat.js"></script>
<script src="%swombatSetup.js"></script>
<script>
  // Get the current url we are serving from.
  // We cannot know it at zim creation as it depends of our server.
  const current_url = (function () {
    var href = new URL(window.location.href);
    href.hash = '';

    return href.toString();
  })();

  // Every ZIM path is prefixed with REPLAY_MARKER (see
  // zimscraperlib.rewriting.url_rewriting.REPLAY_MARKER); stripping it from the
  // current document's own path before subtracting its length from current_url
  // keeps the marker as part of the computed prefix below instead of subtracting
  // it away, so wombat.js's own replay-prefix detection ("wb_rel_prefix") can
  // never again degenerate to '' or '/' (which corrupted any innerHTML/outerHTML
  // read on the page, see openzim/zimit#589) when a ZIM is served with no extra
  // "collection" path segment (e.g. a bare `+"`kiwix.app/<path>`"+`).
  const path = '%s'.startsWith(wombatSetup.REPLAY_MARKER)
    ? '%s'.slice(wombatSetup.REPLAY_MARKER.length)
    : '%s';

  const wbinfo = wombatSetup.getWombatInfo(
    current_url,
    '%s',
    '%s',
    '%s',
    current_url.substring(0, current_url.length - path.length),
  );

  if (window && window._WBWombatInit) {
    window._WBWombatInit(wbinfo);
  }
</script>


<!-- End WB Insert -->`, staticPrefix, staticPrefix, pathQuoted, pathQuoted, pathQuoted, jsSingleQuoted(host), jsSingleQuoted(scheme), jsSingleQuoted(origURL))
}

func renderPostHeadInsert(staticPrefix string, customCSS bool) string {
	if !customCSS {
		return ""
	}
	return fmt.Sprintf("\n<link type=\"text/css\" href=\"%scustom.css\" rel=\"stylesheet\" />\n", staticPrefix)
}
