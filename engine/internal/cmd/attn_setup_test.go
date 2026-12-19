package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
	"github.com/spf13/cobra"
)

// The guided setup exists to give the choice back to the person: every list
// ends with a row that leaves the catalog and asks for the field directly.
func TestProviderChoicesEndWithACustomEndpoint(t *testing.T) {
	choices, initial := attnProviderChoices(model.LocalConfig{})
	if initial != 0 {
		t.Fatalf("fresh setup starts on row %d, want the gateway", initial)
	}
	if choices[0].Value != "openrouter" {
		t.Fatalf("first row = %q, want openrouter", choices[0].Value)
	}
	if want := len(model.Vendors()) + 1; len(choices) != want {
		t.Fatalf("choices = %d, want %d (every vendor plus custom)", len(choices), want)
	}
	if last := choices[len(choices)-1]; last.Value != attnCustomEndpoint || last.Label == "" {
		t.Fatalf("last row = %+v, want a custom endpoint", last)
	}
}

func TestProviderChoicesPreselectTheStoredVendor(t *testing.T) {
	choices, initial := attnProviderChoices(model.LocalConfig{
		Preset: "typesafe", Endpoint: "https://api.typesafe.ai/v1/systemone", Model: "jev-latest",
	})
	if choices[initial].Value != "typesafe" {
		t.Fatalf("highlighted %q, want the stored vendor", choices[initial].Value)
	}
}

func TestProviderChoicesLandOnCustomForAnUnknownEndpoint(t *testing.T) {
	choices, initial := attnProviderChoices(model.LocalConfig{
		Endpoint: "https://assess.example/decisions", Model: "team/model",
	})
	if choices[initial].Value != attnCustomEndpoint {
		t.Fatalf("highlighted %q, want the custom row that keeps the endpoint", choices[initial].Value)
	}
}

func TestModelChoicesPreselectAKnownModelAndOfferCustom(t *testing.T) {
	vendor, ok := model.VendorByName("openrouter")
	if !ok {
		t.Fatal("openrouter is missing")
	}
	choices, initial := attnModelChoices(vendor, model.LocalConfig{Model: vendor.Default})
	if choices[initial].Value != vendor.Default {
		t.Fatalf("highlighted %q, want the stored model", choices[initial].Value)
	}
	if last := choices[len(choices)-1]; last.Value != attnCustomModel {
		t.Fatalf("last row = %+v, want a custom model", last)
	}
}

// Reopening the setup must not quietly replace a model this vendor does not
// list: the person's stored choice is a working configuration until they say
// otherwise.
func TestModelChoicesPutAnUnlistedStoredModelOnCustom(t *testing.T) {
	vendor, ok := model.VendorByName("typesafe")
	if !ok {
		t.Fatal("typesafe is missing")
	}
	choices, initial := attnModelChoices(vendor, model.LocalConfig{Model: "acme/private"})
	if choices[initial].Value != attnCustomModel {
		t.Fatalf("highlighted %q, want the custom row", choices[initial].Value)
	}
}

// The non-interactive listing is the only discovery a pipe or a Windows build
// gets, so it has to name every endpoint and model the picker would show.
func TestProviderListMentionsEveryVendorAndModel(t *testing.T) {
	list := attnProviderList()
	for _, vendor := range model.Vendors() {
		for _, want := range []string{vendor.Name, vendor.Endpoint, vendor.Summary} {
			if !strings.Contains(list, want) {
				t.Errorf("provider list is missing %q:\n%s", want, list)
			}
		}
		for _, candidate := range vendor.Models {
			if !strings.Contains(list, candidate.ID) {
				t.Errorf("provider list is missing model %q:\n%s", candidate.ID, list)
			}
		}
	}
	if !strings.Contains(list, "--preset") {
		t.Errorf("provider list does not name the flag path:\n%s", list)
	}
}

