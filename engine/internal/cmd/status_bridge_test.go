package cmd

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

// The link has four states, and the order between them is the contract: a live
// lease beats "wired", and an offline runtime service is offline whatever the
// project's hook settings say.
func TestBridgeStateNamesTheLink(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bridge *statusBridge
		want   string
	}{
		{"no bridge at all", nil, "offline"},
		{"no runtime service", &statusBridge{}, "offline"},
		{"a live hook lease", &statusBridge{RuntimeOnline: true, HookActive: 1}, "active"},
		{"a subscriber", &statusBridge{RuntimeOnline: true, RuntimeSubscribers: 2}, "active"},
		{"a followed observation", &statusBridge{RuntimeOnline: true, ArtifactObservedAfter: true}, "active"},
		{"hooks wired, nothing moving", &statusBridge{RuntimeOnline: true, HooksEnabled: true}, "ready"},
		{"hooks not wired", &statusBridge{RuntimeOnline: true, HooksPresent: true}, "unwired"},
		{"wired but no runtime service", &statusBridge{HooksEnabled: true, HookActive: 1}, "offline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.bridge.BridgeState(); got != tc.want {
				t.Fatalf("BridgeState() = %q, want %q", got, tc.want)
			}
		})
	}
}

// The link line says each hop in words and shapes. Every number in it comes
// from the bridge's own fields, which the collector fills from real reads.
func TestBridgeLinkLineShowsEachHop(t *testing.T) {
	noColor(t)
	online := &statusBridge{
		RuntimeOnline: true, Scanner: "scanning", RuntimeScans: 12,
		HooksEnabled: true, HookActive: 1, HookConsumed: 3,
	}
	line := online.linkLine()
	for _, want := range []string{
		"Worktree", "Runtime (scanning, 12 scans)", "Agent (observing, 3 delivered)",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("link line = %q, want %q", line, want)
		}
	}
	if strings.Contains(line, "runtime service run") {
		t.Errorf("a working link still offered a fix: %q", line)
	}
}

// An offline runtime service is named as such and carries the one command that
// starts one — never an autostart behind the reader's back.
func TestBridgeLinkLineOffersTheStartCommand(t *testing.T) {
	noColor(t)
	line := (&statusBridge{Scanner: "offline"}).linkLine()
	if !strings.Contains(line, "Runtime (offline)") {
		t.Fatalf("link line = %q, want the offline runtime service", line)
	}
	if !strings.Contains(line, "`oberth runtime service run -d`") {
		t.Fatalf("link line = %q, want the exact start command", line)
	}
}

// A runtime service that is up while the project has no committed hook wiring
// is the "unwired" state, and that is the one the agent end has to say.
func TestBridgeLinkLineOffersTheWiringCommand(t *testing.T) {
	noColor(t)
	line := (&statusBridge{
		RuntimeOnline: true, Scanner: "parked", RuntimeScans: 1,
		HooksPresent: true,
	}).linkLine()
	for _, want := range []string{
		"Agent (not wired, 0 delivered)", "print-config",
		"Runtime (parked, 1 scan)",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("link line = %q, want %q", line, want)
		}
	}
}

// A wired project whose hooks exist but have not fired yet says "wired", not
// "observing": the word must not promise a session that is not there.
func TestBridgeAgentEndSeparatesWiredFromObserving(t *testing.T) {
	noColor(t)
	wired := (&statusBridge{RuntimeOnline: true, HooksEnabled: true}).linkLine()
	if !strings.Contains(wired, "Agent (wired, 0 delivered)") {
		t.Fatalf("link line = %q, want wired", wired)
	}
	observing := (&statusBridge{RuntimeOnline: true, HooksEnabled: true, HookActive: 2, HookConsumed: 5}).linkLine()
	if !strings.Contains(observing, "Agent (observing, 5 delivered)") {
		t.Fatalf("link line = %q, want observing with its deliveries", observing)
	}
}

// The help line is a pure reduction of the document, so every count it prints
// is one the same document carries.
func TestProjectHelpSummaryCountsDocumentFacts(t *testing.T) {
	doc := statusScopeFixture()
	drifting := true
	doc.Worktree.Services[0].CodeChangedSinceStart = &drifting
	doc.Diagnosis = &runtimecore.CausalDiagnosis{
		RootCauses: []runtimecore.RootCause{{Service: "db"}},
	}
	doc.notesSummary = attn.NotesSummary{Active: 2, Critical: 1, High: 1}
	doc.bridge = &statusBridge{
		NotesResolved: 3, HookConsumed: 4, AttnAssessments: 5, AttnEnabled: true,
	}

	help := projectHelpSummary(doc)
	if help.Running != 2 || help.Declared != 4 {
		t.Fatalf("services = %d/%d, want 2/4", help.Running, help.Declared)
	}
	if help.Drifts != 1 || help.Failures != 1 || help.RootCauses != 1 {
		t.Fatalf("drifts/failures/root causes = %d/%d/%d, want 1/1/1", help.Drifts, help.Failures, help.RootCauses)
	}
	if help.NotesOpen != 2 || help.NotesResolved != 3 {
		t.Fatalf("notes = %d open / %d resolved, want 2/3", help.NotesOpen, help.NotesResolved)
	}
	if help.Delivered != 4 || help.Assessments != 5 || !help.TriageOn {
		t.Fatalf("attention = %+v, want 4 delivered, 5 assessments, triage on", help)
	}

	line := help.String()
	for _, want := range []string{
		"2/4 services running", "1 failure", "1 root cause", "1 drift",
		"notes 2 open / 3 resolved", "4 delivered", "triage 5 assessments",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("help line = %q, want %q", line, want)
		}
	}
}

