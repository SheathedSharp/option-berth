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
	initHooksNoMCP   bool
	initHooksMCPOnly bool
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
	Use:     "init-hooks",
	Short:   "Install Oberth hooks and MCP config for coding agents",
	GroupID: commandGroupInfra,
	RunE:    runInitHooks,
}

var uninitHooksCmd = &cobra.Command{
	Use:     "uninit-hooks",
	Short:   "Remove Oberth hooks and MCP config from coding agents",
	GroupID: commandGroupInfra,
	RunE:    runUninitHooks,
}

func init() {
	initHooksCmd.Flags().StringVar(&initHooksAgent, "agent", "detected", "Agent: claude|codex|cursor|grok|pi|omp|agy|all|detected")
	initHooksCmd.Flags().BoolVar(&initHooksGlobal, "global", true, "Install into the user home (default when --dir is omitted)")
	initHooksCmd.Flags().StringVar(&initHooksDir, "dir", "", "Repository directory for repo-scoped install")
	initHooksCmd.Flags().BoolVar(&initHooksNoMCP, "no-mcp", false, "Install hooks only")
	initHooksCmd.Flags().BoolVar(&initHooksMCPOnly, "mcp-only", false, "Install MCP only")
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
	if initHooksStatus {
		return printAgentProbe(cmd.OutOrStdout(), home, repoDir, initHooksJSON)
	}
	agents, err := selectAgents(initHooksAgent, home, repoDir)
	if err != nil {
		return err
	}
	if len(agents) == 0 {
		fmt.Fprintln(cmd.ErrOrStderr(), "No supported coding agents detected. Pass --agent <name> to install anyway.")
		return printAgentProbe(cmd.OutOrStdout(), home, repoDir, false)
	}
	base, scope, err := resolveInitBase(initHooksDir, initHooksGlobal, home)
	if err != nil {
		return err
	}
	binary := executableOrDefault()
	worktree := ""
	if scope == agenthooks.ScopeRepo {
		worktree = base
	}
	var results []agenthooks.InitResult
	for _, agent := range agents {
		res, err := agenthooks.InitHooks(agenthooks.InitOptions{
			Agent: agent, BaseDir: base, Scope: scope, Binary: binary,
			Worktree: worktree, NoMCP: initHooksNoMCP, MCPOnly: initHooksMCPOnly, DryRun: initHooksDryRun,
		})
		if err != nil {
			return err
		}
		results = append(results, res)
	}
	if initHooksJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(results)
	}
	for _, res := range results {
		if !res.Changed {
			continue
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s (%s): updated", res.Agent, scopeLabel(res.Scope))
		if res.HookChanged && res.HookPath != "" {
			fmt.Fprintf(cmd.OutOrStdout(), " hooks %s", res.HookPath)
		}
		if res.MCPChanged && res.MCPPath != "" {
			fmt.Fprintf(cmd.OutOrStdout(), " mcp %s", res.MCPPath)
		}
		fmt.Fprintln(cmd.OutOrStdout())
	}
	return nil
}

func runUninitHooks(cmd *cobra.Command, _ []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	agents, err := selectAgents(uninitHooksAgent, home, "")
	if err != nil {
		return err
	}
	base, _, err := resolveInitBase(uninitHooksDir, uninitHooksGlobal, home)
	if err != nil {
		return err
	}
	var results []agenthooks.UninitHooksResult
	for _, agent := range agents {
		res, err := agenthooks.UninitHooks(agent, base, uninitHooksDryRun)
		if err != nil {
			return err
		}
		if res.HookChanged || res.MCPChanged {
			results = append(results, res)
		}
	}
	if uninitHooksJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(results)
	}
	for _, res := range results {
		fmt.Fprintf(cmd.OutOrStdout(), "%s: removed oberth hooks/mcp", res.Agent)
		for _, p := range res.HookPaths {
			fmt.Fprintf(cmd.OutOrStdout(), " %s", p)
		}
		for _, p := range res.MCPPaths {
			fmt.Fprintf(cmd.OutOrStdout(), " %s", p)
		}
		fmt.Fprintln(cmd.OutOrStdout())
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

func selectAgents(spec, home, repo string) ([]agenthooks.AgentKind, error) {
	spec = strings.ToLower(strings.TrimSpace(spec))
	switch spec {
	case "", "detected":
		var out []agenthooks.AgentKind
		probes := agenthooks.ProbeAgents(home, repo, "oberth")
		for _, p := range probes {
			if p.DetectedGlobal || p.DetectedRepo {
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

func printAgentProbe(w io.Writer, home, repo string, asJSON bool) error {
	probes := agenthooks.ProbeAgents(home, repo, executableOrDefault())
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(probes)
	}
	fmt.Fprintln(w, display.Bold("Agent hooks / MCP status"))
	for _, p := range probes {
		fmt.Fprintf(w, "  %-7s detected(global=%v repo=%v) hooks(global=%v repo=%v) mcp=%v\n",
			p.Slug, p.DetectedGlobal, p.DetectedRepo,
			p.HookConfiguredGlobal, p.HookConfiguredRepo, p.MCPConfigured)
	}
	return nil
}

func scopeLabel(s agenthooks.Scope) string {
	if s == agenthooks.ScopeGlobal {
		return "global"
	}
	return "repo"
}