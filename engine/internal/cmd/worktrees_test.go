package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
	"github.com/spf13/cobra"
)

func withWorktreeFlags(t *testing.T, jsonOut, gone bool) {
	t.Helper()
	prevJSON, prevGone, prevAll, prevNoTUI := worktreesJSONFlag, worktreesGoneFlag, worktreesAllFlag, worktreesNoTUIFlag
	worktreesJSONFlag, worktreesGoneFlag, worktreesAllFlag, worktreesNoTUIFlag = jsonOut, gone, false, true
	t.Cleanup(func() {
		worktreesJSONFlag, worktreesGoneFlag, worktreesAllFlag, worktreesNoTUIFlag = prevJSON, prevGone, prevAll, prevNoTUI
	})
}

// worktreesTestCommand is the command worktreesRun expects under cobra. The
// stored read takes a context, and a command that never went through Execute
// has none; the product path always has one.
func worktreesTestCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "worktrees"}
	cmd.SetContext(context.Background())
	return cmd
}

func TestWorktreesInventoryFailureAndRecovery(t *testing.T) {
	home := t.TempDir()
	t.Chdir(t.TempDir())
	t.Setenv("BERTH_HOME", home)
	db := filepath.Join(home, "option-berth.db")
	t.Setenv("BERTH_DB", db)
	withWorktreeFlags(t, true, false)
	prev := noRuntimeServiceFlag
	noRuntimeServiceFlag = true
	t.Cleanup(func() { noRuntimeServiceFlag = prev })
	const id = "wt_0123456789ab"
	dir := statebranch.DefaultManager().UnitDir(id)
	if !strings.HasPrefix(dir, home+string(filepath.Separator)) {
		t.Fatal("expected isolated branches directory")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "unit.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	check := func(rows int, failed bool) {
		t.Helper()
		out := captureStdout(t, func() {
			if err := worktreesRun(worktreesTestCommand(), nil); err != nil {
				t.Fatal(err)
			}
		})
		var doc worktreesDocument
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Worktrees) != rows || strings.Contains(out, "state_inventory_error") != failed ||
			strings.Contains(doc.StateInventoryError, "unit.json") != failed || strings.Contains(out, dir) {
			t.Fatalf("unexpected inventory result: %s", out)
		}
		if rows > 0 {
			row := doc.Worktrees[0]
			if row.Identity != id || row.StateBranches != nil || row.StateDeltaBytes != nil {
				t.Fatalf("unexpected checkout facts: %+v", row)
			}
			detail := loadWorktreeDetailSnapshot(context.Background(), row, true)
			if detail.StateInventoryError != doc.StateInventoryError || detail.State != nil {
				t.Fatalf("detail inventory = %+v", detail)
			}
		}
		var table bytes.Buffer
		printWorktrees(&table, doc.Worktrees, worktreesDisplayOpts{StateInventoryError: doc.StateInventoryError, Width: 100})
		if strings.Contains(table.String(), "unit.json") != failed || strings.Contains(table.String(), "state prune") ||
			(failed && rows > 0 && !strings.Contains(table.String(), id)) {
			t.Fatalf("worktrees table = %s", table.String())
		}
		snap, err := (&cmdMCPBackend{noRuntimeService: true}).Worktrees(context.Background(), mcp.WorktreesRequest{})
		if err != nil || len(snap.Worktrees) != rows || snap.StateInventoryError != doc.StateInventoryError {
			t.Fatalf("MCP = %+v, %v, CLI = %s", snap, err, out)
		}
	}
	check(0, true)
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordWorktreeIdentity(store.WorktreeIdentity{Identity: id, Root: filepath.Join(home, "gone"), Group: "demo"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	check(1, true)
	if err := os.Rename(dir, filepath.Join(home, "fixture")); err != nil {
		t.Fatal(err)
	}
	check(1, false)
}

func TestWorktreesListsPresentAndGoneCheckouts(t *testing.T) {
	t.Chdir(t.TempDir())
	db := filepath.Join(t.TempDir(), "option-berth.db")
	t.Setenv("BERTH_DB", db)
	present := t.TempDir()
	gone := filepath.Join(t.TempDir(), "deleted")

	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range []store.WorktreeIdentity{
		{Identity: "wt_0123456789ab", Root: present, Group: "demo@feat"},
		{Identity: "wt_abcdef012345", Root: gone, Group: "demo@old"},
	} {
		if err := st.RecordWorktreeIdentity(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	withWorktreeFlags(t, true, false)
	var decode worktreesDocument
	out := captureStdout(t, func() {
		if err := worktreesRun(worktreesTestCommand(), nil); err != nil {
			t.Fatalf("worktreesRun: %v", err)
		}
	})
	if err := json.Unmarshal([]byte(out), &decode); err != nil {
		t.Fatalf("stdout is not the worktrees document: %v\n%s", err, out)
	}
	if len(decode.Worktrees) != 2 {
		t.Fatalf("worktrees = %+v, want both identities", decode.Worktrees)
	}
	byIdentity := map[string]worktreeIdentityRow{}
	for _, row := range decode.Worktrees {
		byIdentity[row.Identity] = row
	}
	if !byIdentity["wt_0123456789ab"].Exists {
		t.Error("the live checkout is reported gone")
	}
	if byIdentity["wt_abcdef012345"].Exists {
		t.Error("the deleted checkout is reported present")
	}

	withWorktreeFlags(t, true, true)
	out = captureStdout(t, func() {
		if err := worktreesRun(worktreesTestCommand(), nil); err != nil {
			t.Fatalf("worktreesRun --gone: %v", err)
		}
	})
	if err := json.Unmarshal([]byte(out), &decode); err != nil {
		t.Fatal(err)
	}
	if len(decode.Worktrees) != 1 || decode.Worktrees[0].Identity != "wt_abcdef012345" {
		t.Fatalf("--gone = %+v, want only the deleted checkout", decode.Worktrees)
	}
}

func TestWorktreesWithoutADatabaseIsAnEmptyList(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("BERTH_DB", filepath.Join(t.TempDir(), "absent.db"))
	withWorktreeFlags(t, true, false)
	out := captureStdout(t, func() {
		if err := worktreesRun(worktreesTestCommand(), nil); err != nil {
			t.Fatalf("worktreesRun: %v", err)
		}
	})
	var doc worktreesDocument
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out)
	}
	if len(doc.Worktrees) != 0 {
		t.Fatalf("worktrees = %+v, want none", doc.Worktrees)
	}
}

func TestWorktreesReadsWithoutCreatingADatabase(t *testing.T) {
	db := filepath.Join(t.TempDir(), "absent.db")
	t.Setenv("BERTH_DB", db)
	withWorktreeFlags(t, true, false)
	_ = captureStdout(t, func() {
		_ = worktreesRun(worktreesTestCommand(), nil)
	})
	if _, err := os.Stat(db); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("database was created by a read-only command: %v", err)
	}
}

