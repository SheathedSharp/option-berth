package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/spf13/cobra"
)

var (
	hooksAgentFlag  string
	hooksGlobalFlag bool
	hooksDirFlag    string
	hooksBinaryFlag string
	hooksNoMCPFlag  bool
	hooksNoSkillFlg bool
	hooksDryRunFlag bool
)

var hooksCmd = &cobra.Command{
	Use:     "hooks",
	Short:   "Install, inspect, or remove Option-Berth v5 hooks (PreToolUse/PostToolUse/Stop), MCP, and skill",
	GroupID: commandGroupAgents,
}

var hooksInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "Wire Option-Berth v5 hooks, 3-primitive MCP server, and slim skill for coding agents",
	Args:  cobra.NoArgs,
	RunE:  runHooksInstall,
}

var hooksUninstallCmd = &cobra.Command{
	Use:     "uninstall",
	Aliases: []string{"remove"},
	Short:   "Remove Option-Berth hooks, MCP server registration, and managed skill cleanly",
	Args:    cobra.NoArgs,
	RunE:    runHooksUninstall,
}

var hooksStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show which coding agents have Option-Berth hooks, MCP, and skill installed",
	Args:  cobra.NoArgs,
	RunE:  runHooksStatus,
}

func init() {
	for _, c := range []*cobra.Command{hooksInstallCmd, hooksUninstallCmd} {
		c.Flags().StringVar(&hooksAgentFlag, "agent", "detected", "Target agent: claude, codex, cursor, grok, pi, omp, agy, detected, or all")
		c.Flags().BoolVar(&hooksGlobalFlag, "global", false, "Install into user home (~/.claude, ~/.codex, ...) instead of repository")
		c.Flags().StringVar(&hooksDirFlag, "dir", "", "Target repository directory (when --global is false)")
		c.Flags().BoolVar(&hooksDryRunFlag, "dry-run", false, "Preview changes without modifying disk")
	}
	hooksInstallCmd.Flags().StringVar(&hooksBinaryFlag, "binary", "oberth", "oberth binary path to write into hook/MCP entries")
	hooksInstallCmd.Flags().BoolVar(&hooksNoMCPFlag, "no-mcp", false, "Skip writing MCP server entry")
	hooksInstallCmd.Flags().BoolVar(&hooksNoSkillFlg, "no-skill", false, "Skip installing the bundled option-berth skill")

	hooksCmd.AddCommand(hooksInstallCmd, hooksUninstallCmd, hooksStatusCmd)
	rootCmd.AddCommand(hooksCmd)
}

func resolveHookTargetAgents(home, repo string) ([]agenthooks.AgentKind, error) {
	sel := strings.ToLower(strings.TrimSpace(hooksAgentFlag))
	if sel == "" || sel == "detected" {
		probes := agenthooks.ProbeAgents(home, repo, hooksBinaryFlag)
		var out []agenthooks.AgentKind
		for _, p := range probes {
			if p.DetectedGlobal || p.DetectedRepo {
				out = append(out, p.Agent)
			}
		}
		return out, nil
	}
	if sel == "all" {
		return append([]agenthooks.AgentKind(nil), agenthooks.AllAgents...), nil
	}
	var out []agenthooks.AgentKind
	for _, part := range strings.Split(sel, ",") {
		k, err := agenthooks.ParseAgentKind(strings.TrimSpace(part))
		if err != nil {
			return nil, usageError{err}
		}
		out = append(out, k)
	}
	return out, nil
}

func runHooksInstall(cmd *cobra.Command, _ []string) error {
	home, _ := os.UserHomeDir()
	repo := strings.TrimSpace(hooksDirFlag)
	if repo == "" {
		repo, _ = resolveWorktreeRoot("")
	}
	agents, err := resolveHookTargetAgents(home, repo)
	if err != nil {
		return err
	}
	scope := agenthooks.ScopeRepo
	baseDir := repo
	wt := repo
	if hooksGlobalFlag {
		scope = agenthooks.ScopeGlobal
		baseDir = home
		wt = ""
	}
	var results []agenthooks.InitResult
	for _, agent := range agents {
		res, err := agenthooks.InitHooks(agenthooks.InitOptions{
			Agent:    agent,
			BaseDir:  baseDir,
			Scope:    scope,
			Binary:   hooksBinaryFlag,
			Worktree: wt,
			NoMCP:    hooksNoMCPFlag,
			NoSkill:  hooksNoSkillFlg,
			DryRun:   hooksDryRunFlag,
		})
		if err != nil {
			return err
		}
		results = append(results, res)
	}
	if flagJSON {
		return writeJSONTo(cmd.OutOrStdout(), map[string]any{"results": results})
	}
	if len(results) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), display.Dim("No matching coding agents detected (pass --agent claude|codex|cursor|all)."))
		return nil
	}
	for _, r := range results {
		status := "up-to-date"
		if r.Changed {
			status = "installed"
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s %-8s %s  hooks=%s\n", display.GlyphOK(), r.Agent, status, shortPath(r.HookPath))
	}
	return nil
}

func runHooksUninstall(cmd *cobra.Command, _ []string) error {
	home, _ := os.UserHomeDir()
	repo := strings.TrimSpace(hooksDirFlag)
	if repo == "" {
		repo, _ = resolveWorktreeRoot("")
	}
	agents, err := resolveHookTargetAgents(home, repo)
	if err != nil {
		return err
	}
	baseDir := repo
	if hooksGlobalFlag {
		baseDir = home
	}
	var results []agenthooks.UninitHooksResult
	for _, agent := range agents {
		res, err := agenthooks.UninitHooks(agent, baseDir, hooksDryRunFlag)
		if err != nil {
			return err
		}
		results = append(results, res)
	}
	if flagJSON {
		return writeJSONTo(cmd.OutOrStdout(), map[string]any{"results": results})
	}
	for _, r := range results {
		fmt.Fprintf(cmd.OutOrStdout(), "%s %-8s removed (hooks=%v mcp=%v skill=%v)\n",
			display.GlyphOK(), r.Agent, r.HookChanged, r.MCPChanged, r.SkillChanged)
	}
	return nil
}

func runHooksStatus(cmd *cobra.Command, _ []string) error {
	home, _ := os.UserHomeDir()
	repo, _ := resolveWorktreeRoot("")
	probes := agenthooks.ProbeAgents(home, repo, "oberth")
	if flagJSON {
		return writeJSONTo(cmd.OutOrStdout(), map[string]any{"agents": probes})
	}
	for _, p := range probes {
		fmt.Fprintf(cmd.OutOrStdout(), "%-8s global(detected=%v hooks=%v mcp=%v skill=%v)  repo(detected=%v hooks=%v skill=%v)\n",
			p.Agent.Slug(),
			p.DetectedGlobal, p.HookConfiguredGlobal, p.MCPConfigured, p.SkillConfiguredGlobal,
			p.DetectedRepo, p.HookConfiguredRepo, p.SkillConfiguredRepo)
	}
	return nil
}
