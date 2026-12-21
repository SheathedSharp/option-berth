package model

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

func TestNoteTriageOptionsBySafetyAndKind(t *testing.T) {
	world := triageWorld()
	cases := []struct {
		name   string
		target TargetFinding
		want   []string
	}{
		{
			name:   "human decision foreign port omits inspect_logs and restart",
			target: TargetFinding{Service: "webhooks", Kind: runtimecore.DriftPortOccupied, Safety: runtimecore.SafetyHumanDecision},
			want:   []string{"ask_user_for_context", "continue_without_action"},
		},
		{
			name:   "local restart offers restart_service",
			target: TargetFinding{Service: "orders", Kind: runtimecore.DriftManifestStale, Safety: runtimecore.SafetyLocalRestart},
			want:   []string{"continue_without_action", "inspect_logs", "restart_service"},
		},
		{
			name:   "crash loop offers ask_user_for_context without restart",
			target: TargetFinding{Service: "pricing", Kind: runtimecore.DriftRepeatedCrash, Safety: runtimecore.SafetyReadOnly},
			want:   []string{"ask_user_for_context", "continue_without_action", "inspect_logs"},
		},
		{
			name:   "read only offers inspect_logs and continue",
			target: TargetFinding{Service: "api", Kind: runtimecore.DriftServiceCrashed, Safety: runtimecore.SafetyReadOnly},
			want:   []string{"continue_without_action", "inspect_logs"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NoteTriageOptions(tc.target, world)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("NoteTriageOptions = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEvaluateNoteSendsRedactedTargetFocusAndDeps(t *testing.T) {
	world := triageWorld()
	world.Services = []runtimecore.ServiceRuntime{
		{Name: "db", State: runtimecore.ServiceReady},
		{Name: "api", State: runtimecore.ServiceCrashed, DependsOn: []string{"db"}},
		{Name: "web", State: runtimecore.ServiceBlockedByDep, DependsOn: []string{"api"}},
	}

	var captured map[string]any
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &captured)
		_, _ = w.Write([]byte(`{"model":"jev-test","answers":{"task_relevant":{"type":"noul","noul":0.95},"needs_human":{"type":"noul","noul":0.2},"urgency":{"type":"score","score":0.85},"next_option":{"type":"choice","choice":"inspect_logs","confidence":0.9,"probabilities":{"inspect_logs":0.9,"continue_without_action":0.1}}}}`))
	}))
	defer server.Close()

	client := Client{
		Endpoint: server.URL, APIKey: "k", Model: "jev-test",
		Protocol: ProtocolDecisions, IncludeErrorLine: true, HTTPClient: server.Client(),
	}
	target := TargetFinding{
		Service:    "api",
		Kind:       runtimecore.DriftServiceCrashed,
		Severity:   runtimecore.SeverityCritical,
		Safety:     runtimecore.SafetyReadOnly,
		Impacted:   []string{"web"},
		FirstError: "panic: token=secret123 in /Users/bob/app/.env",
	}
	// Empty Task verifies fallback task summary is populated; undeclared service
	// name in TaskContext.Services must be filtered out before sending.
	res, err := client.EvaluateNote(context.Background(), world, target, TaskContext{
		Services: []string{"web", "/Users/bob/secret-path", "undeclared"},
	})
	if err != nil {
		t.Fatalf("EvaluateNote: %v", err)
	}
	if res.NextOption != "inspect_logs" || res.TaskRelevant != 0.95 {
		t.Fatalf("result = %+v", res)
	}

	rawCaptured, _ := json.Marshal(captured)
	wire := string(rawCaptured)
	if strings.Contains(wire, "secret123") || strings.Contains(wire, "/Users/bob") || strings.Contains(wire, "undeclared") {
		t.Fatalf("private or undeclared data leaked into wire payload: %s", wire)
	}
	stateObj, _ := captured["state"].(map[string]any)
	if taskStr, _ := stateObj["task"].(string); strings.TrimSpace(taskStr) == "" {
		t.Fatalf("fallback task summary was not sent: %+v", stateObj)
	}
	focused, _ := stateObj["focused_services"].([]any)
	if len(focused) != 1 || focused[0] != "web" {
		t.Fatalf("focused_services = %+v, want [web]", focused)
	}
	deps, _ := stateObj["service_deps"].(map[string]any)
	if len(deps) != 2 {
		t.Fatalf("service_deps = %+v, want api and web edges", deps)
	}
	targetObj, _ := stateObj["target"].(map[string]any)
	if targetObj["service"] != "api" || targetObj["safety"] != runtimecore.SafetyReadOnly {
		t.Fatalf("target = %+v", targetObj)
	}
	if firstErr, _ := targetObj["first_error"].(string); !strings.Contains(firstErr, "<redacted>") || !strings.Contains(firstErr, "<path>") {
		t.Fatalf("target.first_error not redacted: %q", firstErr)
	}
}