func TestAggregateWorktreeGroupsCollectsServicesPortsAndStatus(t *testing.T) {
	portAPI := 3001
	portStopped := 4000
	facts := aggregateWorktreeGroups([]state.Group{
		{
			Identity:        "wt_aaa111222333",
			Branch:          "main",
			Status:          "partial",
			RunningServices: 1,
			Members:         []int{5432, 3001},
			Services: []state.Service{
				{Name: "api", Running: true, PortActual: &portAPI},
				{Name: "worker", Running: false, PortActual: &portStopped},
			},
		},
		{
			Identity:        "wt_bbb444555666",
			Branch:          "feat/billing",
			Status:          "running",
			RunningServices: 1,
			Members:         []int{8080},
			Services:        []state.Service{{Name: "web", Running: true}},
		},
		{
			Identity:        "wt_bbb444555666",
			Status:          "stopped",
			RunningServices: 0,
			Services:        []state.Service{{Name: "jobs", Running: false}},
		},
	})

	a := facts["wt_aaa111222333"]
	if a.Branch != "main" || a.Status != "partial" || a.RunningServices != 1 || a.DeclaredServices != 2 {
		t.Fatalf("wt_aaa = %+v", a)
	}
	if !reflect.DeepEqual(a.Ports, []int{3001, 5432}) {
		t.Fatalf("wt_aaa ports = %v, want [3001 5432]", a.Ports)
	}

	b := facts["wt_bbb444555666"]
	if b.Branch != "feat/billing" || b.Status != "partial" || b.RunningServices != 1 || b.DeclaredServices != 2 {
		t.Fatalf("wt_bbb merged = %+v", b)
	}
	if !reflect.DeepEqual(b.Ports, []int{8080}) {
		t.Fatalf("wt_bbb ports = %v, want [8080]", b.Ports)
	}
}