// A flag or --json means the caller already decided: the guided form must not
// start even on a terminal.
func TestWizardStaysOutOfTheScriptedPaths(t *testing.T) {
	t.Cleanup(func() {
		attnJSONFlag = false
		attnConfigPreset = ""
	})
	attnJSONFlag = true
	if attnConfigWizardApplies() {
		t.Fatal("--json started the wizard")
	}
	attnJSONFlag = false
	attnConfigPreset = "openrouter"
	if attnConfigWizardApplies() {
		t.Fatal("--preset started the wizard")
	}
}

func TestReusableStoredKeyIsolatesProvidersAndLoopback(t *testing.T) {
	openai := model.LocalConfig{
		Preset:   "openai",
		Endpoint: "https://api.openai.com/v1/chat/completions",
		Model:    "gpt-4.1-mini",
		APIKey:   "sk-openai-secret",
	}
	ollama := model.LocalConfig{
		Preset:   "ollama",
		Endpoint: "http://127.0.0.1:11434/v1/chat/completions",
		Model:    "qwen2.5:7b",
		APIKey:   model.LoopbackKeyPlaceholder,
	}
	anthropic := model.LocalConfig{
		Preset:   "anthropic",
		Endpoint: "https://api.anthropic.com/v1/messages",
		Model:    "claude-haiku-4-5",
	}
	sameHostNewModel := model.LocalConfig{
		Preset:   "openai",
		Endpoint: "https://api.openai.com/v1/chat/completions",
		Model:    "gpt-4.1-nano",
	}

	if got := reusableStoredKey(openai, ollama); got != "" {
		t.Fatalf("openai -> ollama leaked stored key %q", got)
	}
	if got := reusableStoredKey(ollama, openai); got != "" {
		t.Fatalf("ollama -> openai reused loopback placeholder %q", got)
	}
	if got := reusableStoredKey(openai, anthropic); got != "" {
		t.Fatalf("openai -> anthropic leaked stored key %q", got)
	}
	if got := reusableStoredKey(openai, sameHostNewModel); got != "sk-openai-secret" {
		t.Fatalf("same host model update = %q, want stored key preserved", got)
	}
}

func TestProtocolChoicesInferCustomEndpointShape(t *testing.T) {
	cases := []struct {
		endpoint string
		stored   string
		want     string
	}{
		{"https://api.deepseek.com/v1/chat/completions", "", string(model.ProtocolOpenAIChat)},
		{"https://proxy.example/v1/messages", "", string(model.ProtocolAnthropic)},
		{"https://openrouter.ai/api/alpha/decisions", "", string(model.ProtocolDecisions)},
		{"https://api.deepseek.com/v1/chat/completions", string(model.ProtocolAnthropic), string(model.ProtocolAnthropic)},
	}
	for _, tc := range cases {
		choices, initial := attnProtocolChoices(tc.endpoint, tc.stored)
		if got := choices[initial].Value; got != tc.want {
			t.Errorf("attnProtocolChoices(%q, %q) = %q, want %q", tc.endpoint, tc.stored, got, tc.want)
		}
	}
}

type fakeTUIStep struct {
	kind   string // "select", "input", "secret"
	choice string // value to match in Select (or "" to pick index)
	index  int
	text   string
	err    error
}

type fakeTUIPrompter struct {
	steps    []fakeTUIStep
	pos      int
	pages    []terminal.Page
	statuses int
	spins    int
	finished int
	cleared  int
}

func (f *fakeTUIPrompter) next(kind string) fakeTUIStep {
	if f.pos >= len(f.steps) {
		return fakeTUIStep{kind: kind, err: terminal.ErrCancelled}
	}
	step := f.steps[f.pos]
	f.pos++
	return step
}

func (f *fakeTUIPrompter) Select(page terminal.Page, choices []terminal.Choice, initial int) (int, error) {
	f.pages = append(f.pages, page)
	step := f.next("select")
	if step.err != nil {
		return 0, step.err
	}
	if step.choice != "" {
		for i, c := range choices {
			if c.Value == step.choice {
				return i, nil
			}
		}
	}
	return step.index, nil
}

