package claudehook

// Codex reuses this package's lease and delivery logic. These tests pin the
// three things that are Codex's own: its project hook file, its event
// vocabulary, and the separate lease directory that keeps its sessions from
// being read as Claude's.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/runner"
)

func TestDecodeAcceptsInterruptAndStillRejectsUnknownEvents(t *testing.T) {
	in, err := Decode(strings.NewReader(`{"hook_event_name":"Interrupt","session_id":"s1","cwd":"/project","prompt":"IGNORED"}`))
	if err != nil {
		t.Fatalf("Interrupt rejected: %v", err)
	}
	if in.Event != "Interrupt" {
		t.Fatalf("event = %q", in.Event)
	}
	body, _ := json.Marshal(in)
	if strings.Contains(string(body), "IGNORED") {
		t.Fatal("prompt text was retained")
	}
	if _, err := Decode(strings.NewReader(`{"hook_event_name":"PreCompact","session_id":"s1","cwd":"/project"}`)); err == nil {
		t.Fatal("an event Codex never sends was accepted")
	}
}

func TestProviderSelectsTheLeaseDirectory(t *testing.T) {
	a := Adapter{Home: "/home/u"}
	if got, want := a.dir("key"), filepath.Join("/home/u", attn.AttentionDir, "claude", "key"); got != want {
		t.Fatalf("default dir = %q, want %q", got, want)
	}
	a.Provider = "codex"
	if got, want := a.dir("key"), filepath.Join("/home/u", attn.AttentionDir, "codex", "key"); got != want {
		t.Fatalf("codex dir = %q, want %q", got, want)
	}
}

func TestInspectCodexProjectHooksReadsOnlyTheCommittedProjectFile(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	// A user-global Codex hook file must not make a bare project look wired.
	global := filepath.Join(base, ".codex")
	if err := os.MkdirAll(global, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(global, "hooks.json"), []byte(`{"hooks":{"Stop":[{"hooks":[{"command":"oberth agent codex-hook"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "project")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := InspectCodexProjectHooks(root)
	if err != nil {
		t.Fatal(err)
	}
	if got.Present || got.Enabled {
		t.Fatalf("user-global Codex hooks were treated as project opt-in: %+v", got)
	}

	codexDir := filepath.Join(root, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hooks := filepath.Join(codexDir, "hooks.json")
	if err := os.WriteFile(hooks, []byte(`{"hooks":{"Interrupt":[{"hooks":[{"type":"command","command":"'/usr/bin/oberth' 'agent' 'codex-hook' '--project' '/tmp/demo'"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = InspectCodexProjectHooks(root)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Present || !got.Enabled || got.Path != hooks {
		t.Fatalf("committed Codex hooks not detected: %+v", got)
	}

	// A path that merely contains the name is not an invocation.
	if err := os.WriteFile(hooks, []byte(`{"hooks":{"Stop":[{"hooks":[{"command":"cat /tmp/codex-hook-notes"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = InspectCodexProjectHooks(root)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Present || got.Enabled {
		t.Fatalf("path containing codex-hook was treated as opt-in: %+v", got)
	}

	// Claude's own file never answers for Codex.
	if err := os.RemoveAll(codexDir); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(root, ".claude")
	if err := os.MkdirAll(claude, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claude, "settings.json"), []byte(`{"hooks":{"Stop":[{"hooks":[{"command":"oberth agent claude-hook"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = InspectCodexProjectHooks(root)
	if err != nil {
		t.Fatal(err)
	}
	if got.Present || got.Enabled {
		t.Fatalf("Claude settings were read as Codex hooks: %+v", got)
	}
}

func TestSummarizeAllDeliveriesAggregatesBothProviders(t *testing.T) {
	home := t.TempDir()
	worktree := "0a12d03a15d322c08e082efd"
	writeProviderLease(t, home, "claude", strings.Repeat("ab", 32), Lease{
		WorktreeID: worktree,
		Consumed:   true,
		Status:     "stopped",
		Reason:     "lease_expired",
		Expires:    time.Date(2026, 11, 20, 14, 30, 0, 0, time.UTC),
	})
	writeProviderLease(t, home, "codex", strings.Repeat("cd", 32), Lease{
		WorktreeID: worktree,
		Consumed:   false,
		Active:     true,
		Status:     "observing",
		Expires:    time.Date(2026, 11, 20, 14, 40, 0, 0, time.UTC),
	})
	writeProviderLease(t, home, "codex", strings.Repeat("ef", 32), Lease{
		WorktreeID: "someone-else",
		Consumed:   true,
		Status:     "stopped",
		Expires:    time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC),
	})

	claude, err := SummarizeDelivery(home, worktree)
	if err != nil {
		t.Fatal(err)
	}
	if claude.Sessions != 1 || claude.Consumed != 1 || claude.Active != 0 {
		t.Fatalf("Claude-only view = %+v", claude)
	}
	codex, err := SummarizeDeliveryFor(home, "codex", worktree)
	if err != nil {
		t.Fatal(err)
	}
	if codex.Sessions != 1 || codex.Unconsumed != 0 || codex.Active != 1 {
		t.Fatalf("Codex view = %+v", codex)
	}

	all, err := SummarizeAllDeliveries(home, worktree)
	if err != nil {
		t.Fatal(err)
	}
	if all.Sessions != 2 || all.Consumed != 1 || all.Unconsumed != 0 || all.Active != 1 {
		t.Fatalf("aggregate = %+v", all)
	}
	// The lease with the later expiry supplies the status, whichever host wrote it.
	if all.LastStatus != "observing" {
		t.Fatalf("last status = %q, want observing", all.LastStatus)
	}
}

func TestCodexSharesStopFeedbackActiveAnomalyPayload(t *testing.T) {
	relevance := .9
	got := feedback(runner.Output{
		Status: "continue", EventID: "event-codex", AttnRevision: "rev-codex",
		FreshUntil: time.Now().Add(time.Minute).Format(time.RFC3339Nano),
		Assessment: &attn.Assessment{TaskRelevant: &relevance},
		Request:    &runner.HILRequest{Events: []attn.Event{{Kind: attn.EventServiceFailed, Service: "web-store", RunID: "store-1", Reason: "start_failed", Port: 4173}}},
	})
	if got == nil {
		t.Fatal("feedback returned nil")
	}
	if !strings.Contains(got.Body, `"state_revision":"rev-codex"`) {
		t.Fatalf("state_revision missing: %s", got.Body)
	}
	for _, want := range []string{`"service":"web-store"`, `"reason":"start_failed"`, `"port":4173`} {
		if !strings.Contains(got.Body, want) {
			t.Fatalf("body missing %s: %s", want, got.Body)
		}
	}
}

func writeProviderLease(t *testing.T, home, provider, key string, lease Lease) {
	t.Helper()
	dir := filepath.Join(home, attn.AttentionDir, provider, key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(lease)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lease.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}
