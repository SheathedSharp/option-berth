package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
)

// ErrBack means the person asked to return to the previous step in a guided
// multi-step TUI page (Esc, ←, h or Backspace on a list, or Esc on a field).
var ErrBack = errors.New("terminal: back")

// Field is one compact key-value fact shown in a Page's live summary block.
type Field struct {
	Label string
	Value string
}

// NoticeKind sets the glyph and colour of an inline Page notice banner.
type NoticeKind int

const (
	NoticeInfo NoticeKind = iota
	NoticeOK
	NoticeWarn
	NoticeErr
)

// Notice is an inline status or error callout rendered inside a TUI card so
// validation or probe failures can be read and retried without dropping out of
// the screen.
type Notice struct {
	Kind   NoticeKind
	Title  string
	Detail string
}

// Page describes one screen in a framed terminal flow. Rendering is a pure
// function of Page + body lines + terminal width + palette, so every state can
// be tested deterministically without a real tty.
type Page struct {
	Title      string
	Subtitle   string
	Steps      []string
	ActiveStep int
	Summary    []Field
	Prompt     string
	Help       string
	Notice     *Notice
	Hint       string
	AllowBack  bool
}

const (
	defaultCardWidth = 74
	maxCardWidth     = 78
	minBoxWidth      = 42
)

// Session owns one in-place framed TUI surface on w (normally os.Stderr).
// Redraws move back over the previous frame and clear leftover trailing rows
// when a step shrinks, leaving scrollback tidy and flicker-free.
type Session struct {
	w            io.Writer
	pal          display.Palette
	widthFn      func() int
	prevLines    int
	raw          bool // true when driving a real terminal via os.Stdin
	spinInterval time.Duration
}

// NewSession starts an in-place TUI session on w using w's own colour
// capability (so capturing stdout does not strip colour from an interactive
// stderr tty).
func NewSession(w io.Writer) *Session {
	return &Session{
		w:            w,
		pal:          display.PaletteForWriter(w),
		widthFn:      terminalWidth,
		raw:          true,
		spinInterval: 90 * time.Millisecond,
	}
}

var spinFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// Spin runs work in a background goroutine while animating a braille spinner
// and elapsed timer inside page in place. Only the caller goroutine writes to
// the session, and work is strictly awaited before Spin returns.
func (s *Session) Spin(ctx context.Context, page Page, label string, work func(context.Context)) {
	page.Hint = ""
	if strings.TrimSpace(label) == "" {
		label = "Working"
	}
	interval := s.spinInterval
	if interval <= 0 {
		interval = 90 * time.Millisecond
	}
	start := time.Now()
	drawFrame := func(idx int) {
		elapsed := time.Since(start)
		frame := spinFrames[idx%len(spinFrames)]
		line := fmt.Sprintf("%s %s  %s",
			s.pal.Accent(frame),
			label,
			s.pal.Dim(fmt.Sprintf("%.1fs", elapsed.Seconds())),
		)
		s.Draw(page, []string{line})
	}
	drawFrame(0)

	done := make(chan struct{})
	go func() {
		defer close(done)
		work(ctx)
	}()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	frameIdx := 1
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			drawFrame(frameIdx)
			frameIdx++
		}
	}
}

func (s *Session) currentWidth() int {
	if s.widthFn == nil {
		return 0
	}
	return s.widthFn()
}

// Draw paints page + body in place over the previous frame.
func (s *Session) Draw(page Page, body []string) {
	lines := renderPageLines(page, body, s.currentWidth(), s.pal)
	s.paint(lines)
}

// Status paints a non-interactive status card in place (for example while
// running a live connectivity probe).
func (s *Session) Status(page Page, statusLine string) {
	page.Hint = ""
	var body []string
	if strings.TrimSpace(statusLine) != "" {
		body = []string{statusLine}
	}
	s.Draw(page, body)
}

// Finish replaces the interactive screen with a final compact card (no key
// hints) and resets the session cursor tracking so subsequent output flows
// cleanly below it.
func (s *Session) Finish(page Page, body []string) {
	page.Hint = ""
	s.Draw(page, body)
	s.prevLines = 0
}

// Clear erases the active TUI card cleanly (for example when the user cancels).
func (s *Session) Clear() {
	if s.prevLines <= 0 {
		return
	}
	fmt.Fprintf(s.w, "\033[%dA", s.prevLines)
	for i := 0; i < s.prevLines; i++ {
		fmt.Fprint(s.w, "\r\033[K\n")
	}
	fmt.Fprintf(s.w, "\033[%dA", s.prevLines)
	s.prevLines = 0
}

