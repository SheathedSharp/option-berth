package display

import (
	"bytes"
	"os"
	"testing"
)

// The first screen paints the brand mark in the client's two colours, which
// only the richer terminals can carry exactly. Each capability level gets the
// nearest colour it can actually render, and the choice is a pure function of
// the environment so it can be pinned here rather than eyeballed.
func TestMarkColoursFollowTerminalCapabilities(t *testing.T) {
	cases := []struct {
		name       string
		colorterm  string
		term       string
		colorfgbg  string
		wantInk    string
		wantAccent string
	}{
		{"truecolor dark", "truecolor", "xterm-256color", "15;0",
			"\033[38;2;248;246;242m", "\033[38;2;219;147;120m"},
		{"truecolor light", "24bit", "xterm-256color", "0;15",
			"\033[38;2;35;38;43m", "\033[38;2;168;84;62m"},
		{"256 dark", "", "xterm-256color", "15;0", "\033[38;5;255m", "\033[38;5;174m"},
		{"256 light", "", "xterm-256color", "0;15", "\033[38;5;235m", "\033[38;5;131m"},
		// Eight colours have no terracotta, and no ink or paper either: the
		// rail stays the terminal's own foreground, the capsule gets yellow.
		{"basic", "", "xterm", "15;0", "", "\033[33m"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotInk, gotAccent := markSequences(tc.colorterm, tc.term, tc.colorfgbg)
			if gotInk != tc.wantInk || gotAccent != tc.wantAccent {
				t.Fatalf("markSequences(%q, %q, %q) = (%q, %q), want (%q, %q)",
					tc.colorterm, tc.term, tc.colorfgbg, gotInk, gotAccent, tc.wantInk, tc.wantAccent)
			}
		})
	}
}

// A terminal that never reports its background (no COLORFGBG, no OSC 11, no
// override) keeps the rail on the terminal's own default foreground ("") so it
// can never disappear on either dark or light backgrounds, and uses a balanced
// mid-tone terracotta for the capsule.
func TestMarkColoursStayLegibleWhenBackgroundIsUnknown(t *testing.T) {
	t.Setenv("BERTH_THEME", "")
	for _, colorfgbg := range []string{"", "0", "not-a-colour", "0;", "0;default"} {
		gotInk, gotAccent := markSequences("truecolor", "xterm-256color", colorfgbg)
		if gotInk != "" {
			t.Errorf("COLORFGBG=%q gave ink %q, want native foreground \"\"", colorfgbg, gotInk)
		}
		if want := "\033[38;2;200;109;85m"; gotAccent != want {
			t.Errorf("COLORFGBG=%q gave accent %q, want balanced terracotta %q", colorfgbg, gotAccent, want)
		}
	}
}

// COLORFGBG classifies dark vs light by actual luminance across standard 0-15
// (0..6 and 8 dark; 7 and 9..15 light) and xterm-256 indices (16..255).
func TestThemeFromColorFGBG(t *testing.T) {
	dark := []string{"15;0", "7;1", "15;6", "15;8", " 15 ; 3 ", "15;234", "15;16"}
	light := []string{"0;7", "0;15", "0;9", "0;231", "0;255"}
	unknown := []string{"", "0", "15", "0;default", "0;-1", "0;256"}
	for _, value := range dark {
		if got := themeFromColorFGBG(value); got != ThemeDark {
			t.Errorf("themeFromColorFGBG(%q) = %v, want ThemeDark", value, got)
		}
	}
	for _, value := range light {
		if got := themeFromColorFGBG(value); got != ThemeLight {
			t.Errorf("themeFromColorFGBG(%q) = %v, want ThemeLight", value, got)
		}
	}
	for _, value := range unknown {
		if got := themeFromColorFGBG(value); got != ThemeUnknown {
			t.Errorf("themeFromColorFGBG(%q) = %v, want ThemeUnknown", value, got)
		}
	}
}

func TestParseOSC11Response(t *testing.T) {
	cases := []struct {
		name  string
		reply string
		want  Theme
	}{
		{"dark 16-bit BEL", "\x1b]11;rgb:1e1e/2020/2828\x07", ThemeDark},
		{"light 16-bit ST", "\x1b]11;rgb:f8f8/f6f6/f2f2\x1b\\", ThemeLight},
		{"dark 8-bit", "\x1b]11;rgb:00/00/00\x07", ThemeDark},
		{"light 8-bit", "\x1b]11;rgb:ff/ff/ff\x07", ThemeLight},
		{"solarized dark", "\x1b]11;rgb:0000/2b2b/3636\x07", ThemeDark},
		{"solarized light", "\x1b]11;rgb:fdfd/f6f6/e3e3\x07", ThemeLight},
		{"empty", "", ThemeUnknown},
		{"garbage", "\x1b]11;nope\x07", ThemeUnknown},
		{"missing channel", "\x1b]11;rgb:ffff/ffff\x07", ThemeUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseOSC11Response(tc.reply); got != tc.want {
				t.Errorf("parseOSC11Response(%q) = %v, want %v", tc.reply, got, tc.want)
			}
		})
	}
}