func TestEvaluateNoteOmitsTargetFirstErrorWhenDisabled(t *testing.T) {
	var wire string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		wire = string(raw)
		body, _ := json.Marshal(`{"task_relevant":0.9,"needs_human":0.8,"urgency":0.7,"next_option":"ask_user_for_context","confidence":0.9,"probabilities":{"ask_user_for_context":0.9,"continue_without_action":0.1},"summary":"Ask before touching foreign listener."}`)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + string(body) + `}}]}`))
	}))
	defer server.Close()

	client := Client{
		Endpoint: server.URL, APIKey: "k", Model: "gpt-test",
		Protocol: ProtocolOpenAIChat, IncludeErrorLine: false, HTTPClient: server.Client(),
	}
	target := TargetFinding{
		Service: "webhooks", Kind: runtimecore.DriftPortOccupied,
		Safety: runtimecore.SafetyHumanDecision, PortHolderKind: "foreign",
		FirstError: "bind: address already in use",
	}
	res, err := client.EvaluateNote(context.Background(), triageWorld(), target, TaskContext{Task: "Focus on orders"})
	if err != nil {
		t.Fatalf("EvaluateNote: %v", err)
	}
	if res.NextOption != "ask_user_for_context" {
		t.Fatalf("result = %+v", res)
	}
	if strings.Contains(wire, "address already in use") {
		t.Fatalf("first_error leaked when IncludeErrorLine=false: %s", wire)
	}
}

func TestEvaluateNoteCarriesRedactedSemanticContextAndAntiDAGPrompt(t *testing.T) {
	world := triageWorld()
	var captured map[string]any
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &captured)
		_, _ = w.Write([]byte(`{"model":"jev-test","answers":{"task_relevant":{"type":"noul","noul":0.92},"needs_human":{"type":"noul","noul":0.1},"urgency":{"type":"score","score":0.8},"next_option":{"type":"choice","choice":"inspect_logs","confidence":0.9,"probabilities":{"inspect_logs":0.9,"continue_without_action":0.1}}}}`))
	}))
	defer server.Close()

	client := Client{
		Endpoint: server.URL, APIKey: "k", Model: "jev-test",
		Protocol: ProtocolDecisions, IncludeErrorLine: true, HTTPClient: server.Client(),
	}
	target := TargetFinding{
		Service:    "worker-notifier",
		Kind:       runtimecore.DriftServiceCrashed,
		Severity:   runtimecore.SeverityCritical,
		Safety:     runtimecore.SafetyReadOnly,
		FirstError: "KeyError: 'receipt_template'",
	}
	_, err := client.EvaluateNote(context.Background(), world, target, TaskContext{
		Task:           "Add currency_code to checkout receipt events",
		Services:       []string{"api"},
		TouchedFiles:   []string{"services/orders/receipt.py", "/Users/alice/.ssh/id_rsa", "../escape"},
		ChangedSymbols: []string{"receipt_template", "currency_code", "token=supersecret999"},
	})
	if err != nil {
		t.Fatalf("EvaluateNote: %v", err)
	}

	rawWire, _ := json.Marshal(captured)
	wire := string(rawWire)
	if strings.Contains(wire, "/Users/alice") || strings.Contains(wire, "supersecret999") || strings.Contains(wire, "../escape") {
		t.Fatalf("unsafe host path or secret leaked: %s", wire)
	}
	stateObj, _ := captured["state"].(map[string]any)
	files, _ := stateObj["touched_files"].([]any)
	if len(files) != 1 || files[0] != "services/orders/receipt.py" {
		t.Fatalf("touched_files = %+v, want [services/orders/receipt.py]", files)
	}
	syms, _ := stateObj["changed_symbols"].([]any)
	if len(syms) != 2 {
		t.Fatalf("changed_symbols = %+v, want [currency_code receipt_template]", syms)
	}
	qObj, _ := captured["questions"].(map[string]any)
	trQ, _ := json.Marshal(qObj["task_relevant"])
	if !strings.Contains(string(trQ), "touched_files") || !strings.Contains(string(trQ), "changed_symbols") {
		t.Fatalf("task_relevant question missing semantic context rubric: %s", string(trQ))
	}
}
