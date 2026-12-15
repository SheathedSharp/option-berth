package terminal

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
)

func TestRenderPageLinesAlignsRightBorderAcrossAllSections(t *testing.T) {
	page := Page{
		Title:      "Attention setup",
		Subtitle:   "oberth",
		Steps:      []string{"Provider", "Model", "Mode", "Key", "Verify"},
		ActiveStep: 2,
		Summary: []Field{
			{Label: "provider", Value: "OpenAI"},
			{Label: "model", Value: "gpt-4.1-mini"},
		},
		Notice: &Notice{
			Kind:   NoticeWarn,
			Title:  "Optional opt-in",
			Detail: "Never sends source code or secrets.",
		},
		Prompt: "Choose autonomy mode",
		Help:   "Controls how Attention reacts when a background service drifts.",
		Hint:   "↑/↓ move · enter select · esc/← back · q cancel",
	}
	choices := []Choice{
		{Value: "assist", Label: "assist", Detail: "alerts your agent on issues (recommended)"},
		{Value: "strict", Label: "strict", Detail: "observe and log notes only"},
	}

	for _, pal := range []display.Palette{{Enabled: false}, {Enabled: true}} {
		for _, termWidth := range []int{0, 60, 80, 120} {
			wantWidth := resolveCardWidth(termWidth)
			body := renderChoiceBody(choices, 0, pageInnerWidth(termWidth), pal)
			lines := renderPageLines(page, body, termWidth, pal)
			if len(lines) < 8 {
				t.Fatalf("width=%d produced too few lines (%d)", termWidth, len(lines))
			}
			for i, line := range lines {
				if got := display.DisplayWidth(line); got != wantWidth {
					t.Errorf("pal=%v width=%d line %d width=%d want=%d: %q",
						pal.Enabled, termWidth, i, got, wantWidth, display.StripANSI(line))
				}
			}
			plain := display.StripANSI(strings.Join(lines, "\n"))
			if !strings.Contains(plain, "╭─") || !strings.Contains(plain, "╰─") {
				t.Errorf("width=%d missing rounded box borders:\n%s", termWidth, plain)
			}
			if !pal.Enabled && strings.Contains(strings.Join(lines, "\n"), "\033[") {
				t.Errorf("pal=false emitted ANSI escapes:\n%q", strings.Join(lines, "\n"))
			}
		}
	}
}

func TestRenderPageDegradesGracefullyOnNarrowTerminal(t *testing.T) {
	page := Page{
		Title:      "Attention setup",
		Steps:      []string{"Provider", "Model", "Mode", "Key", "Verify"},
		ActiveStep: 1,
		Prompt:     "Pick a model for this very narrow terminal pane",
		Hint:       "↑/↓ move · enter select",
	}
	choices := []Choice{{Value: "m", Label: "very-long-model-identifier-v1", Detail: "long description text"}}
	body := renderChoiceBody(choices, 0, pageInnerWidth(34), display.Palette{Enabled: false})
	lines := renderPageLines(page, body, 34, display.Palette{Enabled: false})
	for i, line := range lines {
		if got := display.DisplayWidth(line); got > 33 {
			t.Errorf("narrow line %d width=%d exceeds 33: %q", i, got, line)
		}
	}
	plain := strings.Join(lines, "\n")
	if strings.Contains(plain, "╭─") {
		t.Errorf("narrow terminal should drop outer box borders:\n%s", plain)
	}
}

func TestSessionSelectSupportsNavigationBackAndCancel(t *testing.T) {
	choices := []Choice{
		{Value: "a", Label: "Alpha"},
		{Value: "b", Label: "Beta"},
	}
	t.Run("select with arrows", func(t *testing.T) {
		var out bytes.Buffer
		s := &Session{w: &out, pal: display.Palette{Enabled: false}, widthFn: func() int { return 72 }}
		idx, err := s.selectFrom(bytes.NewReader([]byte("\x1b[B\r")), Page{Title: "Test", AllowBack: true}, choices, 0)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if idx != 1 {
			t.Fatalf("idx = %d, want 1", idx)
		}
		if !strings.Contains(out.String(), "❯ Beta") {
			t.Fatalf("rendered output missing selected marker:\n%s", out.String())
		}
	})

	t.Run("back via left arrow and lone escape when AllowBack", func(t *testing.T) {
		for _, seq := range []string{"\x1b[D", "h", "\x7f", "\x1b"} {
			var out bytes.Buffer
			s := &Session{w: &out, pal: display.Palette{Enabled: false}, widthFn: func() int { return 72 }}
			_, err := s.selectFrom(bytes.NewReader([]byte(seq)), Page{Title: "Test", AllowBack: true}, choices, 0)
			if err != ErrBack {
				t.Errorf("seq %q: err = %v, want ErrBack", seq, err)
			}
		}
	})

	t.Run("escape cancels on first step without AllowBack", func(t *testing.T) {
		var out bytes.Buffer
		s := &Session{w: &out, pal: display.Palette{Enabled: false}, widthFn: func() int { return 72 }}
		_, err := s.selectFrom(bytes.NewReader([]byte("\x1b")), Page{Title: "Test", AllowBack: false}, choices, 0)
		if err != ErrCancelled {
			t.Fatalf("err = %v, want ErrCancelled", err)
		}
	})
}

