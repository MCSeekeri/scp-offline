package rewrite

import (
	"bytes"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

var pdfInfoRefRx = regexp.MustCompile(`/Info\s+(\d+)\s+(\d+)\s+R`)

// extractPDFTitle mirrors warc2zim's PDFItem title extraction: combine the
// non-empty /Title, /Author and /Subject entries from the PDF Info dictionary
// with " - ".  It intentionally reads only literal/hex Info strings so no
// external PDF library is needed for the few PDFs in the archive.
func extractPDFTitle(content []byte) string {
	info := pdfInfoDictionary(content)
	if len(info) == 0 {
		return ""
	}
	var parts []string
	for _, key := range [][]byte{[]byte("/Title"), []byte("/Author"), []byte("/Subject")} {
		if s := pdfInfoString(info, key); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " - ")
}

func pdfInfoDictionary(content []byte) []byte {
	refs := pdfInfoRefRx.FindAllSubmatch(content, -1)
	if len(refs) == 0 {
		return nil
	}
	// The last trailer/Info reference is the current document metadata.
	ref := refs[len(refs)-1]
	num := string(ref[1])
	gen := string(ref[2])
	objRx := regexp.MustCompile(`(?:^|[\r\n])\s*` + regexp.QuoteMeta(num) + `\s+` + regexp.QuoteMeta(gen) + `\s+obj\b`)
	loc := objRx.FindIndex(content)
	if loc == nil {
		return nil
	}
	start := loc[1]
	end := bytes.Index(content[start:], []byte("endobj"))
	if end < 0 {
		end = len(content) - start
	}
	return content[start : start+end]
}

func pdfInfoString(content, key []byte) string {
	search := 0
	for search < len(content) {
		i := bytes.Index(content[search:], key)
		if i < 0 {
			return ""
		}
		pos := search + i
		search = pos + len(key)
		if pos > 0 {
			c := content[pos-1]
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
				continue
			}
		}
		j := pos + len(key)
		for j < len(content) && isPDFWhitespace(content[j]) {
			j++
		}
		if j >= len(content) {
			return ""
		}
		switch content[j] {
		case '(':
			raw, end, ok := parsePDFLiteralString(content, j)
			if !ok {
				search = end
				continue
			}
			return decodePDFString(raw)
		case '<':
			if j+1 < len(content) && content[j+1] == '<' {
				// Not a string (dictionary); keep looking.
				search = j + 2
				continue
			}
			raw, end, ok := parsePDFHexString(content, j)
			if !ok {
				search = end
				continue
			}
			return decodePDFString(raw)
		default:
			search = j
		}
	}
	return ""
}

func isPDFWhitespace(c byte) bool {
	switch c {
	case 0, '\t', '\n', '\f', '\r', ' ':
		return true
	}
	return false
}

func parsePDFLiteralString(content []byte, start int) ([]byte, int, bool) {
	if start >= len(content) || content[start] != '(' {
		return nil, start, false
	}
	var out []byte
	depth := 1
	i := start + 1
	for i < len(content) {
		c := content[i]
		switch c {
		case '(':
			depth++
			out = append(out, c)
			i++
		case ')':
			depth--
			if depth == 0 {
				return out, i + 1, true
			}
			out = append(out, c)
			i++
		case '\\':
			if i+1 >= len(content) {
				return out, len(content), false
			}
			i++
			e := content[i]
			switch e {
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case '(', ')', '\\':
				out = append(out, e)
			case '\r':
				if i+1 < len(content) && content[i+1] == '\n' {
					i++
				}
			case '\n':
				// line continuation
			default:
				if e >= '0' && e <= '7' {
					v := int(e - '0')
					for k := 0; k < 2 && i+1 < len(content) && content[i+1] >= '0' && content[i+1] <= '7'; k++ {
						i++
						v = v*8 + int(content[i]-'0')
					}
					out = append(out, byte(v))
				} else {
					out = append(out, e)
				}
			}
			i++
		default:
			out = append(out, c)
			i++
		}
	}
	return out, len(content), false
}

func parsePDFHexString(content []byte, start int) ([]byte, int, bool) {
	if start >= len(content) || content[start] != '<' {
		return nil, start, false
	}
	var hex []byte
	i := start + 1
	for i < len(content) {
		c := content[i]
		if c == '>' {
			if len(hex)%2 == 1 {
				hex = append(hex, '0')
			}
			out := make([]byte, 0, len(hex)/2)
			for k := 0; k+1 < len(hex); k += 2 {
				out = append(out, byte((hexVal(hex[k])<<4)|hexVal(hex[k+1])))
			}
			return out, i + 1, true
		}
		if isPDFWhitespace(c) {
			i++
			continue
		}
		if hexVal(c) < 0 {
			return nil, i + 1, false
		}
		hex = append(hex, c)
		i++
	}
	return nil, len(content), false
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

func decodePDFString(b []byte) string {
	if len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF {
		u := make([]uint16, 0, (len(b)-2)/2)
		for i := 2; i+1 < len(b); i += 2 {
			u = append(u, uint16(b[i])<<8|uint16(b[i+1]))
		}
		return strings.TrimSpace(string(utf16.Decode(u)))
	}
	if len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE {
		u := make([]uint16, 0, (len(b)-2)/2)
		for i := 2; i+1 < len(b); i += 2 {
			u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
		}
		return strings.TrimSpace(string(utf16.Decode(u)))
	}
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		b = b[3:]
	}
	if utf8.Valid(b) {
		return strings.TrimSpace(string(b))
	}
	// PDFDocEncoding is mostly Latin-1 for the metadata strings encountered
	// here; decode bytes as Unicode code points rather than dropping them.
	var sb strings.Builder
	for _, c := range b {
		sb.WriteRune(rune(c))
	}
	return strings.TrimSpace(sb.String())
}
