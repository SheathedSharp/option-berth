package cmd

// Interactive TUI card flow for bare `oberth init-hooks` on a terminal:
// Step 1 (Agents): multi-select checklist of supported coding agents with
//                  live detection and current wiring state; detected agents
//                  start pre-checked.
// Step 2 (Mode):   Hooks + MCP + bundled skill (recommended), MCP only, or
//                  Hooks + skill without MCP.
// Step 3 (Apply):  writes only Oberth-owned entries and renders a compact
//                  summary card in place.
//
// Passing any flag (including `--agent detected --global` from install.sh)
// bypasses this wizard so scripted and non-interactive runs stay deterministic.

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
	"github.com/spf13/cobra"
)

var initHooksWizardSteps = []string{"Agents", "Mode", "Apply"}

type initHooksTUIPrompter interface {
	MultiSelect(page terminal.Page, choices []terminal.Choice, initialSelected []bool) ([]bool, error)
	Select(page terminal.Page, choices []terminal.Choice, initial int) (int, error)
	Finish(page terminal.Page, body []string)
	Clear()
}

func initHooksWizardApplies(cmd *cobra.Command, asJSON bool) bool {
	if asJSON || initHooksDryRun || initHooksStatus || !terminal.Interactive() {
		return false
	}
	if strings.TrimSpace(initHooksDir) != "" || !initHooksGlobal ||
		initHooksNoMCP || initHooksMCPOnly || initHooksNoSkill ||
		(strings.TrimSpace(initHooksAgent) != "" && strings.ToLower(strings.TrimSpace(initHooksAgent)) != "detected") ||
		(strings.TrimSpace(initHooksBinary) != "" && strings.TrimSpace(initHooksBinary) != "oberth") {
		return false
	}
	if cmd != nil {
		for _, flag := range []string{"agent", "global", "dir", "binary", "no-mcp", "mcp-only", "no-skill"} {
			if cmd.Flags().Changed(flag) {
				return false
			}
		}
	}
	return true
}

func runInitHooksWizard(cmd *cobra.Command, home, repoDir, binary string) error {
	session := terminal.NewSession(os.Stderr)
	return runInitHooksWizardWith(cmd, home, repoDir, binary, session, agenthooks.ProbeAgents, agenthooks.InitHooks)
}

