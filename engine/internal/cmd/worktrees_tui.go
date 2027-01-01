package cmd

// Interactive read-only TUI explorer for `oberth worktrees`.
//
// Everything on screen comes from the same `execWorktrees` / `execInspect`
// single-source-of-truth reads (always with Mark: false so inspecting a
// worktree never moves an agent's status anchor). It never autostarts a
// runtime service, never mutates the ledger, and never stops a process.

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
)

const (
	worktreesTUIRefreshInterval = 2 * time.Second
	worktreesTUIDetailTimeout   = 2 * time.Second
	worktreesTUIMaxCardWidth    = 136
	worktreesTUIMinBoxWidth     = 58
)

type worktreesTab int

const (
	worktreesTabActive worktreesTab = iota
	worktreesTabAll
	worktreesTabGone
)

type worktreesMode int

const (
	worktreesModeList worktreesMode = iota
	worktreesModeFilter
	worktreesModeDetail
)

type worktreeDetailSnapshot struct {
	StateInventoryError string
	Row                 worktreeIdentityRow
	Status              *statusDocument
	Notes               []attnengine.Note
	State               *statebranch.UnitRecord
	Err                 string
}

type worktreesSourceFunc func(context.Context) (worktreesDocument, error)
type worktreeDetailLoaderFunc func(context.Context, worktreeIdentityRow) worktreeDetailSnapshot

func worktreesTUIApplies(asJSON, noTUI bool) bool {
	if asJSON || noTUI {
		return false
	}
	return isTerminalStdout() && terminal.Interactive()
}

func initialWorktreesTab(goneOnly, includeAll bool) worktreesTab {
	switch {
	case goneOnly:
		return worktreesTabGone
	case includeAll:
		return worktreesTabAll
	default:
		return worktreesTabActive
	}
}

// runWorktreesInteractive is the production TUI entry point.
func runWorktreesInteractive(ctx context.Context, noRuntimeService, goneOnly, includeAll bool) error {
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	source := func(c context.Context) (worktreesDocument, error) {
		return execWorktrees(c, worktreesExecOpts{
			Gone:             false,
			NoRuntimeService: noRuntimeService,
		})
	}
	detailLoader := func(c context.Context, row worktreeIdentityRow) worktreeDetailSnapshot {
		return loadWorktreeDetailSnapshot(c, row, noRuntimeService)
	}
	return runWorktreesTUI(sigCtx, os.Stdout, source, detailLoader, worktreesTUIOptions{
		InitialTab:  initialWorktreesTab(goneOnly, includeAll),
		CurrentRoot: currentWorktreeRoot(),
		Palette:     display.PaletteForWriter(os.Stdout),
		Refresh:     worktreesTUIRefreshInterval,
	})
}

func loadWorktreeDetailSnapshot(ctx context.Context, row worktreeIdentityRow, noRuntimeService bool) worktreeDetailSnapshot {
	snap := worktreeDetailSnapshot{Row: row}
	loadCtx, cancel := context.WithTimeout(ctx, worktreesTUIDetailTimeout)
	defer cancel()

	// Load state branches for this identity if any exist.
	units, inventoryError := readWorktreeUnits()
	snap.StateInventoryError = inventoryError
	for i := range units {
		if units[i].WorktreeID == row.Identity {
			snap.State = &units[i]
			break
		}
	}

	// Load persisted Attention notes when present or still running.
	if row.Root != "" && (row.Exists || worktreeHasRunning(row)) {
		ns := attnengine.NoteStore{Home: paths.Dir()}
		if doc, err := ns.Load(row.Root); err == nil {
			snap.Notes = attnengine.ActiveNotes(doc)
		}
	}

	if !row.Exists || row.Root == "" {
		return snap
	}

	inspected, err := execInspect(loadCtx, inspectExecOpts{
		WorktreeDir:      row.Root,
		Mark:             false,
		NoRuntimeService: noRuntimeService,
		SkipWorld:        true,
	})
	if err != nil {
		snap.Err = err.Error()
		return snap
	}
	doc := inspected.Status
	snap.Status = &doc
	return snap
}

type worktreesTUIOptions struct {
	InitialTab  worktreesTab
	CurrentRoot string
	Palette     display.Palette
	Refresh     time.Duration
	SizeFn      func() (int, int)
	Now         func() time.Time
}

func runWorktreesTUI(
	ctx context.Context,
	out io.Writer,
	source worktreesSourceFunc,
	detailLoader worktreeDetailLoaderFunc,
	opts worktreesTUIOptions,
) error {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sizeFn := opts.SizeFn
	if sizeFn == nil {
		sizeFn = func() (int, int) {
			w, h := terminal.Size()
			if w <= 0 {
				w = 100
			}
			if h <= 0 {
				h = 28
			}
			return w, h
		}
	}
	refreshInterval := opts.Refresh
	if refreshInterval <= 0 {
		refreshInterval = worktreesTUIRefreshInterval
	}

	initialDoc, err := source(ctx)
	if err != nil {
		if watchStopped(ctx, err) {
			return nil
		}
		return err
	}

	model := newWorktreesTUIModel(initialDoc, opts.InitialTab, opts.CurrentRoot, opts.Palette, nowFn())

	if _, err := io.WriteString(out, watchEnterScreen); err != nil {
		return err
	}
	defer func() { _, _ = io.WriteString(out, watchLeaveScreen) }()

	keys, closeKeys, keyErr := terminal.StartKeyStream()
	if keyErr != nil {
		return keyErr
	}
	defer closeKeys()

	resizeCh := make(chan struct{}, 1)
	stopResize := terminal.NotifyResize(resizeCh)
	defer stopResize()

	draw := func() {
		w, h := sizeFn()
		lines := model.Render(w, h)
		_, _ = io.WriteString(out, formatAltScreenFrame(lines))
	}
	draw()

	refreshAll := func() {
		doc, refreshErr := source(ctx)
		if refreshErr != nil {
			if !watchStopped(ctx, refreshErr) {
				model.notice = "refresh failed: " + refreshErr.Error()
			}
			return
		}
		model.UpdateDoc(doc, nowFn())
		if model.mode == worktreesModeDetail && detailLoader != nil {
			if current, ok := model.findRowByID(model.detail.Row.Identity); ok {
				model.detail = detailLoader(ctx, current)
			}
		}
	}

	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-resizeCh:
			draw()
		case <-ticker.C:
			refreshAll()
			draw()
		case ev, ok := <-keys:
			if !ok {
				return nil
			}
			w, h := sizeFn()
			action := model.HandleKey(ev, h)
			switch action {
			case worktreesActionQuit:
				return nil
			case worktreesActionRefresh:
				refreshAll()
			case worktreesActionOpenDetail:
				if row, ok := model.SelectedRow(); ok {
					if detailLoader != nil {
						model.detail = detailLoader(ctx, row)
					} else {
						model.detail = worktreeDetailSnapshot{Row: row}
					}
					model.detailScroll = 0
					model.mode = worktreesModeDetail
				}
			}
			_ = w
			draw()
		}
	}
}

