package mcp_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func TestToolsListSchemaSizeBudget(t *testing.T) {
	five, _ := json.Marshal(mcp.ListToolsForTest(false))
	if len(five) > 4096 {
		t.Fatalf("5-tool tools/list JSON = %d bytes, want <= 4096", len(five))
	}
	two, _ := json.Marshal(mcp.ListToolsForTest(true))
	if len(two) > 1800 {
		t.Fatalf("read-only tools/list JSON = %d bytes, want <= 1800", len(two))
	}
	t.Logf("tools/list sizes: 5=%d 2=%d", len(five), len(two))
}

func TestToolAnnotationsExplicitFalse(t *testing.T) {
	for _, tool := range mcp.ListToolsForTest(false).Tools {
		a := tool.Annotations
		if a.ReadOnlyHint == nil || a.DestructiveHint == nil || a.IdempotentHint == nil || a.OpenWorldHint == nil {
			t.Fatalf("%s: missing annotation pointers %+v", tool.Name, a)
		}
	}
	restart := findTool(mcp.ListToolsForTest(false).Tools, "oberth_restart")
	if restart == nil || restart.Annotations.DestructiveHint == nil || !*restart.Annotations.DestructiveHint {
		t.Fatal("oberth_restart must set destructiveHint true")
	}
}

func findTool(tools []mcp.Tool, name string) *mcp.Tool {
	for i := range tools {
		if tools[i].Name == name {
			return &tools[i]
		}
	}
	return nil
}

func TestInspectCompactAndUnchanged(t *testing.T) {
	root := t.TempDir()
	mb := &mockBackend{inspectSnap: mcp.InspectSnapshot{World: sampleWorld(root, "rev1")}}
	s := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root})
	ctx := context.Background()

	res := callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root, "detail": "compact"})
	body := structured(t, res)
	if _, ok := body["healthy_services"]; !ok {
		t.Fatalf("want healthy_services collapse, got %v", body)
	}
	if lengthOf(body["services"]) != 1 {
		t.Fatalf("want one unhealthy full service, got %v", body["services"])
	}

	res = callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root, "since_revision": "rev1"})
	body = structured(t, res)
	if body["unchanged"] != true {
		t.Fatalf("want unchanged, got %v", body)
	}
}

func TestInspectWorktreesScope(t *testing.T) {
	s := mcp.NewServer(mcp.Options{Backend: &mockBackend{worktrees: mcp.WorktreesSnapshot{
		Worktrees: []mcp.WorktreeEntry{{Root: "/x"}},
	}}})
	res := callTool(t, s, context.Background(), "oberth_inspect", map[string]any{"scope": "worktrees"})
	body := structured(t, res)
	if body["scope"] != "worktrees" || body["state_inventory_error"] != nil {
		t.Fatalf("got %v", body)
	}
}

func TestWorktreesInventoryErrorReachesToolAndResource(t *testing.T) {
	const warning = "State branches unknown"
	s := mcp.NewServer(mcp.Options{Backend: &mockBackend{worktrees: mcp.WorktreesSnapshot{
		Worktrees: []mcp.WorktreeEntry{}, StateInventoryError: warning,
	}}})
	ctx := context.Background()
	res := callTool(t, s, ctx, "oberth_inspect", map[string]any{"scope": "worktrees"})
	if body := structured(t, res); body["state_inventory_error"] != warning || body["worktrees"] == nil {
		t.Fatalf("worktrees tool = %v", body)
	}
	r, err := mcp.ReadResourceForTest(s, ctx, "oberth://worktrees")
	if err != nil || len(r.Contents) != 1 {
		t.Fatalf("resource = %+v, %v", r, err)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(r.Contents[0].Text), &body); err != nil || body["state_inventory_error"] != warning {
		t.Fatalf("resource = %v, %v", body, err)
	}
}

