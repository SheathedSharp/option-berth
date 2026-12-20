package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/feedback"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
	"github.com/spf13/cobra"
)

type fakeSetupUI struct {
	multiAnswers  [][]bool
	selectAnswers []int
	selectErrs    []error
	inputAnswers  []string
	secretAnswers []string

	multiCalls   int
	selectCalls  int
	inputCalls   int
	secretCalls  int
	spinCalls    int
	finishedPage *terminal.Page
	finishedBody []string
	cleared      bool
}

func (f *fakeSetupUI) MultiSelect(_ terminal.Page, choices []terminal.Choice, initial []bool) ([]bool, error) {
	idx := f.multiCalls
	f.multiCalls++
	if idx < len(f.multiAnswers) {
		return f.multiAnswers[idx], nil
	}
	out := make([]bool, len(initial))
	copy(out, initial)
	return out, nil
}

func (f *fakeSetupUI) Select(_ terminal.Page, _ []terminal.Choice, initial int) (int, error) {
	idx := f.selectCalls
	f.selectCalls++
	if idx < len(f.selectErrs) && f.selectErrs[idx] != nil {
		return 0, f.selectErrs[idx]
	}
	if idx < len(f.selectAnswers) {
		return f.selectAnswers[idx], nil
	}
	return initial, nil
}

func (f *fakeSetupUI) Input(_ terminal.Page, _, initial string) (string, error) {
	idx := f.inputCalls
	f.inputCalls++
	if idx < len(f.inputAnswers) {
		return f.inputAnswers[idx], nil
	}
	return initial, nil
}

func (f *fakeSetupUI) Secret(_ terminal.Page, _ string, _ bool) (string, error) {
	idx := f.secretCalls
	f.secretCalls++
	if idx < len(f.secretAnswers) {
		return f.secretAnswers[idx], nil
	}
	return "", nil
}

func (f *fakeSetupUI) Status(_ terminal.Page, _ string) {}

func (f *fakeSetupUI) Spin(ctx context.Context, _ terminal.Page, _ string, work func(context.Context)) {
	f.spinCalls++
	work(ctx)
}

func (f *fakeSetupUI) Finish(page terminal.Page, body []string) {
	p := page
	f.finishedPage = &p
	f.finishedBody = append([]string(nil), body...)
}

func (f *fakeSetupUI) Clear() { f.cleared = true }

func newTestSetupCmd() (*cobra.Command, *bytes.Buffer) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetContext(context.Background())
	return cmd, &out
}

func TestSetupWizardFullFlowWithAttnAndAgentFeedback(t *testing.T) {
	var wired []agenthooks.AgentKind
	var savedAttn model.LocalConfig
	attnSaved := false
	var savedFeedback feedback.Consent
	fbSaved := false

	deps := setupDeps{
		home:    "/tmp/fake-home",
		repoDir: "/tmp/fake-repo",
		binary:  "oberth",
		probeAgents: func(_, _, _ string) []agenthooks.AgentProbeInfo {
			return []agenthooks.AgentProbeInfo{
				{Agent: agenthooks.AgentClaude, Slug: "claude", DisplayName: "Claude Code", DetectedGlobal: true},
				{Agent: agenthooks.AgentCodex, Slug: "codex", DisplayName: "Codex", DetectedGlobal: false},
			}
		},
		applyAgent: func(opts agenthooks.InitOptions) (agenthooks.InitResult, error) {
			wired = append(wired, opts.Agent)
			return agenthooks.InitResult{Agent: opts.Agent.Slug(), Changed: true, HookChanged: true, MCPChanged: true, SkillChanged: true}, nil
		},
		loadAttn: func() (model.LocalConfig, bool, error) { return model.LocalConfig{}, false, nil },
		saveAttn: func(cfg model.LocalConfig) error {
			savedAttn = cfg
			attnSaved = true
			return nil
		},
		probeAttn: func(_ context.Context, cfg model.LocalConfig) model.ProbeResult {
			return model.ProbeResult{OK: true, Model: cfg.Model, Latency: 42 * time.Millisecond}
		},
		probeGH: func(_ context.Context) feedback.GHAccount {
			return feedback.GHAccount{State: feedback.GHNotInstalled, Reason: "gh not found"}
		},
		loadFeedback: func() (feedback.Consent, bool, error) { return feedback.Consent{}, false, nil },
		saveFeedback: func(c feedback.Consent) error {
			savedFeedback = c
			fbSaved = true
			return nil
		},
		probeRuntime:          func(_ context.Context) (bool, int) { return true, 4321 },
		feedbackDisabledByEnv: func() bool { return false },
	}

	// Step 1: accept default [true, false] (claude).
	// Step 2: pick 0 ("Enable Attention") -> subflow: provider 0, model 0, mode 0, key "sk-test".
	// Step 3: pick 0 ("Enable (agent + link)").
	ui := &fakeSetupUI{
		multiAnswers:  [][]bool{{true, false}},
		selectAnswers: []int{0, 0, 0, 0, 0},
		secretAnswers: []string{"sk-setup-test"},
	}
	cmd, _ := newTestSetupCmd()
	if err := runSetupWizardWith(cmd, deps, ui); err != nil {
		t.Fatalf("runSetupWizardWith: %v", err)
	}

	if len(wired) != 1 || wired[0] != agenthooks.AgentClaude {
		t.Fatalf("wired = %v, want [claude]", wired)
	}
	if !attnSaved || !savedAttn.Enabled || savedAttn.APIKey != "sk-setup-test" {
		t.Fatalf("savedAttn = %+v (saved=%v), want enabled with key", savedAttn, attnSaved)
	}
	if !fbSaved || savedFeedback.Decision != feedback.DecisionEnabled {
		t.Fatalf("savedFeedback = %+v (saved=%v), want enabled", savedFeedback, fbSaved)
	}
	if ui.finishedPage == nil {
		t.Fatal("expected Ready Finish card")
	}
	joined := strings.Join(ui.finishedBody, "\n")
	for _, want := range []string{"claude", "running (pid 4321)", "on (", "coding agent / browser", "oberth feedback report --dry-run", "oberth feedback report --open"} {
		if !strings.Contains(joined, want) {
			t.Errorf("Ready card body missing %q:\n%s", want, joined)
		}
	}
}

