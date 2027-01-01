package cmd

import (
	"fmt"
	"strings"
	"testing"
	"time"

	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
)

func sampleWorktreesDoc(idleGoneCount int) worktreesDocument {
	intPtr := func(v int) *int { return &v }
	int64Ptr := func(v int64) *int64 { return &v }

	rows := []worktreeIdentityRow{
		{
			Identity: "wt_0a12d03a15d3", Root: "/work/ai-employee-server", Group: "ai-employee-server",
			Branch: "uat_1113", Exists: true, Status: "stopped",
			RunningServices: intPtr(0), DeclaredServices: intPtr(4),
			LastSeen: "2026-12-21T05:00:00Z",
		},
		{
			Identity: "wt_111122223333", Root: "/work/billing", Group: "billing",
			Branch: "feat/checkout", Exists: true, Status: "running",
			RunningServices: intPtr(3), DeclaredServices: intPtr(3),
			Ports: []int{3000, 5432, 8080, 9090}, Health: "healthy", OpenAlerts: intPtr(0),
			StateBranches: intPtr(2), StateDeltaBytes: int64Ptr(12 * 1024 * 1024),
			LastSeen: "2026-12-21T06:00:00Z",
		},
		{
			Identity: "wt_gone_running", Root: "/work/old-api", Group: "old-api",
			Exists: false, Status: "partial",
			RunningServices: intPtr(1), DeclaredServices: intPtr(2),
			Ports: []int{21790}, LastSeen: "2026-12-20T18:00:00Z",
		},
	}
	for i := 0; i < idleGoneCount; i++ {
		rows = append(rows, worktreeIdentityRow{
			Identity: fmt.Sprintf("wt_gone%08x", i),
			Root:     fmt.Sprintf("/private/var/folders/kx/long-temp-dir/TestRun%04d/001/worker-%d", i, i),
			Exists:   false,
			LastSeen: fmt.Sprintf("2026-12-%02dT10:00:00Z", 1+(i%20)),
		})
	}
	return worktreesDocument{Worktrees: rows, runtimeReachable: true}
}

func TestWorktreesTUIInventoryFailureAndRecovery(t *testing.T) {
	now := time.Now()
	row := worktreeIdentityRow{Identity: "wt_0123456789ab", Group: "demo"}
	doc := worktreesDocument{Worktrees: []worktreeIdentityRow{row}, StateInventoryError: "State branches unknown. Check unit.json records before cleanup."}
	m := newWorktreesTUIModel(doc, worktreesTabActive, "", display.Palette{}, now)
	if len(m.VisibleRows()) != 1 {
		t.Fatal("checkout with unknown state was hidden")
	}
	assertWarning := func(want bool) {
		t.Helper()
		for _, width := range []int{44, 80, 120} {
			lines := m.Render(width, 16)
			out := strings.Join(lines, "\n")
			if strings.Contains(out, "State branches unknown") != want || strings.Contains(out, "state prune") {
				t.Fatalf("warning=%t, frame:\n%s", want, out)
			}
			for _, line := range lines {
				if display.DisplayWidth(line) > width {
					t.Fatalf("width %d overflow: %s", width, line)
				}
			}
		}
	}
	assertWarning(true)
	m.mode = worktreesModeDetail
	m.detail = worktreeDetailSnapshot{Row: row, StateInventoryError: doc.StateInventoryError}
	assertWarning(true)
	m.detail.Row.Exists = true
	m.detail.Err = "service read failed"
	assertWarning(true)
	m.mode = worktreesModeList
	doc.StateInventoryError = ""
	m.UpdateDoc(doc, now)
	assertWarning(false)
	if len(m.VisibleRows()) != 0 {
		t.Fatal("idle checkout still shown after inventory recovered")
	}
}