func (s *Session) paint(lines []string) {
	if s.prevLines > 0 {
		fmt.Fprintf(s.w, "\033[%dA", s.prevLines)
	}
	for _, line := range lines {
		fmt.Fprint(s.w, "\r\033[K", line, "\n")
	}
	if extra := s.prevLines - len(lines); extra > 0 {
		for i := 0; i < extra; i++ {
			fmt.Fprint(s.w, "\r\033[K\n")
		}
		fmt.Fprintf(s.w, "\033[%dA", extra)
	}
	s.prevLines = len(lines)
}

// Select renders a framed single-choice menu inside the session and returns the
// selected index, ErrBack (when page.AllowBack is true), or ErrCancelled.
func (s *Session) Select(page Page, choices []Choice, initial int) (int, error) {
	if len(choices) == 0 {
		return 0, errors.New("terminal: a selection needs at least one choice")
	}
	if !Interactive() {
		return 0, ErrNotInteractive
	}
	restore, err := makeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return 0, err
	}
	defer restore()
	return s.selectFrom(ttyByteReader{os.Stdin}, page, choices, initial)
}

func (s *Session) selectFrom(in io.ByteReader, page Page, choices []Choice, initial int) (int, error) {
	if len(choices) == 0 {
		return 0, errors.New("terminal: a selection needs at least one choice")
	}
	if page.Hint == "" {
		if page.AllowBack {
			page.Hint = "↑/↓ move · enter select · esc/← back · q cancel"
		} else {
			page.Hint = "↑/↓ move · enter select · q cancel"
		}
	}
	cursor := clampCursor(initial, len(choices))
	for {
		inner := pageInnerWidth(s.currentWidth())
		body := renderChoiceBody(choices, cursor, inner, s.pal)
		s.Draw(page, body)

		pressed, err := readKey(in)
		if err != nil {
			return 0, ErrCancelled
		}
		switch pressed {
		case keyCancel:
			return 0, ErrCancelled
		case keyEscape:
			if page.AllowBack {
				return 0, ErrBack
			}
			return 0, ErrCancelled
		case keyBack, keyLeft:
			if page.AllowBack {
				return 0, ErrBack
			}
		case keyEnter:
			return cursor, nil
		case keyUp:
			cursor = (cursor - 1 + len(choices)) % len(choices)
		case keyDown:
			cursor = (cursor + 1) % len(choices)
		}
	}
}

// MultiSelect renders a framed checkbox list inside the session and returns a
// boolean slice aligned with choices, ErrBack (when page.AllowBack is true), or
// ErrCancelled.
func (s *Session) MultiSelect(page Page, choices []Choice, initialSelected []bool) ([]bool, error) {
	if len(choices) == 0 {
		return nil, errors.New("terminal: a multi-selection needs at least one choice")
	}
	if !Interactive() {
		return nil, ErrNotInteractive
	}
	restore, err := makeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return nil, err
	}
	defer restore()
	return s.multiSelectFrom(ttyByteReader{os.Stdin}, page, choices, initialSelected)
}

func (s *Session) multiSelectFrom(in io.ByteReader, page Page, choices []Choice, initialSelected []bool) ([]bool, error) {
	if len(choices) == 0 {
		return nil, errors.New("terminal: a multi-selection needs at least one choice")
	}
	if page.Hint == "" {
		if page.AllowBack {
			page.Hint = "↑/↓ move · space toggle · a all · enter confirm · esc/← back · q cancel"
		} else {
			page.Hint = "↑/↓ move · space toggle · a all · enter confirm · q cancel"
		}
	}
	selected := make([]bool, len(choices))
	for i := range selected {
		if i < len(initialSelected) {
			selected[i] = initialSelected[i]
		}
	}
	cursor := 0
	for i, on := range selected {
		if on {
			cursor = i
			break
		}
	}
	for {
		inner := pageInnerWidth(s.currentWidth())
		body := renderMultiChoiceBody(choices, selected, cursor, inner, s.pal)
		s.Draw(page, body)

		pressed, err := readKey(in)
		if err != nil {
			return nil, ErrCancelled
		}
		switch pressed {
		case keyCancel:
			return nil, ErrCancelled
		case keyEscape:
			if page.AllowBack {
				return nil, ErrBack
			}
			return nil, ErrCancelled
		case keyBack, keyLeft:
			if page.AllowBack {
				return nil, ErrBack
			}
		case keySpace:
			selected[cursor] = !selected[cursor]
		case keyToggleAll:
			allOn := true
			for _, on := range selected {
				if !on {
					allOn = false
					break
				}
			}
			for i := range selected {
				selected[i] = !allOn
			}
		case keyEnter:
			out := make([]bool, len(selected))
			copy(out, selected)
			return out, nil
		case keyUp:
			cursor = (cursor - 1 + len(choices)) % len(choices)
		case keyDown:
			cursor = (cursor + 1) % len(choices)
		}
	}
}

