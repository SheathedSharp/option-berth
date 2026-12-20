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
	hooksAgent   string
	hooksGlobal  bool
	hooksDir     string
	hooksBinary  string
	hooksNoMCP   bool
	hooksMCPOnly bool
	hooksNoSkill bool
	hooksDryRun  bool
	hooksJSON    bool

	hooksRemoveAgent  string
	hooksRemoveGlobal bool
	hooksRemoveDir    string
	hooksRemoveDryRun bool
	hooksRemoveJSON   bool

	hooksStatusDir    string
	hooksStatusBinary string
	hooksStatusJSON   bool
)

var hooksCmd = &cobra.Command{
	Use:   "hooks",
	Short: "Connect or manage coding-agent hooks, MCP config, and the bundled skill",
	Long: "Connect coding agents to option-berth (passive Attention hooks, 5-tool MCP\n" +
		"server registration, and the bundled option-berth skill).\n\n" +
		"Run bare `oberth hooks` in a terminal to open an interactive multi-select TUI,\n" +
		"or use `install`, `remove`, and `status` directly for scripts and CI.",
	GroupID: commandGroupAgents,
	Args:    cobra.NoArgs,
	RunE:    runHooksInstall,
}

var hooksInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "Install Oberth hooks, MCP config, and the bundled skill for coding agents",
	Long: "Idempotently wire detected or named coding agents (claude, codex, cursor,\n" +
		"grok, pi, omp, agy) with passive Attention hooks, `oberth mcp` registration,\n" +
		"and the bundled option-berth skill. Preserves unrelated user keys and hooks;\n" +
		"reversible anytime with `oberth hooks remove`.",
	Args: cobra.NoArgs,
	RunE: runHooksInstall,
}

var hooksRemoveCmd = &cobra.Command{
	Use:   "remove",
	Short: "Remove Oberth hooks, MCP config, and the bundled skill from coding agents",
	Long: "Cleanly remove Oberth-owned hook entries, MCP registration, and the managed\n" +
		"option-berth skill without touching unrelated user settings or live symlinks.",
	Args: cobra.NoArgs,
	RunE: runHooksRemove,
}

var hooksStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show detection and wiring status for all supported coding agents",
	Args:  cobra.NoArgs,
	RunE:  runHooksStatus,
}

func bindHooksInstallFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&hooksAgent, "agent", "detected", "Agent: claude|codex|cursor|grok|pi|omp|agy|all|detected")
	cmd.Flags().BoolVar(&hooksGlobal, "global", true, "Install into the user home (default when --dir is omitted)")
	cmd.Flags().StringVar(&hooksDir, "dir", "", "Repository directory for repo-scoped install")
	cmd.Flags().StringVar(&hooksBinary, "binary", "oberth", "Oberth executable command written into hook/MCP configs")
	cmd.Flags().BoolVar(&hooksNoMCP, "no-mcp", false, "Skip MCP registration")
	cmd.Flags().BoolVar(&hooksMCPOnly, "mcp-only", false, "Install MCP only (skips hooks and skill)")
	cmd.Flags().BoolVar(&hooksNoSkill, "no-skill", false, "Skip installing the bundled option-berth skill")
	cmd.Flags().BoolVar(&hooksDryRun, "dry-run", false, "Print what would change without writing")
	cmd.Flags().BoolVar(&hooksJSON, "json", false, "Emit machine-readable JSON")
}

