package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/spf13/cobra"
)

var (
	initHooksAgent   string
	initHooksGlobal  bool
	initHooksDir     string
	initHooksBinary  string
	initHooksNoMCP   bool
	initHooksMCPOnly bool
	initHooksNoSkill bool
	initHooksDryRun  bool
	initHooksStatus  bool
	initHooksJSON    bool

	uninitHooksAgent  string
	uninitHooksGlobal bool
	uninitHooksDir    string
	uninitHooksDryRun bool
	uninitHooksJSON   bool
)

var initHooksCmd = &cobra.Command{
	Use:   "init-hooks",
	Short: "Install Oberth hooks, MCP config and the bundled skill for coding agents",
	Long: "Connect coding agents to option-berth (hooks, MCP server registration, and the\n" +
		"bundled option-berth skill). With no flags on an interactive terminal, opens a\n" +
		"guided TUI checklist to pick agents and integration mode. Pass explicit flags\n" +
		"(for example --agent detected --global, --mcp-only, or --dry-run) for scripted\n" +
		"non-interactive runs. Reversible anytime with `oberth uninit-hooks`.",
	GroupID: commandGroupInfra,
	Args:    cobra.NoArgs,
	RunE:    runInitHooks,
}

var uninitHooksCmd = &cobra.Command{
	Use:     "uninit-hooks",
	Short:   "Remove Oberth hooks, MCP config and the bundled skill from coding agents",
	GroupID: commandGroupInfra,
	Args:    cobra.NoArgs,
	RunE:    runUninitHooks,
}

func init() {
	initHooksCmd.Flags().StringVar(&initHooksAgent, "agent", "detected", "Agent: claude|codex|cursor|grok|pi|omp|agy|all|detected")
	initHooksCmd.Flags().BoolVar(&initHooksGlobal, "global", true, "Install into the user home (default when --dir is omitted)")
	initHooksCmd.Flags().StringVar(&initHooksDir, "dir", "", "Repository directory for repo-scoped install")
	initHooksCmd.Flags().StringVar(&initHooksBinary, "binary", "oberth", "Oberth executable command written into hook/MCP configs")
	initHooksCmd.Flags().BoolVar(&initHooksNoMCP, "no-mcp", false, "Skip MCP registration")
	initHooksCmd.Flags().BoolVar(&initHooksMCPOnly, "mcp-only", false, "Install MCP only (skips hooks and skill)")
	initHooksCmd.Flags().BoolVar(&initHooksNoSkill, "no-skill", false, "Skip installing the bundled option-berth skill")
	initHooksCmd.Flags().BoolVar(&initHooksDryRun, "dry-run", false, "Print what would change without writing")
	initHooksCmd.Flags().BoolVar(&initHooksStatus, "status", false, "Show probe status for all agents")
	initHooksCmd.Flags().BoolVar(&initHooksJSON, "json", false, "Emit machine-readable JSON")
	rootCmd.AddCommand(initHooksCmd)

	uninitHooksCmd.Flags().StringVar(&uninitHooksAgent, "agent", "all", "Agent: claude|codex|cursor|grok|pi|omp|agy|all")
	uninitHooksCmd.Flags().BoolVar(&uninitHooksGlobal, "global", true, "Remove from user home")
	uninitHooksCmd.Flags().StringVar(&uninitHooksDir, "dir", "", "Repository directory")
	uninitHooksCmd.Flags().BoolVar(&uninitHooksDryRun, "dry-run", false, "Print what would change without writing")
	uninitHooksCmd.Flags().BoolVar(&uninitHooksJSON, "json", false, "Emit machine-readable JSON")
	rootCmd.AddCommand(uninitHooksCmd)
}

