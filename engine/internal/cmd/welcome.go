package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/buildinfo"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/impact"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/versioncheck"
)

const welcomeRuntimeTimeout = 180 * time.Millisecond

// welcomeSnapshot carries the read-only local facts shown on bare `oberth`.
// Collecting it never autostarts a Runtime Service, never writes disk, and
// finishes in milliseconds on normal setups.
type welcomeSnapshot struct {
	Version versioncheck.State

	RuntimeOnline   bool
	RuntimePID      int
	RuntimeUptime   string
	RuntimeOutdated bool

	WiredAgents []string

	ActiveWorktrees int
	ActiveServices  int

	CurrentRepo    string
	CurrentRunning int
	CurrentTotal   int
	CurrentIssues  int

	Impact  impact.Summary
	Compact bool
}

// humanStart lists the commands a human developer actually invokes day to day.
// The coding agent's daily service loop (`inspect`, `logs`, `up`, `restart`,
// `down`) lives on `oberth mcp` and passive hooks rather than asking a human
// to type those commands by hand.
var humanStart = []signpostRow{
	{"oberth hooks", "Connect or manage coding agents (MCP, hooks, skill)"},
	{"oberth init", "Declare or adopt a project's oberth.yaml"},
	{"oberth worktrees", "Overview of every active worktree and port"},
	{"oberth status -w", "Live dashboard for the current project"},
	{"oberth stats", "Verified agent assists, savings formula, and DIY weights"},
	{"oberth doctor", "Check installation, permissions, and runtime health"},
}

func collectWelcomeSnapshot(ctx context.Context) welcomeSnapshot {
	if ctx == nil {
		ctx = context.Background()
	}
	home := paths.Dir()
	snap := welcomeSnapshot{
		Version: versioncheck.State{Current: buildinfo.VersionValue()},
		Impact:  impact.Summarize(home, loadedConfig.Impact, time.Now()),
		Compact: loadedConfig != nil && loadedConfig.Display.WelcomeCompact,
	}

	// 1. Probe wired coding agents globally (pure local file stat/read, <5ms).
	if userHome, err := os.UserHomeDir(); err == nil {
		for _, p := range agenthooks.ProbeAgents(userHome, "", "oberth") {
			if p.HookConfiguredGlobal || p.MCPConfigured || p.SkillConfiguredGlobal {
				snap.WiredAgents = append(snap.WiredAgents, p.Slug)
			}
		}
	}

	// 2. Check current directory for a project manifest (pure local stat).
	wd, _ := os.Getwd()
	curName, curRoot := "", ""
	if wd != "" {
		curName, curRoot = projectAt(wd)
		if curRoot != "" && manifestAt(curRoot) == "" {
			curName, curRoot = "", ""
		}
	}

	// 3. Query already-running Runtime Service (strictly no autostart, 180ms cap).
	var runtimeUpdate *rpc.UpdateStatus
	if !noRuntimeServiceFlag {
		dialCtx, cancel := context.WithTimeout(ctx, welcomeRuntimeTimeout)
		if conn, err := connectRunning(dialCtx); err == nil {
			snap.RuntimeOnline = true
			snap.RuntimePID = conn.Hello().PID

			var st rpc.RuntimeServiceStatusResult
			if callErr := conn.Call(dialCtx, "runtime.service.status", rpc.Empty{}, &st); callErr == nil {
				if st.PID > 0 {
					snap.RuntimePID = st.PID
				}
				snap.RuntimeUptime = st.Uptime
				if st.Commit != "" && buildinfo.Commit != "" && buildinfo.Commit != "unknown" && st.Commit != buildinfo.Commit {
					snap.RuntimeOutdated = true
				}
				runtimeUpdate = st.Update
			}

			var listed rpc.GroupsListResult
			if callErr := conn.Call(dialCtx, "groups.list", rpc.Empty{}, &listed); callErr == nil {
				for _, g := range listed.Groups {
					running := 0
					for _, svc := range g.Services {
						if svc.Running {
							running++
						}
					}
					if running > 0 {
						snap.ActiveWorktrees++
						snap.ActiveServices += running
					}
					if curName != "" && g.Name == curName {
						snap.CurrentRepo = g.Name
						snap.CurrentRunning = running
						snap.CurrentTotal = len(g.Services)
					}
				}
			}
			conn.Close()
		}
		cancel()
	}

	if curRoot != "" {
		if snap.CurrentRepo == "" {
			snap.CurrentRepo = curName
		}
		notes := attn.SummarizeNotes(home, curRoot)
		snap.CurrentIssues = notes.Active
	}

	// 4. Resolve version/update state with 0ms cache priority from Runtime Service.
	snap.Version = resolveWelcomeVersion(ctx, snap.RuntimeOnline, runtimeUpdate)
	return snap
}

func resolveWelcomeVersion(ctx context.Context, runtimeOnline bool, rtUpdate *rpc.UpdateStatus) versioncheck.State {
	current := buildinfo.VersionValue()
	state := versioncheck.State{Current: current}
	if loadedConfig != nil && !loadedConfig.UpdateCheck.ResolvedEnabled() {
		return state
	}
	if !versioncheck.IsRelease(current) || !versioncheck.Enabled() {
		return state
	}
	cacheTTL := versioncheck.SuccessTTL
	if loadedConfig != nil {
		if interval := loadedConfig.UpdateCheck.ResolvedInterval(); interval > cacheTTL {
			cacheTTL = interval
		}
	}
	// Fast path (0ms): read what the Runtime Service cached in the background.
	if cached, ok := versioncheck.ReadCached(current, cacheTTL); ok {
		return cached
	}
	if rtUpdate != nil && rtUpdate.Latest != "" {
		return versioncheck.State{Current: current, Latest: rtUpdate.Latest}
	}
	// If the Runtime Service is running it owns background release checks, so
	// keep bare `oberth` instant rather than blocking on network.
	if runtimeOnline {
		return state
	}
	checked, _ := versioncheck.Lookup(ctx, current, false, versioncheck.WelcomeTimeout)
	return checked
}

