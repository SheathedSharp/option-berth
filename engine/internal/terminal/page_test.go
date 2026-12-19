package terminal

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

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

func TestSessionInputCursorNavigationAndLineEditing(t *testing.T) {
	t.Run("left right insert home end delete", func(t *testing.T) {
		var out bytes.Buffer
		s := &Session{w: &out, pal: display.Palette{Enabled: false}, widthFn: func() int { return 72 }}
		// Type "ac", left, insert 'b' -> "abc", Home (Ctrl-A), insert '>', End (Ctrl-E), insert '!' -> ">abc!"
		// Left twice, Delete (CSI 3~) removes 'c' -> ">ab!"
		seq := "ac\x1b[Db\x01>\x05!\x1b[D\x1b[D\x1b[3~\r"
		got, err := s.inputFrom(bytes.NewReader([]byte(seq)), Page{Title: "Edit"}, "URL", "", false)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != ">ab!" {
			t.Fatalf("got = %q, want %q", got, ">ab!")
		}
	})

	t.Run("ctrl-w deletes word and ctrl-k kills to end", func(t *testing.T) {
		var out bytes.Buffer
		s := &Session{w: &out, pal: display.Palette{Enabled: false}, widthFn: func() int { return 72 }}
		// Type "hello world extra", Ctrl-W -> "hello world ", Left 6, Ctrl-K -> "hello "
		// Trimmed on submit -> "hello"
		seq := "hello world extra\x17\x1b[D\x1b[D\x1b[D\x1b[D\x1b[D\x1b[D\x0b\r"
		got, err := s.inputFrom(bytes.NewReader([]byte(seq)), Page{Title: "Edit"}, "Text", "", false)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != "hello" {
			t.Fatalf("got = %q, want %q", got, "hello")
		}
	})

	t.Run("viewport stays within width for long URLs with mid-string cursor", func(t *testing.T) {
		buf := []rune("https://very-long-gateway.internal.example.com/v1/chat/completions?version=2026")
		pal := display.Palette{Enabled: false}
		for _, pos := range []int{0, 10, len(buf) / 2, len(buf) - 5, len(buf)} {
			view := renderEditableViewport(buf, pos, 28, pal)
			if w := display.DisplayWidth(view); w > 28 {
				t.Errorf("pos=%d view width=%d > 28: %q", pos, w, view)
			}
			if !strings.Contains(view, "▏") {
				t.Errorf("pos=%d view missing cursor bar: %q", pos, view)
			}
		}
	})
}

func TestSessionMultiSelectTogglesConfirmAndBack(t *testing.T) {
	choices := []Choice{
		{Value: "claude", Label: "Claude Code", Detail: "detected"},
		{Value: "codex", Label: "Codex", Detail: "detected"},
		{Value: "cursor", Label: "Cursor", Detail: "not detected"},
	}

	t.Run("space toggles individual items and enter confirms", func(t *testing.T) {
		var out bytes.Buffer
		s := &Session{w: &out, pal: display.Palette{Enabled: false}, widthFn: func() int { return 74 }}
		// Initially [true, false, false]; cursor starts at 0 (first selected).
		// Down -> codex, Space -> select codex, Down -> cursor, Space -> select cursor, Up twice -> claude, Space -> unselect claude, Enter.
		got, err := s.multiSelectFrom(
			bytes.NewReader([]byte("\x1b[B \x1b[B \x1b[A\x1b[A \r")),
			Page{Title: "Agents", Prompt: "Pick agents"},
			choices,
			[]bool{true, false, false},
		)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		want := []bool{false, true, true}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("selected = %v, want %v", got, want)
		}
		if !strings.Contains(out.String(), "[✓]") || !strings.Contains(out.String(), "[ ]") {
			t.Fatalf("missing checkbox glyphs:\n%s", out.String())
		}
	})

	t.Run("a toggles all on and off", func(t *testing.T) {
		var out bytes.Buffer
		s := &Session{w: &out, pal: display.Palette{Enabled: false}, widthFn: func() int { return 74 }}
		got, err := s.multiSelectFrom(bytes.NewReader([]byte("a\r")), Page{Title: "Agents"}, choices, []bool{true, false, false})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !reflect.DeepEqual(got, []bool{true, true, true}) {
			t.Fatalf("first 'a' = %v, want all true", got)
		}
		got2, err := s.multiSelectFrom(bytes.NewReader([]byte("a\r")), Page{Title: "Agents"}, choices, []bool{true, true, true})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !reflect.DeepEqual(got2, []bool{false, false, false}) {
			t.Fatalf("second 'a' = %v, want all false", got2)
		}
	})

	t.Run("aligns card width across palettes and widths", func(t *testing.T) {
		page := Page{Title: "Connect agents", Steps: []string{"Agents", "Mode", "Apply"}, ActiveStep: 0}
		for _, pal := range []display.Palette{{Enabled: false}, {Enabled: true}} {
			for _, w := range []int{60, 74, 100} {
				body := renderMultiChoiceBody(choices, []bool{true, false, true}, 1, pageInnerWidth(w), pal)
				lines := renderPageLines(page, body, w, pal)
				wantW := resolveCardWidth(w)
				for i, line := range lines {
					if got := display.DisplayWidth(line); got != wantW {
						t.Errorf("pal=%v w=%d line %d width=%d want=%d: %q", pal.Enabled, w, i, got, wantW, display.StripANSI(line))
					}
				}
			}
		}
	})
}

func TestSessionSpinAnimatesFramesAndAwaitsWork(t *testing.T) {
	var out bytes.Buffer
	s := &Session{
		w:            &out,
		pal:          display.Palette{Enabled: false},
		widthFn:      func() int { return 72 },
		spinInterval: 5 * time.Millisecond,
	}
	ran := false
	s.Spin(context.Background(), Page{Title: "Verify"}, "Probing endpoint", func(context.Context) {
		time.Sleep(25 * time.Millisecond)
		ran = true
	})
	if !ran {
		t.Fatal("Spin returned before work completed")
	}
	rendered := out.String()
	if !strings.Contains(rendered, "Probing endpoint") {
		t.Fatalf("missing spin label:\n%s", rendered)
	}
	if !strings.Contains(rendered, "⠋") || !strings.Contains(rendered, "⠙") {
		t.Fatalf("expected multiple spinner frames:\n%s", rendered)
	}
}