// Input renders a framed inline text field inside the session. Submitting an
// empty value returns initial so a prefilled default can be accepted with Enter.
func (s *Session) Input(page Page, label, initial string) (string, error) {
	if !Interactive() {
		return "", ErrNotInteractive
	}
	restore, err := makeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return "", err
	}
	defer restore()
	return s.inputFrom(ttyByteReader{os.Stdin}, page, label, initial, false)
}

// Secret renders a framed masked input field inside the session. Typed bytes
// are never echoed — only mask bullets and a character count are drawn.
func (s *Session) Secret(page Page, label string, hasStored bool) (string, error) {
	if !Interactive() {
		return "", ErrNotInteractive
	}
	restore, err := makeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return "", err
	}
	defer restore()
	placeholder := ""
	if hasStored {
		placeholder = "enter keeps stored key"
	}
	return s.inputFrom(ttyByteReader{os.Stdin}, page, label, placeholder, true)
}

func (s *Session) inputFrom(in io.ByteReader, page Page, label, placeholder string, secret bool) (string, error) {
	if page.Hint == "" {
		switch {
		case !secret && page.AllowBack:
			page.Hint = "←/→ move · enter submit · esc back · ctrl-u clear · ctrl-c cancel"
		case !secret:
			page.Hint = "←/→ move · enter submit · ctrl-u clear · ctrl-c cancel"
		case page.AllowBack:
			page.Hint = "enter submit · esc back · ctrl-u clear · ctrl-c cancel"
		default:
			page.Hint = "enter submit · ctrl-u clear · ctrl-c cancel"
		}
	}
	var buf []rune
	pos := 0
	var utf8Buf []byte
	for {
		inner := pageInnerWidth(s.currentWidth())
		body := renderInputBody(label, buf, pos, placeholder, secret, inner, s.pal)
		s.Draw(page, body)

		b, err := in.ReadByte()
		if err != nil {
			if len(buf) == 0 {
				return "", ErrCancelled
			}
			return strings.TrimSpace(string(buf)), nil
		}
		switch b {
		case 0x03: // Ctrl-C
			return "", ErrCancelled
		case '\r', '\n':
			value := strings.TrimSpace(string(buf))
			if value == "" && !secret {
				return placeholder, nil
			}
			return value, nil
		case 0x01: // Ctrl-A (Home)
			utf8Buf = utf8Buf[:0]
			pos = 0
		case 0x05: // Ctrl-E (End)
			utf8Buf = utf8Buf[:0]
			pos = len(buf)
		case 0x0b: // Ctrl-K (kill to end)
			utf8Buf = utf8Buf[:0]
			if pos < len(buf) {
				buf = buf[:pos]
			}
		case 0x17: // Ctrl-W (delete previous word)
			utf8Buf = utf8Buf[:0]
			if pos > 0 {
				start := pos
				for start > 0 && unicode.IsSpace(buf[start-1]) {
					start--
				}
				for start > 0 && !unicode.IsSpace(buf[start-1]) {
					start--
				}
				buf = append(buf[:start], buf[pos:]...)
				pos = start
			}
		case 0x7f, 0x08: // Backspace
			utf8Buf = utf8Buf[:0]
			if pos > 0 {
				buf = append(buf[:pos-1], buf[pos:]...)
				pos--
			}
		case 0x15: // Ctrl-U
			utf8Buf = utf8Buf[:0]
			buf = buf[:0]
			pos = 0
		case 0x1b: // Escape or CSI/SS3 sequence
			utf8Buf = utf8Buf[:0]
			switch readEscapeAction(in) {
			case escLone:
				if page.AllowBack {
					return "", ErrBack
				}
				return "", ErrCancelled
			case escLeft:
				if pos > 0 {
					pos--
				}
			case escRight:
				if pos < len(buf) {
					pos++
				}
			case escHome:
				pos = 0
			case escEnd:
				pos = len(buf)
			case escDelete:
				if pos < len(buf) {
					buf = append(buf[:pos], buf[pos+1:]...)
				}
			}
		default:
			if b < 0x20 {
				continue
			}
			utf8Buf = append(utf8Buf, b)
			if utf8.FullRune(utf8Buf) {
				r, _ := utf8.DecodeRune(utf8Buf)
				utf8Buf = utf8Buf[:0]
				if r != utf8.RuneError {
					buf = append(buf, 0)
					copy(buf[pos+1:], buf[pos:])
					buf[pos] = r
					pos++
				}
			} else if len(utf8Buf) >= utf8.UTFMax {
				utf8Buf = utf8Buf[:0]
			}
		}
	}
}

