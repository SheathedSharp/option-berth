package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
	"github.com/spf13/cobra"
)

type fakeHooksUI struct {
	multiSteps [][]bool
	multiErrs  []error
	multiPos   int

	selectChoices []string
	selectErrs    []error
	selectPos     int

	pages    []terminal.Page
	finished int
	cleared  int
}

func (f *fakeHooksUI) MultiSelect(page terminal.Page, _ []terminal.Choice, _ []bool) ([]bool, error) {
	f.pages = append(f.pages, page)
	i := f.multiPos
	f.multiPos++
	if i < len(f.multiErrs) && f.multiErrs[i] != nil {
		return nil, f.multiErrs[i]
	}
	if i < len(f.multiSteps) {
		return f.multiSteps[i], nil
	}
	return nil, terminal.ErrCancelled
}

func (f *fakeHooksUI) Select(page terminal.Page, choices []terminal.Choice, _ int) (int, error) {
	f.pages = append(f.pages, page)
	i := f.selectPos
	f.selectPos++
	if i < len(f.selectErrs) && f.selectErrs[i] != nil {
		return 0, f.selectErrs[i]
	}
	if i < len(f.selectChoices) {
		for idx, c := range choices {
			if c.Value == f.selectChoices[i] {
				return idx, nil
			}
		}
	}
	return 0, nil
}

func (f *fakeHooksUI) Finish(page terminal.Page, _ []string) {
	f.pages = append(f.pages, page)
	f.finished++
}

func (f *fakeHooksUI) Clear() { f.cleared++ }

func TestHooksWizardSelectsAgentsBackNavAndAppliesMCPOnly(t *testing.T) {
	probes := []agenthooks.AgentProbeInfo{
		{Agent: agenthooks.AgentClaude, Slug: "claude", DisplayName: "Claude Code", DetectedGlobal: true},
		{Agent: agenthooks.AgentCodex, Slug: "codex", DisplayName: "Codex", DetectedGlobal: true, MCPConfigured: true},
		{Agent: agenthooks.AgentCursor, Slug: "cursor", DisplayName: "Cursor", DetectedGlobal: false},
	}
	ui := &fakeHooksUI{
		multiSteps: [][]bool{
			{false, false, false}, // empty -> inline warning
			{true, true, false},   // select claude + codex
			{false, true, false},  // after Back from Mode, pick codex only
		},
		selectErrs:    []error{terminal.ErrBack, nil},
		selectChoices: []string{"", "mcp_only"},
	}
	var applied []agenthooks.InitOptions
	applyFn := func(opts agenthooks.InitOptions) (agenthooks.InitResult, error) {
		applied = append(applied, opts)
		return agenthooks.InitResult{Agent: opts.Agent.Slug(), Scope: opts.Scope, Changed: true, MCPChanged: true}, nil
	}
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)

	err := runHooksWizardWith(cmd, "/tmp/home", "/tmp/repo", "oberth", ui,
		func(_, _, _ string) []agenthooks.AgentProbeInfo { return probes }, applyFn)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(applied) != 1 || applied[0].Agent != agenthooks.AgentCodex || !applied[0].MCPOnly || applied[0].NoMCP {
		t.Fatalf("applied = %+v, want codex mcp_only", applied)
	}
	if ui.finished != 1 {
		t.Fatalf("finished = %d, want 1", ui.finished)
	}
	sawWarn := false
	for _, p := range ui.pages {
		if p.Notice != nil && p.Notice.Kind == terminal.NoticeWarn && strings.Contains(p.Notice.Title, "Select at least one") {
			sawWarn = true
			break
		}
	}
	if !sawWarn {
		t.Fatal("expected inline warning when zero agents were selected")
	}
}

func TestHooksWizardCancelLeavesDiskUntouched(t *testing.T) {
	probes := []agenthooks.AgentProbeInfo{
		{Agent: agenthooks.AgentClaude, Slug: "claude", DisplayName: "Claude Code", DetectedGlobal: true},
	}
	ui := &fakeHooksUI{
		multiErrs: []error{terminal.ErrCancelled},
	}
	applyCalled := false
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)

	err := runHooksWizardWith(cmd, "/tmp/home", "/tmp/repo", "oberth", ui,
		func(_, _, _ string) []agenthooks.AgentProbeInfo { return probes },
		func(agenthooks.InitOptions) (agenthooks.InitResult, error) {
			applyCalled = true
			return agenthooks.InitResult{}, nil
		},
	)
	if err != nil {
		t.Fatalf("cancel should return nil, got %v", err)
	}
	if applyCalled {
		t.Fatal("applyFn must not run on cancel")
	}
	if !strings.Contains(out.String(), "cancelled; nothing was changed") {
		t.Fatalf("stdout = %q, want cancelled notice", out.String())
	}
	if ui.cleared == 0 {
		t.Fatal("expected Clear() on cancel")
	}
}

func TestHooksWizardStaysOutOfExplicitInstallAndFlagPaths(t *testing.T) {
	resetHooksFlags(t)
	cmd := &cobra.Command{Use: "hooks"}
	cmd.Flags().StringVar(&hooksAgent, "agent", "detected", "")
	cmd.Flags().BoolVar(&hooksGlobal, "global", true, "")
	if err := cmd.Flags().Set("agent", "detected"); err != nil {
		t.Fatal(err)
	}
	if hooksWizardApplies(cmd, false) {
		t.Fatal("explicit --agent flag must bypass interactive wizard")
	}
	installCmd := &cobra.Command{Use: "install"}
	if hooksWizardApplies(installCmd, false) {
		t.Fatal("explicit `oberth hooks install` must bypass interactive wizard")
	}
}
