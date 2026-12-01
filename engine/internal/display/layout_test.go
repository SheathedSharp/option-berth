package display

import (
	"strings"
	"testing"
)

// Every glyph is one cell: a column of them is what makes the status tables
// line up, and a two-cell emoji would tilt everything after it.
func TestStatusGlyphsAreOneCell(t *testing.T) {
	noColorDisplay(t)
	for name, glyph := range map[string]string{
		"ok": GlyphOK(), "warn": GlyphWarn(), "err": GlyphErr(),
		"idle": GlyphIdle(), "info": GlyphInfo(), "accent": GlyphAccent(),
	} {
		if got := DisplayWidth(glyph); got != 1 {
			t.Errorf("%s glyph %q is %d cells, want 1", name, glyph, got)
		}
		if glyph == "" {
			t.Errorf("%s glyph is empty", name)
		}
	}
}

// Colour is a second channel: with colour on, the glyph still draws the same
// character, so a reader without colour recognises it.
func TestStatusGlyphsKeepTheirShapeWithColorOn(t *testing.T) {
	restore := NoColor
	NoColor = false
	t.Cleanup(func() { NoColor = restore })

	if got := StripANSI(GlyphOK()); got != "●" {
		t.Fatalf("GlyphOK() draws %q, want ●", got)
	}
	if !strings.Contains(GlyphOK(), "\x1b") {
		t.Fatal("GlyphOK() painted nothing with colour on")
	}
}

func TestRuleDrawsExactlyItsWidth(t *testing.T) {
	noColorDisplay(t)
	if got := DisplayWidth(Rule(12)); got != 12 {
		t.Fatalf("Rule(12) is %d cells", got)
	}
	if !strings.Contains(Rule(3), "─") {
		t.Fatalf("Rule(3) = %q, want a hairline", Rule(3))
	}
	for _, width := range []int{0, -1} {
		if got := Rule(width); got != "" {
			t.Fatalf("Rule(%d) = %q, want nothing", width, got)
		}
	}
}

// A section header is one line the reader can scan: the title, a hairline, and
// the meta right-aligned inside the same width.
func TestSectionTitlePutsMetaOnTheSameLine(t *testing.T) {
	noColorDisplay(t)
	got := SectionTitle("services", "3 running", 40)
	if !strings.Contains(got, "SERVICES") || !strings.Contains(got, "3 running") {
		t.Fatalf("SectionTitle = %q, want the title and its meta", got)
	}
	if width := DisplayWidth(got); width > 40 {
		t.Fatalf("SectionTitle is %d cells, want <= 40", width)
	}
	if strings.Contains(got, "\n") {
		t.Fatalf("SectionTitle wrapped: %q", got)
	}
}

// With no room for the fill, the header keeps both words instead of dropping
// the meta or spilling past the terminal.
func TestSectionTitleDegradesWithoutRoom(t *testing.T) {
	noColorDisplay(t)
	got := SectionTitle("services", "3 running", 10)
	if !strings.Contains(got, "SERVICES") || !strings.Contains(got, "3 running") {
		t.Fatalf("SectionTitle = %q, want both words", got)
	}
	if got := SectionTitle("services", "", 40); strings.Contains(got, "─") {
		t.Fatalf("SectionTitle with no meta drew a fill: %q", got)
	}
}

// ClipDisplay is how a fixed-width frame is built: it cuts to the cell budget,
// never inside an escape sequence, and never splits a wide rune.
func TestClipDisplayCutsToTheBudget(t *testing.T) {
	cases := []struct {
		name  string
		in    string
		width int
		want  string
	}{
		{"short enough", "api", 8, "api"},
		{"exact", "api", 3, "api"},
		{"cut", "gateway", 4, "gate"},
		{"zero width", "api", 0, ""},
		{"negative width", "api", -2, ""},
		{"wide rune dropped whole", "a漢b", 2, "a"},
		{"colour kept when it fits", "\x1b[32mok\x1b[0m", 4, "\x1b[32mok\x1b[0m"},
		{"cut line loses its colour rather than half its escape", "\x1b[32mgateway\x1b[0m", 3, "gat"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClipDisplay(tc.in, tc.width)
			if got != tc.want {
				t.Fatalf("ClipDisplay(%q, %d) = %q, want %q", tc.in, tc.width, got, tc.want)
			}
			if DisplayWidth(got) > max(tc.width, 0) {
				t.Fatalf("ClipDisplay(%q, %d) drew %d cells", tc.in, tc.width, DisplayWidth(got))
			}
		})
	}
}
