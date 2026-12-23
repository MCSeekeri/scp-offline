package rewrite

import "testing"

func pdfWithInfo(info string) string {
	return "%PDF-1.4\n1 0 obj\n" + info + "\nendobj\ntrailer\n<< /Info 1 0 R >>\n%%EOF\n"
}

func TestExtractPDFTitle(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "literal title and author",
			content: pdfWithInfo(`<< /Title (Klein-Bottle_permission) /Author (Buchmann, Dorothea) /Subject () >>`),
			want:    "Klein-Bottle_permission - Buchmann, Dorothea",
		},
		{
			name:    "escaped and nested parentheses",
			content: pdfWithInfo(`<< /Title (A \(nested\) title) /Author (R5) >>`),
			want:    "A (nested) title - R5",
		},
		{
			name:    "UTF-16BE literal",
			content: pdfWithInfo("<< /Title (\xfe\xff\x00Q\x00u\x00i\x00c\x00k\x00 \x20\x13\x00N\x00o\x00s\x00e) /Author (R5) >>"),
			want:    "Quick –Nose - R5",
		},
		{
			name:    "hex string",
			content: pdfWithInfo(`<< /Title <FEFF4E2D6587> /Author <41> >>`),
			want:    "中文 - A",
		},
		{
			name:    "empty title skips to author",
			content: pdfWithInfo(`<< /Title() /Author(OxygenNine;MrPasserby) /Subject() >>`),
			want:    "OxygenNine;MrPasserby",
		},
		{
			name:    "no metadata",
			content: "%PDF-1.7\n1 0 obj << /Type /Catalog >> endobj\n%%EOF\n",
			want:    "",
		},
		{
			name:    "unreferenced info ignored",
			content: "%PDF-1.7\n1 0 obj << /Title (Not In Info) >> endobj\ntrailer << /Root 1 0 R >>\n%%EOF\n",
			want:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractPDFTitle([]byte(tc.content)); got != tc.want {
				t.Fatalf("extractPDFTitle() = %q, want %q", got, tc.want)
			}
		})
	}
}