func TestInspectDeltaReboundBlueprint(t *testing.T) {
	root := t.TempDir()
	mb := &mockBackend{inspectSnap: mcp.InspectSnapshot{World: sampleWorld(root, "rev1")}}
	s := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root})
	ctx := context.Background()
	svc := &mb.inspectSnap.World.Services[0]
	svc.Blueprint = &state.BlueprintComparison{Status: state.BlueprintDifferent, Revision: 1, Generation: 3, RunRevision: 1, RunGeneration: 1}
	args := map[string]any{"worktree": root, "detail": "delta"}
	callTool(t, s, ctx, "oberth_inspect", args)
	mb.inspectSnap.World.Revision = "rev2"
	svc.Blueprint.Generation++
	body := structured(t, callTool(t, s, ctx, "oberth_inspect", args))
	if !reflect.DeepEqual(body["changed_services"], []string{"api"}) {
		t.Fatalf("missed generation-only change: %+v", body)
	}
	data, err := json.Marshal(body["services"])
	if err != nil || !strings.Contains(string(data), `"generation":4`) {
		t.Fatalf("missing comparison: %s, %v", data, err)
	}
}

func TestInspectDeltaChangedServices(t *testing.T) {
	root := t.TempDir()
	mb := &mockBackend{inspectSnap: mcp.InspectSnapshot{World: sampleWorld(root, "rev1")}}
	s := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root})
	ctx := context.Background()
	callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root, "detail": "delta"})

	// A filtered inspect must not clobber the full-worktree baseline.
	callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root, "services": []string{"web"}, "detail": "compact"})

	mb.inspectSnap.World = sampleWorld(root, "rev2")
	p := 3001
	mb.inspectSnap.World.Services[0].PortActual = &p
	res := callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root, "detail": "delta"})
	body := structured(t, res)
	changed, ok := body["changed_services"].([]string)
	if !ok || len(changed) != 1 || changed[0] != "api" {
		t.Fatalf("changed_services = %#v, want [api] only", body["changed_services"])
	}
}

func TestInspectAllHealthyNonNilServicesAndSingleNotesRead(t *testing.T) {
	root := t.TempDir()
	mb := &mockBackend{
		inspectSnap: mcp.InspectSnapshot{
			World: runtimecore.World{
				Schema: runtimecore.WorldSchema, Revision: "r1",
				Coverage: runtimecore.CoverageObservable, Health: runtimecore.WorldHealthy,
				Worktree: runtimecore.WorldIdentity{Root: root, Identity: "wt_ok", Branch: "feat/x", Group: "g1"},
				Services: []runtimecore.ServiceRuntime{
					{Name: "api", State: runtimecore.ServiceReady, Ready: true, Running: true},
				},
			},
		},
	}
	s := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root})
	res := callTool(t, s, context.Background(), "oberth_inspect", map[string]any{"worktree": root})
	if res.IsError {
		t.Fatalf("unexpected error: %+v", res)
	}
	if mb.liveNotesCalls.Load() != 1 {
		t.Fatalf("LiveNotes calls = %d, want 1", mb.liveNotesCalls.Load())
	}
	if !strings.Contains(res.Content[0].Text, `"services":[]`) {
		t.Fatalf("want non-nil empty services JSON array, got %s", res.Content[0].Text)
	}
	body := structured(t, res)
	wt, ok := body["worktree"].(map[string]any)
	if !ok || wt["identity"] != "wt_ok" || wt["branch"] != "feat/x" || wt["manifest_present"] != true {
		t.Fatalf("worktree metadata = %#v", body["worktree"])
	}
}

func TestInspectHealthyWithDriftsIncludesDiagnosis(t *testing.T) {
	root := t.TempDir()
	w := runtimecore.World{
		Schema: runtimecore.WorldSchema, Revision: "r1",
		Coverage: runtimecore.CoverageObservable, Health: runtimecore.WorldHealthy,
		Diagnosis: runtimecore.CausalDiagnosis{
			Healthy: true,
			Drifts:  []runtimecore.Drift{{Kind: runtimecore.DriftCodeStale, Severity: runtimecore.SeverityWarning, Summary: "drift"}},
		},
	}
	s := mcp.NewServer(mcp.Options{Backend: &mockBackend{inspectSnap: mcp.InspectSnapshot{World: w}}, PinnedWorktree: root})
	res := callTool(t, s, context.Background(), "oberth_inspect", map[string]any{"worktree": root})
	body := structured(t, res)
	if _, ok := body["diagnosis"]; !ok {
		t.Fatalf("want diagnosis when drifts present even with healthy status, got %v", body)
	}
}

