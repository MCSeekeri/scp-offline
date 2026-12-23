package types

// ZimPath is a normalized ZIM entry path, normally prefixed with "-/".
type ZimPath string

// RewriteResult is the result of rewriting one URL inside an article.
type RewriteResult struct {
	AbsoluteURL  string
	RewrittenURL string
	ZimPath      ZimPath
	HasZimPath   bool
}

// URLRewriter is the single URL transformation boundary used by the HTML,
// CSS and JS rewriters.
type URLRewriter interface {
	Rewrite(itemURL string, baseHref *string, rewriteAllURL bool) RewriteResult
	GetItemPath(itemURL string, baseHref *string) (ZimPath, error)
	GetDocumentURI(path ZimPath, fragment string) string
	ArticleURL() string
}

// CSSRewriter rewrites URLs in a stylesheet or an inline style attribute.
type CSSRewriter interface {
	Rewrite(content []byte) ([]byte, error)
	RewriteInline(content string) string
}

// JSRewriter rewrites a JavaScript file or inline script.
type JSRewriter interface {
	Rewrite(content []byte, isModule bool) ([]byte, error)
}