func init() {
	bindHooksInstallFlags(hooksCmd)
	bindHooksInstallFlags(hooksInstallCmd)

	hooksRemoveCmd.Flags().StringVar(&hooksRemoveAgent, "agent", "all", "Agent: claude|codex|cursor|grok|pi|omp|agy|all")
	hooksRemoveCmd.Flags().BoolVar(&hooksRemoveGlobal, "global", true, "Remove from user home")
	hooksRemoveCmd.Flags().StringVar(&hooksRemoveDir, "dir", "", "Repository directory")
	hooksRemoveCmd.Flags().BoolVar(&hooksRemoveDryRun, "dry-run", false, "Print what would change without writing")
	hooksRemoveCmd.Flags().BoolVar(&hooksRemoveJSON, "json", false, "Emit machine-readable JSON")

	hooksStatusCmd.Flags().StringVar(&hooksStatusDir, "dir", "", "Repository directory for repo-scoped probe")
	hooksStatusCmd.Flags().StringVar(&hooksStatusBinary, "binary", "oberth", "Oberth executable command to match")
	hooksStatusCmd.Flags().BoolVar(&hooksStatusJSON, "json", false, "Emit machine-readable JSON")

	hooksCmd.AddCommand(hooksInstallCmd, hooksRemoveCmd, hooksStatusCmd)
	rootCmd.AddCommand(hooksCmd)
}

func runHooksStatus(cmd *cobra.Command, _ []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	repoDir, _ := os.Getwd()
	if strings.TrimSpace(hooksStatusDir) != "" {
		if abs, err := filepath.Abs(hooksStatusDir); err == nil {
			repoDir = abs
		}
	}
	binary := strings.TrimSpace(hooksStatusBinary)
	if binary == "" {
		binary = "oberth"
	}
	asJSON := hooksStatusJSON || jsonMode
	return printAgentProbe(cmd.OutOrStdout(), home, repoDir, binary, asJSON)
}

func runHooksInstall(cmd *cobra.Command, _ []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	repoDir, _ := os.Getwd()
	if strings.TrimSpace(hooksDir) != "" {
		if abs, err := filepath.Abs(hooksDir); err == nil {
			repoDir = abs
		}
	}
	binary := strings.TrimSpace(hooksBinary)
	if binary == "" {
		binary = "oberth"
	}
	asJSON := hooksJSON || jsonMode
	if hooksWizardApplies(cmd, asJSON) {
		return runHooksWizard(cmd, home, repoDir, binary)
	}
	base, scope, err := resolveHooksBase(hooksDir, hooksGlobal, home)
	if err != nil {
		return err
	}
	agents, err := selectAgents(hooksAgent, home, repoDir, binary, scope)
	if err != nil {
		return usageError{err}
	}
	if len(agents) == 0 {
		if asJSON {
			return writePrettyJSON(cmd.OutOrStdout(), []agenthooks.InitResult{})
		}
		if scope == agenthooks.ScopeGlobal {
			fmt.Fprintln(cmd.ErrOrStderr(), "No globally installed coding agents detected. Pass --agent <name> to install anyway.")
		} else {
			fmt.Fprintln(cmd.ErrOrStderr(), "No supported coding agents detected. Pass --agent <name> to install anyway.")
		}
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
			Worktree: worktree, NoMCP: hooksNoMCP, MCPOnly: hooksMCPOnly,
			NoSkill: hooksNoSkill, DryRun: hooksDryRun,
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

func runHooksRemove(cmd *cobra.Command, _ []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	base, scope, err := resolveHooksBase(hooksRemoveDir, hooksRemoveGlobal, home)
	if err != nil {
		return err
	}
	agents, err := selectAgents(hooksRemoveAgent, home, "", "oberth", scope)
	if err != nil {
		return usageError{err}
	}
	results := make([]agenthooks.UninitHooksResult, 0)
	for _, agent := range agents {
		res, err := agenthooks.UninitHooks(agent, base, hooksRemoveDryRun)
		if err != nil {
			return err
		}
		if res.HookChanged || res.MCPChanged || res.SkillChanged {
			results = append(results, res)
		}
	}
	asJSON := hooksRemoveJSON || jsonMode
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

func resolveHooksBase(dir string, global bool, home string) (string, agenthooks.Scope, error) {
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

func selectAgents(spec, home, repo, binary string, scope agenthooks.Scope) ([]agenthooks.AgentKind, error) {
	spec = strings.ToLower(strings.TrimSpace(spec))
	switch spec {
	case "", "detected":
		var out []agenthooks.AgentKind
		probes := agenthooks.ProbeAgents(home, repo, binary)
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
