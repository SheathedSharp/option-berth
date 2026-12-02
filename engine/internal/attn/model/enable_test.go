package model

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
)

// `enable` is the one command that both writes a secret and proves it works.
// What has to hold: a probe that fails writes nothing, a written file is
// owner-only, and the key comes from the source the caller named.

func TestEnableKeySources(t *testing.T) {
	env := func(name string) string {
		if name == "JEV_KEY" {
			return "  secret-from-env  "
		}
		return ""
	}
	readLine := func() (string, error) { return "secret-from-stdin\n", nil }

	fromEnv := EnableOptions{KeyKind: KeyFromEnv, KeyEnv: "JEV_KEY"}
	got, err := fromEnv.ResolveKey(env, readLine)
	if err != nil || got != "secret-from-env" {
		t.Fatalf("env key = %q, err=%v", got, err)
	}

	fromStdin := EnableOptions{KeyKind: KeyFromStdin}
	got, err = fromStdin.ResolveKey(env, readLine)
	if err != nil || got != "secret-from-stdin" {
		t.Fatalf("stdin key = %q, err=%v", got, err)
	}

	fromPrompt := EnableOptions{KeyKind: KeyFromPrompt, KeyValue: " typed "}
	got, err = fromPrompt.ResolveKey(env, readLine)
	if err != nil || got != "typed" {
		t.Fatalf("prompt key = %q, err=%v", got, err)
	}

	// Every failure is an error, never an empty key that would silently disable
	// the provider the person just chose.
	if _, err := (EnableOptions{KeyKind: KeyFromEnv, KeyEnv: "MISSING"}).ResolveKey(env, readLine); err == nil {
		t.Fatal("an empty environment variable was accepted")
	}
	if _, err := (EnableOptions{KeyKind: KeyFromStdin}).ResolveKey(env, func() (string, error) {
		return "\n", nil
	}); err == nil {
		t.Fatal("empty standard input was accepted")
	}
	if _, err := (EnableOptions{KeyKind: KeyFromPrompt}).ResolveKey(env, readLine); err == nil {
		t.Fatal("an empty prompt answer was accepted")
	}
}

func TestWriteSettingsIsOwnerOnlyAndAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "attn.json")
	cfg := LocalConfig{
		Schema: LocalConfigSchema, Enabled: true, Preset: "openrouter",
		Endpoint: "https://assess.example/decisions", Model: "test/model",
		APIKey: "test-key", TimeoutMS: 5000,
	}
	if err := WriteSettings(path, cfg); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("settings mode = %o, want 600", info.Mode().Perm())
	}
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if parent.Mode().Perm() != 0o700 {
		t.Fatalf("settings directory mode = %o, want 700", parent.Mode().Perm())
	}
	loaded, present, err := LoadLocalConfigFrom(path)
	if err != nil || !present {
		t.Fatalf("load = %+v, present=%v, err=%v", loaded, present, err)
	}
	if loaded.APIKey != "test-key" || !loaded.Enabled {
		t.Fatalf("loaded = %+v", loaded)
	}
}

// An empty key is not a configuration: `enable` must not publish one.
func TestWriteSettingsRefusesAnEmptyKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "attn.json")
	if err := WriteSettings(path, LocalConfig{Schema: LocalConfigSchema, Enabled: true, Endpoint: "https://assess.example/decisions", Model: "test/model"}); err == nil {
		t.Fatal("settings with an empty key were written")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a refused write still created the file: %v", err)
	}
}

func TestDisableKeepsOrForgetsTheKey(t *testing.T) {
	dir := t.TempDir()
	cfg := LocalConfig{Schema: LocalConfigSchema, Enabled: true, Preset: "openrouter", Endpoint: "https://assess.example/decisions", Model: "test/model", APIKey: "kept-key"}

	kept := filepath.Join(dir, "kept.json")
	if err := DisableSettings(kept, cfg, false); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := LoadLocalConfigFrom(kept)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Enabled || loaded.APIKey != "kept-key" {
		t.Fatalf("disable kept = %+v, want disabled with the key", loaded)
	}

	forgotten := filepath.Join(dir, "forgotten.json")
	if err := DisableSettings(forgotten, cfg, true); err != nil {
		t.Fatal(err)
	}
	loaded, _, err = LoadLocalConfigFrom(forgotten)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Enabled || loaded.APIKey != "" {
		t.Fatalf("disable --forget = %+v, want disabled without the key", loaded)
	}
	// A forgotten key must not be resolvable afterwards: this is the whole
	// point of the flag.
	if resolved := Resolve(ResolveInput{Settings: loaded, SettingsPresent: true}); resolved.Enabled || resolved.Key != "" {
		t.Fatalf("forgotten settings still resolved a key: %+v", resolved)
	}
}