type escAction int

const (
	escIgnore escAction = iota
	escLone
	escLeft
	escRight
	escHome
	escEnd
	escDelete
)

// readEscapeAction distinguishes a standalone Escape keypress from ANSI
// editing/navigation sequences (arrows, Home/End, Delete) and drains unknown
// CSI/SS3 bytes so they never leak into a text or secret buffer.
func readEscapeAction(in io.ByteReader) escAction {
	if p, ok := in.(escPeeker); ok && !p.HasPending(25) {
		return escLone
	}
	second, err := in.ReadByte()
	if err != nil {
		return escLone
	}
	switch second {
	case '[':
		var seq []byte
		for i := 0; i < 16; i++ {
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
		case "D":
			return escLeft
		case "C":
			return escRight
		case "H", "1~", "7~":
			return escHome
		case "F", "4~", "8~":
			return escEnd
		case "3~":
			return escDelete
		default:
			return escIgnore
		}
	case 'O':
		third, err := in.ReadByte()
		if err != nil {
			return escIgnore
		}
		switch third {
		case 'D':
			return escLeft
		case 'C':
			return escRight
		case 'H':
			return escHome
		case 'F':
			return escEnd
		default:
			return escIgnore
		}
	default:
		return escLone
	}
}

func resolveCardWidth(termWidth int) int {
	if termWidth <= 0 {
		return defaultCardWidth
	}
	// Leave one trailing cell empty to avoid terminal pending-wrap double lines.
	w := termWidth - 1
	if w > maxCardWidth {
		w = maxCardWidth
	}
	if w < 1 {
		w = 1
	}
	return w
}

func pageInnerWidth(termWidth int) int {
	cardWidth := resolveCardWidth(termWidth)
	if cardWidth < minBoxWidth {
		return cardWidth
	}
	return cardWidth - 4
}

// renderPageLines builds the full TUI card as terminal-width-exact lines.
func renderPageLines(page Page, body []string, termWidth int, pal display.Palette) []string {
	cardWidth := resolveCardWidth(termWidth)
	if cardWidth < minBoxWidth {
		return renderNarrowPage(page, body, cardWidth, pal)
	}
	inner := cardWidth - 4
	border := func(s string) string { return pal.Dim(s) }
	boxRow := func(content string) string {
		clipped := clipStyled(content, inner)
		padded := display.PadDisplay(clipped, inner)
		return border("│") + " " + padded + " " + border("│")
	}
	divider := border("├" + strings.Repeat("─", cardWidth-2) + "┤")

	lines := make([]string, 0, len(body)+12)
	lines = append(lines, renderTopBorder(page.Title, page.Subtitle, cardWidth, pal))

	if len(page.Steps) > 0 {
		lines = append(lines, boxRow(renderStepBar(page.Steps, page.ActiveStep, inner, pal)))
		lines = append(lines, divider)
	}

	if len(page.Summary) > 0 {
		for _, row := range renderSummaryRows(page.Summary, inner, pal) {
			lines = append(lines, boxRow(row))
		}
		lines = append(lines, divider)
	}

	if page.Notice != nil {
		for _, row := range renderNoticeRows(*page.Notice, inner, pal) {
			lines = append(lines, boxRow(row))
		}
		if strings.TrimSpace(page.Prompt) != "" || strings.TrimSpace(page.Help) != "" || len(body) > 0 {
			lines = append(lines, boxRow(""))
		}
	}

	if strings.TrimSpace(page.Prompt) != "" {
		lines = append(lines, boxRow(pal.Bold(clipText(page.Prompt, inner))))
	}
	if strings.TrimSpace(page.Help) != "" {
		for _, wrapped := range wrapPlain(page.Help, inner) {
			lines = append(lines, boxRow(pal.Dim(wrapped)))
		}
	}
	if (strings.TrimSpace(page.Prompt) != "" || strings.TrimSpace(page.Help) != "") && len(body) > 0 {
		lines = append(lines, boxRow(""))
	}
	for _, row := range body {
		lines = append(lines, boxRow(row))
	}

	lines = append(lines, renderBottomBorder(page.Hint, cardWidth, pal))
	return lines
}

