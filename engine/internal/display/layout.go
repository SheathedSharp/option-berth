package display

import "strings"

// The terminal's small vocabulary of shapes. Every glyph here is one cell wide
// in this package's own width rule (runeCells), so a column of them lines up in
// the reading tables that use them. They are shapes, not emoji: an emoji is two
// cells in some terminals and one in others, which would tilt every column it
// appears in.
//
// Colour is the second channel, never the only one: each glyph is a different
// shape, so NO_COLOR loses nothing an uncoloured reader needs.

// GlyphOK is the healthy mark: a filled circle.
func GlyphOK() string { return Green("●") }

// GlyphWarn is the attention mark: a triangle for something that still runs but
// is not right (a drift, a limited check, an unconsumed finding).
func GlyphWarn() string { return Yellow("▲") }

// GlyphErr is the failure mark.
func GlyphErr() string { return Red("✗") }

// GlyphIdle is the stopped/off mark: an empty circle.
func GlyphIdle() string { return Dim("○") }

// GlyphInfo is the neutral notice mark.
func GlyphInfo() string { return Cyan("◆") }

// GlyphAccent is the brand mark, used for this tool's own presence in a line
// (the berth a carrier pigeon lands on). It never means "healthy".
func GlyphAccent() string { return Accent("◈") }

// Rule is a horizontal hairline of width cells. A width of zero or less draws
// nothing, which is what a caller in a pipe wants rather than a stray line.
func Rule(width int) string {
	if width <= 0 {
		return ""
	}
	return Dim(strings.Repeat("─", width))
}

// SectionTitle is one section header: the title in bold capitals, then a dim
// hairline, then the section's meta right-aligned on the same line.
//
// The fill is what makes the meta read as an aside instead of as another title;
// when there is no room for it the header degrades to the two words rather than
// wrapping, because a header that wraps stops being scannable.
func SectionTitle(title, meta string, width int) string {
	head := Bold(strings.ToUpper(strings.TrimSpace(title)))
	meta = strings.TrimSpace(meta)
	if meta == "" {
		return head
	}
	metaWidth := DisplayWidth(meta)
	if width <= 0 || DisplayWidth(head)+metaWidth+3 > width {
		return head + "  " + Dim(meta)
	}
	fill := width - DisplayWidth(head) - metaWidth - 2
	return head + " " + Dim(strings.Repeat("─", fill)) + " " + Dim(meta)
}
