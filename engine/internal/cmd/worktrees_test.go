package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
	"github.com/spf13/cobra"
)

func withWorktreeFlags(t *testing.T, jsonOut, gone bool) {
	t.Helper()
	prevJSON, prevGone := worktreesJSONFlag, worktreesGoneFlag
	worktreesJSONFlag, worktreesGoneFlag = jsonOut, gone
	t.Cleanup(func() { worktreesJSONFlag, worktreesGoneFlag = prevJSON, prevGone })
}

// worktreesTestCommand is the command worktreesRun expects under cobra. The
// stored read takes a context, and a command that never went through Execute
// has none; the product path always has one.
func worktreesTestCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "worktrees"}
	cmd.SetContext(context.Background())
	return cmd
}

func TestWorktreesListsPresentAndGoneCheckouts(t *testing.T) {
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
		"alerts:     oberth attn notes --project /work/demo-billing",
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