func renderNarrowPage(page Page, body []string, width int, pal display.Palette) []string {
	lines := make([]string, 0, len(body)+8)
	title := strings.TrimSpace(page.Title)
	if title != "" {
		lines = append(lines, clipStyled(pal.GlyphAccent()+" "+pal.Bold(title), width))
	}
	if len(page.Steps) > 0 {
		lines = append(lines, clipStyled(renderStepBar(page.Steps, page.ActiveStep, width, pal), width))
	}
	lines = append(lines, pal.Dim(strings.Repeat("─", width)))
	for _, row := range renderSummaryRows(page.Summary, width, pal) {
		lines = append(lines, clipStyled(row, width))
	}
	if page.Notice != nil {
		for _, row := range renderNoticeRows(*page.Notice, width, pal) {
			lines = append(lines, clipStyled(row, width))
		}
	}
	if strings.TrimSpace(page.Prompt) != "" {
		lines = append(lines, clipStyled(pal.Bold(page.Prompt), width))
	}
	if strings.TrimSpace(page.Help) != "" {
		for _, wrapped := range wrapPlain(page.Help, width) {
			lines = append(lines, clipStyled(pal.Dim(wrapped), width))
		}
	}
	for _, row := range body {
		lines = append(lines, clipStyled(row, width))
	}
	if strings.TrimSpace(page.Hint) != "" {
		lines = append(lines, clipStyled(pal.Dim(page.Hint), width))
	}
	return lines
}

func renderTopBorder(title, subtitle string, cardWidth int, pal display.Palette) string {
	border := func(s string) string { return pal.Dim(s) }
	title = strings.TrimSpace(title)
	subtitle = strings.TrimSpace(subtitle)

	left := ""
	if title != "" {
		left = " " + pal.GlyphAccent() + " " + pal.Bold(title) + " "
	}
	right := ""
	if subtitle != "" {
		right = " " + pal.Dim(subtitle) + " "
	}

	// Minimum corners: "╭─" (2) and "─╮" (2).
	avail := cardWidth - 4
	if display.DisplayWidth(left)+display.DisplayWidth(right) > avail {
		right = ""
	}
	if display.DisplayWidth(left) > avail {
		clippedTitle := clipText(title, avail-4)
		left = " " + pal.GlyphAccent() + " " + pal.Bold(clippedTitle) + " "
	}
	fill := avail - display.DisplayWidth(left) - display.DisplayWidth(right)
	if fill < 0 {
		fill = 0
	}
	return border("╭─") + left + border(strings.Repeat("─", fill)) + right + border("─╮")
}

func renderBottomBorder(hint string, cardWidth int, pal display.Palette) string {
	border := func(s string) string { return pal.Dim(s) }
	hint = strings.TrimSpace(hint)
	if hint == "" {
		return border("╰" + strings.Repeat("─", cardWidth-2) + "╯")
	}
	maxHint := cardWidth - 6 // "╰─ " + hint + " ─╯"
	if maxHint < 4 {
		return border("╰" + strings.Repeat("─", cardWidth-2) + "╯")
	}
	clipped := clipText(hint, maxHint)
	text := " " + pal.Dim(clipped) + " "
	fill := cardWidth - 4 - display.DisplayWidth(text)
	if fill < 0 {
		fill = 0
	}
	return border("╰─") + text + border(strings.Repeat("─", fill)) + border("─╯")
}