func TestResolveMarkSequencesOverridesAndOSFallback(t *testing.T) {
	// OSC 11 confirmed dark -> paper rail + dark terracotta.
	r, a := resolveMarkSequences("truecolor", "xterm-256color", "", "", ThemeDark, ThemeLight, BrandOptions{})
	if r != "\033[38;2;248;246;242m" || a != "\033[38;2;219;147;120m" {
		t.Fatalf("OSC dark = (%q, %q), want paper + dark terracotta", r, a)
	}
	// Unknown terminal + OS dark (e.g., Terminal.app without OSC 11 in macOS Dark Mode):
	// rail stays native foreground ("") so even a light profile on dark macOS stays legible,
	// while the capsule picks the dark-mode terracotta.
	r, a = resolveMarkSequences("truecolor", "xterm-256color", "", "", ThemeUnknown, ThemeDark, BrandOptions{})
	if r != "" || a != "\033[38;2;219;147;120m" {
		t.Fatalf("OS dark fallback = (%q, %q), want native rail + dark terracotta", r, a)
	}
	// Explicit BERTH_THEME beats config and COLORFGBG.
	r, a = resolveMarkSequences("truecolor", "xterm-256color", "0;15", "dark", ThemeLight, ThemeLight, BrandOptions{Theme: "light"})
	if r != "\033[38;2;248;246;242m" || a != "\033[38;2;219;147;120m" {
		t.Fatalf("BERTH_THEME=dark = (%q, %q)", r, a)
	}
	// Explicit DIY custom hex colors and native rail.
	r, a = resolveMarkSequences("truecolor", "xterm-256color", "", "", ThemeDark, ThemeDark, BrandOptions{
		LogoRail:   "native",
		LogoAccent: "#00FFAA",
	})
	if r != "" || a != "\033[38;2;0;255;170m" {
		t.Fatalf("custom DIY = (%q, %q)", r, a)
	}
}

func TestResolveBrandThemeProbesLazilyOnce(t *testing.T) {
	restoreNoColor := NoColor
	NoColor = false
	brandMu.Lock()
	origOpts := brandOptions
	origProbed, origTerm, origOS := terminalProbed, probedTermTheme, probedOSTheme
	origProbeTerm, origProbeOS := probeTerminalFn, probeOSThemeFn
	origGetenv, origOutTTY, origInTTY := getenvFn, stdoutIsTTYFn, stdinIsTTYFn
	terminalProbed = false
	probedTermTheme = ThemeUnknown
	probedOSTheme = ThemeUnknown
	brandOptions = BrandOptions{}
	brandMu.Unlock()
	t.Cleanup(func() {
		NoColor = restoreNoColor
		brandMu.Lock()
		brandOptions = origOpts
		terminalProbed, probedTermTheme, probedOSTheme = origProbed, origTerm, origOS
		probeTerminalFn, probeOSThemeFn = origProbeTerm, origProbeOS
		getenvFn, stdoutIsTTYFn, stdinIsTTYFn = origGetenv, origOutTTY, origInTTY
		recomputeBrandLocked()
		brandMu.Unlock()
	})

	oscCalls := 0
	osCalls := 0
	probeTerminalFn = func() Theme { oscCalls++; return ThemeUnknown }
	probeOSThemeFn = func() Theme { osCalls++; return ThemeDark }
	stdoutIsTTYFn = func() bool { return true }
	stdinIsTTYFn = func() bool { return true }
	getenvFn = func(k string) string {
		if k == "COLORTERM" {
			return "truecolor"
		}
		if k == "TERM" {
			return "xterm-256color"
		}
		return ""
	}

	ResolveBrandTheme()
	ResolveBrandTheme()
	if oscCalls != 1 || osCalls != 1 {
		t.Fatalf("probes ran (%d, %d) times, want (1, 1)", oscCalls, osCalls)
	}
	rail, cap := brandSequencesSnapshot()
	if rail != "" || cap != "\033[38;2;219;147;120m" {
		t.Fatalf("resolved = (%q, %q), want native rail + dark terracotta", rail, cap)
	}
}