func TestInspectUsageCountsSharedDownstreamOnce(t *testing.T) {
	root := t.TempDir()
	w := runtimecore.World{
		Schema: runtimecore.WorldSchema, Revision: "r1",
		Coverage: runtimecore.CoverageObservable, Health: runtimecore.WorldBroken,
		Diagnosis: runtimecore.CausalDiagnosis{RootCauses: []runtimecore.RootCause{
			{Service: "billing", Impacted: []string{"store", "invoices"}},
			{Service: "pricing", Impacted: []string{"store", "catalog"}},
		}},
	}
	var usage mcp.ToolUsage
	s := mcp.NewServer(mcp.Options{
		Backend:        &mockBackend{inspectSnap: mcp.InspectSnapshot{World: w}},
		PinnedWorktree: root,
		OnToolCall:     func(u mcp.ToolUsage) { usage = u },
	})
	callTool(t, s, context.Background(), "oberth_inspect", map[string]any{"worktree": root})
	if usage.RootCauses != 2 || usage.ImpactedCount != 3 {
		t.Fatalf("usage = %+v, want two causes and three distinct downstream services", usage)
	}
}

func TestInspectEmitsPortConflicts(t *testing.T) {
	root := t.TempDir()
	w := runtimecore.World{
		Schema: runtimecore.WorldSchema, Revision: "r1",
		Coverage: runtimecore.CoverageObservable, Health: runtimecore.WorldBroken,
		Diagnosis: runtimecore.CausalDiagnosis{Healthy: false, Summary: "1 declared port conflict(s) detected"},
	}
	mb := &mockBackend{
		inspectSnap: mcp.InspectSnapshot{
			World: w,
			PortConflicts: []mcp.PortConflict{
				{Port: 3000, Service: "ztnet", Source: "docker-compose.yml", HolderPID: 206, HolderCmd: "python3 -m http.server 3000", HolderScope: "external_host"},
			},
		},
	}
	s := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root})
	res := callTool(t, s, context.Background(), "oberth_inspect", map[string]any{"worktree": root})
	body := structured(t, res)
	if lengthOf(body["port_conflicts"]) != 1 {
		t.Fatalf("port_conflicts = %#v, want 1 conflict", body["port_conflicts"])
	}
}

func TestInspectResolvesShortWorktreeBasename(t *testing.T) {
	mainDir := t.TempDir()
	peerDir := filepath.Join(t.TempDir(), "ztnet-peer")
	if err := os.MkdirAll(peerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mb := &mockBackend{
		worktrees: mcp.WorktreesSnapshot{
			Worktrees: []mcp.WorktreeEntry{
				{Root: mainDir, Identity: "wt_main", Branch: "main", Exists: true},
				{Root: peerDir, Identity: "wt_peer", Branch: "feat/peer", Exists: true},
			},
		},
		inspectSnap: mcp.InspectSnapshot{
			WorktreeRoot: peerDir,
			Branch:       "feat/peer",
			World: runtimecore.World{
				Schema: runtimecore.WorldSchema, Revision: "r1",
				Coverage: runtimecore.CoverageObservable, Health: runtimecore.WorldIdle,
			},
		},
	}
	s := mcp.NewServer(mcp.Options{Backend: mb, DefaultWorktree: mainDir})
	res := callTool(t, s, context.Background(), "oberth_inspect", map[string]any{"worktree": "ztnet-peer"})
	if res.IsError {
		t.Fatalf("oberth_inspect(worktree='ztnet-peer') returned error: %+v", res)
	}
	body := structured(t, res)
	wt, ok := body["worktree"].(map[string]any)
	if !ok || wt["root"] != peerDir {
		t.Fatalf("resolved worktree = %#v, want root=%q", body["worktree"], peerDir)
	}
}

func TestLogsDefaultsAndUnknownField(t *testing.T) {
	root := t.TempDir()
	mb := &mockBackend{logsSnap: mcp.LogsSnapshot{Lines: []string{"err line"}}}
	s := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root})
	ctx := context.Background()
	res := callTool(t, s, ctx, "oberth_logs", map[string]any{"service": "api"})
	body := structured(t, res)
	if body["run"] != "current" || body["mode"] != "first_error" || lengthOf(body["lines"]) != 1 {
		t.Fatalf("defaults wrong: %v", body)
	}
	bad := callToolRaw(t, s, ctx, "oberth_logs", json.RawMessage(`{"service":"api","extra":true}`))
	if !bad.IsError {
		t.Fatal("want unknown field rejection")
	}
}