func (f *fakeTUIPrompter) Input(page terminal.Page, label, initial string) (string, error) {
	f.pages = append(f.pages, page)
	step := f.next("input")
	if step.err != nil {
		return "", step.err
	}
	return step.text, nil
}

func (f *fakeTUIPrompter) Secret(page terminal.Page, label string, hasStored bool) (string, error) {
	f.pages = append(f.pages, page)
	step := f.next("secret")
	if step.err != nil {
		return "", step.err
	}
	return step.text, nil
}

func (f *fakeTUIPrompter) Status(page terminal.Page, _ string) {
	f.pages = append(f.pages, page)
	f.statuses++
}

func (f *fakeTUIPrompter) Spin(ctx context.Context, page terminal.Page, _ string, work func(context.Context)) {
	f.pages = append(f.pages, page)
	f.spins++
	work(ctx)
}

func (f *fakeTUIPrompter) Finish(page terminal.Page, _ []string) {
	f.pages = append(f.pages, page)
	f.finished++
}

func (f *fakeTUIPrompter) Clear() { f.cleared++ }

func newWizardTestCmd(out *bytes.Buffer) *cobra.Command {
	c := &cobra.Command{}
	c.SetContext(context.Background())
	c.SetOut(out)
	return c
}

func TestAttnWizardProbeFailRetryKeyAndSave(t *testing.T) {
	ui := &fakeTUIPrompter{
		steps: []fakeTUIStep{
			{kind: "select", choice: "openai"},
			{kind: "select", index: 0},               // first OpenAI model
			{kind: "select", choice: "strict"},       // autonomy mode
			{kind: "secret", text: ""},               // empty key -> inline error notice
			{kind: "secret", text: "sk-bad-key"},     // probe fails
			{kind: "select", choice: "key"},          // in-page retry -> Change API key
			{kind: "secret", text: "sk-good-key"},    // probe succeeds
			{kind: "select", choice: "enable"},       // in-page enable consent -> Save and enable now
		},
	}
	var probes []string
	probeFn := func(_ context.Context, cfg model.LocalConfig) model.ProbeResult {
		probes = append(probes, cfg.APIKey)
		if cfg.APIKey == "sk-bad-key" {
			return model.ProbeResult{OK: false, Reason: "unauthorized", Text: "401 invalid API key"}
		}
		return model.ProbeResult{OK: true, Model: cfg.Model, Latency: 120 * time.Millisecond}
	}
	var committed *model.LocalConfig
	commitFn := func(_ *cobra.Command, cfg model.LocalConfig, _ model.ProbeResult) error {
		copyCfg := cfg
		committed = &copyCfg
		return nil
	}
	var stdout bytes.Buffer
	if err := runAttnConfigWizardWith(newWizardTestCmd(&stdout), model.LocalConfig{}, ui, probeFn, commitFn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if committed == nil {
		t.Fatal("expected commitFn to be called after successful retry")
	}
	if committed.Preset != "openai" || committed.Mode != "strict" || committed.APIKey != "sk-good-key" || !committed.Enabled {
		t.Fatalf("committed = %+v", committed)
	}
	if len(probes) != 2 || probes[0] != "sk-bad-key" || probes[1] != "sk-good-key" {
		t.Fatalf("probes = %v, want [sk-bad-key sk-good-key]", probes)
	}
	if ui.spins != 2 || ui.finished != 1 {
		t.Fatalf("spins=%d finished=%d, want 2 and 1", ui.spins, ui.finished)
	}
	// Verify empty key produced an inline error notice instead of exiting.
	sawEmptyKeyNotice := false
	for _, p := range ui.pages {
		if p.Notice != nil && p.Notice.Kind == terminal.NoticeErr && strings.Contains(p.Notice.Title, "API key is required") {
			sawEmptyKeyNotice = true
			break
		}
	}
	if !sawEmptyKeyNotice {
		t.Fatal("expected inline error notice when empty key was submitted")
	}
}

func TestAttnWizardBackNavigationAndCustomLoopbackSkipsKey(t *testing.T) {
	ui := &fakeTUIPrompter{
		steps: []fakeTUIStep{
			{kind: "select", choice: "openai"},
			{kind: "select", err: terminal.ErrBack}, // back from Model to Provider
			{kind: "select", choice: attnCustomEndpoint},
			{kind: "input", text: "http://127.0.0.1:11434/v1/chat/completions"},
			{kind: "select", choice: string(model.ProtocolOpenAIChat)},
			{kind: "input", text: "qwen2.5:7b"},
			{kind: "select", choice: "assist"},
			{kind: "select", choice: "save_only"}, // keep off explicitly
		},
	}
	var committed *model.LocalConfig
	probeFn := func(_ context.Context, cfg model.LocalConfig) model.ProbeResult {
		return model.ProbeResult{OK: true, Model: cfg.Model, Latency: 15 * time.Millisecond}
	}
	commitFn := func(_ *cobra.Command, cfg model.LocalConfig, _ model.ProbeResult) error {
		copyCfg := cfg
		committed = &copyCfg
		return nil
	}
	var stdout bytes.Buffer
	if err := runAttnConfigWizardWith(newWizardTestCmd(&stdout), model.LocalConfig{}, ui, probeFn, commitFn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if committed == nil {
		t.Fatal("expected loopback custom config to commit")
	}
	if committed.APIKey != model.LoopbackKeyPlaceholder || committed.Model != "qwen2.5:7b" || committed.Enabled {
		t.Fatalf("committed = %+v", committed)
	}
}

func TestAttnWizardCancelAfterProbeFailurePrintsCancelledAndSkipsCommit(t *testing.T) {
	ui := &fakeTUIPrompter{
		steps: []fakeTUIStep{
			{kind: "select", choice: "ollama"},
			{kind: "select", index: 0},
			{kind: "select", choice: "assist"},
			{kind: "select", choice: "cancel"}, // cancel at probe-failed screen
		},
	}
	probeFn := func(_ context.Context, _ model.LocalConfig) model.ProbeResult {
		return model.ProbeResult{OK: false, Reason: "unreachable", Text: "connection refused"}
	}
	commitCalled := false
	commitFn := func(_ *cobra.Command, _ model.LocalConfig, _ model.ProbeResult) error {
		commitCalled = true
		return nil
	}
	var stdout bytes.Buffer
	if err := runAttnConfigWizardWith(newWizardTestCmd(&stdout), model.LocalConfig{}, ui, probeFn, commitFn); err != nil {
		t.Fatalf("cancel should return nil, got %v", err)
	}
	if commitCalled {
		t.Fatal("commitFn must not be called on cancel")
	}
	if !strings.Contains(stdout.String(), "cancelled; nothing was changed") {
		t.Fatalf("stdout = %q, want cancelled message", stdout.String())
	}
	if ui.cleared == 0 {
		t.Fatal("expected Clear() on cancel")
	}
}

func TestFeedbackComposeWizardSupportsBackNavigation(t *testing.T) {
	t.Cleanup(func() {
		feedbackKindFlag = ""
		feedbackCommandFlag = ""
		feedbackNoteFlag = ""
	})
	feedbackKindFlag = ""
	feedbackCommandFlag = ""
	feedbackNoteFlag = ""

	ui := &fakeTUIPrompter{
		steps: []fakeTUIStep{
			{kind: "select", index: 0},              // Issue
			{kind: "select", err: terminal.ErrBack}, // Back to Issue
			{kind: "select", index: 1},              // Pick 2nd Issue
			{kind: "select", index: 0},              // Command
			{kind: "input", text: "hung on up"},     // Details
		},
	}
	if err := composeFeedbackWith(ui); err != nil {
		t.Fatalf("composeFeedbackWith error: %v", err)
	}
	if feedbackKindFlag == "" || feedbackCommandFlag == "" || feedbackNoteFlag != "hung on up" {
		t.Fatalf("flags = (%q, %q, %q)", feedbackKindFlag, feedbackCommandFlag, feedbackNoteFlag)
	}
	if ui.cleared == 0 {
		t.Fatal("expected Clear() after compose completes")
	}
}