func runInitHooks(cmd *cobra.Command, _ []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	repoDir, _ := os.Getwd()
	if strings.TrimSpace(initHooksDir) != "" {
		if abs, err := filepath.Abs(initHooksDir); err == nil {
			repoDir = abs
		}
	}
	binary := strings.TrimSpace(initHooksBinary)
	if binary == "" {
		binary = "oberth"
	}
	asJSON := initHooksJSON || jsonMode
	if initHooksStatus {
		return printAgentProbe(cmd.OutOrStdout(), home, repoDir, binary, asJSON)
	}
	if initHooksWizardApplies(cmd, asJSON) {
		return runInitHooksWizard(cmd, home, repoDir, binary)
	}
	base, scope, err := resolveInitBase(initHooksDir, initHooksGlobal, home)
	if err != nil {
		return err
	}
	agents, err := selectAgents(initHooksAgent, home, repoDir, scope)
	if err != nil {
		return usageError{err}
	}
	if len(agents) == 0 {
		if asJSON {
			return writePrettyJSON(cmd.OutOrStdout(), []agenthooks.InitResult{})
		}
		fmt.Fprintln(cmd.ErrOrStderr(), "No supported coding agents detected. Pass --agent <name> to install anyway.")
		return printAgentProbe(cmd.OutOrStdout(), home, repoDir, binary, false)
	}
	worktree := ""
	if scope == agenthooks.ScopeRepo {
		worktree = base
	}
	results := make([]agenthooks.InitResult, 0, len(agents))
	for _, agent := range agents {
		res, err := agenthooks.InitHooks(agenthooks.InitOptions{
			Agent: agent, BaseDir: base, Scope: scope, Binary: binary,
			Worktree: worktree, NoMCP: initHooksNoMCP, MCPOnly: initHooksMCPOnly,
			NoSkill: initHooksNoSkill, DryRun: initHooksDryRun,
		})
		if err != nil {
			return err
		}
		results = append(results, res)
	}
	if asJSON {
		return writePrettyJSON(cmd.OutOrStdout(), results)
	}
	for _, res := range results {
		if !res.Changed && !res.SkillSkippedSymlink {
			fmt.Fprintf(cmd.OutOrStdout(), "  %s %s (%s)  %s\n",
				display.Dim("·"), display.Bold(res.Agent), scopeLabel(res.Scope), display.Dim("already up to date"))
			continue
		}
		if res.Changed {
			fmt.Fprintf(cmd.OutOrStdout(), "  %s %s (%s)\n",
				display.Green("✔"), display.Bold(res.Agent), scopeLabel(res.Scope))
			if res.HookChanged && res.HookPath != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "      %s  %s\n", display.Dim("hooks"), shortPath(res.HookPath))
			}
			if res.MCPChanged && res.MCPPath != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "      %s  %s\n", display.Dim("mcp  "), shortPath(res.MCPPath))
			}
			if res.SkillChanged && res.SkillPath != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "      %s  %s\n", display.Dim("skill"), shortPath(res.SkillPath))
			}
		}
		if res.SkillSkippedSymlink && res.SkillPath != "" {
			if !res.Changed {
				fmt.Fprintf(cmd.OutOrStdout(), "  %s %s (%s)\n",
					display.Dim("·"), display.Bold(res.Agent), scopeLabel(res.Scope))
			}
			fmt.Fprintf(cmd.OutOrStdout(), "      %s  %s %s\n",
				display.Dim("skill"), shortPath(res.SkillPath), display.Dim("(symlink kept)"))
		}
	}
	return nil
}

func runUninitHooks(cmd *cobra.Command, _ []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	base, scope, err := resolveInitBase(uninitHooksDir, uninitHooksGlobal, home)
	if err != nil {
		return err
	}
	agents, err := selectAgents(uninitHooksAgent, home, "", scope)
	if err != nil {
		return usageError{err}
	}
	results := make([]agenthooks.UninitHooksResult, 0)
	for _, agent := range agents {
		res, err := agenthooks.UninitHooks(agent, base, uninitHooksDryRun)
		if err != nil {
			return err
		}
		if res.HookChanged || res.MCPChanged || res.SkillChanged {
			results = append(results, res)
		}
	}
	asJSON := uninitHooksJSON || jsonMode
	if asJSON {
		return writePrettyJSON(cmd.OutOrStdout(), results)
	}
	if len(results) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), display.Dim("No oberth hooks, MCP configs, or skills found to remove."))
		return nil
	}
	for _, res := range results {
		fmt.Fprintf(cmd.OutOrStdout(), "  %s %s  %s\n", display.Green("✔"), display.Bold(res.Agent), display.Dim("removed"))
		for _, p := range res.HookPaths {
			fmt.Fprintf(cmd.OutOrStdout(), "      %s  %s\n", display.Dim("hooks"), shortPath(p))
		}
		for _, p := range res.MCPPaths {
			fmt.Fprintf(cmd.OutOrStdout(), "      %s  %s\n", display.Dim("mcp  "), shortPath(p))
		}
		for _, p := range res.SkillPaths {
			fmt.Fprintf(cmd.OutOrStdout(), "      %s  %s\n", display.Dim("skill"), shortPath(p))
		}
	}
	return nil
}