func TestToolValidationAndGuards(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	nilSrv := mcp.NewServer(mcp.Options{PinnedWorktree: root})
	if res := callTool(t, nilSrv, ctx, "oberth_inspect", map[string]any{}); !res.IsError {
		t.Fatal("want error when backend is nil")
	}

	mb := &mockBackend{}
	s := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root})
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"oberth_inspect", map[string]any{"scope": "bogus"}},
		{"oberth_inspect", map[string]any{"detail": "bogus"}},
		{"oberth_logs", map[string]any{"service": "api", "mode": "bogus"}},
		{"oberth_up", map[string]any{"wait": false, "wait_timeout": "5s"}},
		{"oberth_up", map[string]any{"wait_timeout": "-1s"}},
		{"oberth_restart", map[string]any{"wait": false, "wait_timeout": "5s"}},
		{"oberth_restart", map[string]any{"wait_timeout": "not-a-duration"}},
		{"oberth_restart", map[string]any{"all": true, "services": []string{"api"}}},
	} {
		res := callTool(t, s, ctx, tc.tool, tc.args)
		if !res.IsError {
			t.Fatalf("%s(%v) should fail validation", tc.tool, tc.args)
		}
	}

	// Read-only mode must refuse mutations.
	ro := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root, ReadOnly: true})
	for _, tool := range []string{"oberth_up", "oberth_restart", "oberth_down"} {
		if res := callTool(t, ro, ctx, tool, map[string]any{}); !res.IsError {
			t.Fatalf("read-only %s should be refused", tool)
		}
	}

	// Progress callback must be nil when client supplies no progressToken.
	callTool(t, s, ctx, "oberth_up", map[string]any{})
	callTool(t, s, ctx, "oberth_restart", map[string]any{"all": true})
	if !mb.lastUpProgNil || !mb.lastRestartProgNil {
		t.Fatalf("want nil progress callback without token: up=%v restart=%v", mb.lastUpProgNil, mb.lastRestartProgNil)
	}

	// Down must canonicalize explicit worktree path.
	unclean := filepath.Join(root, "sub", "..")
	callTool(t, s, ctx, "oberth_down", map[string]any{"worktree": unclean})
	if mb.lastDown.WorktreeRoot != root {
		t.Fatalf("down worktree = %q, want canonical %q", mb.lastDown.WorktreeRoot, root)
	}
}

func TestUpProgressTokenNoPanic(t *testing.T) {
	root := t.TempDir()
	s := mcp.NewServer(mcp.Options{Backend: &mockBackend{}, PinnedWorktree: root})
	_, err := s.InvokeTool(context.Background(), mcp.CallToolParams{
		Name: "oberth_up",
		Meta: &mcp.CallToolMeta{ProgressToken: "tok"},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestUpDefaultsWaitAndRejectsReplace(t *testing.T) {
	root := t.TempDir()
	mb := &mockBackend{}
	s := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root})
	ctx := context.Background()
	callTool(t, s, ctx, "oberth_up", map[string]any{})
	if mb.upCalls.Load() != 1 {
		t.Fatalf("up calls = %d", mb.upCalls.Load())
	}
	if mb.lastUpBlueprint {
		t.Fatal("default up must use the local manifest")
	}
	callTool(t, s, ctx, "oberth_up", map[string]any{"blueprint": true})
	if !mb.lastUpBlueprint {
		t.Fatal("explicit blueprint selection lost")
	}
	bad := callToolRaw(t, s, ctx, "oberth_up", json.RawMessage(`{"replace":true}`))
	if !bad.IsError {
		t.Fatal("want replace rejected")
	}
}

func TestRestartMutualExclusion(t *testing.T) {
	root := t.TempDir()
	s := mcp.NewServer(mcp.Options{Backend: &mockBackend{}, PinnedWorktree: root})
	ctx := context.Background()
	bad := callTool(t, s, ctx, "oberth_restart", map[string]any{"run_id": "r1", "services": []string{"api"}})
	if !bad.IsError {
		t.Fatal("want mutual exclusion")
	}
}

func TestDownMutualExclusion(t *testing.T) {
	root := t.TempDir()
	s := mcp.NewServer(mcp.Options{Backend: &mockBackend{}, PinnedWorktree: root})
	ctx := context.Background()
	res := callTool(t, s, ctx, "oberth_down", map[string]any{"worktree": root, "identity": "wt_x"})
	if !res.IsError {
		t.Fatal("want worktree vs identity exclusion")
	}
}

func TestPiggybackAlertsDeduplicateByContentAcrossRevisions(t *testing.T) {
	root := t.TempDir()
	mb := &mockBackend{
		inspectSnap: mcp.InspectSnapshot{World: runtimecore.World{Revision: "r1", Health: runtimecore.WorldHealthy, Services: []runtimecore.ServiceRuntime{{Name: "api", State: runtimecore.ServiceReady, Ready: true}}}},
		liveNotes: attn.LiveNotesDocument{
			WorldRevision: "wr1",
			Notes:         []attn.LiveNote{{ID: "n1", Status: "open", Severity: "high", Summary: "boom", WorldRevision: "wr1"}},
		},
	}
	s := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root})
	ctx := context.Background()
	res1 := callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root})
	b1 := structured(t, res1)
	if _, ok := b1["alerts"]; !ok {
		t.Fatal("want alerts first call")
	}
	res2 := callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root})
	b2 := structured(t, res2)
	if _, ok := b2["alerts"]; ok {
		t.Fatal("want zero alerts on repeat")
	}
	// An unrelated world revision move with identical finding content must NOT spam.
	mb.liveNotes.WorldRevision = "wr2"
	mb.liveNotes.Notes[0].WorldRevision = "wr2"
	res3 := callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root})
	b3 := structured(t, res3)
	if _, ok := b3["alerts"]; ok {
		t.Fatal("want zero alerts when only world_revision moved")
	}
	// Substantive finding content change DOES re-emit once.
	mb.liveNotes.Notes[0].Summary = "crashed with exit code 2"
	res4 := callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root})
	b4 := structured(t, res4)
	if _, ok := b4["alerts"]; !ok {
		t.Fatal("want alerts after substantive finding change")
	}
}

