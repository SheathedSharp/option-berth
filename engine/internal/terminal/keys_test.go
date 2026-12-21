package terminal

import (
	"bytes"
	"testing"
)

func TestReadKeyEventDecodesNavigationUTF8AndDrainsUnknownEscapes(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  KeyEvent
	}{
		{"rune ascii", "/", KeyEvent{Kind: KeyRune, Rune: '/'}},
		{"rune utf8", "中", KeyEvent{Kind: KeyRune, Rune: '中'}},
		{"enter", "\r", KeyEvent{Kind: KeyEnter}},
		{"tab", "\t", KeyEvent{Kind: KeyTab}},
		{"shift-tab", "\x1b[Z", KeyEvent{Kind: KeyShiftTab}},
		{"up", "\x1b[A", KeyEvent{Kind: KeyUp}},
		{"down", "\x1b[B", KeyEvent{Kind: KeyDown}},
		{"right", "\x1b[C", KeyEvent{Kind: KeyRight}},
		{"left", "\x1b[D", KeyEvent{Kind: KeyLeft}},
		{"pgup", "\x1b[5~", KeyEvent{Kind: KeyPageUp}},
		{"pgdn", "\x1b[6~", KeyEvent{Kind: KeyPageDown}},
		{"home", "\x1b[H", KeyEvent{Kind: KeyHome}},
		{"end", "\x1b[F", KeyEvent{Kind: KeyEnd}},
		{"ctrl-c", "\x03", KeyEvent{Kind: KeyCtrlC}},
		{"ctrl-u", "\x15", KeyEvent{Kind: KeyCtrlU}},
		{"ctrl-d", "\x04", KeyEvent{Kind: KeyCtrlD}},
		{"backspace", "\x7f", KeyEvent{Kind: KeyBackspace}},
		{"lone escape at EOF", "\x1b", KeyEvent{Kind: KeyEscape}},
		{"stray osc drained", "\x1b]11;rgb:11/22/33\x07", KeyEvent{Kind: KeyUnknown}},
		{"unknown csi drained", "\x1b[?1;2c", KeyEvent{Kind: KeyUnknown}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := bytes.NewReader([]byte(tc.input))
			got, err := ReadKeyEvent(r)
			if err != nil {
				t.Fatalf("ReadKeyEvent(%q): %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("ReadKeyEvent(%q) = %+v, want %+v", tc.input, got, tc.want)
			}
			if r.Len() != 0 {
				t.Fatalf("ReadKeyEvent(%q) left %d unread trailing bytes", tc.input, r.Len())
			}
		})
	}
}