func resolveInitBase(dir string, global bool, home string) (string, agenthooks.Scope, error) {
	if strings.TrimSpace(dir) != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", agenthooks.ScopeRepo, err
		}
		return abs, agenthooks.ScopeRepo, nil
	}
	if global {
		return home, agenthooks.ScopeGlobal, nil
	}
	return agenthooks.ResolveInstallBase(".", false, home)
}

func selectAgents(spec, home, repo string, scope agenthooks.Scope) ([]agenthooks.AgentKind, error) {
	spec = strings.ToLower(strings.TrimSpace(spec))
	switch spec {
	case "", "detected":
		var out []agenthooks.AgentKind
		probes := agenthooks.ProbeAgents(home, repo, "oberth")
		for _, p := range probes {
			if scope == agenthooks.ScopeGlobal {
				if p.DetectedGlobal {
					out = append(out, p.Agent)
				}
			} else if p.DetectedRepo || p.DetectedGlobal {
				out = append(out, p.Agent)
			}
		}
		return out, nil
	case "all":
		return agenthooks.AllAgents, nil
	default:
		k, err := agenthooks.ParseAgentKind(spec)
		if err != nil {
			return nil, err
		}
		return []agenthooks.AgentKind{k}, nil
	}
}

func printAgentProbe(w io.Writer, home, repo, binary string, asJSON bool) error {
	probes := agenthooks.ProbeAgents(home, repo, binary)
	if asJSON {
		return writePrettyJSON(w, probes)
	}
	fmt.Fprintln(w, display.Bold("Coding agent integrations"))
	fmt.Fprintln(w)
	fmt.Fprintf(w, "  %s  %s  %s  %s  %s\n",
		display.Dim(display.PadDisplay("AGENT", 8)),
		display.Dim(display.PadDisplay("DETECTED", 10)),
		display.Dim(display.PadDisplay("HOOKS", 10)),
		display.Dim(display.PadDisplay("MCP", 7)),
		display.Dim("SKILL"),
	)
	for _, p := range probes {
		det := formatScopeCell(p.DetectedGlobal, p.DetectedRepo, true)
		hooks := formatScopeCell(p.HookConfiguredGlobal, p.HookConfiguredRepo, false)
		mcpCell := display.Dim("· off")
		if p.MCPConfigured {
			mcpCell = display.Green("✔ on")
		}
		skillCell := display.Dim("· off")
		if p.SkillConfiguredGlobal || p.SkillConfiguredRepo {
			skillCell = display.Green("✔ synced")
		}
		fmt.Fprintf(w, "  %s  %s  %s  %s  %s\n",
			display.Bold(display.PadDisplay(p.Slug, 8)),
			display.PadDisplay(det, 10),
			display.PadDisplay(hooks, 10),
			display.PadDisplay(mcpCell, 7),
			skillCell,
		)
	}
	return nil
}

func formatScopeCell(global, repo, isDetect bool) string {
	switch {
	case global && repo:
		if isDetect {
			return display.Green("● both")
		}
		return display.Green("✔ both")
	case global:
		if isDetect {
			return display.Green("● global")
		}
		return display.Green("✔ global")
	case repo:
		if isDetect {
			return display.Green("● repo")
		}
		return display.Green("✔ repo")
	default:
		if isDetect {
			return display.Dim("○ —")
		}
		return display.Dim("· off")
	}
}

func writePrettyJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func scopeLabel(s agenthooks.Scope) string {
	if s == agenthooks.ScopeGlobal {
		return "global"
	}
	return "repo"
}