// The probe is a real request with a synthetic, redacted event. It must succeed
// on a working provider and classify a broken one.
func TestProbeOnceSucceedsAndClassifiesFailures(t *testing.T) {
	good := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The probe asks the multi-option choice question a real triage asks,
		// so a working provider has to answer next_option as well.
		var request struct {
			Questions map[string]struct {
				Type     string          `json:"type"`
				Criteria json.RawMessage `json:"criteria"`
			} `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("probe request: %v", err)
		} else if choice := request.Questions["next_option"]; choice.Type != "choice" {
			t.Errorf("probe next_option type = %q, want the multi-option choice question", choice.Type)
		} else {
			var criteria map[string]string
			if err := json.Unmarshal(choice.Criteria, &criteria); err != nil {
				t.Errorf("probe next_option criteria: %v", err)
			} else if len(criteria) != 2 ||
				criteria["inspect_logs"] == "" || criteria["continue_without_action"] == "" {
				t.Errorf("probe offered criteria %v, want the production two-option set", criteria)
			}
		}
		_, _ = w.Write([]byte(`{"model":"jev-test","answers":{
			"task_relevant":{"type":"noul","noul":0.2},
			"needs_human":{"type":"noul","noul":0.8},
			"next_option":{"type":"choice","choice":"inspect_logs","probabilities":{"continue_without_action":0.2,"inspect_logs":0.8},"confidence":0.8}}}`))
	}))
	defer good.Close()
	cfg := LocalConfig{Endpoint: good.URL, Model: "test/model", APIKey: "k", TimeoutMS: 3000}
	result := ProbeWithClient(context.Background(), cfg, good.Client())
	if !result.OK {
		t.Fatalf("probe failed: %+v", result)
	}
	if result.Reason != "" || result.Text == "" {
		t.Fatalf("probe result = %+v", result)
	}

	bad := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer bad.Close()
	result = ProbeWithClient(context.Background(), LocalConfig{Endpoint: bad.URL, Model: "test/model", APIKey: "k", TimeoutMS: 3000}, bad.Client())
	if result.OK || result.Reason != ReasonUnauthorized {
		t.Fatalf("failed probe = %+v, want unauthorized", result)
	}
	if result.Text == "" {
		t.Fatal("a failed probe has no next step")
	}
}

func TestKeyFingerprintNeverEchoesTheKey(t *testing.T) {
	const key = "sk-very-secret-value"
	fingerprint := KeyFingerprint(key)
	if fingerprint == "" || strings.Contains(fingerprint, key) {
		t.Fatalf("fingerprint = %q", fingerprint)
	}
	if KeyFingerprint("") != "" {
		t.Fatal("an empty key has a fingerprint")
	}
	if KeyFingerprint(key) != KeyFingerprint(key) {
		t.Fatal("fingerprint is not stable")
	}
}

// The preview has to show the real request shape, and it must not contain the
// task's absolute paths or the key.
func TestPreviewRequestShowsTheBoundaryWithoutSecrets(t *testing.T) {
	declared := 3000
	artifact := attn.Artifact{
		Schema: attn.Schema, EventID: "event-1", StateRevision: "rev-1",
		WorktreeRoot: "/Users/alice/work/private-project", Branch: "feature/x",
		GeneratedAt: time.Now().UTC().Format(time.RFC3339Nano),
		FreshUntil:  time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano),
		Event: attn.Event{
			Kind: attn.EventServiceFailed, Service: "api", Reason: "start_failed",
			DeclaredPort: &declared, At: time.Now().UTC().Format(time.RFC3339Nano),
		},
		Evidence: []attn.Evidence{{Ref: "status.worktree.services[api].last_exit", LogPath: "/Users/alice/work/private-project/api.log"}},
		Options:  []attn.Option{{ID: "inspect_logs"}, {ID: "restart_service"}},
	}
	body, err := PreviewRequest(artifact, TaskContext{
		Task: "fix the api startup", AuthorizedOptions: []string{"inspect_logs", "restart_service"},
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, forbidden := range []string{"/Users/alice", "private-project", "api.log"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("preview leaks %q: %s", forbidden, text)
		}
	}
	state := body["state"].(map[string]any)
	if state["worktree_id"] == "" || state["worktree_id"] == artifact.WorktreeRoot {
		t.Fatalf("worktree_id = %v", state["worktree_id"])
	}
	if state["model"] != "<the configured model>" {
		t.Fatalf("preview named a model: %v", state["model"])
	}
	questions := body["questions"].([]map[string]string)
	if len(questions) != 3 {
		t.Fatalf("questions = %v, want task_relevant, needs_human and next_option", questions)
	}
}

func TestPreviewRequiresAnAuthorizedOption(t *testing.T) {
	artifact := attn.Artifact{
		Options: []attn.Option{{ID: "inspect_logs"}},
		Event:   attn.Event{Kind: attn.EventServiceFailed, Service: "api"},
	}
	if _, err := PreviewRequest(artifact, TaskContext{
		Task: "fix it", AuthorizedOptions: []string{"stop_service"},
	}); err == nil {
		t.Fatal("preview accepted an authorization the event does not offer")
	}
}

// The boundary summary is data, so `enable --json` and the human text cannot
// disagree about what is sent.
func TestSendsSummaryCoversBothDirections(t *testing.T) {
	summary := SendsSummary()
	for _, key := range []string{"always", "never", "depends"} {
		list, ok := summary[key].([]string)
		if !ok || len(list) == 0 {
			t.Fatalf("summary %q = %v", key, summary[key])
		}
	}
	text := HumanSendsSummary()
	if !strings.Contains(text, "Will be sent") || !strings.Contains(text, "Will never be sent") {
		t.Fatalf("human summary = %q", text)
	}
	if !strings.Contains(text, "oberth attn assess --dry-run") {
		t.Fatal("the human summary does not point at the exact body")
	}
}

// Setup stores credentials; it does not opt the person in. `oberth attn on` is
// the one verb that flips consent, so a `config` run must preserve whatever the
// person already decided — including the default "not yet".
func TestSettingsFromNeverGrantsConsent(t *testing.T) {
	fresh := (EnableOptions{Preset: "openrouter"}).SettingsFrom(LocalConfig{})
	if fresh.Enabled {
		t.Fatal("config turned the assessment on")
	}
	already := (EnableOptions{Preset: "typesafe"}).SettingsFrom(LocalConfig{Enabled: true})
	if !already.Enabled {
		t.Fatal("config dropped a consent the person had already given")
	}
}

// `config` and `test` must exercise the schema production uses. A provider that
// answers the two probability questions but cannot answer the multi-option
// choice is a configuration that would fail its first real triage, so the probe
// has to report bad_response and write nothing.
func TestProbeRejectsAProviderThatCannotAnswerTheChoiceSchema(t *testing.T) {
	for name, body := range map[string]string{
		"no next_option": `{"model":"jev-test","answers":{
			"task_relevant":{"type":"noul","noul":0.2},
			"needs_human":{"type":"noul","noul":0.8}}}`,
		"unauthorized option": `{"model":"jev-test","answers":{
			"task_relevant":{"type":"noul","noul":0.2},
			"needs_human":{"type":"noul","noul":0.8},
			"next_option":{"type":"choice","choice":"run_shell","probabilities":{"continue_without_action":0.2,"inspect_logs":0.8},"confidence":0.8}}}`,
		"probabilities do not describe one choice": `{"model":"jev-test","answers":{
			"task_relevant":{"type":"noul","noul":0.2},
			"needs_human":{"type":"noul","noul":0.8},
			"next_option":{"type":"choice","choice":"inspect_logs","probabilities":{"continue_without_action":0.9,"inspect_logs":0.9},"confidence":0.8}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			result := ProbeWithClient(context.Background(),
				LocalConfig{Endpoint: server.URL, Model: "test/model", APIKey: "k", TimeoutMS: 3000}, server.Client())
			if result.OK || result.Reason != ReasonBadResponse {
				t.Fatalf("probe = %+v, want bad_response", result)
			}
			if result.Text == "" {
				t.Fatal("a failed probe has no next step")
			}
		})
	}
}