// printWelcome renders the bare-`oberth` home cockpit:
//   - Adaptive brand mark + positioning + version/update state
//   - Live local status pulse (runtime, wired agents, worktrees/current repo, impact)
//   - Clear human-vs-coding-agent split so humans know what they run vs what
//     their coding agent drives automatically via MCP and hooks
func printWelcome(w io.Writer, snap welcomeSnapshot) {
	fmt.Fprintln(w, logoBlock(versionLine(snap.Version)))
	fmt.Fprintln(w)
	printWelcomeStatus(w, snap)

	if snap.Version.UpdateAvailable() {
		printUpgrade(w, snap.Version.Latest)
	}
	if snap.Compact {
		return
	}

	fmt.Fprintln(w)
	width := signpostWidth(humanStart)
	signpost(w, "For you (human CLI):", width, humanStart)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  Handled by your coding agent:")
	fmt.Fprintln(w, "    "+display.Dim("Once wired via `oberth hooks`, your agent runs inspect, logs, up, restart,"))
	fmt.Fprintln(w, "    "+display.Dim("and down automatically via `oberth mcp` and passive hooks."))
	fmt.Fprintln(w, "    "+display.Dim("Run `oberth --help` for every command and the `--json` fallback contract."))
}

func printWelcomeStatus(w io.Writer, snap welcomeSnapshot) {
	fmt.Fprintln(w, "  Status:")
	row := func(label, val string) {
		fmt.Fprintf(w, "    %s  %s\n", display.Dim(display.PadDisplay(label, 9)), val)
	}

	// Runtime row.
	if snap.RuntimeOnline {
		var meta []string
		if snap.RuntimePID > 0 {
			meta = append(meta, fmt.Sprintf("pid %d", snap.RuntimePID))
		}
		if snap.RuntimeUptime != "" {
			meta = append(meta, "up "+snap.RuntimeUptime)
		}
		detail := "running"
		if len(meta) > 0 {
			detail += " " + display.Dim("("+strings.Join(meta, " · ")+")")
		}
		if snap.RuntimeOutdated {
			detail += "  " + display.Yellow("outdated build → oberth runtime service restart")
		}
		row("runtime", display.Green("●")+" "+detail)
	} else {
		row("runtime", display.Dim("○ offline  (oberth runtime service run -d)"))
	}

	// Coding agents row.
	if len(snap.WiredAgents) > 0 {
		row("agents", display.Green("●")+" "+strings.Join(snap.WiredAgents, ", ")+"  "+display.Dim("(hooks · mcp · skill)"))
	} else {
		row("agents", display.Yellow("○")+" none connected  "+display.Dim("(run `oberth hooks` to connect Claude, Codex, Cursor…)"))
	}

	// Current repo or active worktrees row.
	if snap.CurrentRepo != "" {
		hereVal := display.Bold(snap.CurrentRepo)
		if snap.CurrentTotal > 0 {
			hereVal += fmt.Sprintf(" · %d/%d running", snap.CurrentRunning, snap.CurrentTotal)
		}
		if snap.CurrentIssues > 0 {
			hereVal += " · " + display.Yellow(fmt.Sprintf("%d open %s", snap.CurrentIssues, pluralWord(snap.CurrentIssues, "note")))
		}
		hereVal += "  " + display.Dim("(oberth status)")
		row("here", hereVal)
	} else if snap.ActiveWorktrees > 0 {
		row("worktrees", fmt.Sprintf("%d active · %d %s running  %s",
			snap.ActiveWorktrees,
			snap.ActiveServices,
			pluralWord(snap.ActiveServices, "service"),
			display.Dim("(oberth worktrees)")))
	}

	// Factual impact / value row.
	m := snap.Impact.Measured
	e := snap.Impact.Estimated
	if m.AgentAssists > 0 {
		sincePart := ""
		if m.InstalledSince != "" {
			sincePart = " " + display.Dim("since "+m.InstalledSince)
		}
		line1 := fmt.Sprintf("%s agent %s%s%s",
			display.Bold(fmt.Sprintf("%d", m.AgentAssists)),
			pluralWord(m.AgentAssists, "assist"),
			sincePart,
			formatChannelBreakdown(m.ByChannel))
		row("impact", line1)

		estParts := []string{
			display.Green("~"+impact.FormatTokens(e.TokensSaved)) + " tokens",
			display.Green("~"+impact.FormatSteps(e.StepsSaved)) + " steps",
			display.Green("~"+impact.FormatDuration(e.SecondsSaved)) + " saved",
		}
		if e.EstimatedUSD != nil {
			estParts = append(estParts, display.Green(fmt.Sprintf("~$%.2f", *e.EstimatedUSD)))
		}
		fmt.Fprintf(w, "    %s  %s %s  %s\n",
			display.PadDisplay("", 9),
			display.Dim("est."),
			strings.Join(estParts, display.Dim(" · ")),
			display.Dim("(oberth stats)"))
	} else if m.HumanOps > 0 {
		row("impact", fmt.Sprintf("0 agent assists yet · %d human CLI %s  %s",
			m.HumanOps, pluralWord(m.HumanOps, "op"), display.Dim("(oberth stats)")))
	} else if len(snap.WiredAgents) > 0 {
		row("impact", display.Dim("0 agent assists yet — starts counting once an agent runs oberth"))
	} else {
		row("impact", display.Dim("0 agent assists yet — connect an agent with `oberth hooks`"))
	}
}
