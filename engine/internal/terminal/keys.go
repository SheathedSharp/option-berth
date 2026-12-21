package terminal

import (
	"io"
	"os"
	"sync"
	"unicode/utf8"
)

// KeyKind identifies one decoded terminal keypress for full-screen TUIs.
type KeyKind int

const (
	KeyUnknown KeyKind = iota
	KeyRune
	KeyEnter
	KeyEscape
	KeyCtrlC
	KeyCtrlU
	KeyCtrlD
	KeyBackspace
	KeyTab
	KeyShiftTab
	KeyUp
	KeyDown
	KeyLeft
	KeyRight
	KeyHome
	KeyEnd
	KeyPageUp
	KeyPageDown
	KeyDelete
)

// KeyEvent is one decoded key from a raw terminal stream.
type KeyEvent struct {
	Kind KeyKind
	Rune rune
}

// ReadKeyEvent decodes a single keypress (including UTF-8 runes and CSI/SS3
// navigation sequences) from in without leaking trailing escape bytes.
func ReadKeyEvent(in io.ByteReader) (KeyEvent, error) {
	b, err := in.ReadByte()
	if err != nil {
		return KeyEvent{}, err
	}
	switch b {
	case 0x03:
		return KeyEvent{Kind: KeyCtrlC}, nil
	case 0x04:
		return KeyEvent{Kind: KeyCtrlD}, nil
	case 0x15:
		return KeyEvent{Kind: KeyCtrlU}, nil
	case '\r', '\n':
		return KeyEvent{Kind: KeyEnter}, nil
	case '\t':
		return KeyEvent{Kind: KeyTab}, nil
	case 0x7f, 0x08:
		return KeyEvent{Kind: KeyBackspace}, nil
	case 0x1b:
		return readEscapeKeyEvent(in), nil
	default:
		if b < 0x20 {
			return KeyEvent{Kind: KeyUnknown}, nil
		}
		if b < utf8.RuneSelf {
			return KeyEvent{Kind: KeyRune, Rune: rune(b)}, nil
		}
		buf := []byte{b}
		for !utf8.FullRune(buf) && len(buf) < utf8.UTFMax {
			next, readErr := in.ReadByte()
			if readErr != nil {
				return KeyEvent{Kind: KeyUnknown}, nil
			}
			buf = append(buf, next)
		}
		r, _ := utf8.DecodeRune(buf)
		if r == utf8.RuneError {
			return KeyEvent{Kind: KeyUnknown}, nil
		}
		return KeyEvent{Kind: KeyRune, Rune: r}, nil
	}
}

func readEscapeKeyEvent(in io.ByteReader) KeyEvent {
	if p, ok := in.(escPeeker); ok && !p.HasPending(25) {
		return KeyEvent{Kind: KeyEscape}
	}
	second, err := in.ReadByte()
	if err != nil {
		return KeyEvent{Kind: KeyEscape}
	}
	switch second {
	case '[':
		var seq []byte
		for i := 0; i < 24; i++ {
			next, err := in.ReadByte()
			if err != nil {
				break
			}
			seq = append(seq, next)
			if next >= 0x40 && next <= 0x7e {
				break
			}
		}
		switch string(seq) {
		case "A":
			return KeyEvent{Kind: KeyUp}
		case "B":
			return KeyEvent{Kind: KeyDown}
		case "C":
			return KeyEvent{Kind: KeyRight}
		case "D":
			return KeyEvent{Kind: KeyLeft}
		case "Z":
			return KeyEvent{Kind: KeyShiftTab}
		case "H", "1~", "7~":
			return KeyEvent{Kind: KeyHome}
		case "F", "4~", "8~":
			return KeyEvent{Kind: KeyEnd}
		case "3~":
			return KeyEvent{Kind: KeyDelete}
		case "5~":
			return KeyEvent{Kind: KeyPageUp}
		case "6~":
			return KeyEvent{Kind: KeyPageDown}
		default:
			return KeyEvent{Kind: KeyUnknown}
		}
	case 'O':
		third, err := in.ReadByte()
		if err != nil {
			return KeyEvent{Kind: KeyUnknown}
		}
		switch third {
		case 'A':
			return KeyEvent{Kind: KeyUp}
		case 'B':
			return KeyEvent{Kind: KeyDown}
		case 'C':
			return KeyEvent{Kind: KeyRight}
		case 'D':
			return KeyEvent{Kind: KeyLeft}
		case 'H':
			return KeyEvent{Kind: KeyHome}
		case 'F':
			return KeyEvent{Kind: KeyEnd}
		default:
			return KeyEvent{Kind: KeyUnknown}
		}
	case ']':
		// Drain any stray OSC reply (terminated by BEL or ST) cleanly.
		for i := 0; i < 128; i++ {
			next, err := in.ReadByte()
			if err != nil || next == 0x07 {
				break
			}
			if next == 0x1b {
				_, _ = in.ReadByte()
				break
			}
		}
		return KeyEvent{Kind: KeyUnknown}
	default:
		return KeyEvent{Kind: KeyUnknown}
	}
}

// StartKeyStream enters raw mode on os.Stdin and emits decoded KeyEvents until
// closeFn is invoked or stdin returns an error. It returns ErrNotInteractive
// when raw mode is unsupported or stdin is not a terminal.
func StartKeyStream() (<-chan KeyEvent, func(), error) {
	restore, err := Raw()
	if err != nil {
		return nil, func() {}, err
	}
	events := make(chan KeyEvent, 16)
	stop := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(events)
		reader := ttyByteReader{file: os.Stdin}
		for {
			ev, readErr := ReadKeyEvent(reader)
			if readErr != nil {
				return
			}
			select {
			case events <- ev:
			case <-stop:
				return
			}
		}
	}()
	return events, func() {
		once.Do(func() {
			close(stop)
			restore()
		})
	}, nil
}