func TestPiggybackAlertsSurfaceHumanDecisionFlag(t *testing.T) {
	root := t.TempDir()
	mb := &mockBackend{
		inspectSnap: mcp.InspectSnapshot{World: runtimecore.World{Revision: "r1", Health: runtimecore.WorldBroken}},
		liveNotes: attn.LiveNotesDocument{
			WorldRevision: "wr1",
			Notes: []attn.LiveNote{{
				ID: "n1", Status: "open", Severity: "high", Summary: "port held by foreign process",
				Safety: "human_decision", WorldRevision: "wr1", Command: "oberth status",
			}},
		},
	}
	s := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root})
	ctx := context.Background()
	res := callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root})
	alerts, ok := structured(t, res)["alerts"].([]mcp.Alert)
	if !ok || len(alerts) != 1 {
		t.Fatalf("alerts = %#v", res)
	}
	if !alerts[0].NeedsHuman || alerts[0].Command != "oberth status" {
		t.Fatalf("alert = %+v", alerts[0])
	}
	if _, ok := structured(t, callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root}))["alerts"]; ok {
		t.Fatal("want no duplicate after delivery")
	}
}

func TestPiggybackAlertsTruncateUTF8AndBoundTotal(t *testing.T) {
	root := t.TempDir()
	longSummary := strings.Repeat("错误", 400) // 2400 bytes of multi-byte UTF-8
	longErr := strings.Repeat("日志", 200)     // 1200 bytes
	mb := &mockBackend{
		inspectSnap: mcp.InspectSnapshot{World: runtimecore.World{Revision: "r1", Health: runtimecore.WorldHealthy}},
		liveNotes: attn.LiveNotesDocument{
			WorldRevision: "wr1",
			Notes: []attn.LiveNote{
				{ID: "n1", Status: "open", Severity: "critical", Summary: longSummary, FirstError: longErr, WorldRevision: "wr1"},
			},
		},
	}
	s := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root})
	res := callTool(t, s, context.Background(), "oberth_inspect", map[string]any{"worktree": root})
	body := structured(t, res)
	alerts, ok := body["alerts"].([]mcp.Alert)
	if !ok || len(alerts) != 1 {
		t.Fatalf("alerts = %#v, want 1", body["alerts"])
	}
	if len(alerts[0].Summary) > 240 || !utf8.ValidString(alerts[0].Summary) {
		t.Fatalf("summary len=%d valid=%v", len(alerts[0].Summary), utf8.ValidString(alerts[0].Summary))
	}
	if len(alerts[0].FirstError) > 180 || !utf8.ValidString(alerts[0].FirstError) {
		t.Fatalf("first_error len=%d valid=%v", len(alerts[0].FirstError), utf8.ValidString(alerts[0].FirstError))
	}
}