// The zero counts still print: a missing "0 failures" would read as "not
// checked", and the optional counts stay quiet when there is nothing to say.
func TestProjectHelpSummaryKeepsZeroesAndDropsEmptyOptionals(t *testing.T) {
	noColor(t)
	clean := statusDocument{Worktree: state.Group{Services: []state.Service{{Name: "api", Running: true}}}}
	line := projectHelpSummary(clean).String()
	for _, want := range []string{"0 failures", "0 root causes", "notes 0 open / 0 resolved", "triage off"} {
		if !strings.Contains(line, want) {
			t.Errorf("help line = %q, want %q", line, want)
		}
	}
	for _, absent := range []string{"auto port", "ad-hoc", "drift"} {
		if strings.Contains(line, absent) {
			t.Errorf("help line = %q, want no %q when there is none", line, absent)
		}
	}
}

// The bridge is a human-screen fact. It must not appear in either JSON
// document, because both are documented shapes and adding a field would be a
// silent contract change.
func TestBridgeNeverReachesTheJSONDocuments(t *testing.T) {
	doc := statusScopeFixture()
	doc.bridge = &statusBridge{RuntimeOnline: true, HooksEnabled: true, HookConsumed: 2}

	full, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	brief, err := json.Marshal(briefStatusFrom(doc))
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{"full": string(full), "brief": string(brief)} {
		for _, absent := range []string{"bridge", "RuntimeOnline", "runtime_online", "HookConsumed"} {
			if strings.Contains(raw, absent) {
				t.Errorf("%s document contains %q: %s", name, absent, raw)
			}
		}
	}
}

// A full status read prints the link and help lines; --brief is the runtime
// facts only and must not pay for them, in bytes or in a dial.
func TestPrintStatusShowsTheBridgeOnlyInTheFullView(t *testing.T) {
	noColor(t)
	doc := statusScopeFixture()
	doc.bridge = &statusBridge{
		RuntimeOnline: true, Scanner: "scanning", RuntimeScans: 7,
		HooksEnabled: true, HookActive: 1, HookConsumed: 2,
	}

	full := captureStdout(t, func() { printStatus(doc) })
	for _, want := range []string{"link", "help", "Runtime (scanning, 7 scans)", "Agent (observing, 2 delivered)"} {
		if !strings.Contains(full, want) {
			t.Errorf("full status is missing %q:\n%s", want, full)
		}
	}

	brief := captureStdout(t, func() { printStatusBrief(doc) })
	for _, absent := range []string{"link", "help", "Runtime (scanning"} {
		if strings.Contains(brief, absent) {
			t.Errorf("brief status contains %q:\n%s", absent, brief)
		}
	}
}

// A document built by hand has no bridge, so the block is simply absent rather
// than a line of zeroes.
func TestPrintStatusLinkStaysSilentWithoutABridge(t *testing.T) {
	noColor(t)
	out := captureStdout(t, func() { printStatus(statusScopeFixture()) })
	if strings.Contains(out, "Runtime (") || strings.Contains(out, "services running · ") {
		t.Fatalf("a bridgeless document printed link facts:\n%s", out)
	}
}

// The collector must not autostart anything: with the runtime service look
// disabled it reports the disabled state and stops.
func TestCollectStatusBridgeNeverStartsARuntimeService(t *testing.T) {
	prev := noRuntimeServiceFlag
	noRuntimeServiceFlag = true
	t.Cleanup(func() { noRuntimeServiceFlag = prev })

	bridge := collectStatusBridge(context.Background(), statusDocument{})
	if bridge.RuntimeOnline {
		t.Fatal("the bridge reported an online runtime service it did not dial")
	}
	if bridge.Scanner != "offline" {
		t.Fatalf("scanner = %q, want offline when the look is disabled", bridge.Scanner)
	}
	if got := bridge.BridgeState(); got != "offline" {
		t.Fatalf("BridgeState() = %q, want offline", got)
	}
}

// buildStatusDocument stays cheap for --json, --brief and runtime inspect: it
// leaves doc.bridge nil until the human status or watch path asks for it. Once
// collected with no runtime service on this machine, the bridge reports the
// honest offline state and prints link/help lines.
func TestBuildStatusDocumentLeavesBridgeNilUntilCollected(t *testing.T) {
	dir := demoManifest(t)
	prev := noRuntimeServiceFlag
	noRuntimeServiceFlag = true
	t.Cleanup(func() { noRuntimeServiceFlag = prev })
	blindObservation(t)

	doc, err := buildStatusDocument(context.Background(), dir, false, nil)
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if doc.bridge != nil {
		t.Fatalf("buildStatusDocument eagerly populated bridge = %+v, want nil for --json/--brief cost isolation", doc.bridge)
	}

	doc.bridge = collectStatusBridge(context.Background(), doc)
	if doc.bridge == nil || doc.bridge.RuntimeOnline || doc.bridge.Scanner != "offline" {
		t.Fatalf("bridge = %+v, want the offline read", doc.bridge)
	}

	noColor(t)
	out := captureStdout(t, func() { printStatus(doc) })
	for _, want := range []string{"link", "help", "Runtime (offline)", "0/1 services running"} {
		if !strings.Contains(out, want) {
			t.Errorf("status output is missing %q:\n%s", want, out)
		}
	}
}