func renderStepBar(steps []string, active, inner int, pal display.Palette) string {
	if len(steps) == 0 {
		return ""
	}
	parts := make([]string, len(steps))
	for i, name := range steps {
		switch {
		case i < active:
			parts[i] = pal.GlyphOK() + " " + pal.Dim(name)
		case i == active:
			parts[i] = pal.GlyphActive() + " " + pal.Bold(name)
		default:
			parts[i] = pal.GlyphIdle() + " " + pal.Dim(name)
		}
	}
	full := strings.Join(parts, pal.Dim(" ─ "))
	if display.DisplayWidth(full) <= inner {
		return full
	}
	idx := active
	if idx < 0 {
		idx = 0
	}
	if idx >= len(steps) {
		idx = len(steps) - 1
	}
	compact := fmt.Sprintf("%s %s  %s",
		pal.GlyphActive(),
		pal.Bold(steps[idx]),
		pal.Dim(fmt.Sprintf("step %d/%d", idx+1, len(steps))),
	)
	return clipStyled(compact, inner)
}

func renderSummaryRows(fields []Field, inner int, pal display.Palette) []string {
	if len(fields) == 0 {
		return nil
	}
	labelWidth := 0
	for _, f := range fields {
		if w := display.DisplayWidth(f.Label); w > labelWidth {
			labelWidth = w
		}
	}
	if labelWidth > 14 {
		labelWidth = 14
	}
	rows := make([]string, 0, len(fields))
	for _, f := range fields {
		lbl := display.PadDisplay(clipText(f.Label, labelWidth), labelWidth)
		valBudget := inner - labelWidth - 2
		val := clipText(f.Value, valBudget)
		rows = append(rows, pal.Dim(lbl)+"  "+val)
	}
	return rows
}

func renderNoticeRows(n Notice, inner int, pal display.Palette) []string {
	var glyph, title string
	switch n.Kind {
	case NoticeOK:
		glyph = pal.GlyphOK()
		title = pal.Green(n.Title)
	case NoticeWarn:
		glyph = pal.GlyphWarn()
		title = pal.Yellow(n.Title)
	case NoticeErr:
		glyph = pal.GlyphErr()
		title = pal.Red(n.Title)
	default:
		glyph = pal.GlyphInfo()
		title = pal.Cyan(n.Title)
	}
	rows := []string{glyph + " " + clipStyled(title, inner-2)}
	if strings.TrimSpace(n.Detail) != "" {
		for _, line := range wrapPlain(n.Detail, inner-2) {
			rows = append(rows, "  "+pal.Dim(line))
		}
	}
	return rows
}

func renderChoiceBody(choices []Choice, cursor, inner int, pal display.Palette) []string {
	labelCol := 0
	for _, choice := range choices {
		if w := display.DisplayWidth(choice.Label); w > labelCol {
			labelCol = w
		}
	}
	maxLabel := inner - 4 // "❯ " + label + "  "
	if maxLabel < 8 {
		maxLabel = 8
	}
	if labelCol > maxLabel {
		labelCol = maxLabel
	}
	rows := make([]string, 0, len(choices))
	for i, choice := range choices {
		marker := "  "
		label := clipText(choice.Label, labelCol)
		detail := choice.Detail
		detailRoom := inner - 2 - labelCol - 2
		if detailRoom > 0 {
			detail = clipText(detail, detailRoom)
		} else {
			detail = ""
		}
		if i == cursor {
			marker = pal.Accent("❯") + " "
			label = pal.Bold(label)
		}
		row := marker + display.PadDisplay(label, labelCol)
		if detail != "" {
			row += "  " + pal.Dim(detail)
		}
		rows = append(rows, strings.TrimRight(row, " "))
	}
	return rows
}

func renderMultiChoiceBody(choices []Choice, selected []bool, cursor, inner int, pal display.Palette) []string {
	labelCol := 0
	for _, choice := range choices {
		if w := display.DisplayWidth(choice.Label); w > labelCol {
			labelCol = w
		}
	}
	// Prefix is "❯ [✓] " = 6 display cells.
	maxLabel := inner - 8
	if maxLabel < 8 {
		maxLabel = 8
	}
	if labelCol > maxLabel {
		labelCol = maxLabel
	}
	rows := make([]string, 0, len(choices))
	for i, choice := range choices {
		marker := "  "
		box := pal.Dim("[ ]")
		if i < len(selected) && selected[i] {
			box = pal.Green("[✓]")
		}
		label := clipText(choice.Label, labelCol)
		detail := choice.Detail
		detailRoom := inner - 6 - labelCol - 2
		if detailRoom > 0 {
			detail = clipText(detail, detailRoom)
		} else {
			detail = ""
		}
		if i == cursor {
			marker = pal.Accent("❯") + " "
			label = pal.Bold(label)
		}
		row := marker + box + " " + display.PadDisplay(label, labelCol)
		if detail != "" {
			row += "  " + pal.Dim(detail)
		}
		rows = append(rows, strings.TrimRight(row, " "))
	}
	return rows
}