func callTool(t *testing.T, s *mcp.Server, ctx context.Context, name string, args map[string]any) mcp.CallToolResult {
	t.Helper()
	raw, _ := json.Marshal(args)
	return callToolRaw(t, s, ctx, name, raw)
}

func callToolRaw(t *testing.T, s *mcp.Server, ctx context.Context, name string, raw json.RawMessage) mcp.CallToolResult {
	t.Helper()
	res, err := s.InvokeTool(ctx, mcp.CallToolParams{Name: name, Arguments: raw})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func structured(t *testing.T, res mcp.CallToolResult) map[string]any {
	t.Helper()
	m, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("structured type %T", res.StructuredContent)
	}
	return m
}

func lengthOf(v any) int {
	if v == nil {
		return 0
	}
	val := reflect.ValueOf(v)
	if val.Kind() == reflect.Slice {
		return val.Len()
	}
	return 0
}

func TestClassifyErrorNextTool(t *testing.T) {
	env := mcp.ClassifyError(&mcp.CodedError{Code: "not_found", Message: "x"})
	if env.NextTool != "oberth_inspect" || env.Category != "refusal" {
		t.Fatalf("env = %+v", env)
	}
}

func TestInspectManifestlessFieldsAndNoSelfLoopNextTool(t *testing.T) {
	root := t.TempDir()
	mb := &mockBackend{
		inspectSnap: mcp.InspectSnapshot{
			World: runtimecore.World{
				Schema: runtimecore.WorldSchema, Revision: "r-ml",
				Coverage: runtimecore.CoverageObservable, Health: runtimecore.WorldIdle,
				Worktree: runtimecore.WorldIdentity{Root: root, Identity: "wt_ml", Group: "demo"},
			},
			ManifestMissing: true,
			UnownedPorts:    []mcp.UnownedPort{{Port: 8000, PID: 4242, Command: "python app.py"}},
			DeclaredCandidates: []mcp.DeclaredCandidate{
				{Name: "web", Cmd: "npm run dev", Port: 3000, Source: "package.json#scripts.dev"},
			},
			Guidance: "No oberth.yaml yet.",
		},
	}
	s := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: root})
	ctx := context.Background()

	res := callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root})
	if res.IsError {
		t.Fatalf("unexpected error: %+v", res)
	}
	body := structured(t, res)
	wt, _ := body["worktree"].(map[string]any)
	if wt["manifest_present"] != false {
		t.Fatalf("manifest_present = %#v, want false", wt["manifest_present"])
	}
	if lengthOf(body["unowned_ports"]) != 1 {
		t.Fatalf("unowned_ports = %#v, want 1", body["unowned_ports"])
	}
	if lengthOf(body["declared_candidates"]) != 1 {
		t.Fatalf("declared_candidates = %#v, want 1", body["declared_candidates"])
	}
	if body["guidance"] != "No oberth.yaml yet." {
		t.Fatalf("guidance = %#v", body["guidance"])
	}

	// If oberth_inspect itself returns not_found, it must not self-loop via next_tool="oberth_inspect".
	mb.inspectErr = &mcp.CodedError{Code: "not_found", Message: "missing path"}
	errRes := callTool(t, s, ctx, "oberth_inspect", map[string]any{"worktree": root})
	if !errRes.IsError {
		t.Fatalf("expected error result")
	}
	errBody := structured(t, errRes)
	env, ok := errBody["error"].(mcp.ErrorEnvelope)
	if !ok {
		t.Fatalf("error body type = %T (%#v)", errBody["error"], errBody["error"])
	}
	if env.NextTool != "" {
		t.Fatalf("oberth_inspect must not suggest itself as next_tool, got %+v", env)
	}

	// Another tool returning not_found still suggests oberth_inspect.
	mb.logsErr = &mcp.CodedError{Code: "not_found", Message: "unknown service"}
	logsErrRes := callTool(t, s, ctx, "oberth_logs", map[string]any{"service": "nope", "worktree": root})
	if !logsErrRes.IsError {
		t.Fatalf("expected logs error")
	}
	logsEnv, _ := structured(t, logsErrRes)["error"].(mcp.ErrorEnvelope)
	if logsEnv.NextTool != "oberth_inspect" {
		t.Fatalf("oberth_logs not_found next_tool = %q, want oberth_inspect", logsEnv.NextTool)
	}
}
