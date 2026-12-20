package display

import (
	"io"
	"os"
	"strconv"
	"strings"
)

// Style is the SGR parameters that turn terminal attributes on: the numbers
// between ESC[ and m. Painting is the package's only output operation, so a
// caller cannot emit an attribute it never closed.
type Style []int

// Paint wraps s in this style. Colour that is off, or a style that names
// nothing, leaves the text exactly as it was.
func (st Style) Paint(s string) string {
	return st.paintIf(s, !NoColor)
}

func (st Style) paintIf(s string, enabled bool) string {
	if !enabled || len(st) == 0 {
		return s
	}
	params := make([]string, len(st))
	for i, code := range st {
		params[i] = strconv.Itoa(code)
	}
	return "\033[" + strings.Join(params, ";") + "m" + s + "\033[0m"
}

// Palette paints text using this package's visual vocabulary with a per-stream
// colour toggle. Stdout callers keep the package-level helpers; interactive
// stderr prompts use PaletteForWriter so capturing stdout (for example in
// install.sh) does not strip colour from an interactive stderr terminal while
// NO_COLOR and non-terminal writers remain plain.
type Palette struct {
	Enabled bool
}

// PaletteForWriter enables colour iff w is a character device and the
// environment allows colour (NO_COLOR unset, TERM set and not "dumb").
func PaletteForWriter(w io.Writer) Palette {
	_, hasNoColor := os.LookupEnv("NO_COLOR")
	isTTY := false
	if f, ok := w.(*os.File); ok && f.Name() != os.DevNull {
		if fi, err := f.Stat(); err == nil {
			isTTY = fi.Mode()&os.ModeCharDevice != 0
		}
	}
	return Palette{Enabled: ColorEnabled(hasNoColor, isTTY, os.Getenv("TERM"))}
}

func (p Palette) Bold(s string) string   { return Style{1}.paintIf(s, p.Enabled) }
func (p Palette) Dim(s string) string    { return Style{2}.paintIf(s, p.Enabled) }
func (p Palette) Red(s string) string    { return Style{31}.paintIf(s, p.Enabled) }
func (p Palette) Green(s string) string  { return Style{32}.paintIf(s, p.Enabled) }
func (p Palette) Yellow(s string) string { return Style{33}.paintIf(s, p.Enabled) }
func (p Palette) Cyan(s string) string   { return Style{36}.paintIf(s, p.Enabled) }
func (p Palette) Ink(s string) string {
	rail, _ := brandSequencesSnapshot()
	return brandPaintIf(s, rail, p.Enabled)
}
func (p Palette) Accent(s string) string {
	_, cap := brandSequencesSnapshot()
	return brandPaintIf(s, cap, p.Enabled)
}

func (p Palette) GlyphOK() string     { return p.Green("●") }
func (p Palette) GlyphActive() string { return p.Accent("◉") }
func (p Palette) GlyphWarn() string   { return p.Yellow("▲") }
func (p Palette) GlyphErr() string    { return p.Red("✗") }
func (p Palette) GlyphIdle() string   { return p.Dim("○") }
func (p Palette) GlyphInfo() string   { return p.Cyan("◆") }
func (p Palette) GlyphAccent() string { return p.Accent("◈") }

// painter is Paint with the style already chosen: it is what each exported name
// below is.
func (st Style) painter() func(string) string {
	return func(s string) string { return st.Paint(s) }
}

// The named styles this CLI uses. Status keeps to green/yellow/red/dim; the
// brand pair (Ink, Accent) is separate and never means "healthy".
var (
	Bold      = Style{1}.painter()
	Dim       = Style{2}.painter()
	Underline = Style{4, 34}.painter()
	Red       = Style{31}.painter()
	Green     = Style{32}.painter()
	Yellow    = Style{33}.painter()
	Cyan      = Style{36}.painter()
)

// NoColor turns every style off for the whole process. It is set once at
// startup from the environment and from what stdout is.
var NoColor bool

// ColorEnabled decides whether this process paints at all. It is a pure
// function of its inputs, so every rule is testable without a terminal.
//
// NO_COLOR wins whenever it is set, whatever its value (no-color.org); a stdout
// that is not a character device gets no colour because a pipe is going to a
// file or another program; and TERM=dumb or an unset TERM means the terminal
// cannot render it.
func ColorEnabled(hasNoColorEnv bool, stdoutIsTerminal bool, term string) bool {
	switch {
	case hasNoColorEnv:
		return false
	case !stdoutIsTerminal:
		return false
	case term == "dumb" || term == "":
		return false
	}
	return true
}

func init() {
	_, hasNoColor := os.LookupEnv("NO_COLOR")
	stdoutIsTerminal := false
	if fi, err := os.Stdout.Stat(); err == nil {
		stdoutIsTerminal = fi.Mode()&os.ModeCharDevice != 0
	}
	NoColor = !ColorEnabled(hasNoColor, stdoutIsTerminal, os.Getenv("TERM"))
}

// The brand palette. The mark is two shapes in two colours: the rails in ink,
// and the capsule — the run that has a berth of its own — in terracotta. Each
// has a light and a dark form, so a dark terminal gets paper rails and the
// lightened terracotta, matching the dark lockup.
const (
	inkRGB        = "#23262B"
	paperRGB      = "#F8F6F2"
	accentRGB     = "#A8543E"
	darkAccentRGB = "#DB9378"

	// Nearest xterm-256 slots to the four above, by sRGB distance.
	inkSlot, paperSlot         = 235, 255
	accentSlot, darkAccentSlot = 131, 174
)

// The mark's two sequences, initially resolved from environment hints only (0ms
// startup cost) and refined lazily via ResolveBrandTheme() when rendering the
// brand mark on an interactive terminal.
var ink, accent = markSequences(os.Getenv("COLORTERM"), os.Getenv("TERM"), os.Getenv("COLORFGBG"))

// Ink paints in the mark's rail colour, or leaves the text on the terminal's
// own default foreground when the background theme is not directly confirmed.
func Ink(s string) string {
	rail, _ := brandSequencesSnapshot()
	return brandPaint(s, rail)
}

// Accent paints in the mark's capsule colour.
func Accent(s string) string {
	_, cap := brandSequencesSnapshot()
	return brandPaint(s, cap)
}

func brandPaint(s, sequence string) string {
	return brandPaintIf(s, sequence, !NoColor)
}

func brandPaintIf(s, sequence string, enabled bool) string {
	if !enabled || sequence == "" {
		return s
	}
	return sequence + s + "\033[0m"
}

// markSequences resolves both of the mark's colours from environment hints
// alone (no terminal or OS probes).
func markSequences(colorterm, term, colorfgbg string) (string, string) {
	return resolveMarkSequences(colorterm, term, colorfgbg, os.Getenv("BERTH_THEME"), ThemeUnknown, ThemeUnknown, BrandOptions{})
}

func isTruecolor(colorterm string) bool {
	colorterm = strings.ToLower(strings.TrimSpace(colorterm))
	return colorterm == "truecolor" || colorterm == "24bit"
}

func sgrRGB(hex string) string {
	channel := func(from, to int) string {
		value, err := strconv.ParseUint(hex[from:to], 16, 8)
		if err != nil {
			return "0"
		}
		return strconv.FormatUint(value, 10)
	}
	return channel(1, 3) + ";" + channel(3, 5) + ";" + channel(5, 7)
}