func TestWorktreesJoinsOfflineBranchAndPersistedNotesWithoutMutatingDisk(t *testing.T) {
	t.Chdir(t.TempDir())
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	db := filepath.Join(home, "option-berth.db")
	t.Setenv("BERTH_DB", db)

	present := groups.Canonical(t.TempDir())
	if err := os.Mkdir(filepath.Join(present, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(present, ".git", "HEAD"), []byte("ref: refs/heads/feat/overview\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(groups.Canonical(t.TempDir()), "gone-checkout")

	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range []store.WorktreeIdentity{
		{Identity: "wt_111111111111", Root: present, Group: "demo@overview"},
		{Identity: "wt_222222222222", Root: gone, Group: "demo@gone"},
	} {
		if err := st.RecordWorktreeIdentity(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	ns := attnengine.NoteStore{Home: home}
	if err := ns.Save(attnengine.WorktreeNotes{
		WorktreeRoot:  present,
		Group:         "demo@overview",
		WorldRevision: "rev-1",
		WorldHealth:   runtimecore.WorldBroken,
		Notes: []attnengine.Note{
			{ID: "n1", Status: attnengine.NoteOpen, Severity: runtimecore.SeverityCritical, Summary: "api crashed"},
			{ID: "n2", Status: attnengine.NoteResolved, Severity: runtimecore.SeverityHigh, Summary: "old"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Stale notes for a gone idle checkout must not surface as active health/alerts.
	if err := ns.Save(attnengine.WorktreeNotes{
		WorktreeRoot:  gone,
		Group:         "demo@gone",
		WorldRevision: "rev-old",
		WorldHealth:   runtimecore.WorldBroken,
		Notes:         []attnengine.Note{{ID: "n3", Status: attnengine.NoteOpen, Severity: runtimecore.SeverityHigh, Summary: "stale"}},
	}); err != nil {
		t.Fatal(err)
	}

	doc, err := execWorktrees(context.Background(), worktreesExecOpts{NoRuntimeService: true})
	if err != nil {
		t.Fatalf("execWorktrees: %v", err)
	}
	byID := map[string]worktreeIdentityRow{}
	for _, r := range doc.Worktrees {
		byID[r.Identity] = r
	}
	live := byID["wt_111111111111"]
	if live.Branch != "feat/overview" {
		t.Errorf("present branch = %q, want feat/overview", live.Branch)
	}
	if live.Health != "broken" {
		t.Errorf("present health = %q, want broken", live.Health)
	}
	if live.OpenAlerts == nil || *live.OpenAlerts != 1 {
		t.Errorf("present open_alerts = %v, want 1", live.OpenAlerts)
	}
	if live.RunningServices != nil || live.DeclaredServices != nil {
		t.Errorf("offline read fabricated runtime counts: %+v", live)
	}

	dead := byID["wt_222222222222"]
	if dead.Health != "" || dead.OpenAlerts != nil {
		t.Errorf("gone idle checkout leaked stale notes: %+v", dead)
	}
}

func TestPrintWorktreesBirdEyeTableAndHints(t *testing.T) {
	prevColor := display.NoColor
	display.NoColor = true
	t.Cleanup(func() { display.NoColor = prevColor })

	intPtr := func(v int) *int { return &v }
	rows := []worktreeIdentityRow{
		{
			Identity: "wt_0123456789ab", Root: "/work/demo", Group: "demo", Branch: "main",
			Exists: true, Status: "running", RunningServices: intPtr(4), DeclaredServices: intPtr(4),
			Ports: []int{3000, 5432, 8080, 9000, 9001}, Health: "healthy", OpenAlerts: intPtr(0),
		},
		{
			Identity: "wt_89abcdef0123", Root: "/work/demo-billing", Group: "demo@billing", Branch: "feat/billing",
			Exists: true, Status: "partial", RunningServices: intPtr(3), DeclaredServices: intPtr(4),
			Ports: []int{21740}, Health: "broken", OpenAlerts: intPtr(2),
		},
		{
			Identity: "wt_abcdef012345", Root: "/work/demo-old", Group: "demo@old",
			Exists: false, Status: "partial", RunningServices: intPtr(1), DeclaredServices: intPtr(4),
			Ports: []int{21790},
		},
	}

	var buf bytes.Buffer
	printWorktrees(&buf, rows, worktreesDisplayOpts{
		RuntimeReachable: true,
		CurrentRoot:      "/work/demo",
	})
	out := buf.String()
	for _, want := range []string{
		"Worktrees · 2 present, 1 gone",
		"WORKTREE", "BRANCH", "STATE", "PORTS", "ALERTS",
		"demo (here)", "4/4 healthy", ":3000, :5432, :8080 +2",
		"demo@billing", "feat/billing", "3/4 broken", "2 open",
		"demo@old", "gone · 1 running", ":21790",
		"stop gone:  oberth down --identity wt_abcdef012345",
		"alerts:     oberth status /work/demo-billing",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "runtime service not reached") {
		t.Errorf("reachable output should not print offline notice:\n%s", out)
	}

	// Verify offline notice prints when runtime service did not answer.
	buf.Reset()
	printWorktrees(&buf, []worktreeIdentityRow{
		{Identity: "wt_0123456789ab", Root: "/work/demo", Group: "demo", Exists: true},
	}, worktreesDisplayOpts{RuntimeReachable: false})
	if !strings.Contains(buf.String(), "runtime service not reached") {
		t.Errorf("offline output missing notice:\n%s", buf.String())
	}
}

func TestPrintWorktreesCollapsesIdleGoneAndAlignsWithinTerminalWidth(t *testing.T) {
	prevColor := display.NoColor
	display.NoColor = true
	t.Cleanup(func() { display.NoColor = prevColor })

	intPtr := func(v int) *int { return &v }
	int64Ptr := func(v int64) *int64 { return &v }
	rows := []worktreeIdentityRow{
		// Unnamed idle gone checkout with a very long path (reproduces the 141-gone clutter bug).
		{
			Identity: "wt_958130a1918f",
			Root:     "/private/var/folders/kx/7mf2593x7gv75jx01vqxbbv40000gn/T/snrun2874791855/TestRunningButUndeclared3216649941/001/run-undecl",
			Exists:   false,
			LastSeen: "2026-12-20T09:00:00Z",
		},
		// Present worktree.
		{
			Identity: "wt_0a12d03a15d3", Root: "/work/ai-employee-server", Group: "ai-employee-server",
			Branch: "uat_1113", Exists: true, Status: "stopped",
			RunningServices: intPtr(0), DeclaredServices: intPtr(4),
		},
		// Actionable gone worktree owning state branches must still surface.
		{
			Identity: "wt_deadbeef0001", Root: "/work/orphan-state", Group: "orphan-state",
			Exists: false, StateBranches: intPtr(2), StateDeltaBytes: int64Ptr(4 * 1024 * 1024),
		},
	}

	var buf bytes.Buffer
	printWorktrees(&buf, rows, worktreesDisplayOpts{
		RuntimeReachable: true,
		Width:            88,
	})
	out := buf.String()

	if !strings.Contains(out, "ai-employee-server") {
		t.Fatalf("expected present worktree visible:\n%s", out)
	}
	if !strings.Contains(out, "orphan-state") || !strings.Contains(out, "oberth state prune") {
		t.Fatalf("expected actionable gone worktree with state branches and prune hint:\n%s", out)
	}
	if strings.Contains(out, "wt_958130a1918f") {
		t.Fatalf("idle gone checkout should be collapsed by default:\n%s", out)
	}
	if !strings.Contains(out, "+ 1 idle gone checkout hidden") {
		t.Fatalf("expected collapsed idle gone summary:\n%s", out)
	}
	// Present worktree sorts before actionable gone worktree.
	if strings.Index(out, "ai-employee-server") > strings.Index(out, "orphan-state") {
		t.Fatalf("present worktree should sort before gone worktree:\n%s", out)
	}

	// With --all, the idle gone row renders with its directory basename (not duplicating wt_ id)
	// and every rendered line stays strictly within the 88-column width budget.
	buf.Reset()
	printWorktrees(&buf, rows, worktreesDisplayOpts{
		IncludeAll:       true,
		RuntimeReachable: true,
		Width:            88,
	})
	allOut := buf.String()
	if !strings.Contains(allOut, "run-undecl") {
		t.Fatalf("unnamed row should use basename instead of duplicating identity:\n%s", allOut)
	}
	for i, line := range strings.Split(strings.TrimRight(allOut, "\n"), "\n") {
		if w := display.DisplayWidth(line); w > 88 {
			t.Errorf("line %d exceeds width 88 (%d cells): %q", i, w, line)
		}
	}
}

func TestSortWorktreesForHumanPriorityOrder(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	rows := []worktreeIdentityRow{
		{Identity: "wt_old_gone", Root: "/work/old", Exists: false, LastSeen: "2026-10-01T00:00:00Z"},
		{Identity: "wt_new_gone", Root: "/work/new", Exists: false, LastSeen: "2026-12-20T00:00:00Z"},
		{Identity: "wt_idle", Root: "/work/idle", Group: "idle", Exists: true, RunningServices: intPtr(0)},
		{Identity: "wt_run", Root: "/work/run", Group: "run", Exists: true, RunningServices: intPtr(2), Health: "healthy"},
		{Identity: "wt_broken", Root: "/work/broken", Group: "broken", Exists: true, RunningServices: intPtr(1), Health: "broken"},
		{Identity: "wt_here", Root: "/work/here", Group: "here", Exists: true, RunningServices: intPtr(0)},
		{Identity: "wt_gone_run", Root: "/work/gone-run", Group: "gone-run", Exists: false, RunningServices: intPtr(1)},
	}
	got := sortWorktreesForHuman(rows, groups.Canonical("/work/here"))
	want := []string{"wt_here", "wt_broken", "wt_run", "wt_idle", "wt_gone_run", "wt_new_gone", "wt_old_gone"}
	for i, id := range want {
		if got[i].Identity != id {
			t.Fatalf("sorted[%d] = %s, want %s (full: %+v)", i, got[i].Identity, id, got)
		}
	}
}

func TestWorktreesRejectsGoneWithAll(t *testing.T) {
	prevGone, prevAll := worktreesGoneFlag, worktreesAllFlag
	worktreesGoneFlag, worktreesAllFlag = true, true
	t.Cleanup(func() { worktreesGoneFlag, worktreesAllFlag = prevGone, prevAll })

	err := validateWorktreesFlags()
	if err == nil || exitCodeFor(err) != exitUsage {
		t.Fatalf("validateWorktreesFlags() = %v (code %d), want usage error", err, exitCodeFor(err))
	}
}

func TestClipPathMiddleKeepsTrailingSegments(t *testing.T) {
	p := "~/.t3/worktrees/option-berth/t3-34cd561d-7cff9d44c6423a71/examples/hello-worktree"
	got := clipPathMiddle(p, 36)
	if display.DisplayWidth(got) > 36 {
		t.Fatalf("clipPathMiddle width = %d > 36: %q", display.DisplayWidth(got), got)
	}
	if !strings.HasPrefix(got, "~/…/") || !strings.HasSuffix(got, "examples/hello-worktree") {
		t.Fatalf("clipPathMiddle = %q, want ~/…/examples/hello-worktree", got)
	}
	// Narrow budget where the trailing segment itself must be truncated must
	// never emit a doubled ellipsis like "/…/…".
	narrow := clipPathMiddle("/private/tmp/work/ai-employee-server", 18)
	if display.DisplayWidth(narrow) > 18 {
		t.Fatalf("narrow clipPathMiddle width = %d > 18: %q", display.DisplayWidth(narrow), narrow)
	}
	if strings.Contains(narrow, "…/…") {
		t.Fatalf("narrow clipPathMiddle doubled ellipsis: %q", narrow)
	}
}

func TestWorktreesDiscoversGitWorktreesAndExternalContainersWithoutDatabase(t *testing.T) {
	home := t.TempDir()
	db := filepath.Join(home, "absent.db")
	t.Setenv("BERTH_HOME", home)
	t.Setenv("BERTH_DB", db)

	base := groups.Canonical(t.TempDir())
	mainDir := filepath.Join(base, "ztnet")
	peerDir := filepath.Join(base, "ztnet-peer")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	runGit(mainDir, "init", "-q", "-b", "main")
	runGit(mainDir, "config", "user.name", "option-berth test")
	runGit(mainDir, "config", "user.email", "test@example.com")
	compose := "services:\n  web:\n    image: nginx\n    ports:\n      - \"3000:80\"\n"
	if err := os.WriteFile(filepath.Join(mainDir, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(mainDir, "add", "docker-compose.yml")
	runGit(mainDir, "commit", "-q", "-m", "init")
	runGit(mainDir, "worktree", "add", "-q", "-b", "peer-branch", peerDir)

	prevDocker := listDockerContainers
	listDockerContainers = func(_ context.Context) ([]docker.ObservedContainer, error) {
		return []docker.ObservedContainer{
			{
				Name:              "ztnet_web",
				Image:             "nginx",
				State:             "running",
				Status:            "Up 3 minutes",
				Ports:             []int{3000},
				ComposeService:    "web",
				ComposeProject:    "oe-main",
				ComposeWorkingDir: mainDir,
			},
		}, nil
	}
	t.Cleanup(func() { listDockerContainers = prevDocker })

	doc, err := execWorktrees(context.Background(), worktreesExecOpts{
		WorktreeDir:      peerDir,
		NoRuntimeService: true,
	})
	if err != nil {
		t.Fatalf("execWorktrees: %v", err)
	}
	if _, statErr := os.Stat(db); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("execWorktrees created absent database: %v", statErr)
	}
	if len(doc.Worktrees) != 2 {
		t.Fatalf("worktrees = %+v, want 2 (main + peer)", doc.Worktrees)
	}
	byRoot := map[string]worktreeIdentityRow{}
	for _, row := range doc.Worktrees {
		byRoot[canonicalPath(row.Root)] = row
	}
	mainRow, ok := byRoot[canonicalPath(mainDir)]
	if !ok {
		t.Fatalf("missing main worktree %s in %+v", mainDir, doc.Worktrees)
	}
	if mainRow.Branch != "main" || mainRow.Status != "running" || len(mainRow.Ports) != 1 || mainRow.Ports[0] != 3000 || len(mainRow.ExternalContainers) != 1 {
		t.Fatalf("main worktree row = %+v, want branch=main status=running ports=[3000] ext=1", mainRow)
	}
	peerRow, ok := byRoot[canonicalPath(peerDir)]
	if !ok || peerRow.Branch != "peer-branch" {
		t.Fatalf("peer worktree row = %+v, want branch=peer-branch", peerRow)
	}

	// MCP backend Worktrees mirrors git worktrees + external containers cleanly.
	backend := newCmdMCPBackend(true)
	wtSnap, wtErr := backend.Worktrees(context.Background(), mcp.WorktreesRequest{WorktreeDir: mainDir})
	if wtErr != nil {
		t.Fatalf("backend.Worktrees failed: %v", wtErr)
	}
	if len(wtSnap.Worktrees) != 2 {
		t.Fatalf("backend.Worktrees = %+v, want 2", wtSnap.Worktrees)
	}
	matched, ok, matchErr := mcp.MatchKnownWorktree("ztnet-peer", wtSnap.Worktrees)
	if matchErr != nil || !ok || canonicalPath(matched) != canonicalPath(peerDir) {
		t.Fatalf("MatchKnownWorktree('ztnet-peer') = (%q, %v, %v), want %q", matched, ok, matchErr, peerDir)
	}
}