func TestSessionInputHandlesEditingEscapesAndDefault(t *testing.T) {
	t.Run("typing backspace utf8 and ignoring arrow CSI", func(t *testing.T) {
		var out bytes.Buffer
		s := &Session{w: &out, pal: display.Palette{Enabled: false}, widthFn: func() int { return 72 }}
		// Type "ab", arrow up (ignored), backspace ('b'), "cd", enter -> "acd"
		got, err := s.inputFrom(bytes.NewReader([]byte("ab\x1b[A\x7fcd\r")), Page{Title: "Input", AllowBack: true}, "Endpoint", "https://default", false)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != "acd" {
			t.Fatalf("got = %q, want %q", got, "acd")
		}
	})

	t.Run("empty enter keeps placeholder default", func(t *testing.T) {
		var out bytes.Buffer
		s := &Session{w: &out, pal: display.Palette{Enabled: false}, widthFn: func() int { return 72 }}
		got, err := s.inputFrom(bytes.NewReader([]byte("\r")), Page{Title: "Input"}, "Endpoint", "https://api.example/v1", false)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != "https://api.example/v1" {
			t.Fatalf("got = %q, want default", got)
		}
	})

	t.Run("ctrl-u clears and lone escape goes back", func(t *testing.T) {
		var out bytes.Buffer
		s := &Session{w: &out, pal: display.Palette{Enabled: false}, widthFn: func() int { return 72 }}
		got, err := s.inputFrom(bytes.NewReader([]byte("typo\x15ok\r")), Page{Title: "Input", AllowBack: true}, "Model", "", false)
		if err != nil || got != "ok" {
			t.Fatalf("ctrl-u got=(%q, %v), want (\"ok\", nil)", got, err)
		}
		_, err = s.inputFrom(bytes.NewReader([]byte("abc\x1b")), Page{Title: "Input", AllowBack: true}, "Model", "", false)
		if err != ErrBack {
			t.Fatalf("lone esc err = %v, want ErrBack", err)
		}
	})
}

func TestSessionSecretNeverEchoesKeyBytesAndClipsLongKeys(t *testing.T) {
	secret := "sk-super-secret-value-never-print-0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	var out bytes.Buffer
	s := &Session{w: &out, pal: display.Palette{Enabled: false}, widthFn: func() int { return 68 }}
	got, err := s.inputFrom(bytes.NewReader([]byte(secret+"\r")), Page{Title: "Key", AllowBack: true}, "API key", "", true)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if got != secret {
		t.Fatalf("secret mismatch: got len=%d want len=%d", len(got), len(secret))
	}
	rendered := out.String()
	for _, leak := range []string{"sk-super", "never-print", "012345", "XYZ"} {
		if strings.Contains(rendered, leak) {
			t.Fatalf("secret leaked %q into rendered TUI output!", leak)
		}
	}
	if !strings.Contains(rendered, "•••") || !strings.Contains(rendered, "(94)") {
		t.Fatalf("secret field did not render masked bullets and count:\n%s", rendered)
	}
}

func TestSessionShrinkAndClearEmitCleanupEscapes(t *testing.T) {
	var out bytes.Buffer
	s := &Session{w: &out, pal: display.Palette{Enabled: false}, widthFn: func() int { return 70 }}
	s.Draw(Page{Title: "Tall"}, []string{"1", "2", "3", "4", "5"})
	tall := s.prevLines
	s.Draw(Page{Title: "Short"}, []string{"1"})
	if s.prevLines >= tall {
		t.Fatalf("expected shorter frame: tall=%d short=%d", tall, s.prevLines)
	}
	if !strings.Contains(out.String(), "\033[4A") {
		t.Fatalf("expected shrink to move cursor back up over cleared lines:\n%q", out.String())
	}
	s.Clear()
	if s.prevLines != 0 {
		t.Fatalf("prevLines after Clear = %d, want 0", s.prevLines)
	}
}
