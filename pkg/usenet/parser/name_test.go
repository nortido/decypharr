package parser

import (
	"testing"

	"github.com/rs/zerolog"
)

func TestDetermineNZBName(t *testing.T) {
	cases := []struct {
		name     string
		filename string
		meta     map[string]string
		want     string
	}{
		{"valid filename strips ext", "Great.Movie.2024.nzb", nil, "Great.Movie.2024"},
		{"empty filename, no meta", "", nil, ""},
		{"bare extension collapses", ".nzb", nil, ""},
		{"all invalid chars collapse", "???.nzb", nil, ""},
		{"stars collapse", "***.nzb", nil, ""},
		{"collapsing filename falls back to meta Name", "???.nzb", map[string]string{"Name": "Fallback Movie"}, "Fallback Movie"},
		{"collapsing filename falls back to title", "***.nzb", map[string]string{"title": "Title Movie"}, "Title Movie"},
		{"meta Name preferred over title", "", map[string]string{"Name": "By Name", "title": "By Title"}, "By Name"},
		{"multi-space release name preserved", "www.UIndex.org    Some.Movie.mkv", nil, "www.UIndex.org    Some.Movie"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := determineNZBName(tc.filename, tc.meta); got != tc.want {
				t.Fatalf("determineNZBName(%q, %v) = %q, want %q", tc.filename, tc.meta, got, tc.want)
			}
		})
	}
}

func TestParseUsesNZBIDWhenNameIsUnusable(t *testing.T) {
	broker := newArticleBroker(&fakeArticleBackend{}, 1, 0)
	parser := NewParserWithSource(broker, 1, zerolog.Nop())
	const source = `<?xml version="1.0" encoding="UTF-8"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
  <file poster="poster" date="1" subject='"movie.mkv" yEnc (1/1)'>
    <groups><group>alt.test</group></groups>
    <segments><segment bytes="16" number="1">media@example</segment></segments>
  </file>
</nzb>`
	nzb, _, err := parser.Parse(t.Context(), "???.nzb", []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	if nzb.ID == "" || nzb.Name != nzb.ID {
		t.Fatalf("name = %q, want NZB ID %q", nzb.Name, nzb.ID)
	}
}