// formatAltScreenFrame writes lines from home (1,1), clearing each line tail
// and trailing rows below without a full-screen erase flash.
func formatAltScreenFrame(lines []string) string {
	var b strings.Builder
	b.WriteString("\033[H")
	for i, line := range lines {
		b.WriteString(line)
		b.WriteString("\033[K")
		if i+1 < len(lines) {
			b.WriteByte('\n')
		}
	}
	b.WriteString("\033[J")
	return b.String()
}

type worktreesAction int

const (
	worktreesActionNone worktreesAction = iota
	worktreesActionQuit
	worktreesActionRefresh
	worktreesActionOpenDetail
)

// worktreesTUIModel holds all state for the interactive explorer so every
// transition and rendered frame can be tested deterministically without a TTY.
type worktreesTUIModel struct {
	allRows          []worktreeIdentityRow
	runtimeReachable bool
	runtimeNote      string
	inventoryError   string
	currentRoot      string
	pal              display.Palette

	tab          worktreesTab
	mode         worktreesMode
	filterQuery  string
	cursor       int
	scrollOffset int
	selectedID   string

	detail       worktreeDetailSnapshot
	detailScroll int

	lastRefresh time.Time
	notice      string
}

func newWorktreesTUIModel(
	doc worktreesDocument,
	initialTab worktreesTab,
	currentRoot string,
	pal display.Palette,
	now time.Time,
) *worktreesTUIModel {
	m := &worktreesTUIModel{
		tab:         initialTab,
		currentRoot: currentRoot,
		pal:         pal,
	}
	m.UpdateDoc(doc, now)
	return m
}

// UpdateDoc replaces the snapshot while preserving the cursor on the same
// worktree identity whenever it remains in the active view.
func (m *worktreesTUIModel) UpdateDoc(doc worktreesDocument, now time.Time) {
	m.allRows = sortWorktreesForHuman(doc.Worktrees, m.currentRoot)
	m.runtimeReachable = doc.runtimeReachable
	m.runtimeNote = doc.runtimeNote
	m.inventoryError = doc.StateInventoryError
	m.lastRefresh = now
	m.notice = ""
	m.reconcileSelection()
}

func (m *worktreesTUIModel) findRowByID(id string) (worktreeIdentityRow, bool) {
	for _, r := range m.allRows {
		if r.Identity == id {
			return r, true
		}
	}
	return worktreeIdentityRow{}, false
}

func (m *worktreesTUIModel) tabCounts() (active, all, gone, idleGone int) {
	all = len(m.allRows)
	for _, r := range m.allRows {
		if worktreeIsActive(r, m.inventoryError) {
			active++
		} else {
			idleGone++
		}
		if !r.Exists {
			gone++
		}
	}
	return active, all, gone, idleGone
}