func runInitHooksWizardWith(
	cmd *cobra.Command,
	home, repoDir, binary string,
	ui initHooksTUIPrompter,
	probeFn func(homeDir, repoDir, binary string) []agenthooks.AgentProbeInfo,
	applyFn func(agenthooks.InitOptions) (agenthooks.InitResult, error),
) error {
	probes := probeFn(home, repoDir, binary)
	choices := make([]terminal.Choice, 0, len(probes))
	selected := make([]bool, len(probes))
	detectedCount := 0
	for i, p := range probes {
		if p.DetectedGlobal {
			selected[i] = true
			detectedCount++
		}
		choices = append(choices, terminal.Choice{
			Value:  p.Slug,
			Label:  p.DisplayName,
			Detail: initHooksProbeDetail(p),
		})
	}

	modeChoices := []terminal.Choice{
		{
			Value:  "full",
			Label:  "Hooks + MCP + bundled skill (recommended)",
			Detail: "full runtime loop, delta MCP tools, and passive Attention hooks",
		},
		{
			Value:  "mcp_only",
			Label:  "MCP only (zero hooks)",
			Detail: "registers 5-tool MCP server only; ideal for restricted Responses gateways",
		},
		{
			Value:  "no_mcp",
			Label:  "Hooks + bundled skill (no MCP)",
			Detail: "passive hooks and CLI skill without MCP server registration",
		},
	}

	var notice *terminal.Notice
	if detectedCount == 0 {
		notice = &terminal.Notice{
			Kind:   terminal.NoticeInfo,
			Title:  "No coding agents detected in this home directory",
			Detail: "Press Space to check any agent you want to configure anyway, or q to cancel.",
		}
	}

	step := 0
	modeIdx := 0
	for {
		switch step {
		case 0:
			page := terminal.Page{
				Title:      "Connect coding agents",
				Subtitle:   "oberth",
				Steps:      initHooksWizardSteps,
				ActiveStep: 0,
				Notice:     notice,
				Prompt:     "Select coding agents to wire (global user config)",
				Help:       "Reversible anytime with 'oberth uninit-hooks'. Unrelated settings are never touched.",
				AllowBack:  false,
			}
			nextSel, err := ui.MultiSelect(page, choices, selected)
			notice = nil
			if err != nil {
				return initHooksWizardStop(cmd, ui, err)
			}
			selected = nextSel
			picked := chosenProbes(probes, selected)
			if len(picked) == 0 {
				notice = &terminal.Notice{
					Kind:   terminal.NoticeWarn,
					Title:  "Select at least one coding agent",
					Detail: "Use Space to toggle an agent, 'a' to select all, or q to cancel.",
				}
				continue
			}
			step = 1

		case 1:
			picked := chosenProbes(probes, selected)
			names := make([]string, 0, len(picked))
			for _, p := range picked {
				names = append(names, p.Slug)
			}
			page := terminal.Page{
				Title:      "Connect coding agents",
				Subtitle:   "oberth",
				Steps:      initHooksWizardSteps,
				ActiveStep: 1,
				Summary: []terminal.Field{
					{Label: "agents", Value: strings.Join(names, ", ")},
					{Label: "scope", Value: "global (~)"},
				},
				Prompt:    "Choose integration mode",
				Help:      "MCP owns the agent's 5-tool daily runtime loop; hooks deliver passive Attention notes.",
				AllowBack: true,
			}
			idx, err := ui.Select(page, modeChoices, modeIdx)
			if errors.Is(err, terminal.ErrBack) {
				step = 0
				continue
			}
			if err != nil {
				return initHooksWizardStop(cmd, ui, err)
			}
			modeIdx = idx
			mode := modeChoices[modeIdx].Value

			results := make([]agenthooks.InitResult, 0, len(picked))
			for _, p := range picked {
				res, applyErr := applyFn(agenthooks.InitOptions{
					Agent:    p.Agent,
					BaseDir:  home,
					Scope:    agenthooks.ScopeGlobal,
					Binary:   binary,
					NoMCP:    mode == "no_mcp",
					MCPOnly:  mode == "mcp_only",
					NoSkill:  false,
					DryRun:   false,
				})
				if applyErr != nil {
					ui.Clear()
					return applyErr
				}
				results = append(results, res)
			}

			var body []string
			changedCount := 0
			for _, res := range results {
				if res.Changed {
					changedCount++
				}
				body = append(body, formatInitHooksResultRow(res))
			}
			doneTitle := fmt.Sprintf("Connected %d coding agent(s)", len(results))
			doneDetail := "Updated Oberth entries only. Run 'oberth uninit-hooks' anytime to remove them."
			if changedCount == 0 {
				doneTitle = fmt.Sprintf("%d coding agent(s) already up to date", len(results))
				doneDetail = "All selected Oberth entries were already current."
			}
			donePage := terminal.Page{
				Title:      "Connect coding agents",
				Subtitle:   "oberth",
				Steps:      initHooksWizardSteps,
				ActiveStep: len(initHooksWizardSteps),
				Summary: []terminal.Field{
					{Label: "agents", Value: strings.Join(names, ", ")},
					{Label: "mode", Value: modeChoices[modeIdx].Label},
				},
				Notice: &terminal.Notice{
					Kind:   terminal.NoticeOK,
					Title:  doneTitle,
					Detail: doneDetail,
				},
			}
			ui.Finish(donePage, body)
			return nil
		}
	}
}

func chosenProbes(probes []agenthooks.AgentProbeInfo, selected []bool) []agenthooks.AgentProbeInfo {
	var out []agenthooks.AgentProbeInfo
	for i, p := range probes {
		if i < len(selected) && selected[i] {
			out = append(out, p)
		}
	}
	return out
}

func initHooksProbeDetail(p agenthooks.AgentProbeInfo) string {
	var parts []string
	if p.DetectedGlobal {
		parts = append(parts, "detected")
	} else {
		parts = append(parts, "not detected")
	}
	var wired []string
	if p.HookConfiguredGlobal {
		wired = append(wired, "hooks")
	}
	if p.MCPConfigured {
		wired = append(wired, "mcp")
	}
	if p.SkillConfiguredGlobal {
		wired = append(wired, "skill")
	}
	if len(wired) > 0 {
		parts = append(parts, "wired: "+strings.Join(wired, "/"))
	}
	return strings.Join(parts, " · ")
}

func formatInitHooksResultRow(res agenthooks.InitResult) string {
	var parts []string
	if res.HookChanged {
		parts = append(parts, "hooks")
	}
	if res.MCPChanged {
		parts = append(parts, "mcp")
	}
	if res.SkillChanged {
		parts = append(parts, "skill")
	}
	if res.SkillSkippedSymlink {
		parts = append(parts, "skill (symlink kept)")
	}
	if len(parts) == 0 {
		return fmt.Sprintf("• %-7s up to date", res.Agent)
	}
	return fmt.Sprintf("• %-7s updated: %s", res.Agent, strings.Join(parts, ", "))
}

func initHooksWizardStop(cmd *cobra.Command, ui initHooksTUIPrompter, err error) error {
	if ui != nil {
		ui.Clear()
	}
	if errors.Is(err, terminal.ErrCancelled) {
		fmt.Fprintln(cmd.OutOrStdout(), "cancelled; nothing was changed")
		return nil
	}
	return err
}