func TestSetupWizardWithGHAndSkipAttnAndBackNav(t *testing.T) {
	var savedFeedback feedback.Consent
	deps := setupDeps{
		home:    "/tmp/fake-home",
		repoDir: "/tmp/fake-repo",
		binary:  "oberth",
		noHooks: true,
		probeAgents: func(_, _, _ string) []agenthooks.AgentProbeInfo {
			return []agenthooks.AgentProbeInfo{
				{Agent: agenthooks.AgentClaude, Slug: "claude", DisplayName: "Claude Code", DetectedGlobal: true, HookConfiguredGlobal: true},
			}
		},
		applyAgent: func(agenthooks.InitOptions) (agenthooks.InitResult, error) {
			t.Fatal("applyAgent must not be called when --no-hooks is set")
			return agenthooks.InitResult{}, nil
		},
		loadAttn: func() (model.LocalConfig, bool, error) { return model.LocalConfig{}, false, nil },
		saveAttn: func(model.LocalConfig) error {
			t.Fatal("saveAttn must not be called when Attention is skipped")
			return nil
		},
		probeAttn: func(_ context.Context, _ model.LocalConfig) model.ProbeResult {
			return model.ProbeResult{OK: false}
		},
		probeGH: func(_ context.Context) feedback.GHAccount {
			return feedback.GHAccount{State: feedback.GHSignedIn, Account: "octocat"}
		},
		loadFeedback: func() (feedback.Consent, bool, error) { return feedback.Consent{}, false, nil },
		saveFeedback: func(c feedback.Consent) error {
			savedFeedback = c
			return nil
		},
		probeRuntime:          func(_ context.Context) (bool, int) { return false, 0 },
		feedbackDisabledByEnv: func() bool { return false },
	}

	// Step 2: pick 0 ("Enable Attention") -> Esc at Provider (ErrBack) -> back to Step 2 -> pick 1 ("Skip for now").
	// Step 3: pick 0 ("Enable via gh").
	ui := &fakeSetupUI{
		selectAnswers: []int{0, 0, 1, 0},
		selectErrs:    []error{nil, terminal.ErrBack, nil, nil},
	}
	cmd, _ := newTestSetupCmd()
	if err := runSetupWizardWith(cmd, deps, ui); err != nil {
		t.Fatalf("runSetupWizardWith: %v", err)
	}
	if ui.multiCalls != 0 {
		t.Fatalf("multiCalls = %d, want 0 with --no-hooks", ui.multiCalls)
	}
	if savedFeedback.Decision != feedback.DecisionEnabled {
		t.Fatalf("feedback decision = %q, want enabled", savedFeedback.Decision)
	}
	joined := strings.Join(ui.finishedBody, "\n")
	if !strings.Contains(joined, "gh @octocat") {
		t.Errorf("Ready card missing gh @octocat:\n%s", joined)
	}
	if strings.Contains(joined, "no gh needed") {
		t.Errorf("Ready card should not show no-gh agent prompt when gh is active:\n%s", joined)
	}
}

func TestCollectSetupStatusJSONShape(t *testing.T) {
	deps := setupDeps{
		home:    "/tmp/fake-home",
		repoDir: "/tmp/fake-repo",
		binary:  "oberth",
		probeAgents: func(_, _, _ string) []agenthooks.AgentProbeInfo {
			return []agenthooks.AgentProbeInfo{
				{Agent: agenthooks.AgentClaude, Slug: "claude", DetectedGlobal: true, MCPConfigured: true},
			}
		},
		loadAttn: func() (model.LocalConfig, bool, error) {
			return model.LocalConfig{Enabled: true, Model: "gpt-5-mini", Mode: "assist"}, true, nil
		},
		probeGH: func(_ context.Context) feedback.GHAccount {
			return feedback.GHAccount{State: feedback.GHSignedIn, Account: "dev"}
		},
		loadFeedback: func() (feedback.Consent, bool, error) {
			return feedback.Consent{Decision: feedback.DecisionEnabled}, true, nil
		},
		probeRuntime:          func(_ context.Context) (bool, int) { return true, 999 },
		feedbackDisabledByEnv: func() bool { return false },
	}
	doc := collectSetupStatus(context.Background(), deps)
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	text := string(raw)
	for _, want := range []string{`"schema":"oberth.setup.status/v1"`, `"wired":["claude"]`, `"running":true`, `"pid":999`, `"model":"gpt-5-mini"`, `"channel":"gh"`, `"account":"dev"`} {
		if !strings.Contains(text, want) {
			t.Errorf("JSON missing %s: %s", want, text)
		}
	}
}
