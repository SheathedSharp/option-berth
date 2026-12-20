package cmd

// `oberth setup` is the unified, guided four-step onboarding TUI
// (Agents -> Attention -> Feedback -> Ready). Both `install.sh` and people
// running `oberth setup` later share this exact flow, so onboarding stays one
// coherent terminal experience instead of shell `[y/N]` prompts stitched around
// separate subcommands.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/buildinfo"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/feedback"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
	"github.com/spf13/cobra"
)

var (
	setupNoHooksFlag bool
	setupJSONFlag    bool
)

var setupWizardSteps = []string{"Agents", "Attention", "Feedback", "Ready"}

var setupCmd = &cobra.Command{
	Use:     "setup",
	Short:   "Guided setup for coding agents, Attention, and feedback",
	GroupID: commandGroupInfra,
	Long: "Walk through a four-step interactive TUI to wire detected coding agents\n" +
		"(hooks, MCP server, and bundled skill), optionally configure and live-test\n" +
		"Attention model triage, and choose redacted bug reporting (via gh or a\n" +
		"coding-agent / browser link).\n\n" +
		"Safe to re-run anytime: existing settings are detected and preserved unless\n" +
		"you change them. Outside an interactive terminal (or with --json), reports\n" +
		"current setup state without blocking for input.",
	Args: cobra.NoArgs,
	RunE: runSetup,
}

func init() {
	setupCmd.Flags().BoolVar(&setupNoHooksFlag, "no-hooks", false, "Skip the coding agent integration step")
	setupCmd.Flags().BoolVar(&setupJSONFlag, "json", false, "Print current setup status as JSON without prompting")
	rootCmd.AddCommand(setupCmd)
}

type setupPrompter interface {
	tuiPrompter
	MultiSelect(page terminal.Page, choices []terminal.Choice, initialSelected []bool) ([]bool, error)
}

type setupDeps struct {
	home                  string
	repoDir               string
	binary                string
	noHooks               bool
	probeAgents           func(homeDir, repoDir, binary string) []agenthooks.AgentProbeInfo
	applyAgent            func(agenthooks.InitOptions) (agenthooks.InitResult, error)
	loadAttn              func() (model.LocalConfig, bool, error)
	saveAttn              func(model.LocalConfig) error
	probeAttn             func(context.Context, model.LocalConfig) model.ProbeResult
	probeGH               func(context.Context) feedback.GHAccount
	loadFeedback          func() (feedback.Consent, bool, error)
	saveFeedback          func(feedback.Consent) error
	probeRuntime          func(context.Context) (bool, int)
	feedbackDisabledByEnv func() bool
}

func defaultSetupDeps() (setupDeps, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return setupDeps{}, err
	}
	repoDir, _ := os.Getwd()
	return setupDeps{
		home:        home,
		repoDir:     repoDir,
		binary:      "oberth",
		noHooks:     setupNoHooksFlag,
		probeAgents: agenthooks.ProbeAgents,
		applyAgent:  agenthooks.InitHooks,
		loadAttn:    model.LoadLocalConfig,
		saveAttn: func(cfg model.LocalConfig) error {
			return model.WriteSettings(paths.AttnConfigPath(), cfg)
		},
		probeAttn: model.ProbeOnce,
		probeGH:   feedback.GHLogin,
		loadFeedback: func() (feedback.Consent, bool, error) {
			return feedback.LoadConsent(paths.FeedbackPath())
		},
		saveFeedback: func(c feedback.Consent) error {
			return feedback.WriteConsent(paths.FeedbackPath(), c)
		},
		probeRuntime:          probeRuntimeQuick,
		feedbackDisabledByEnv: feedbackDisabledByEnv,
	}, nil
}

