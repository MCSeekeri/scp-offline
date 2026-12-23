package cleanhtml

import (
	"bytes"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// StripSearchUI removes Wikidot's client-side search box and links to
// server-side search/random pages. It returns changed=false when nothing had
// to be removed, so callers can keep the original response bytes untouched.
func StripSearchUI(doc []byte) ([]byte, bool, error) {
	root, err := html.Parse(bytes.NewReader(doc))
	if err != nil {
		return doc, false, err
	}
	changed := false
	var walk func(*html.Node) bool
	walk = func(n *html.Node) bool {
		if n.Type == html.ElementNode && shouldRemoveNode(n) {
			changed = true
			return true
		}
		removedLink := false
		for c := n.FirstChild; c != nil; {
			next := c.NextSibling
			if c.Type == html.ElementNode && c.Data == "a" && isSearchOrRandomLink(c) {
				n.RemoveChild(c)
				changed = true
				removedLink = true
			} else if walk(c) {
				n.RemoveChild(c)
			}
			c = next
		}
		if n.Type == html.ElementNode && removedLink && isDecorationOnly(n) {
			changed = true
			return true
		}
		return false
	}
	walk(root)
	if !changed {
		return doc, false, nil
	}
	var buf bytes.Buffer
	if err := html.Render(&buf, root); err != nil {
		return doc, false, err
	}
	return buf.Bytes(), true, nil
}

func shouldRemoveNode(n *html.Node) bool {
	switch n.Data {
	case "div":
		if strings.EqualFold(attr(n, "id"), "search-top-box") {
			return true
		}
		return hasClass(n, "form-search")
	case "form":
		return isSearchForm(n)
	case "input":
		return strings.EqualFold(attr(n, "type"), "search")
	}
	return false
}

func isSearchForm(n *html.Node) bool {
	id := strings.ToLower(attr(n, "id"))
	class := strings.ToLower(attr(n, "class"))
	if strings.Contains(id, "search") || strings.Contains(class, "search") {
		return true
	}
	action := strings.ToLower(strings.TrimSpace(attr(n, "action")))
	if action == "" {
		return false
	}
	if u, err := url.Parse(action); err == nil {
		p := strings.ToLower(u.Path)
		return p == "/search" || strings.HasPrefix(p, "/search:") || strings.HasPrefix(p, "/search/")
	}
	return strings.Contains(action, "/search:") || strings.Contains(action, "/search/")
}

func isSearchOrRandomLink(n *html.Node) bool {
	href := strings.TrimSpace(attr(n, "href"))
	if href == "" {
		return false
	}
	lower := strings.ToLower(href)
	if strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "#") {
		return false
	}
	u, err := url.Parse(href)
	if err != nil {
		return strings.Contains(lower, "/random:") || strings.Contains(lower, "/search:") || strings.HasPrefix(lower, "/tag-search")
	}
	p := strings.ToLower(u.Path)
	switch {
	case p == "/random", strings.HasPrefix(p, "/random:"), strings.HasPrefix(p, "/random/"):
		return true
	case p == "/search", strings.HasPrefix(p, "/search:"), strings.HasPrefix(p, "/search/"):
		return true
	case p == "/tag-search", strings.HasPrefix(p, "/tag-search/"):
		return true
	}
	return false
}

// isDecorationOnly reports whether a subtree has no remaining links and no
// visible text other than separators/punctuation. Icons and whitespace do not
// count as meaningful content.
func isDecorationOnly(n *html.Node) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		switch c.Type {
		case html.TextNode:
			if hasMeaningfulText(c.Data) {
				return false
			}
		case html.ElementNode:
			switch c.Data {
			case "a":
				return false
			case "script", "style":
				continue
			default:
				if !isDecorationOnly(c) {
					return false
				}
			}
		}
	}
	return true
}

func hasMeaningfulText(s string) bool {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "|·•/-—–,，、;；:：()（）[]【】 \t\r\n")
	return s != ""
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func hasClass(n *html.Node, want string) bool {
	for _, f := range strings.Fields(attr(n, "class")) {
		if strings.EqualFold(f, want) {
			return true
		}
	}
	return false
}