func TestWorktreesTUITabsHideIdleGoneByDefaultAndSwitchCleanly(t *testing.T) {
	now := time.Date(2026, 12, 21, 6, 30, 0, 0, time.UTC)
	doc := sampleWorktreesDoc(141)
	m := newWorktreesTUIModel(doc, worktreesTabActive, "/work/ai-employee-server", display.Palette{Enabled: false}, now)

	// Default Active tab keeps the 2 present worktrees + 1 actionable gone (still running),
	// hiding all 141 idle gone checkouts.
	if got := len(m.VisibleRows()); got != 3 {
		t.Fatalf("Active visible = %d, want 3", got)
	}
	// Current worktree (here) sorts first.
	sel, ok := m.SelectedRow()
	if !ok || sel.Identity != "wt_0a12d03a15d3" {
		t.Fatalf("initial selected = %+v, want ai-employee-server (here)", sel)
	}

	rendered := strings.Join(m.Render(100, 24), "\n")
	for _, want := range []string{
		"[Active 3]", "All 144", "Gone 142",
		"ai-employee-server (here)", "billing", "old-api",
		"+ 141 idle gone checkouts hidden",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("Active render missing %q:\n%s", want, rendered)
		}
	}

	// Tab -> All (144) -> Tab -> Gone (142) -> Shift-Tab -> All
	m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyTab}, 24)
	if m.tab != worktreesTabAll || len(m.VisibleRows()) != 144 {
		t.Fatalf("after Tab: tab=%v visible=%d, want All/144", m.tab, len(m.VisibleRows()))
	}
	m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyTab}, 24)
	if m.tab != worktreesTabGone || len(m.VisibleRows()) != 142 {
		t.Fatalf("after 2nd Tab: tab=%v visible=%d, want Gone/142", m.tab, len(m.VisibleRows()))
	}
	// On Gone tab, actionable gone (running) must appear first.
	if sel, _ := m.SelectedRow(); sel.Identity != "wt_gone_running" {
		t.Fatalf("Gone top row = %s, want wt_gone_running", sel.Identity)
	}
	m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyShiftTab}, 24)
	if m.tab != worktreesTabAll {
		t.Fatalf("after Shift-Tab: tab=%v, want All", m.tab)
	}
	// Number keys jump directly to tabs.
	m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyRune, Rune: '1'}, 24)
	if m.tab != worktreesTabActive {
		t.Fatalf("after '1': tab=%v, want Active", m.tab)
	}
}

func TestWorktreesTUIScrollAndLiveFilter(t *testing.T) {
	now := time.Date(2026, 12, 21, 6, 30, 0, 0, time.UTC)
	m := newWorktreesTUIModel(sampleWorktreesDoc(60), worktreesTabAll, "", display.Palette{Enabled: false}, now)

	// Jump to end ('G') and verify scroll window moves to bottom.
	m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyRune, Rune: 'G'}, 22)
	if m.cursor != 62 {
		t.Fatalf("cursor after G = %d, want 62", m.cursor)
	}
	if m.scrollOffset == 0 {
		t.Fatalf("scrollOffset stayed 0 after jumping to bottom of 63 rows")
	}
	// Jump back to top ('g').
	m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyRune, Rune: 'g'}, 22)
	if m.cursor != 0 || m.scrollOffset != 0 {
		t.Fatalf("after g: cursor=%d scroll=%d, want 0/0", m.cursor, m.scrollOffset)
	}

	// Open filter with '/', filter by port "21790", lock with Enter.
	m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyRune, Rune: '/'}, 22)
	if m.mode != worktreesModeFilter {
		t.Fatalf("mode = %v, want filter", m.mode)
	}
	for _, r := range "21790" {
		m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyRune, Rune: r}, 22)
	}
	if got := len(m.VisibleRows()); got != 1 {
		t.Fatalf("filter '21790' matched %d rows, want 1", got)
	}
	m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyEnter}, 22)
	if m.mode != worktreesModeList || m.filterQuery != "21790" {
		t.Fatalf("after Enter: mode=%v query=%q", m.mode, m.filterQuery)
	}
	// Esc on list clears active filter rather than quitting.
	action := m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyEscape}, 22)
	if action != worktreesActionNone || m.filterQuery != "" {
		t.Fatalf("Esc with filter = action:%v query:%q, want None/empty", action, m.filterQuery)
	}
	// Second Esc with no filter quits cleanly.
	if action := m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyEscape}, 22); action != worktreesActionQuit {
		t.Fatalf("Esc without filter = %v, want Quit", action)
	}
}

func TestWorktreesTUICursorPinsToIdentityAcrossRefreshes(t *testing.T) {
	now := time.Date(2026, 12, 21, 6, 30, 0, 0, time.UTC)
	doc := sampleWorktreesDoc(2)
	m := newWorktreesTUIModel(doc, worktreesTabActive, "", display.Palette{Enabled: false}, now)

	// Move cursor to "ai-employee-server" (2nd row when no currentRoot).
	m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyDown}, 24)
	before, ok := m.SelectedRow()
	if !ok || before.Identity != "wt_0a12d03a15d3" {
		t.Fatalf("before refresh selected = %+v, want wt_0a12d03a15d3", before)
	}

	// Refresh adds a new broken present worktree that sorts at index 0.
	intPtr := func(v int) *int { return &v }
	doc.Worktrees = append(doc.Worktrees, worktreeIdentityRow{
		Identity: "wt_new_broken", Root: "/work/broken", Group: "broken",
		Exists: true, Health: "broken", RunningServices: intPtr(1), DeclaredServices: intPtr(2),
	})
	m.UpdateDoc(doc, now.Add(2*time.Second))

	after, ok := m.SelectedRow()
	if !ok || after.Identity != "wt_0a12d03a15d3" {
		t.Fatalf("after refresh cursor drifted to %+v, want pinned wt_0a12d03a15d3", after)
	}
}

