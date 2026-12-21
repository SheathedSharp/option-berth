package display

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text helpers for the human renderings: a column width that ignores colour
// codes and counts what a terminal actually draws.

var ansiRegex = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// runeCells is how many terminal cells r takes. Zero-width control and
// combining marks take zero; East Asian Wide and Fullwidth ranges take two;
// everything else takes one.
func runeCells(r rune) int {
	if r < 0x20 || r == 0x7f {
		return 0
	}
	if (r >= 0xFE00 && r <= 0xFE0F) ||
		unicode.Is(unicode.Mn, r) ||
		unicode.Is(unicode.Me, r) ||
		unicode.Is(unicode.Cf, r) {
		return 0
	}
	switch {
	case r >= 0x1100 && r <= 0x115F, // Hangul Jamo
		r >= 0x2E80 && r <= 0x303E, // CJK Radicals .. CJK punctuation
		r >= 0x3041 && r <= 0x33FF, // Hiragana .. CJK Compatibility
		r >= 0x3400 && r <= 0x4DBF, // CJK Extension A
		r >= 0x4E00 && r <= 0x9FFF, // CJK Unified
		r >= 0xA000 && r <= 0xA4CF, // Yi
		r >= 0xAC00 && r <= 0xD7A3, // Hangul syllables
		r >= 0xF900 && r <= 0xFAFF, // CJK Compatibility Ideographs
		r >= 0xFE30 && r <= 0xFE4F, // CJK Compatibility Forms
		r >= 0xFF00 && r <= 0xFF60, // Fullwidth Forms
		r >= 0xFFE0 && r <= 0xFFE6:
		return 2
	}
	return 1
}

// StripANSI removes the SGR colour sequences a service may have written into
// its own output. It is the rendering half of the no-color rule: the log file
// keeps the bytes the service wrote, while a reader that cannot or must not
// render colour gets the plain text. Other escape sequences (cursor movement,
// screen control) are not colour and are left untouched.
func StripANSI(s string) string {
	return ansiRegex.ReplaceAllString(s, "")
}

// DisplayWidth is how many terminal cells s occupies, ignoring ANSI codes and
// counting a wide rune as two. Counting runes instead would make a column
// holding both "failed" and a CJK word drift.
func DisplayWidth(s string) int {
	s = ansiRegex.ReplaceAllString(s, "")
	width := 0
	for _, r := range s {
		width += runeCells(r)
	}
	return width
}

// PadDisplay pads to a display-width column, so a string that already carries
// colour codes still lines up.
func PadDisplay(s string, width int) string {
	if drawn := DisplayWidth(s); drawn < width {
		return s + strings.Repeat(" ", width-drawn)
	}
	return s
}

// ClipDisplay shortens s to at most width terminal cells. A wide rune that
// would straddle the edge is dropped rather than halved, and colour codes are
// removed before the cut so the result never ends inside an escape sequence.
//
// It is the rendering half of a fixed-width track: a frame that must not scroll
// a terminal gets clipped here instead of at the terminal's edge.
func ClipDisplay(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if DisplayWidth(s) <= width {
		return s
	}
	var out strings.Builder
	drawn := 0
	for _, r := range StripANSI(s) {
		cells := runeCells(r)
		if drawn+cells > width {
			break
		}
		out.WriteRune(r)
		drawn += cells
	}
	return out.String()
}

// ClipStyled shortens s to at most width terminal cells while preserving SGR
// colour sequences and always closing any open colour state with ESC[0m.
func ClipStyled(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if DisplayWidth(s) <= width {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	drawn := 0
	styled := false
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			end := i + 2
			for end < len(s) && ((s[end] >= '0' && s[end] <= '9') || s[end] == ';') {
				end++
			}
			if end < len(s) && s[end] == 'm' {
				seq := s[i : end+1]
				out.WriteString(seq)
				styled = seq != "\x1b[0m" && seq != "\x1b[m"
				i = end + 1
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		cells := runeCells(r)
		if drawn+cells > width {
			break
		}
		out.WriteString(s[i : i+size])
		drawn += cells
		i += size
	}
	if styled {
		out.WriteString("\033[0m")
	}
	return out.String()
}