func (m *worktreesTUIModel) VisibleRows() []worktreeIdentityRow {
	q := strings.ToLower(strings.TrimSpace(m.filterQuery))
	out := make([]worktreeIdentityRow, 0, len(m.allRows))
	for _, r := range m.allRows {
		switch m.tab {
		case worktreesTabActive:
			if !worktreeIsActive(r, m.inventoryError) {
				continue
			}
		case worktreesTabGone:
			if r.Exists {
				continue
			}
		}
		if q != "" && !worktreeMatchesQuery(r, q) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func worktreeMatchesQuery(row worktreeIdentityRow, q string) bool {
	if strings.Contains(strings.ToLower(worktreeDisplayName(row)), q) ||
		strings.Contains(strings.ToLower(row.Group), q) ||
		strings.Contains(strings.ToLower(row.Branch), q) ||
		strings.Contains(strings.ToLower(row.Root), q) ||
		strings.Contains(strings.ToLower(row.Identity), q) ||
		strings.Contains(strings.ToLower(row.Health), q) ||
		strings.Contains(strings.ToLower(row.Status), q) {
		return true
	}
	for _, p := range row.Ports {
		ps := strconv.Itoa(p)
		if strings.Contains(ps, q) || strings.Contains(":"+ps, q) {
			return true
		}
	}
	return false
}

func (m *worktreesTUIModel) SelectedRow() (worktreeIdentityRow, bool) {
	rows := m.VisibleRows()
	if len(rows) == 0 || m.cursor < 0 || m.cursor >= len(rows) {
		return worktreeIdentityRow{}, false
	}
	return rows[m.cursor], true
}

func (m *worktreesTUIModel) reconcileSelection() {
	rows := m.VisibleRows()
	if len(rows) == 0 {
		m.cursor = 0
		m.scrollOffset = 0
		m.selectedID = ""
		return
	}
	if m.selectedID != "" {
		for i, r := range rows {
			if r.Identity == m.selectedID {
				m.cursor = i
				return
			}
		}
	}
	if m.cursor >= len(rows) {
		m.cursor = len(rows) - 1
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
	m.selectedID = rows[m.cursor].Identity
}

func (m *worktreesTUIModel) setCursor(pos, pageSize int) {
	rows := m.VisibleRows()
	if len(rows) == 0 {
		m.cursor = 0
		m.scrollOffset = 0
		m.selectedID = ""
		return
	}
	if pos < 0 {
		pos = 0
	}
	if pos >= len(rows) {
		pos = len(rows) - 1
	}
	m.cursor = pos
	m.selectedID = rows[pos].Identity
	m.ensureCursorVisible(pageSize, len(rows))
}

func (m *worktreesTUIModel) ensureCursorVisible(pageSize, total int) {
	if pageSize < 1 {
		pageSize = 1
	}
	if m.cursor < m.scrollOffset {
		m.scrollOffset = m.cursor
	}
	if m.cursor >= m.scrollOffset+pageSize {
		m.scrollOffset = m.cursor - pageSize + 1
	}
	maxOff := total - pageSize
	if maxOff < 0 {
		maxOff = 0
	}
	if m.scrollOffset > maxOff {
		m.scrollOffset = maxOff
	}
	if m.scrollOffset < 0 {
		m.scrollOffset = 0
	}
}

func (m *worktreesTUIModel) setTab(tab worktreesTab) {
	if m.tab == tab {
		return
	}
	m.tab = tab
	m.cursor = 0
	m.scrollOffset = 0
	m.selectedID = ""
	m.reconcileSelection()
}

func (m *worktreesTUIModel) listPageSize(height int) int {
	if height <= 0 {
		height = 28
	}
	_, _, _, idleGone := m.tabCounts()
	// Fixed chrome: top border(1) + tab(1) + div(1) + header(2) + div(1) + inspector + bottom(1)
	inspector := inspectorLinesForHeight(height)
	chrome := 7 + inspector
	if m.tab == worktreesTabActive && m.filterQuery == "" && idleGone > 0 {
		chrome++ // hidden gone footer line
	}
	slots := height - chrome
	if slots < 1 {
		slots = 1
	}
	return slots
}

func inspectorLinesForHeight(height int) int {
	switch {
	case height >= 16:
		return 4
	case height >= 12:
		return 2
	default:
		return 0
	}
}

// HandleKey processes one decoded keypress and returns any high-level side
// effect the caller should run (quit, refresh, load detail).
func (m *worktreesTUIModel) HandleKey(ev terminal.KeyEvent, height int) worktreesAction {
	if ev.Kind == terminal.KeyCtrlC {
		return worktreesActionQuit
	}
	switch m.mode {
	case worktreesModeFilter:
		return m.handleFilterKey(ev)
	case worktreesModeDetail:
		return m.handleDetailKey(ev, height)
	default:
		return m.handleListKey(ev, height)
	}
}

func (m *worktreesTUIModel) handleFilterKey(ev terminal.KeyEvent) worktreesAction {
	switch ev.Kind {
	case terminal.KeyEscape:
		m.filterQuery = ""
		m.mode = worktreesModeList
		m.cursor = 0
		m.scrollOffset = 0
		m.selectedID = ""
		m.reconcileSelection()
	case terminal.KeyEnter:
		m.mode = worktreesModeList
		m.reconcileSelection()
	case terminal.KeyCtrlU:
		m.filterQuery = ""
		m.cursor = 0
		m.scrollOffset = 0
		m.reconcileSelection()
	case terminal.KeyBackspace:
		runes := []rune(m.filterQuery)
		if len(runes) > 0 {
			m.filterQuery = string(runes[:len(runes)-1])
		}
		m.cursor = 0
		m.scrollOffset = 0
		m.reconcileSelection()
	case terminal.KeyRune:
		m.filterQuery += string(ev.Rune)
		m.cursor = 0
		m.scrollOffset = 0
		m.reconcileSelection()
	}
	return worktreesActionNone
}

func (m *worktreesTUIModel) handleDetailKey(ev terminal.KeyEvent, height int) worktreesAction {
	step := max(height-10, 4)
	switch ev.Kind {
	case terminal.KeyEscape, terminal.KeyLeft, terminal.KeyBackspace:
		m.mode = worktreesModeList
		m.detailScroll = 0
	case terminal.KeyUp:
		if m.detailScroll > 0 {
			m.detailScroll--
		}
	case terminal.KeyDown:
		m.detailScroll++
	case terminal.KeyPageUp, terminal.KeyCtrlU:
		m.detailScroll = max(0, m.detailScroll-step)
	case terminal.KeyPageDown, terminal.KeyCtrlD:
		m.detailScroll += step
	case terminal.KeyHome:
		m.detailScroll = 0
	case terminal.KeyRune:
		switch ev.Rune {
		case 'q', 'Q':
			return worktreesActionQuit
		case 'b', 'h':
			m.mode = worktreesModeList
			m.detailScroll = 0
		case 'k':
			if m.detailScroll > 0 {
				m.detailScroll--
			}
		case 'j':
			m.detailScroll++
		case 'g':
			m.detailScroll = 0
		case 'r', 'R':
			return worktreesActionRefresh
		}
	}
	return worktreesActionNone
}

func (m *worktreesTUIModel) handleListKey(ev terminal.KeyEvent, height int) worktreesAction {
	pageSize := m.listPageSize(height)
	rows := m.VisibleRows()
	switch ev.Kind {
	case terminal.KeyEscape:
		if m.filterQuery != "" {
			m.filterQuery = ""
			m.cursor = 0
			m.scrollOffset = 0
			m.reconcileSelection()
			return worktreesActionNone
		}
		return worktreesActionQuit
	case terminal.KeyUp:
		m.setCursor(m.cursor-1, pageSize)
	case terminal.KeyDown:
		m.setCursor(m.cursor+1, pageSize)
	case terminal.KeyPageUp, terminal.KeyCtrlU:
		m.setCursor(m.cursor-pageSize, pageSize)
	case terminal.KeyPageDown, terminal.KeyCtrlD:
		m.setCursor(m.cursor+pageSize, pageSize)
	case terminal.KeyHome:
		m.setCursor(0, pageSize)
	case terminal.KeyEnd:
		m.setCursor(len(rows)-1, pageSize)
	case terminal.KeyTab:
		m.setTab((m.tab + 1) % 3)
	case terminal.KeyShiftTab:
		m.setTab((m.tab + 2) % 3)
	case terminal.KeyEnter, terminal.KeyRight:
		if len(rows) > 0 {
			return worktreesActionOpenDetail
		}
	case terminal.KeyRune:
		switch ev.Rune {
		case 'q', 'Q':
			return worktreesActionQuit
		case 'k':
			m.setCursor(m.cursor-1, pageSize)
		case 'j':
			m.setCursor(m.cursor+1, pageSize)
		case 'g':
			m.setCursor(0, pageSize)
		case 'G':
			m.setCursor(len(rows)-1, pageSize)
		case '1':
			m.setTab(worktreesTabActive)
		case '2':
			m.setTab(worktreesTabAll)
		case '3':
			m.setTab(worktreesTabGone)
		case '/':
			m.mode = worktreesModeFilter
		case 'r', 'R':
			return worktreesActionRefresh
		case 'i', 'l':
			if len(rows) > 0 {
				return worktreesActionOpenDetail
			}
		}
	}
	return worktreesActionNone
}

// ---------------------------------------------------------------------------
// Rendering (guaranteed <= width cells per line, <= height lines total)
// ---------------------------------------------------------------------------

func (m *worktreesTUIModel) Render(width, height int) []string {
	if width <= 0 {
		width = 100
	}
	if height <= 0 {
		height = 28
	}
	cardW := width - 1
	if cardW > worktreesTUIMaxCardWidth {
		cardW = worktreesTUIMaxCardWidth
	}
	if cardW < 24 {
		cardW = width
	}
	if m.mode == worktreesModeDetail {
		return m.renderDetailScreen(cardW, height)
	}
	return m.renderListScreen(cardW, height)
}

func (m *worktreesTUIModel) renderListScreen(cardW, height int) []string {
	pal := m.pal
	boxed := cardW >= worktreesTUIMinBoxWidth
	inner := cardW
	if boxed {
		inner = cardW - 4
	}

	activeCount, allCount, goneCount, idleGoneCount := m.tabCounts()
	rows := m.VisibleRows()
	m.reconcileSelection()

	inspectorCount := inspectorLinesForHeight(height)
	showHiddenNote := m.tab == worktreesTabActive && m.filterQuery == "" && idleGoneCount > 0 && len(rows) > 0

	// Fixed chrome lines.
	fixedLines := 5 // top + tab + div1 + header + rule
	if !boxed {
		fixedLines = 4 // top + tab + header + rule
	}
	if inspectorCount > 0 {
		fixedLines += inspectorCount
		if boxed {
			fixedLines++ // divider above inspector
		}
	}
	if boxed {
		fixedLines++ // bottom border
	} else {
		fixedLines++ // plain bottom key hint
	}
	if showHiddenNote {
		fixedLines++
	}

	maxListSlots := height - fixedLines
	if maxListSlots < 1 {
		maxListSlots = 1
	}

	// Keep the card compact when there are only a handful of rows, and expand
	// cleanly to fill the terminal when browsing large lists.
	desiredSlots := max(len(rows), 5)
	if len(rows) == 0 {
		desiredSlots = 4
	}
	listSlots := min(maxListSlots, desiredSlots)
	m.ensureCursorVisible(listSlots, len(rows))

	var bodyLines []string
	// 1. Tab / Filter bar
	tabLine := m.renderTabOrFilterBar(inner, activeCount, allCount, goneCount, len(rows), listSlots)

	// 2. Table header + rows
	// Prefix is "❯ " (2) + glyph (1) + " " (1) = 4 cells before WORKTREE column.
	tableAvail := inner - 4
	if tableAvail < 24 {
		tableAvail = 24
	}
	cols := computeWorktreesColumns(rows, m.currentRoot, tableAvail, true)

	headerRow := renderWorktreesHeaderRow("    ", cols, pal)
	ruleRow := "    " + pal.Dim(strings.Repeat("─", max(inner-4, 1)))

	if m.inventoryError != "" {
		ruleRow = pal.Yellow(clipWithEllipsis(m.inventoryError, inner))
	}
	listBody := make([]string, 0, listSlots+1)
	if len(rows) == 0 {
		listBody = append(listBody, m.renderEmptyListLines(inner, activeCount, goneCount)...)
		for len(listBody) < listSlots {
			listBody = append(listBody, "")
		}
		if len(listBody) > listSlots {
			listBody = listBody[:listSlots]
		}
	} else {
		end := min(m.scrollOffset+listSlots, len(rows))
		for i := m.scrollOffset; i < end; i++ {
			row := rows[i]
			selected := i == m.cursor
			cursorMark := "  "
			if selected {
				cursorMark = pal.Accent("❯") + " "
			}
			line := renderWorktreeTableRow(cursorMark, row, worktreeIsHere(row, m.currentRoot), selected, cols, pal)
			listBody = append(listBody, line)
		}
		for len(listBody) < listSlots {
			listBody = append(listBody, "")
		}
	}
	if showHiddenNote {
		note := fmt.Sprintf("  + %d idle gone %s hidden · press Tab or 3 to browse",
			idleGoneCount, pluralWord(idleGoneCount, "checkout"))
		listBody = append(listBody, pal.Dim(clipWithEllipsis(note, inner)))
	}

	// 3. Selected inspector lines
	var inspector []string
	if inspectorCount > 0 {
		if sel, ok := m.SelectedRow(); ok {
			inspector = m.renderInspectorLines(sel, inner, inspectorCount)
		} else {
			inspector = m.renderEmptyInspectorLines(inner, inspectorCount)
		}
	}

	// 4. Assemble outer card
	topRight := m.runtimeStatusBadge()
	hint := "↑/↓ move · Enter inspect · Tab view · / filter · r sync · q quit"
	if m.mode == worktreesModeFilter {
		hint = "type to filter · Enter apply · Ctrl-U clear · Esc cancel"
	} else if m.filterQuery != "" {
		hint = "↑/↓ move · Enter inspect · / edit filter · Esc clear filter · q quit"
	}

	if !boxed {
		bodyLines = append(bodyLines, tuiHeaderPlain("oberth worktrees", topRight, cardW, pal))
		bodyLines = append(bodyLines, display.ClipStyled(tabLine, cardW))
		bodyLines = append(bodyLines, display.ClipStyled(headerRow, cardW))
		bodyLines = append(bodyLines, display.ClipStyled(ruleRow, cardW))
		for _, r := range listBody {
			bodyLines = append(bodyLines, display.ClipStyled(r, cardW))
		}
		for _, r := range inspector {
			bodyLines = append(bodyLines, display.ClipStyled(r, cardW))
		}
		bodyLines = append(bodyLines, display.ClipStyled(pal.Dim(clipWithEllipsis(hint, cardW)), cardW))
		return clampScreenLines(bodyLines, cardW, height)
	}

	lines := make([]string, 0, height)
	lines = append(lines, tuiTopBorder("oberth worktrees", topRight, cardW, pal))
	lines = append(lines, tuiBoxRow(tabLine, inner, pal))
	lines = append(lines, tuiDivider(cardW, pal))
	lines = append(lines, tuiBoxRow(headerRow, inner, pal))
	lines = append(lines, tuiBoxRow(ruleRow, inner, pal))
	for _, r := range listBody {
		lines = append(lines, tuiBoxRow(r, inner, pal))
	}
	if len(inspector) > 0 {
		lines = append(lines, tuiDivider(cardW, pal))
		for _, r := range inspector {
			lines = append(lines, tuiBoxRow(r, inner, pal))
		}
	}
	lines = append(lines, tuiBottomBorder(hint, cardW, pal))
	return clampScreenLines(lines, cardW, height)
}

func (m *worktreesTUIModel) renderTabOrFilterBar(inner, activeCount, allCount, goneCount, shownTotal, listSlots int) string {
	pal := m.pal
	if m.mode == worktreesModeFilter {
		matchLabel := fmt.Sprintf("%d matches", shownTotal)
		if shownTotal == 1 {
			matchLabel = "1 match"
		}
		right := pal.Dim(matchLabel)
		prefix := pal.Accent("▸") + " " + pal.Bold("Filter") + pal.Dim(": ")
		avail := inner - display.DisplayWidth(prefix) - display.DisplayWidth(right) - 2
		queryText := m.filterQuery
		if avail > 2 && display.DisplayWidth(queryText) > avail-1 {
			queryText = clipLeftWithEllipsis(queryText, avail-1)
		}
		left := prefix + queryText + pal.Accent("▏")
		return alignLeftRight(left, right, inner)
	}

	tabPill := func(tab worktreesTab, label string, count int) string {
		text := fmt.Sprintf("%s %d", label, count)
		if m.tab == tab {
			return pal.Accent("[") + pal.Bold(text) + pal.Accent("]")
		}
		return pal.Dim(" " + text + " ")
	}
	sep := pal.Dim(" · ")
	left := tabPill(worktreesTabActive, "Active", activeCount) + sep +
		tabPill(worktreesTabAll, "All", allCount) + sep +
		tabPill(worktreesTabGone, "Gone", goneCount)

	if m.filterQuery != "" {
		left += "   " + pal.Cyan("filter:") + " " + pal.Bold(clipWithEllipsis(m.filterQuery, 18))
	}

	var right string
	switch {
	case m.notice != "":
		right = pal.Yellow(clipWithEllipsis(m.notice, 28))
	case shownTotal > listSlots:
		lo := m.scrollOffset + 1
		hi := min(m.scrollOffset+listSlots, shownTotal)
		right = pal.Dim(fmt.Sprintf("%d–%d / %d", lo, hi, shownTotal))
	case m.filterQuery == "":
		right = pal.Dim("/ filter · r sync")
	}
	return alignLeftRight(left, right, inner)
}

func (m *worktreesTUIModel) renderEmptyListLines(inner, activeCount, goneCount int) []string {
	pal := m.pal
	if m.filterQuery != "" {
		return []string{
			"",
			"  " + pal.Dim(clipWithEllipsis(fmt.Sprintf("No worktrees match %q — press Esc to clear filter.", m.filterQuery), inner-2)),
		}
	}
	switch m.tab {
	case worktreesTabActive:
		if goneCount > 0 {
			return []string{
				"",
				"  " + pal.Dim("No active worktrees right now."),
				"  " + pal.Dim(fmt.Sprintf("Press Tab or 3 to browse %d gone %s.", goneCount, pluralWord(goneCount, "checkout"))),
			}
		}
		return []string{
			"",
			"  " + pal.Dim("No worktree identities recorded yet."),
			"  " + pal.Dim("Run `oberth init` in a project or start the runtime service to discover worktrees."),
		}
	case worktreesTabGone:
		return []string{
			"",
			"  " + pal.Dim(fmt.Sprintf("No gone checkouts (%d active present).", activeCount)),
		}
	default:
		return []string{
			"",
			"  " + pal.Dim("No worktree identities recorded yet."),
		}
	}
}

func (m *worktreesTUIModel) renderInspectorLines(row worktreeIdentityRow, inner, count int) []string {
	pal := m.pal
	glyph, _ := formatWorktreeStatePal(row, 16, pal)

	titleLeft := glyph + " " + pal.Bold(clipWithEllipsis(worktreeDisplayName(row), max(inner/2, 16)))
	if row.Branch != "" {
		titleLeft += "  " + pal.Accent("["+clipWithEllipsis(row.Branch, 24)+"]")
	}
	if worktreeIsHere(row, m.currentRoot) {
		titleLeft += "  " + pal.Accent("(here)")
	} else if !row.Exists {
		titleLeft += "  " + pal.Dim("(gone)")
	}
	metaRight := row.Identity
	if rel := formatRelativeTime(row.LastSeen, m.lastRefresh); rel != "" {
		metaRight += " · " + rel
	}
	line1 := alignLeftRight(titleLeft, pal.Dim(metaRight), inner)

	labelW := 8
	kv := func(label, val string) string {
		valBudget := max(inner-2-labelW-2, 8)
		return "  " + pal.Dim(display.PadDisplay(label, labelW)) + "  " + display.ClipStyled(val, valBudget)
	}

	pathText := "-"
	if row.Root != "" {
		pathText = clipPathMiddle(shortPath(row.Root), max(inner-2-labelW-2, 16))
	}
	line2 := kv("path", pathText)

	if count <= 2 {
		return []string{line1, line2}
	}

	// Runtime / Ports / Alerts / State summary (shows ALL ports cleanly).
	_, stLabel := plainWorktreeState(row)
	var rtParts []string
	rtParts = append(rtParts, stLabel)
	if len(row.Ports) > 0 {
		ps := make([]string, 0, len(row.Ports))
		for _, p := range row.Ports {
			ps = append(ps, fmt.Sprintf(":%d", p))
		}
		rtParts = append(rtParts, "ports "+strings.Join(ps, ", "))
	} else if m.runtimeReachable && row.Exists {
		rtParts = append(rtParts, "no ports")
	}
	if worktreeHasAlerts(row) {
		rtParts = append(rtParts, pal.Yellow(fmt.Sprintf("%d open %s", *row.OpenAlerts, pluralWord(*row.OpenAlerts, "alert"))))
	}
	if worktreeHasState(row) {
		rtParts = append(rtParts, "state "+plainWorktreeData(row))
	}
	if !m.runtimeReachable && row.Exists {
		rtParts = append(rtParts, pal.Dim("runtime offline"))
	}
	line3 := kv("runtime", strings.Join(rtParts, pal.Dim(" · ")))

	// Next action hint.
	var nextVal string
	switch {
	case !row.Exists && worktreeHasRunning(row):
		nextVal = pal.Yellow("oberth down --identity "+row.Identity) + pal.Dim("  · Enter details")
	case m.inventoryError != "":
		nextVal = pal.Yellow("Check unit.json before cleanup")
	case !row.Exists && worktreeHasState(row):
		nextVal = pal.Yellow("oberth state prune") + pal.Dim("  · Enter details")
	case !row.Exists:
		nextVal = pal.Dim(fmt.Sprintf("identity kept for app_%s / .data/%s  · Enter details", row.Identity, row.Identity))
	case worktreeHasAlerts(row):
		cmdStr := "oberth status"
		if !worktreeIsHere(row, m.currentRoot) && row.Root != "" {
			cmdStr += " " + clipPathMiddle(shortPath(row.Root), 36)
		}
		nextVal = pal.Accent("Enter") + pal.Dim(" inspect services  ·  ") + pal.Yellow(cmdStr)
	case worktreeIsHere(row, m.currentRoot):
		nextVal = pal.Accent("Enter") + pal.Dim(" inspect services & alerts  ·  oberth status -w")
	default:
		statusCmd := "oberth status"
		if row.Root != "" {
			statusCmd += " " + clipPathMiddle(shortPath(row.Root), 40)
		}
		nextVal = pal.Accent("Enter") + pal.Dim(" inspect services & alerts  ·  "+statusCmd)
	}
	line4 := kv("next", nextVal)

	return []string{line1, line2, line3, line4}
}

func (m *worktreesTUIModel) renderEmptyInspectorLines(inner, count int) []string {
	pal := m.pal
	lines := make([]string, count)
	if count >= 1 {
		lines[0] = "  " + pal.Dim("No worktree selected.")
	}
	if count >= 2 && !m.runtimeReachable {
		note := m.runtimeNote
		if note == "" {
			note = "runtime service offline — start with `oberth runtime service run -d`"
		}
		lines[1] = "  " + pal.Dim(clipWithEllipsis(note, inner-2))
	}
	return lines
}

// ---------------------------------------------------------------------------
// Detail Drill-Down Screen (read-only services, notes, state branches)
// ---------------------------------------------------------------------------

func (m *worktreesTUIModel) renderDetailScreen(cardW, height int) []string {
	pal := m.pal
	snap := m.detail
	row := snap.Row
	boxed := cardW >= worktreesTUIMinBoxWidth
	inner := cardW
	if boxed {
		inner = cardW - 4
	}

	title := worktreeDisplayName(row)
	topRight := m.runtimeStatusBadge()
	if snap.Status != nil {
		badge := statusHealthBadge(*snap.Status)
		if !pal.Enabled {
			badge = display.StripANSI(badge)
		}
		topRight = badge + " · " + m.lastRefresh.Local().Format("15:04:05")
	}

	// Build summary rows
	labelW := 9
	kv := func(label, val string) string {
		budget := max(inner-labelW-2, 8)
		return pal.Dim(display.PadDisplay(label, labelW)) + "  " + display.ClipStyled(val, budget)
	}
	var summary []string
	pathVal := "-"
	if row.Root != "" {
		pathVal = clipPathMiddle(shortPath(row.Root), max(inner-labelW-2, 16))
	}
	idVal := row.Identity
	if row.Branch != "" {
		idVal = pal.Accent("["+clipWithEllipsis(row.Branch, 28)+"]") + "  " + pal.Dim(row.Identity)
	}
	if rel := formatRelativeTime(row.LastSeen, m.lastRefresh); rel != "" {
		idVal += pal.Dim(" · last seen " + rel)
	}
	summary = append(summary, kv("worktree", idVal))
	summary = append(summary, kv("path", pathVal))
	if snap.StateInventoryError != "" {
		summary = append(summary, pal.Yellow(clipWithEllipsis(snap.StateInventoryError, inner)))
	}

	// Build scrollable body lines
	body := m.buildDetailBody(snap, inner)

	fixed := 3 + len(summary) // top + summary + div + bottom
	if !boxed {
		fixed = 3 + len(summary) // header + summary + rule + hint
	}
	bodyCap := height - fixed
	if bodyCap < 3 {
		bodyCap = 3
	}
	maxScroll := max(0, len(body)-bodyCap)
	if m.detailScroll > maxScroll {
		m.detailScroll = maxScroll
	}
	if m.detailScroll < 0 {
		m.detailScroll = 0
	}
	viewSlots := min(bodyCap, max(len(body), 6))
	end := min(m.detailScroll+viewSlots, len(body))
	visibleBody := body[m.detailScroll:end]

	hint := "Esc/← back · r refresh · q quit"
	if maxScroll > 0 {
		hint = fmt.Sprintf("Esc/← back · ↑/↓ scroll (%d–%d/%d) · r refresh · q quit", m.detailScroll+1, end, len(body))
	}

	if !boxed {
		lines := []string{tuiHeaderPlain(title, topRight, cardW, pal)}
		for _, s := range summary {
			lines = append(lines, display.ClipStyled(s, cardW))
		}
		lines = append(lines, pal.Dim(strings.Repeat("─", cardW)))
		for _, b := range visibleBody {
			lines = append(lines, display.ClipStyled(b, cardW))
		}
		lines = append(lines, display.ClipStyled(pal.Dim(clipWithEllipsis(hint, cardW)), cardW))
		return clampScreenLines(lines, cardW, height)
	}

	lines := make([]string, 0, height)
	lines = append(lines, tuiTopBorder(title, topRight, cardW, pal))
	for _, s := range summary {
		lines = append(lines, tuiBoxRow(s, inner, pal))
	}
	lines = append(lines, tuiDivider(cardW, pal))
	for _, b := range visibleBody {
		lines = append(lines, tuiBoxRow(b, inner, pal))
	}
	for len(visibleBody) < viewSlots {
		lines = append(lines, tuiBoxRow("", inner, pal))
		viewSlots--
	}
	lines = append(lines, tuiBottomBorder(hint, cardW, pal))
	return clampScreenLines(lines, cardW, height)
}

func (m *worktreesTUIModel) buildDetailBody(snap worktreeDetailSnapshot, inner int) []string {
	pal := m.pal
	row := snap.Row
	var lines []string

	section := func(name, meta string) {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		head := pal.Bold(strings.ToUpper(name))
		if meta != "" {
			lines = append(lines, alignLeftRight(head, pal.Dim(meta), inner))
		} else {
			lines = append(lines, head)
		}
	}

	if !row.Exists {
		section("checkout gone", row.Identity)
		lines = append(lines, "  "+pal.Dim("The directory at the recorded path no longer exists."))
		lines = append(lines, "  "+pal.Dim(fmt.Sprintf("Identity is retained so databases (app_%s) and data dirs (.data/%s) stay traceable.", row.Identity, row.Identity)))
		if worktreeHasRunning(row) {
			portsStr := plainWorktreePorts(row.Ports)
			lines = append(lines, "")
			lines = append(lines, "  "+pal.Red(fmt.Sprintf("✗ %d service(s) still running", *row.RunningServices))+pal.Dim(" · ports: "+portsStr))
			lines = append(lines, "  "+pal.Yellow("Stop: ")+"oberth down --identity "+row.Identity)
		}
		if snap.State != nil && len(snap.State.Branches) > 0 {
			lines = append(lines, "")
			lines = append(lines, "  "+pal.Yellow(fmt.Sprintf("▲ %d orphaned state branch(es) (%s)", len(snap.State.Branches), formatByteSize(snap.State.TotalDelta))))
			lines = append(lines, "  "+pal.Yellow("Prune: ")+"oberth state prune")
		}
		return lines
	}

	// Present worktree: services section.
	if snap.Err != "" {
		section("services", "unavailable")
		lines = append(lines, "  "+pal.Yellow("▲ "+clipWithEllipsis(snap.Err, inner-4)))
	} else if snap.Status != nil {
		doc := *snap.Status
		svcs := doc.Worktree.Services
		running := 0
		for _, s := range svcs {
			if s.Running {
				running++
			}
		}
		section("services", fmt.Sprintf("%d/%d running", running, len(svcs)))
		if len(svcs) == 0 {
			if doc.manifestMissing {
				lines = append(lines, "  "+pal.Dim("No oberth.yaml in this checkout — run `oberth init` to declare services."))
			} else {
				lines = append(lines, "  "+pal.Dim("No services declared."))
			}
		} else {
			nameW := 10
			for _, s := range svcs {
				if w := display.DisplayWidth(s.Name); w > nameW {
					nameW = w
				}
			}
			if nameW > 24 {
				nameW = 24
			}
			for _, s := range svcs {
				glyph := pal.Dim("○")
				stateText := pal.Dim("stopped")
				detail := ""
				switch {
				case s.Running:
					glyph = pal.Green("●")
					stateText = pal.Green("running")
					if s.PortActual != nil && *s.PortActual > 0 {
						detail = fmt.Sprintf(":%d", *s.PortActual)
					} else if s.Port != nil && *s.Port > 0 {
						detail = fmt.Sprintf(":%d", *s.Port)
					}
					if s.PID != nil && *s.PID > 0 {
						if detail != "" {
							detail += "  "
						}
						detail += pal.Dim(fmt.Sprintf("pid %d", *s.PID))
					}
				case s.Starting != nil:
					glyph = pal.Yellow("▲")
					stateText = pal.Yellow("starting")
				case s.LastExit != nil && (s.LastExit.Code != 0 || (s.LastExit.Reason != "" && s.LastExit.Reason != "stopped")):
					glyph = pal.Red("✗")
					if s.LastExit.Code != 0 {
						stateText = pal.Red(fmt.Sprintf("exit %d", s.LastExit.Code))
					} else {
						stateText = pal.Red("failed")
					}
					if s.LastExit.Reason != "" {
						detail = pal.Dim(s.LastExit.Reason)
					}
				default:
					if s.Port != nil && *s.Port > 0 {
						detail = pal.Dim(fmt.Sprintf(":%d", *s.Port))
					}
				}
				rowText := fmt.Sprintf("  %s %s  %s",
					glyph,
					display.PadDisplay(pal.Bold(clipWithEllipsis(s.Name, nameW)), nameW),
					display.PadDisplay(stateText, 10))
				if detail != "" {
					rowText += "  " + detail
				}
				lines = append(lines, rowText)
			}
		}
		if len(doc.Runs) > 0 {
			adHocCount := 0
			declared := make(map[string]bool, len(svcs))
			for _, s := range svcs {
				declared[s.Name] = true
			}
			for _, r := range doc.Runs {
				if !declared[r.Name] {
					adHocCount++
				}
			}
			if adHocCount > 0 {
				section("ad-hoc runs", fmt.Sprintf("%d running", adHocCount))
				for _, r := range doc.Runs {
					if declared[r.Name] {
						continue
					}
					extra := pal.Dim(fmt.Sprintf("pid %d", r.PID))
					if r.PortHint != nil && *r.PortHint > 0 {
						extra = fmt.Sprintf(":%d  ", *r.PortHint) + extra
					}
					lines = append(lines, fmt.Sprintf("  %s %s  %s", pal.Green("●"), pal.Bold(r.Name), extra))
				}
			}
		}
	}

	// Attention notes section.
	if len(snap.Notes) > 0 {
		section("attention notes", fmt.Sprintf("%d open", len(snap.Notes)))
		for i, n := range snap.Notes {
			if i >= 6 {
				lines = append(lines, "  "+pal.Dim(fmt.Sprintf("+%d more — run `oberth status`", len(snap.Notes)-6)))
				break
			}
			g := pal.Yellow("▲")
			if n.Severity == runtimecore.SeverityCritical {
				g = pal.Red("✗")
			}
			lines = append(lines, fmt.Sprintf("  %s %s", g, clipWithEllipsis(n.Summary, inner-6)))
		}
	}

	// State branches section.
	if snap.State != nil && len(snap.State.Branches) > 0 {
		section("state branches", fmt.Sprintf("%d · %s", len(snap.State.Branches), formatByteSize(snap.State.TotalDelta)))
		names := make([]string, 0, len(snap.State.Branches))
		for k := range snap.State.Branches {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			b := snap.State.Branches[k]
			g := pal.Dim("○")
			if b.State == statebranch.StateRunning || b.State == statebranch.StateReady {
				g = pal.Green("●")
			} else if b.State == statebranch.StateBroken {
				g = pal.Red("▲")
			}
			lines = append(lines, fmt.Sprintf("  %s %s  %s  %s",
				g,
				display.PadDisplay(pal.Bold(b.Resource), 14),
				display.PadDisplay(pal.Dim(b.Driver), 10),
				pal.Dim(fmt.Sprintf("%s · %s", b.State, formatByteSize(b.DeltaBytes)))))
		}
	}

	// Copy-ready commands section.
	section("commands", "")
	if worktreeIsHere(row, m.currentRoot) {
		lines = append(lines, "  "+pal.Bold("oberth status -w")+"   "+pal.Dim("live dashboard for this worktree"))
		lines = append(lines, "  "+pal.Bold("oberth up / down")+"   "+pal.Dim("start or stop declared services"))
	} else if row.Root != "" {
		sp := clipPathMiddle(shortPath(row.Root), max(inner-28, 20))
		lines = append(lines, "  "+pal.Bold("oberth status "+sp))
		lines = append(lines, "  "+pal.Bold("oberth down --identity "+row.Identity))
	}
	return lines
}

func (m *worktreesTUIModel) runtimeStatusBadge() string {
	pal := m.pal
	clock := ""
	if !m.lastRefresh.IsZero() {
		clock = " · " + m.lastRefresh.Local().Format("15:04:05")
	}
	if m.runtimeReachable {
		return pal.Green("●") + " runtime" + pal.Dim(clock)
	}
	return pal.Dim("○ offline" + clock)
}

// ---------------------------------------------------------------------------
// Frame drawing helpers (width-exact, ANSI-preserving)
// ---------------------------------------------------------------------------

func tuiBoxRow(content string, inner int, pal display.Palette) string {
	clipped := display.ClipStyled(content, inner)
	padded := display.PadDisplay(clipped, inner)
	return pal.Dim("│") + " " + padded + " " + pal.Dim("│")
}

func tuiDivider(cardW int, pal display.Palette) string {
	return pal.Dim("├" + strings.Repeat("─", cardW-2) + "┤")
}

func tuiTopBorder(title, right string, cardW int, pal display.Palette) string {
	left := " " + pal.GlyphAccent() + " " + pal.Bold(title) + " "
	rightPart := ""
	if strings.TrimSpace(right) != "" {
		rightPart = " " + right + " "
	}
	avail := cardW - 4
	if display.DisplayWidth(left)+display.DisplayWidth(rightPart) > avail {
		rightPart = ""
	}
	if display.DisplayWidth(left) > avail {
		left = " " + pal.GlyphAccent() + " " + pal.Bold(clipWithEllipsis(title, max(avail-4, 4))) + " "
	}
	fill := max(avail-display.DisplayWidth(left)-display.DisplayWidth(rightPart), 0)
	return pal.Dim("╭─") + left + pal.Dim(strings.Repeat("─", fill)) + rightPart + pal.Dim("─╮")
}

func tuiBottomBorder(hint string, cardW int, pal display.Palette) string {
	maxHint := cardW - 6
	if maxHint < 4 || strings.TrimSpace(hint) == "" {
		return pal.Dim("╰" + strings.Repeat("─", cardW-2) + "╯")
	}
	text := " " + pal.Dim(clipWithEllipsis(hint, maxHint)) + " "
	fill := max(cardW-4-display.DisplayWidth(text), 0)
	return pal.Dim("╰─") + text + pal.Dim(strings.Repeat("─", fill)+"─╯")
}

func tuiHeaderPlain(title, right string, width int, pal display.Palette) string {
	left := pal.GlyphAccent() + " " + pal.Bold(title)
	return alignLeftRight(left, right, width)
}

func alignLeftRight(left, right string, width int) string {
	if strings.TrimSpace(right) == "" {
		return display.ClipStyled(left, width)
	}
	rw := display.DisplayWidth(right)
	if rw+3 >= width {
		return display.ClipStyled(left, width)
	}
	leftBudget := width - rw - 2
	leftClipped := display.ClipStyled(left, leftBudget)
	gap := width - display.DisplayWidth(leftClipped) - rw
	if gap < 1 {
		gap = 1
	}
	return leftClipped + strings.Repeat(" ", gap) + right
}

func clampScreenLines(lines []string, width, height int) []string {
	if len(lines) > height {
		lines = lines[:height]
	}
	for i := range lines {
		if display.DisplayWidth(lines[i]) > width {
			lines[i] = display.ClipStyled(lines[i], width)
		}
	}
	return lines
}