func TestWorktreesTUIDetailDrillDownAndBackNavigation(t *testing.T) {
	now := time.Date(2026, 12, 21, 6, 30, 0, 0, time.UTC)
	doc := sampleWorktreesDoc(3)
	m := newWorktreesTUIModel(doc, worktreesTabActive, "/work/billing", display.Palette{Enabled: false}, now)

	action := m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyEnter}, 28)
	if action != worktreesActionOpenDetail {
		t.Fatalf("Enter action = %v, want OpenDetail", action)
	}
	sel, _ := m.SelectedRow()
	portAPI := 3000
	pidAPI := 4242
	m.detail = worktreeDetailSnapshot{
		Row: sel,
		Status: &statusDocument{
			Worktree: state.Group{
				Name: "billing", Branch: "feat/checkout",
				Services: []state.Service{
					{Name: "api", Running: true, PortActual: &portAPI, PID: &pidAPI},
					{Name: "worker", Running: false, LastExit: &state.ServiceExit{Code: 1, Reason: "crashed"}},
				},
			},
		},
		Notes: []attnengine.Note{
			{ID: "n1", Status: attnengine.NoteOpen, Severity: runtimecore.SeverityCritical, Summary: "worker exited 1"},
		},
		State: &statebranch.UnitRecord{
			WorktreeID: sel.Identity,
			TotalDelta: 4 * 1024 * 1024,
			Branches: map[string]statebranch.BranchRecord{
				"pg": {Resource: "pg", Driver: "postgres", State: statebranch.StateReady, DeltaBytes: 4 * 1024 * 1024},
			},
		},
	}
	m.mode = worktreesModeDetail

	lines := m.Render(100, 28)
	rendered := strings.Join(lines, "\n")
	for _, want := range []string{
		"billing", "[feat/checkout]",
		"SERVICES", "api", "running", ":3000", "pid 4242",
		"worker", "exit 1", "crashed",
		"ATTENTION NOTES", "worker exited 1",
		"STATE BRANCHES", "pg", "postgres",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("detail render missing %q:\n%s", want, rendered)
		}
	}

	// Esc returns to list mode cleanly.
	m.HandleKey(terminal.KeyEvent{Kind: terminal.KeyEscape}, 28)
	if m.mode != worktreesModeList {
		t.Fatalf("mode after Esc = %v, want List", m.mode)
	}
}

// TestWorktreesTUIRenderNeverOverflowsOrMisalignsBorders pins the exact
// geometric invariant across narrow, standard, and wide terminals in both
// coloured and NO_COLOR modes so right borders are always razor-straight and
// no line ever wraps.
func TestWorktreesTUIRenderNeverOverflowsOrMisalignsBorders(t *testing.T) {
	now := time.Date(2026, 12, 21, 6, 30, 0, 0, time.UTC)
	doc := sampleWorktreesDoc(40)

	for _, colorOn := range []bool{false, true} {
		pal := display.Palette{Enabled: colorOn}
		for _, tab := range []worktreesTab{worktreesTabActive, worktreesTabAll, worktreesTabGone} {
			for _, width := range []int{44, 58, 68, 80, 100, 120, 160} {
				for _, height := range []int{12, 16, 24, 34} {
					m := newWorktreesTUIModel(doc, tab, "/work/ai-employee-server", pal, now)
					lines := m.Render(width, height)
					if len(lines) > height {
						t.Fatalf("color=%v tab=%v %dx%d: rendered %d lines > height %d",
							colorOn, tab, width, height, len(lines), height)
					}
					expectedBoxW := min(width-1, worktreesTUIMaxCardWidth)
					for i, line := range lines {
						w := display.DisplayWidth(line)
						if w > width {
							t.Errorf("color=%v tab=%v %dx%d line %d width=%d > %d: %q",
								colorOn, tab, width, height, i, w, width, display.StripANSI(line))
						}
						if expectedBoxW >= worktreesTUIMinBoxWidth && w != expectedBoxW {
							t.Errorf("color=%v tab=%v %dx%d boxed line %d width=%d, want exact %d: %q",
								colorOn, tab, width, height, i, w, expectedBoxW, display.StripANSI(line))
						}
					}
				}
			}
		}
	}
}
