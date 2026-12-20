package display

import (
	"os"
	"strconv"
	"strings"
	"sync"
)

// Theme describes how the brand mark adapts to the terminal background.
type Theme int

const (
	// ThemeUnknown means the terminal background has not been directly confirmed.
	// In this state the rail keeps the terminal's own foreground color so it is
	// guaranteed legible on both dark and light backgrounds.
	ThemeUnknown Theme = iota
	ThemeDark
	ThemeLight
	// ThemeANSI explicitly keeps the rail on the terminal's native foreground
	// color for users who customize their terminal palette.
	ThemeANSI
)

// BrandOptions customizes brand rendering from config.yaml or environment
// overrides. Empty fields leave automatic detection in charge.
type BrandOptions struct {
	Theme      string
	LogoRail   string
	LogoAccent string
}

const (
	// neutralAccentRGB balances contrast across both dark and light backgrounds
	// when neither the terminal nor the OS reports a theme.
	neutralAccentRGB  = "#C86D55"
	neutralAccentSlot = 167
)

var (
	brandMu         sync.RWMutex
	brandOptions    BrandOptions
	terminalProbed  bool
	probedTermTheme Theme
	probedOSTheme   Theme
	probeTerminalFn = probeTerminalBackground
	probeOSThemeFn  = detectOSAppearance
	getenvFn        = os.Getenv
	stdoutIsTTYFn   = stdoutIsTerminal
	stdinIsTTYFn    = stdinIsTerminal
)

// ParseTheme parses a user-configured theme name.
func ParseTheme(raw string) (Theme, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return ThemeUnknown, true
	case "dark":
		return ThemeDark, true
	case "light":
		return ThemeLight, true
	case "ansi", "native":
		return ThemeANSI, true
	default:
		return ThemeUnknown, false
	}
}