// The rail and the accent obey the same NO_COLOR switch as every other colour
// in the package, and an empty sequence — the rail on an eight-colour terminal
// — leaves the text alone rather than wrapping it in a bare reset.
func TestBrandColoursHonourNoColorAndEmptySequences(t *testing.T) {
	restore := NoColor
	NoColor = true
	t.Cleanup(func() { NoColor = restore })

	if got := Ink("mark"); got != "mark" {
		t.Fatalf("Ink with NoColor = %q, want the plain text", got)
	}
	if got := Accent("mark"); got != "mark" {
		t.Fatalf("Accent with NoColor = %q, want the plain text", got)
	}

	NoColor = false
	if got := brandPaint("mark", ""); got != "mark" {
		t.Fatalf("brand with an empty sequence = %q, want the plain text", got)
	}
	if got := brandPaint("mark", "\033[33m"); got != "\033[33mmark\033[0m" {
		t.Fatalf("brand with a sequence = %q, want it wrapped", got)
	}
}

// When a process paints at all is decided in one place, from three
// environment facts: every combination is pinned here instead of being
// discovered in a terminal.
func TestColorEnabledReadsTheEnvironment(t *testing.T) {
	cases := []struct {
		name       string
		noColorEnv bool
		stdoutTTY  bool
		term       string
		want       bool
	}{
		{"an ordinary terminal", false, true, "xterm-256color", true},
		{"NO_COLOR set", true, true, "xterm-256color", false},
		{"stdout redirected", false, false, "xterm-256color", false},
		{"TERM=dumb", false, true, "dumb", false},
		{"no TERM", false, true, "", false},
		// NO_COLOR wins over everything else, whatever its value.
		{"NO_COLOR beats a terminal", true, true, "xterm-256color", false},
		{"NO_COLOR in a pipe", true, false, "xterm", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ColorEnabled(tc.noColorEnv, tc.stdoutTTY, tc.term); got != tc.want {
				t.Fatalf("ColorEnabled(%v, %v, %q) = %v, want %v",
					tc.noColorEnv, tc.stdoutTTY, tc.term, got, tc.want)
			}
		})
	}
}

// Paint wraps in the style's own parameters and closes them; with colour off or
// a style that names nothing, the text comes back exactly as it went in.
func TestPaintWrapsAndCloses(t *testing.T) {
	restore := NoColor
	t.Cleanup(func() { NoColor = restore })

	NoColor = false
	if got, want := Bold("x"), "\033[1mx\033[0m"; got != want {
		t.Errorf("Bold = %q, want %q", got, want)
	}
	if got, want := Underline("x"), "\033[4;34mx\033[0m"; got != want {
		t.Errorf("Underline = %q, want %q (two parameters, one sequence)", got, want)
	}
	if got := (Style{}).Paint("x"); got != "x" {
		t.Errorf("an empty style = %q, want the plain text", got)
	}

	NoColor = true
	if got := Bold("x"); got != "x" {
		t.Errorf("Bold with NoColor = %q, want the plain text", got)
	}
}

func TestPaletteFollowsExplicitToggleAndWriter(t *testing.T) {
	restore := NoColor
	t.Cleanup(func() { NoColor = restore })
	// Even when stdout NoColor is true (stdout piped/captured), an explicit
	// enabled Palette paints colour for an interactive stderr writer.
	NoColor = true
	on := Palette{Enabled: true}
	if got, want := on.Bold("x"), "\033[1mx\033[0m"; got != want {
		t.Errorf("Palette{Enabled:true}.Bold = %q, want %q", got, want)
	}
	if got, want := on.GlyphOK(), "\033[32m●\033[0m"; got != want {
		t.Errorf("Palette{Enabled:true}.GlyphOK = %q, want %q", got, want)
	}
	off := Palette{Enabled: false}
	if got := off.Bold("x"); got != "x" {
		t.Errorf("Palette{Enabled:false}.Bold = %q, want plain text", got)
	}
	if got := off.Accent("◈"); got != "◈" {
		t.Errorf("Palette{Enabled:false}.Accent = %q, want plain text", got)
	}

	var buf bytes.Buffer
	if p := PaletteForWriter(&buf); p.Enabled {
		t.Errorf("PaletteForWriter(bytes.Buffer).Enabled = true, want false")
	}
	if devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		defer devNull.Close()
		if p := PaletteForWriter(devNull); p.Enabled {
			t.Errorf("PaletteForWriter(os.DevNull).Enabled = true, want false")
		}
	}
}
