package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/feedback"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
	"github.com/spf13/cobra"
)

type fakeOnboardingUI struct {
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

func (f *fakeOnboardingUI) MultiSelect(_ terminal.Page, _ []terminal.Choice, initial []bool) ([]bool, error) {
	idx := f.multiCalls
	f.multiCalls++
	if idx < len(f.multiAnswers) {
		return f.multiAnswers[idx], nil
	}
	out := make([]bool, len(initial))
	copy(out, initial)
	return out, nil
}

func (f *fakeOnboardingUI) Select(_ terminal.Page, _ []terminal.Choice, initial int) (int, error) {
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

func (f *fakeOnboardingUI) Input(_ terminal.Page, _, initial string) (string, error) {
	idx := f.inputCalls
	f.inputCalls++
	if idx < len(f.inputAnswers) {
		return f.inputAnswers[idx], nil
	}
	return initial, nil
}

func (f *fakeOnboardingUI) Secret(_ terminal.Page, _ string, _ bool) (string, error) {
	idx := f.secretCalls
	f.secretCalls++
	if idx < len(f.secretAnswers) {
		return f.secretAnswers[idx], nil
	}
	return "", nil
}

func (f *fakeOnboardingUI) Status(_ terminal.Page, _ string) {}

func (f *fakeOnboardingUI) Spin(ctx context.Context, _ terminal.Page, _ string, work func(context.Context)) {
	f.spinCalls++
	work(ctx)
}

func (f *fakeOnboardingUI) Finish(page terminal.Page, body []string) {
	p := page
	f.finishedPage = &p
	f.finishedBody = append([]string(nil), body...)
}

func (f *fakeOnboardingUI) Clear() { f.cleared = true }

func newTestOnboardCmd() (*cobra.Command, *bytes.Buffer) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetContext(context.Background())
	return cmd, &out
}

func TestOnboardingCommandIsHiddenAndSetupRemoved(t *testing.T) {
	for _, c := range rootCmd.Commands() {
		if c.Name() == "setup" {
			t.Fatalf("public command %q must not exist on rootCmd", c.Name())
		}
	}
	if !onboardCmd.Hidden {
		t.Fatal("__onboard must remain hidden from public CLI help")
	}
}

func TestOnboardingWizardFullFlowWithAttnAndAgentFeedback(t *testing.T) {
	var wired []agenthooks.AgentKind
	var savedAttn model.LocalConfig
	attnSaved := false
	var savedFeedback feedback.Consent
	fbSaved := false
	recordedStatus := ""

	deps := onboardingDeps{
		home:    "/tmp/fake-home",
		repoDir: "/tmp/fake-repo",
		binary:  "oberth",
		version: "v3.8.0",
		writeOnboarding: func(status string) error {
			recordedStatus = status
			return nil
		},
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

	ui := &fakeOnboardingUI{
		multiAnswers:  [][]bool{{true, false}},
		selectAnswers: []int{0, 0, 0, 0, 0},
		secretAnswers: []string{"sk-onboard-test"},
	}
	cmd, _ := newTestOnboardCmd()
	if err := runOnboardingWizardWith(cmd, deps, ui); err != nil {
		t.Fatalf("runOnboardingWizardWith: %v", err)
	}

	if recordedStatus != onboardingStatusCompleted {
		t.Fatalf("recorded onboarding status = %q, want %q", recordedStatus, onboardingStatusCompleted)
	}
	if len(wired) != 1 || wired[0] != agenthooks.AgentClaude {
		t.Fatalf("wired = %v, want [claude]", wired)
	}
	if !attnSaved || !savedAttn.Enabled || savedAttn.APIKey != "sk-onboard-test" {
		t.Fatalf("savedAttn = %+v (saved=%v), want enabled with key", savedAttn, attnSaved)
	}
	if !fbSaved || savedFeedback.Decision != feedback.DecisionEnabled {
		t.Fatalf("savedFeedback = %+v (saved=%v), want enabled", savedFeedback, fbSaved)
	}
	if ui.finishedPage == nil {
		t.Fatal("expected Ready Finish card")
	}
	if strings.Contains(ui.finishedPage.Notice.Detail, "oberth setup") {
		t.Errorf("Ready notice must not mention removed oberth setup: %q", ui.finishedPage.Notice.Detail)
	}
	joined := strings.Join(ui.finishedBody, "\n")
	for _, want := range []string{"claude", "running (pid 4321)", "on (", "coding agent / browser", "oberth feedback report --dry-run", "oberth feedback report --open"} {
		if !strings.Contains(joined, want) {
			t.Errorf("Ready card body missing %q:\n%s", want, joined)
		}
	}
}

func TestOnboardingWizardCancelRecordsDismissed(t *testing.T) {
	recordedStatus := ""
	deps := onboardingDeps{
		home:    "/tmp/fake-home",
		binary:  "oberth",
		noHooks: true,
		writeOnboarding: func(status string) error {
			recordedStatus = status
			return nil
		},
		probeAgents: func(_, _, _ string) []agenthooks.AgentProbeInfo { return nil },
		loadAttn:    func() (model.LocalConfig, bool, error) { return model.LocalConfig{}, false, nil },
		loadFeedback: func() (feedback.Consent, bool, error) {
			return feedback.Consent{}, false, nil
		},
		feedbackDisabledByEnv: func() bool { return false },
	}
	ui := &fakeOnboardingUI{
		selectErrs: []error{terminal.ErrCancelled},
	}
	cmd, out := newTestOnboardCmd()
	if err := runOnboardingWizardWith(cmd, deps, ui); err != nil {
		t.Fatalf("cancel should not error: %v", err)
	}
	if recordedStatus != onboardingStatusDismissed {
		t.Fatalf("recorded status = %q, want %q", recordedStatus, onboardingStatusDismissed)
	}
	if !ui.cleared {
		t.Fatal("expected UI clear on cancel")
	}
	if strings.Contains(out.String(), "oberth setup") {
		t.Errorf("cancel message must not mention oberth setup: %q", out.String())
	}
}

func TestNeedsFirstRunOnboardingDetectsExistingState(t *testing.T) {
	base := func() onboardingDeps {
		return onboardingDeps{
			onboardingPath:     "/tmp/none/onboarding.json",
			feedbackPath:       "/tmp/none/feedback.json",
			attnPath:           "/tmp/none/attn.json",
			dbPath:             "/tmp/none/option-berth.db",
			fileExists:         func(string) bool { return false },
			probeAgents:        func(_, _, _ string) []agenthooks.AgentProbeInfo { return nil },
			onboardingDisabled: func() bool { return false },
		}
	}

	if !needsFirstRunOnboarding(base()) {
		t.Fatal("clean home should need first-run onboarding")
	}

	for _, tc := range []struct {
		name   string
		mutate func(*onboardingDeps)
	}{
		{"onboarding record present", func(d *onboardingDeps) {
			d.fileExists = func(p string) bool { return p == d.onboardingPath }
		}},
		{"feedback record present", func(d *onboardingDeps) {
			d.fileExists = func(p string) bool { return p == d.feedbackPath }
		}},
		{"attn config present", func(d *onboardingDeps) {
			d.fileExists = func(p string) bool { return p == d.attnPath }
		}},
		{"database present", func(d *onboardingDeps) {
			d.fileExists = func(p string) bool { return p == d.dbPath }
		}},
		{"agent already wired", func(d *onboardingDeps) {
			d.probeAgents = func(_, _, _ string) []agenthooks.AgentProbeInfo {
				return []agenthooks.AgentProbeInfo{{Slug: "claude", HookConfiguredGlobal: true}}
			}
		}},
		{"disabled by env", func(d *onboardingDeps) {
			d.onboardingDisabled = func() bool { return true }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := base()
			tc.mutate(&d)
			if needsFirstRunOnboarding(d) {
				t.Fatalf("expected needsFirstRunOnboarding=false for %s", tc.name)
			}
		})
	}
}

func TestUpgradeRefreshPreservesAgentModesAndWritesReceipt(t *testing.T) {
	prevColor := display.NoColor
	display.NoColor = true
	t.Cleanup(func() { display.NoColor = prevColor })

	var calls []agenthooks.InitOptions
	recordedStatus := ""
	deps := onboardingDeps{
		home:           "/tmp/fake-home",
		binary:         "oberth",
		version:        "v3.8.0",
		onboardingPath: "/tmp/fake-home/.option-berth/onboarding.json",
		fileExists:     func(string) bool { return false },
		writeOnboarding: func(status string) error {
			recordedStatus = status
			return nil
		},
		probeAgents: func(_, _, _ string) []agenthooks.AgentProbeInfo {
			return []agenthooks.AgentProbeInfo{
				// Full wiring: hooks + mcp + skill -> refresh full.
				{Agent: agenthooks.AgentClaude, Slug: "claude", DetectedGlobal: true, HookConfiguredGlobal: true, MCPConfigured: true, SkillConfiguredGlobal: true},
				// MCP-only: must stay MCPOnly.
				{Agent: agenthooks.AgentCodex, Slug: "codex", DetectedGlobal: true, MCPConfigured: true},
				// Hooks without MCP or skill: must keep NoMCP=true and NoSkill=true.
				{Agent: agenthooks.AgentCursor, Slug: "cursor", DetectedGlobal: true, HookConfiguredGlobal: true},
				// Skill-only: must refresh only the skill without adding hooks or MCP.
				{Agent: agenthooks.AgentAgy, Slug: "agy", DetectedGlobal: true, SkillConfiguredGlobal: true},
				// Detected but NOT wired: must NOT be touched on upgrade.
				{Agent: agenthooks.AgentGrok, Slug: "grok", DetectedGlobal: true},
			}
		},
		applyAgent: func(opts agenthooks.InitOptions) (agenthooks.InitResult, error) {
			calls = append(calls, opts)
			return agenthooks.InitResult{Agent: opts.Agent.Slug(), Changed: true}, nil
		},
		probeRuntime: func(_ context.Context) (bool, int) { return true, 7777 },
	}

	cmd, out := newTestOnboardCmd()
	if err := runUpgradeRefreshWith(cmd, deps, "v3.7.0"); err != nil {
		t.Fatalf("runUpgradeRefreshWith: %v", err)
	}
	if len(calls) != 4 {
		t.Fatalf("applyAgent calls = %d, want 4 (must skip unwired grok): %+v", len(calls), calls)
	}
	if calls[0].Agent != agenthooks.AgentClaude || calls[0].MCPOnly || calls[0].NoHooks || calls[0].NoMCP || calls[0].NoSkill {
		t.Errorf("claude opts = %+v, want full refresh", calls[0])
	}
	if calls[1].Agent != agenthooks.AgentCodex || !calls[1].MCPOnly {
		t.Errorf("codex opts = %+v, want MCPOnly=true", calls[1])
	}
	if calls[2].Agent != agenthooks.AgentCursor || calls[2].NoHooks || !calls[2].NoMCP || !calls[2].NoSkill || calls[2].MCPOnly {
		t.Errorf("cursor opts = %+v, want hooks-only refresh (NoMCP=true, NoSkill=true)", calls[2])
	}
	if calls[3].Agent != agenthooks.AgentAgy || !calls[3].NoHooks || !calls[3].NoMCP || calls[3].NoSkill || calls[3].MCPOnly {
		t.Errorf("agy opts = %+v, want skill-only refresh (NoHooks=true, NoMCP=true, NoSkill=false)", calls[3])
	}
	if recordedStatus != onboardingStatusCompleted {
		t.Fatalf("recordedStatus = %q, want completed", recordedStatus)
	}
	got := out.String()
	for _, want := range []string{"upgraded", "v3.7.0 → v3.8.0", "runtime running (pid 7777)", "claude, codex, cursor, agy"} {
		if !strings.Contains(got, want) {
			t.Errorf("upgrade output missing %q:\n%s", want, got)
		}
	}
}

func TestWriteOnboardingRecordPersistsOwnerOnlyJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state", "onboarding.json")
	if err := writeOnboardingRecord(path, onboardingStatusSkipped, "v3.8.0", time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("writeOnboardingRecord: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("mode = %o, want 0600", mode)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var rec onboardingRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if rec.Schema != onboardingSchema || rec.Status != onboardingStatusSkipped || rec.Version != "v3.8.0" {
		t.Fatalf("unexpected record: %+v", rec)
	}
}