// ValidHexColor reports whether raw is a 6-digit #RRGGBB color.
func ValidHexColor(raw string) bool {
	s := strings.TrimSpace(raw)
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	for i := 1; i < 7; i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

// ConfigureBrand applies config-level brand preferences and recomputes the
// active brand escape sequences. Environment overrides (BERTH_THEME) still win.
func ConfigureBrand(opts BrandOptions) {
	brandMu.Lock()
	brandOptions = opts
	recomputeBrandLocked()
	brandMu.Unlock()
}

// ResolveBrandTheme performs the lazy interactive terminal/OS theme probe at
// most once per process. Callers that render the brand logo on a human screen
// call this; JSON, MCP, and hook paths never pay for a terminal probe.
func ResolveBrandTheme() {
	if NoColor {
		return
	}
	brandMu.Lock()
	defer brandMu.Unlock()
	if terminalProbed {
		return
	}
	terminalProbed = true

	// Skip live probes when an explicit override or COLORFGBG already answers.
	if explicitTheme(getenvFn("BERTH_THEME"), brandOptions.Theme) != ThemeUnknown {
		recomputeBrandLocked()
		return
	}
	if themeFromColorFGBG(getenvFn("COLORFGBG")) != ThemeUnknown {
		recomputeBrandLocked()
		return
	}
	if stdoutIsTTYFn() && stdinIsTTYFn() && !envTruthyTheme(getenvFn("CI")) {
		probedTermTheme = probeTerminalFn()
	}
	if probedTermTheme == ThemeUnknown {
		probedOSTheme = probeOSThemeFn()
	}
	recomputeBrandLocked()
}

func envTruthyTheme(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func explicitTheme(envTheme, cfgTheme string) Theme {
	if t, ok := ParseTheme(envTheme); ok && t != ThemeUnknown {
		return t
	}
	if t, ok := ParseTheme(cfgTheme); ok && t != ThemeUnknown {
		return t
	}
	return ThemeUnknown
}

func recomputeBrandLocked() {
	ink, accent = resolveMarkSequences(
		getenvFn("COLORTERM"),
		getenvFn("TERM"),
		getenvFn("COLORFGBG"),
		getenvFn("BERTH_THEME"),
		probedTermTheme,
		probedOSTheme,
		brandOptions,
	)
}

func brandSequencesSnapshot() (string, string) {
	brandMu.RLock()
	defer brandMu.RUnlock()
	return ink, accent
}

// resolveMarkSequences is the pure decision function behind the brand mark's
// colors. Every source of theme truth flows through here so the matrix can be
// tested deterministically without a live TTY.
//
// Contrast invariant:
//   - Only a directly confirmed terminal background (explicit override,
//     COLORFGBG, or OSC 11 reply) paints the rail with an explicit ink/paper
//     color.
//   - Whenever the terminal background is unconfirmed (for example Terminal.app
//     or SSH without OSC 11/COLORFGBG), the rail stays on the terminal's own
//     foreground color ("") so dark-on-dark or light-on-light invisibility is
//     impossible, while the terracotta capsule uses the OS theme hint (or a
//     balanced mid-tone terracotta when OS appearance is also unknown).
func resolveMarkSequences(
	colorterm, term, colorfgbg, envTheme string,
	oscTheme, osTheme Theme,
	opts BrandOptions,
) (string, string) {
	// 1. Determine confirmed terminal background theme.
	termTheme := explicitTheme(envTheme, opts.Theme)
	if termTheme == ThemeUnknown {
		termTheme = themeFromColorFGBG(colorfgbg)
	}
	if termTheme == ThemeUnknown {
		termTheme = oscTheme
	}

	// 2. Determine accent theme (may fall back to OS appearance).
	accentTheme := termTheme
	if accentTheme == ThemeUnknown || accentTheme == ThemeANSI {
		accentTheme = osTheme
	}

	// 3. Resolve rail sequence.
	var railSeq string
	if customRail := strings.TrimSpace(opts.LogoRail); customRail != "" {
		railSeq = customColorSequence(customRail, colorterm, term)
	} else {
		switch termTheme {
		case ThemeDark:
			railSeq = colorSequence(paperRGB, paperSlot, "", colorterm, term)
		case ThemeLight:
			railSeq = colorSequence(inkRGB, inkSlot, "", colorterm, term)
		default:
			// ThemeUnknown or ThemeANSI: terminal's own default foreground
			// guarantees readability on any background.
			railSeq = ""
		}
	}

	// 4. Resolve accent (capsule) sequence.
	var accentSeq string
	if customAccent := strings.TrimSpace(opts.LogoAccent); customAccent != "" {
		accentSeq = customColorSequence(customAccent, colorterm, term)
	} else {
		switch accentTheme {
		case ThemeDark:
			accentSeq = colorSequence(darkAccentRGB, darkAccentSlot, "\033[33m", colorterm, term)
		case ThemeLight:
			accentSeq = colorSequence(accentRGB, accentSlot, "\033[33m", colorterm, term)
		default:
			accentSeq = colorSequence(neutralAccentRGB, neutralAccentSlot, "\033[33m", colorterm, term)
		}
	}

	return railSeq, accentSeq
}

func customColorSequence(raw, colorterm, term string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "default" || lower == "native" || lower == "ansi" {
		return ""
	}
	if !ValidHexColor(raw) {
		return ""
	}
	r, g, b := parseHexRGB(raw)
	return colorSequence(raw, nearestXterm256(r, g, b), "", colorterm, term)
}

func colorSequence(rgb string, slot int, basic, colorterm, term string) string {
	switch {
	case isTruecolor(colorterm):
		return "\033[38;2;" + sgrRGB(rgb) + "m"
	case strings.Contains(term, "256color"):
		return "\033[38;5;" + strconv.Itoa(slot) + "m"
	default:
		return basic
	}
}

// themeFromColorFGBG parses the "fg;bg" (or "fg;extra;bg") terminal hint.
// Unlike the old <8 heuristic (which misclassified classic xterm color 7 light
// gray as dark and color 8 dark gray as light), this classifies standard ANSI
// 0-15 and xterm-256 16-255 indices by actual luminance.
func themeFromColorFGBG(colorfgbg string) Theme {
	fields := strings.Split(colorfgbg, ";")
	if len(fields) < 2 {
		return ThemeUnknown
	}
	index, err := strconv.Atoi(strings.TrimSpace(fields[len(fields)-1]))
	if err != nil || index < 0 || index > 255 {
		return ThemeUnknown
	}
	if index <= 15 {
		// 0..6 (black, red, green, yellow, blue, magenta, cyan) and 8 (bright black / dark gray) are dark;
		// 7 (light gray/white) and 9..15 (bright colors & white) are light.
		if index <= 6 || index == 8 {
			return ThemeDark
		}
		return ThemeLight
	}
	r, g, b := xterm256RGB(index)
	if relativeLuminance(r, g, b) < 0.5 {
		return ThemeDark
	}
	return ThemeLight
}

// parseOSC11Response extracts the background theme from a terminal OSC 11 reply
// such as "\x1b]11;rgb:1e1e/2020/2828\x07" or "\x1b]11;rgb:ffff/ffff/ffff\x1b\\".
func parseOSC11Response(reply string) Theme {
	idx := strings.Index(reply, "rgb:")
	if idx < 0 {
		return ThemeUnknown
	}
	rest := reply[idx+4:]
	end := strings.IndexAny(rest, "\x07\x1b\r\n")
	if end >= 0 {
		rest = rest[:end]
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 {
		return ThemeUnknown
	}
	r, okR := parseOSCChannel(parts[0])
	g, okG := parseOSCChannel(parts[1])
	b, okB := parseOSCChannel(parts[2])
	if !okR || !okG || !okB {
		return ThemeUnknown
	}
	if relativeLuminance(r, g, b) < 0.5 {
		return ThemeDark
	}
	return ThemeLight
}

// parseOSCChannel normalizes an XParseColor hex component (1 to 4 hex digits)
// into [0, 255].
func parseOSCChannel(hexPart string) (uint8, bool) {
	hexPart = strings.TrimSpace(hexPart)
	n := len(hexPart)
	if n < 1 || n > 4 {
		return 0, false
	}
	val, err := strconv.ParseUint(hexPart, 16, 16)
	if err != nil {
		return 0, false
	}
	maxVal := uint64((1 << (4 * n)) - 1)
	return uint8((val*255 + maxVal/2) / maxVal), true
}

func relativeLuminance(r, g, b uint8) float64 {
	return (0.2126*float64(r) + 0.7152*float64(g) + 0.0722*float64(b)) / 255.0
}

func parseHexRGB(hex string) (uint8, uint8, uint8) {
	channel := func(from, to int) uint8 {
		v, err := strconv.ParseUint(hex[from:to], 16, 8)
		if err != nil {
			return 0
		}
		return uint8(v)
	}
	return channel(1, 3), channel(3, 5), channel(5, 7)
}

func xterm256RGB(index int) (uint8, uint8, uint8) {
	if index >= 232 && index <= 255 {
		v := uint8(8 + (index-232)*10)
		return v, v, v
	}
	if index >= 16 && index <= 231 {
		levels := [6]uint8{0, 95, 135, 175, 215, 255}
		c := index - 16
		return levels[c/36], levels[(c/6)%6], levels[c%6]
	}
	return 0, 0, 0
}

func nearestXterm256(r, g, b uint8) int {
	bestSlot := 235
	bestDist := int(1<<30 - 1)
	for slot := 16; slot <= 255; slot++ {
		sr, sg, sb := xterm256RGB(slot)
		dr := int(r) - int(sr)
		dg := int(g) - int(sg)
		db := int(b) - int(sb)
		dist := dr*dr + dg*dg + db*db
		if dist < bestDist {
			bestDist = dist
			bestSlot = slot
		}
	}
	return bestSlot
}