func probeRuntimeQuick(ctx context.Context) (bool, int) {
	if noRuntimeServiceFlag {
		return false, 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dialCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	conn, err := connectRunning(dialCtx)
	if err != nil {
		return false, 0
	}
	defer conn.Close()
	var st rpc.RuntimeServiceStatusResult
	if err := conn.Call(dialCtx, "runtime.service.status", rpc.Empty{}, &st); err == nil && st.PID > 0 {
		return true, st.PID
	}
	return true, conn.Hello().PID
}

type setupStatusDoc struct {
	Schema    string               `json:"schema"`
	Agents    setupAgentsSummary   `json:"agents"`
	Runtime   setupRuntimeSummary  `json:"runtime"`
	Attention setupAttnSummary     `json:"attention"`
	Feedback  setupFeedbackSummary `json:"feedback"`
}

type setupAgentsSummary struct {
	Detected []string `json:"detected"`
	Wired    []string `json:"wired"`
}

type setupRuntimeSummary struct {
	Running bool `json:"running"`
	PID     int  `json:"pid,omitempty"`
}

type setupAttnSummary struct {
	Enabled  bool   `json:"enabled"`
	Preset   string `json:"preset,omitempty"`
	Model    string `json:"model,omitempty"`
	Mode     string `json:"mode,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
}

type setupFeedbackSummary struct {
	Decision      string `json:"decision"`
	Enabled       bool   `json:"enabled"`
	DisabledByEnv bool   `json:"disabled_by_env"`
	Channel       string `json:"channel"`
	Account       string `json:"account,omitempty"`
}

func collectSetupStatus(ctx context.Context, deps setupDeps) setupStatusDoc {
	probes := deps.probeAgents(deps.home, deps.repoDir, deps.binary)
	detected := make([]string, 0, len(probes))
	wired := make([]string, 0, len(probes))
	for _, p := range probes {
		if p.DetectedGlobal || p.DetectedRepo {
			detected = append(detected, p.Slug)
		}
		if p.HookConfiguredGlobal || p.HookConfiguredRepo || p.MCPConfigured || p.SkillConfiguredGlobal || p.SkillConfiguredRepo {
			wired = append(wired, p.Slug)
		}
	}

	online, pid := deps.probeRuntime(ctx)

	attnCfg, attnPresent, attnErr := deps.loadAttn()
	attnSummary := setupAttnSummary{}
	if attnPresent && attnErr == nil {
		attnSummary = setupAttnSummary{
			Enabled:  attnCfg.Enabled,
			Preset:   attnCfg.Preset,
			Model:    attnCfg.Model,
			Mode:     model.NormalizeMode(attnCfg.Mode),
			Endpoint: attnCfg.Endpoint,
		}
	}

	fbConsent, fbPresent, fbErr := deps.loadFeedback()
	fbDisabled := deps.feedbackDisabledByEnv()
	ghAccount := deps.probeGH(ctx)
	fbSummary := setupFeedbackSummary{
		Decision:      feedbackDecision(fbConsent, fbPresent, fbErr),
		Enabled:       fbErr == nil && fbPresent && fbConsent.Enabled() && !fbDisabled,
		DisabledByEnv: fbDisabled,
		Channel:       feedback.ChannelFor(ghAccount),
		Account:       ghAccount.Account,
	}

	return setupStatusDoc{
		Schema:    "oberth.setup.status/v1",
		Agents:    setupAgentsSummary{Detected: detected, Wired: wired},
		Runtime:   setupRuntimeSummary{Running: online, PID: pid},
		Attention: attnSummary,
		Feedback:  fbSummary,
	}
}

func runSetup(cmd *cobra.Command, _ []string) error {
	deps, err := defaultSetupDeps()
	if err != nil {
		return err
	}
	asJSON := setupJSONFlag || jsonMode
	if asJSON {
		doc := collectSetupStatus(cmd.Context(), deps)
		return printJSON(doc)
	}
	if !terminal.Interactive() {
		doc := collectSetupStatus(cmd.Context(), deps)
		renderSetupPlainStatus(cmd.OutOrStdout(), doc)
		return nil
	}
	session := terminal.NewSession(os.Stderr)
	return runSetupWizardWith(cmd, deps, session)
}

func renderSetupPlainStatus(w io.Writer, doc setupStatusDoc) {
	fmt.Fprintln(w, display.Bold("option-berth setup status"))
	if len(doc.Agents.Wired) > 0 {
		fmt.Fprintf(w, "  agents     %s %s  %s\n", display.GlyphOK(), strings.Join(doc.Agents.Wired, ", "), display.Dim("(hooks · mcp · skill)"))
	} else {
		fmt.Fprintf(w, "  agents     %s %s\n", display.GlyphIdle(), display.Dim("none wired — run `oberth init-hooks --agent detected --global`"))
	}
	if doc.Runtime.Running {
		fmt.Fprintf(w, "  runtime    %s running (pid %d)\n", display.GlyphOK(), doc.Runtime.PID)
	} else {
		fmt.Fprintf(w, "  runtime    %s %s\n", display.GlyphIdle(), display.Dim("offline — run `oberth runtime service run --detach`"))
	}
	if doc.Attention.Enabled {
		fmt.Fprintf(w, "  attention  %s on (%s)\n", display.GlyphOK(), firstNonEmptyString(doc.Attention.Model, "configured"))
	} else {
		fmt.Fprintf(w, "  attention  %s %s\n", display.GlyphIdle(), display.Dim("off (local notes stay on) — run `oberth attn config` in a terminal"))
	}
	switch {
	case doc.Feedback.DisabledByEnv:
		fmt.Fprintf(w, "  feedback   %s %s\n", display.GlyphIdle(), display.Dim("disabled by "+feedbackOffEnv))
	case doc.Feedback.Enabled && doc.Feedback.Channel == "gh":
		who := "gh"
		if doc.Feedback.Account != "" {
			who = "gh @" + doc.Feedback.Account
		}
		fmt.Fprintf(w, "  feedback   %s enabled (%s)\n", display.GlyphOK(), who)
	case doc.Feedback.Enabled:
		fmt.Fprintf(w, "  feedback   %s enabled (coding agent / browser)\n", display.GlyphOK())
	default:
		fmt.Fprintf(w, "  feedback   %s %s\n", display.GlyphIdle(), display.Dim("off — run `oberth feedback on` to enable"))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, display.Dim("Run `oberth setup` in an interactive terminal for the guided TUI."))
}

type setupState struct {
	agentsSkipped bool
	agentsWired   []string
	attnEnabled   bool
	attnModel     string
	attnMode      string
	fbDisabledEnv bool
	fbEnabled     bool
	fbChannel     string
	fbAccount     string
}

func (s setupState) summaryFields(includeAgents, includeAttn, includeFeedback bool) []terminal.Field {
	var fields []terminal.Field
	if includeAgents {
		switch {
		case s.agentsSkipped:
			fields = append(fields, terminal.Field{Label: "agents", Value: "skipped"})
		case len(s.agentsWired) > 0:
			fields = append(fields, terminal.Field{Label: "agents", Value: strings.Join(s.agentsWired, ", ")})
		default:
			fields = append(fields, terminal.Field{Label: "agents", Value: "none wired"})
		}
	}
	if includeAttn {
		if s.attnEnabled {
			val := "on"
			if s.attnModel != "" {
				val = "on (" + s.attnModel + ")"
			}
			fields = append(fields, terminal.Field{Label: "attention", Value: val})
		} else {
			fields = append(fields, terminal.Field{Label: "attention", Value: "off (local notes on)"})
		}
	}
	if includeFeedback {
		switch {
		case s.fbDisabledEnv:
			fields = append(fields, terminal.Field{Label: "feedback", Value: "disabled by env"})
		case s.fbEnabled && s.fbChannel == "gh":
			if s.fbAccount != "" {
				fields = append(fields, terminal.Field{Label: "feedback", Value: "on (gh @" + s.fbAccount + ")"})
			} else {
				fields = append(fields, terminal.Field{Label: "feedback", Value: "on (gh)"})
			}
		case s.fbEnabled:
			fields = append(fields, terminal.Field{Label: "feedback", Value: "on (agent / browser)"})
		default:
			fields = append(fields, terminal.Field{Label: "feedback", Value: "off"})
		}
	}
	return fields
}

func runSetupWizardWith(cmd *cobra.Command, deps setupDeps, ui setupPrompter) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	const (
		setupStepAgents = iota
		setupStepAttn
		setupStepFeedback
		setupStepReady
	)

	state := setupState{
		agentsSkipped: deps.noHooks,
		fbDisabledEnv: deps.feedbackDisabledByEnv(),
	}

	// Seed agent state so skipping step 1 still reflects already-wired agents.
	probes := deps.probeAgents(deps.home, deps.repoDir, deps.binary)
	selected := make([]bool, len(probes))
	detectedCount := 0
	for i, p := range probes {
		if p.DetectedGlobal {
			selected[i] = true
			detectedCount++
		}
		if p.HookConfiguredGlobal || p.MCPConfigured || p.SkillConfiguredGlobal {
			state.agentsWired = append(state.agentsWired, p.Slug)
		}
	}

	// Seed Attention state.
	attnCfg, attnPresent, attnErr := deps.loadAttn()
	if attnErr != nil {
		attnCfg = model.LocalConfig{}
		attnPresent = false
	}
	if attnPresent && attnCfg.Enabled {
		state.attnEnabled = true
		state.attnModel = attnCfg.Model
		state.attnMode = model.NormalizeMode(attnCfg.Mode)
	}

	// Seed Feedback state (gh probe runs once when reaching step 3).
	fbConsent, fbPresent, fbErr := deps.loadFeedback()
	if fbErr == nil && fbPresent && fbConsent.Enabled() && !state.fbDisabledEnv {
		state.fbEnabled = true
	}
	ghProbed := false
	var ghAccount feedback.GHAccount

	step := setupStepAgents
	if deps.noHooks {
		step = setupStepAttn
	}

	for {
		switch step {
		case setupStepAgents:
			choices := make([]terminal.Choice, 0, len(probes))
			for _, p := range probes {
				choices = append(choices, terminal.Choice{
					Value:  p.Slug,
					Label:  p.DisplayName,
					Detail: initHooksProbeDetail(p),
				})
			}
			var notice *terminal.Notice
			if detectedCount == 0 {
				notice = &terminal.Notice{
					Kind:   terminal.NoticeInfo,
					Title:  "No coding agents detected yet",
					Detail: "Press Space to check an agent anyway, or press Enter to skip this step.",
				}
			}
			page := terminal.Page{
				Title:      "Setup",
				Subtitle:   "option-berth",
				Steps:      setupWizardSteps,
				ActiveStep: 0,
				Notice:     notice,
				Prompt:     "Connect coding agents (hooks · MCP · bundled skill)",
				Help:       "Detected agents start checked. Uncheck all to skip. Reversible via 'oberth uninit-hooks'.",
				AllowBack:  false,
			}
			nextSel, err := ui.MultiSelect(page, choices, selected)
			if err != nil {
				return setupWizardStop(cmd, ui, err)
			}
			selected = nextSel
			picked := chosenProbes(probes, selected)
			if len(picked) == 0 {
				state.agentsWired = nil
				state.agentsSkipped = false
			} else {
				wired := make([]string, 0, len(picked))
				for _, p := range picked {
					if _, applyErr := deps.applyAgent(agenthooks.InitOptions{
						Agent:   p.Agent,
						BaseDir: deps.home,
						Scope:   agenthooks.ScopeGlobal,
						Binary:  deps.binary,
					}); applyErr != nil {
						ui.Clear()
						return applyErr
					}
					wired = append(wired, p.Slug)
				}
				state.agentsWired = wired
				state.agentsSkipped = false
			}
			step = setupStepAttn

		case setupStepAttn:
			allowBack := !deps.noHooks
			var choices []terminal.Choice
			var notice *terminal.Notice
			initial := 0
			if state.attnEnabled {
				notice = &terminal.Notice{
					Kind:   terminal.NoticeOK,
					Title:  fmt.Sprintf("Attention is already on (%s)", firstNonEmptyString(state.attnModel, "configured")),
					Detail: fmt.Sprintf("Mode: %s · watches background services and alerts your agent only on relevant issues.", firstNonEmptyString(state.attnMode, "assist")),
				}
				choices = []terminal.Choice{
					{Value: "keep", Label: "Keep current setup", Detail: "continue to feedback step"},
					{Value: "config", Label: "Reconfigure model", Detail: "choose provider, key, and verify live"},
					{Value: "off", Label: "Turn off Attention", Detail: "keep key; local notes still stay on"},
				}
			} else {
				notice = &terminal.Notice{
					Kind:   terminal.NoticeInfo,
					Title:  "Optional model triage (off by default)",
					Detail: "Local Attention notes are already on offline. Add a small model to filter noisy failures — never sends source code or secrets.",
				}
				choices = []terminal.Choice{
					{Value: "config", Label: "Enable Attention", Detail: "choose provider, enter key & verify live"},
					{Value: "skip", Label: "Skip for now", Detail: "keep off; run 'oberth attn config' anytime"},
				}
				initial = 1
			}
			page := terminal.Page{
				Title:      "Setup",
				Subtitle:   "option-berth",
				Steps:      setupWizardSteps,
				ActiveStep: 1,
				Summary:    state.summaryFields(true, false, false),
				Notice:     notice,
				Prompt:     "Configure Attention model triage?",
				AllowBack:  allowBack,
			}
			picked, err := ui.Select(page, choices, initial)
			if errors.Is(err, terminal.ErrBack) && allowBack {
				step = setupStepAgents
				continue
			}
			if err != nil {
				return setupWizardStop(cmd, ui, err)
			}
			switch choices[picked].Value {
			case "config":
				nextCfg, probe, subErr := runAttnConfigSubflow(ctx, attnCfg, ui, deps.probeAttn, attnSubflowOptions{
					Subtitle:           "oberth setup",
					AllowBackFromStart: true,
					AutoEnableOnVerify: true,
				})
				if errors.Is(subErr, terminal.ErrBack) {
					continue
				}
				if subErr != nil {
					return setupWizardStop(cmd, ui, subErr)
				}
				if err := deps.saveAttn(nextCfg); err != nil {
					ui.Clear()
					return err
				}
				attnCfg = nextCfg
				state.attnEnabled = nextCfg.Enabled
				state.attnModel = firstNonEmptyString(probe.Model, nextCfg.Model)
				state.attnMode = model.NormalizeMode(nextCfg.Mode)
			case "off":
				attnCfg.Enabled = false
				if err := deps.saveAttn(attnCfg); err != nil {
					ui.Clear()
					return err
				}
				state.attnEnabled = false
			case "keep", "skip":
				// Keep existing state untouched.
			}
			step = setupStepFeedback

		case setupStepFeedback:
			if state.fbDisabledEnv {
				step = setupStepReady
				continue
			}
			if !ghProbed {
				checkingPage := terminal.Page{
					Title:      "Setup",
					Subtitle:   "option-berth",
					Steps:      setupWizardSteps,
					ActiveStep: 2,
					Summary:    state.summaryFields(true, true, false),
				}
				ui.Spin(ctx, checkingPage, "Checking GitHub CLI (gh)", func(c context.Context) {
					ghAccount = deps.probeGH(c)
				})
				ghProbed = true
				state.fbChannel = feedback.ChannelFor(ghAccount)
				state.fbAccount = ghAccount.Account
			}

			var notice *terminal.Notice
			var choices []terminal.Choice
			initial := 0
			if ghAccount.AttemptsGH() {
				who := "GitHub CLI (gh)"
				if ghAccount.Account != "" {
					who = "GitHub CLI (@" + ghAccount.Account + ")"
				}
				notice = &terminal.Notice{
					Kind:   terminal.NoticeOK,
					Title:  "Found " + who,
					Detail: "When oberth hits a bug, it can file a short redacted issue under your account — exact text is always shown and confirmed first.",
				}
				enableLabel := "Enable via gh"
				if state.fbEnabled {
					enableLabel = "Keep enabled (gh)"
				}
				choices = []terminal.Choice{
					{Value: "on", Label: enableLabel, Detail: "files redacted issues with your approval"},
					{Value: "off", Label: "Keep off", Detail: "never sends anything; change anytime"},
				}
			} else {
				notice = &terminal.Notice{
					Kind:   terminal.NoticeInfo,
					Title:  "No GitHub CLI (gh) needed",
					Detail: "Send redacted bug reports through your coding agent or a prefilled browser link — zero extra CLI tools required.",
				}
				enableLabel := "Enable (agent + link)"
				if state.fbEnabled {
					enableLabel = "Keep enabled"
				}
				choices = []terminal.Choice{
					{Value: "on", Label: enableLabel, Detail: "shows coding-agent prompt & prefilled URL"},
					{Value: "off", Label: "Keep off", Detail: "never sends anything; change anytime"},
				}
			}
			if !state.fbEnabled {
				initial = 1
			}
			page := terminal.Page{
				Title:      "Setup",
				Subtitle:   "option-berth",
				Steps:      setupWizardSteps,
				ActiveStep: 2,
				Summary:    state.summaryFields(true, true, false),
				Notice:     notice,
				Prompt:     "Help improve option-berth? (optional, redacted only)",
				AllowBack:  true,
			}
			picked, err := ui.Select(page, choices, initial)
			if errors.Is(err, terminal.ErrBack) {
				step = setupStepAttn
				continue
			}
			if err != nil {
				return setupWizardStop(cmd, ui, err)
			}
			decision := feedback.DecisionDeclined
			state.fbEnabled = false
			if choices[picked].Value == "on" {
				decision = feedback.DecisionEnabled
				state.fbEnabled = true
			}
			record := feedback.Decide(decision, buildinfo.VersionValue(), time.Now())
			if err := deps.saveFeedback(record); err != nil {
				ui.Clear()
				return err
			}
			step = setupStepReady

		case setupStepReady:
			online, pid := deps.probeRuntime(ctx)
			pal := display.PaletteForWriter(os.Stderr)
			body := renderSetupReadyBody(pal, state, online, pid)
			donePage := terminal.Page{
				Title:      "Setup",
				Subtitle:   "option-berth",
				Steps:      setupWizardSteps,
				ActiveStep: len(setupWizardSteps),
				Notice: &terminal.Notice{
					Kind:   terminal.NoticeOK,
					Title:  "option-berth is ready",
					Detail: "Run 'oberth setup' anytime to update coding agents, Attention, or feedback.",
				},
			}
			ui.Finish(donePage, body)
			return nil
		}
	}
}

func renderSetupReadyBody(pal display.Palette, state setupState, runtimeOnline bool, runtimePID int) []string {
	var rows []string
	agentVal := pal.Dim("○ none wired  (run 'oberth init-hooks' anytime)")
	if state.agentsSkipped {
		agentVal = pal.Dim("○ skipped (--no-hooks)")
	} else if len(state.agentsWired) > 0 {
		agentVal = pal.Green("●") + " " + strings.Join(state.agentsWired, ", ") + "  " + pal.Dim("(hooks · mcp · skill)")
	}
	rows = append(rows, pal.Dim("agents    ")+"  "+agentVal)

	rtVal := pal.Dim("○ offline  (run 'oberth runtime service run -d')")
	if runtimeOnline {
		if runtimePID > 0 {
			rtVal = pal.Green("●") + fmt.Sprintf(" running (pid %d)", runtimePID)
		} else {
			rtVal = pal.Green("●") + " running"
		}
	}
	rows = append(rows, pal.Dim("runtime   ")+"  "+rtVal)

	attnVal := pal.Dim("○ off  (local notes stay on)")
	if state.attnEnabled {
		if state.attnModel != "" {
			attnVal = pal.Green("●") + " on (" + state.attnModel + ")"
		} else {
			attnVal = pal.Green("●") + " on"
		}
	}
	rows = append(rows, pal.Dim("attention ")+"  "+attnVal)

	fbVal := pal.Dim("○ off")
	switch {
	case state.fbDisabledEnv:
		fbVal = pal.Dim("○ disabled by " + feedbackOffEnv)
	case state.fbEnabled && state.fbChannel == "gh":
		if state.fbAccount != "" {
			fbVal = pal.Green("●") + " on (gh @" + state.fbAccount + ")"
		} else {
			fbVal = pal.Green("●") + " on (gh)"
		}
	case state.fbEnabled:
		fbVal = pal.Green("●") + " on (coding agent / browser)"
	}
	rows = append(rows, pal.Dim("feedback  ")+"  "+fbVal)

	if state.fbEnabled && state.fbChannel != "gh" {
		rows = append(rows,
			"",
			pal.Cyan("◆")+" "+pal.Bold("Report a bug with your coding agent (no gh needed):"),
			"  "+pal.Dim(`Ask: "Run 'oberth feedback report --dry-run' and help me file`),
			"  "+pal.Dim(`      the redacted issue at SheathedSharp/option-berth."`),
			"  "+pal.Dim("Or open a prefilled browser form: ")+pal.Bold("oberth feedback report --open"),
		)
	}

	rows = append(rows,
		"",
		pal.Accent("▸")+" "+pal.Dim("New repo: ")+pal.Bold("cd <project> && oberth init"),
		pal.Accent("▸")+" "+pal.Dim("Existing: ")+pal.Bold("cd <project> && oberth up --wait"),
	)
	return rows
}

func setupWizardStop(cmd *cobra.Command, ui setupPrompter, err error) error {
	if ui != nil {
		ui.Clear()
	}
	if errors.Is(err, terminal.ErrCancelled) {
		fmt.Fprintln(cmd.OutOrStdout(), "setup stopped; any completed steps were kept (run `oberth setup` anytime)")
		return nil
	}
	return err
}