func renderInputBody(label string, buf []rune, pos int, placeholder string, secret bool, inner int, pal display.Palette) []string {
	prefix := pal.Accent("▸") + " " + pal.Bold(label) + pal.Dim(": ")
	prefixW := display.DisplayWidth(prefix)
	avail := inner - prefixW
	if avail < 6 {
		avail = 6
	}
	var value string
	switch {
	case secret:
		if len(buf) == 0 {
			if placeholder != "" {
				value = pal.Dim("[" + clipText(placeholder, avail-2) + "]")
			} else {
				value = pal.Dim("(input hidden)")
			}
		} else {
			count := fmt.Sprintf(" (%d)", len(buf))
			dotBudget := avail - len(count)
			if dotBudget < 3 {
				value = pal.Dim(strings.TrimSpace(count))
			} else if len(buf) <= dotBudget {
				value = strings.Repeat("•", len(buf)) + pal.Dim(count)
			} else {
				value = "…" + strings.Repeat("•", dotBudget-1) + pal.Dim(count)
			}
		}
	default:
		if len(buf) == 0 {
			if placeholder != "" {
				value = pal.Dim("[" + clipText(placeholder, avail-2) + "]")
			} else {
				value = pal.Accent("▏")
			}
		} else {
			value = renderEditableViewport(buf, pos, avail, pal)
		}
	}
	return []string{prefix + value}
}

// renderEditableViewport renders buf with an inline cursor at rune index pos,
// scrolling horizontally when the text exceeds width cells.
func renderEditableViewport(buf []rune, pos, width int, pal display.Palette) string {
	if pos < 0 {
		pos = 0
	}
	if pos > len(buf) {
		pos = len(buf)
	}
	textBudget := width - 1 // reserve 1 cell for cursor bar "▏"
	if textBudget < 2 {
		return pal.Accent("▏")
	}
	if display.DisplayWidth(string(buf)) <= textBudget {
		return string(buf[:pos]) + pal.Accent("▏") + string(buf[pos:])
	}
	// Expand a window around pos so the cursor stays visible with room on both sides.
	start, end := pos, pos
	used := 0
	leftBudget := textBudget - 2 // reserve up to 2 cells for potential leading/trailing "…"
	if leftBudget < 1 {
		leftBudget = 1
	}
	// Fill up to ~2/3 before cursor, then after cursor, then remaining before cursor.
	prefBefore := (leftBudget * 2) / 3
	for start > 0 {
		cw := display.DisplayWidth(string(buf[start-1]))
		if used+cw > prefBefore {
			break
		}
		used += cw
		start--
	}
	for end < len(buf) {
		cw := display.DisplayWidth(string(buf[end]))
		if used+cw > leftBudget {
			break
		}
		used += cw
		end++
	}
	for start > 0 {
		cw := display.DisplayWidth(string(buf[start-1]))
		if used+cw > leftBudget {
			break
		}
		used += cw
		start--
	}
	var out strings.Builder
	if start > 0 {
		out.WriteString("…")
	}
	out.WriteString(string(buf[start:pos]))
	out.WriteString(pal.Accent("▏"))
	out.WriteString(string(buf[pos:end]))
	if end < len(buf) {
		out.WriteString("…")
	}
	return out.String()
}

func clipStyled(s string, width int) string {
	if width <= 0 || display.DisplayWidth(s) <= width {
		return s
	}
	return clipText(display.StripANSI(s), width)
}

func wrapPlain(text string, width int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if width <= 4 {
		return []string{clipText(text, width)}
	}
	var lines []string
	for _, para := range strings.Split(text, "\n") {
		words := strings.Fields(para)
		if len(words) == 0 {
			continue
		}
		cur := ""
		for _, w := range words {
			if display.DisplayWidth(w) > width {
				if cur != "" {
					lines = append(lines, cur)
					cur = ""
				}
				lines = append(lines, clipText(w, width))
				continue
			}
			if cur == "" {
				cur = w
			} else if display.DisplayWidth(cur)+1+display.DisplayWidth(w) <= width {
				cur += " " + w
			} else {
				lines = append(lines, cur)
				cur = w
			}
		}
		if cur != "" {
			lines = append(lines, cur)
		}
	}
	return lines
}
