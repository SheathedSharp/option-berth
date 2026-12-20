package cmd

// First-run onboarding and silent upgrade refresh.
//
// Onboarding is a one-time installation event rather than a permanent public
// CLI subcommand:
//   - Fresh `install.sh` on a terminal invokes the hidden `__onboard` entry
//     directly so the person gets one cohesive four-step arrow-key TUI
//     (Agents -> Attention -> Feedback -> Ready).
//   - Package-manager installs (Homebrew, .deb, .rpm, manual archives) cannot
//     prompt during installation; the first interactive run of bare `oberth`
//     opens the exact same TUI once, then never again.
//   - Upgrades invoke `__onboard --upgrade` to refresh already-wired agent
//     hooks/skills silently and print a two-line upgrade receipt without
//     re-opening the wizard.
//
// Day-2 changes go directly to each focused command (`oberth hooks`,
// `oberth attn config`, `oberth feedback`).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

const (
	onboardingSchema       = "oberth.onboarding/v1"
	onboardingOffEnv       = "BERTH_NO_ONBOARDING"
	onboardingLegacyOffEnv = "BERTH_NO_SETUP"

	onboardingStatusCompleted = "completed"
	onboardingStatusDismissed = "dismissed"
	onboardingStatusSkipped   = "skipped"
)

var (
	onboardNoHooksFlag     bool
	onboardUpgradeFlag     bool
	onboardFromVersionFlag string
	onboardMarkSkippedFlag bool
)

var onboardWizardSteps = []string{"Agents", "Attention", "Feedback", "Ready"}

// onboardCmd is an internal entry point invoked by install scripts. It stays
// hidden from `oberth --help` and completion so onboarding does not stack
// another top-level CLI verb on top of `hooks`, `attn`, and `feedback`.
var onboardCmd = &cobra.Command{
	Use:          "__onboard",
	Hidden:       true,
	SilenceUsage: true,
	Short:        "Internal first-run onboarding and upgrade refresh",
	Args:         cobra.NoArgs,
	RunE:         runOnboardCommand,
}

func init() {
	onboardCmd.Flags().BoolVar(&onboardNoHooksFlag, "no-hooks", false, "Skip coding agent integration or refresh")
	onboardCmd.Flags().BoolVar(&onboardUpgradeFlag, "upgrade", false, "Silently refresh already-wired agents after an upgrade")
	onboardCmd.Flags().StringVar(&onboardFromVersionFlag, "from", "", "Previous version before upgrade")
	onboardCmd.Flags().BoolVar(&onboardMarkSkippedFlag, "mark-skipped", false, "Record that onboarding was skipped and exit")
	rootCmd.AddCommand(onboardCmd)
}

type onboardingRecord struct {
	Schema  string `json:"schema"`
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
	At      string `json:"at,omitempty"`
}

type onboardingPrompter interface {
	tuiPrompter
	MultiSelect(page terminal.Page, choices []terminal.Choice, initialSelected []bool) ([]bool, error)
}

type onboardingDeps struct {
	home                  string
	repoDir               string
	binary                string
	noHooks               bool
	onboardingPath        string
	feedbackPath          string
	attnPath              string
	dbPath                string
	version               string
	now                   func() time.Time
	fileExists            func(string) bool
	writeOnboarding       func(status string) error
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
	onboardingDisabled    func() bool
}

func defaultOnboardingDeps(noHooks bool) (onboardingDeps, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return onboardingDeps{}, err
	}
	repoDir, _ := os.Getwd()
	onboardPath := paths.OnboardingPath()
	ver := buildinfo.VersionValue()
	return onboardingDeps{
		home:           home,
		repoDir:        repoDir,
		binary:         "oberth",
		noHooks:        noHooks,
		onboardingPath: onboardPath,
		feedbackPath:   paths.FeedbackPath(),
		attnPath:       paths.AttnConfigPath(),
		dbPath:         paths.DB(),
		version:        ver,
		now:            time.Now,
		fileExists:     pathExists,
		writeOnboarding: func(status string) error {
			return writeOnboardingRecord(onboardPath, status, ver, time.Now())
		},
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
		onboardingDisabled:    onboardingDisabledByEnv,
	}, nil
}

func pathExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func envTruthy(key string) bool {
	switch strings.TrimSpace(strings.ToLower(os.Getenv(key))) {
	case "", "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func onboardingDisabledByEnv() bool {
	return envTruthy("CI") || envTruthy(onboardingOffEnv) || envTruthy(onboardingLegacyOffEnv)
}

func writeOnboardingRecord(path, status, version string, now time.Time) error {
	rec := onboardingRecord{
		Schema:  onboardingSchema,
		Status:  status,
		Version: version,
		At:      now.UTC().Format(time.RFC3339),
	}
	body, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding onboarding record: %w", err)
	}
	body = append(body, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".onboarding-*.json")
	if err != nil {
		return fmt.Errorf("creating temp onboarding record: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

// needsFirstRunOnboarding reports whether bare `oberth` should open the
// one-time onboarding wizard. Any existing installation state (a recorded
// onboarding status, feedback consent, Attention config, database, or a
// globally wired coding agent) means the person already uses oberth and should
// go straight to the welcome signpost.
func needsFirstRunOnboarding(deps onboardingDeps) bool {
	if deps.onboardingDisabled != nil && deps.onboardingDisabled() {
		return false
	}
	if deps.fileExists(deps.onboardingPath) ||
		deps.fileExists(deps.feedbackPath) ||
		deps.fileExists(deps.attnPath) ||
		deps.fileExists(deps.dbPath) {
		return false
	}
	for _, p := range deps.probeAgents(deps.home, "", deps.binary) {
		if p.HookConfiguredGlobal || p.MCPConfigured || p.SkillConfiguredGlobal {
			return false
		}
	}
	return true
}

// maybeRunFirstRunOnboarding runs the one-time onboarding TUI on the first
// interactive invocation of bare `oberth` (covering Homebrew, .deb/.rpm, and
// manual tarball installs that cannot prompt during package installation).
func maybeRunFirstRunOnboarding(cmd *cobra.Command) (bool, error) {
	if !terminal.Interactive() || onboardingDisabledByEnv() {
		return false, nil
	}
	deps, err := defaultOnboardingDeps(false)
	if err != nil {
		return false, nil
	}
	if !needsFirstRunOnboarding(deps) {
		return false, nil
	}
	session := terminal.NewSession(os.Stderr)
	return true, runOnboardingWizardWith(cmd, deps, session)
}

func runOnboardCommand(cmd *cobra.Command, _ []string) error {
	deps, err := defaultOnboardingDeps(onboardNoHooksFlag)
	if err != nil {
		return err
	}
	if onboardMarkSkippedFlag {
		return deps.writeOnboarding(onboardingStatusSkipped)
	}
	if onboardUpgradeFlag {
		return runUpgradeRefreshWith(cmd, deps, onboardFromVersionFlag)
	}
	if !terminal.Interactive() {
		return nil
	}
	session := terminal.NewSession(os.Stderr)
	return runOnboardingWizardWith(cmd, deps, session)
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

// runUpgradeRefreshWith runs after an upgrade install: it never re-opens the
// onboarding wizard, silently refreshes hooks/MCP/bundled skill only for agents
// that were already wired globally (preserving MCP-only and no-MCP choices),
// marks onboarding complete for pre-onboarding installations, and prints a
// compact two-line upgrade receipt.
func runUpgradeRefreshWith(cmd *cobra.Command, deps onboardingDeps, fromVersion string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	var synced []string
	if !deps.noHooks {
		probes := deps.probeAgents(deps.home, "", deps.binary)
		for _, p := range probes {
			if !p.HookConfiguredGlobal && !p.MCPConfigured && !p.SkillConfiguredGlobal {
				continue
			}
			opts := agenthooks.InitOptions{
				Agent:   p.Agent,
				BaseDir: deps.home,
				Scope:   agenthooks.ScopeGlobal,
				Binary:  deps.binary,
			}
			if p.MCPConfigured && !p.HookConfiguredGlobal && !p.SkillConfiguredGlobal {
				opts.MCPOnly = true
			} else {
				opts.NoHooks = !p.HookConfiguredGlobal
				opts.NoMCP = !p.MCPConfigured
				opts.NoSkill = !p.SkillConfiguredGlobal
			}
			if _, err := deps.applyAgent(opts); err != nil {
				return err
			}
			synced = append(synced, p.Slug)
		}
	}
	if !deps.fileExists(deps.onboardingPath) && deps.writeOnboarding != nil {
		_ = deps.writeOnboarding(onboardingStatusCompleted)
	}

	online, pid := deps.probeRuntime(ctx)
	out := cmd.OutOrStdout()
	cur := strings.TrimSpace(deps.version)
	prev := strings.TrimSpace(fromVersion)

	label := "upgraded  "
	verPart := cur
	switch {
	case prev != "" && cur != "" && prev != cur:
		verPart = prev + " → " + cur
	case prev != "" && cur != "" && prev == cur:
		label = "reinstalled"
		verPart = cur
	case cur == "":
		label = "updated   "
		verPart = "oberth"
	}

	rtPart := display.Dim("runtime offline")
	if online {
		if pid > 0 {
			rtPart = display.Green("●") + fmt.Sprintf(" runtime running (pid %d)", pid)
		} else {
			rtPart = display.Green("●") + " runtime running"
		}
	}
	fmt.Fprintf(out, "%s %s  %s  %s\n", display.Dim(label), display.Bold(verPart), display.Dim("·"), rtPart)

	switch {
	case deps.noHooks:
		fmt.Fprintf(out, "%s %s\n", display.Dim("synced    "), display.Dim("skipped (--no-hooks)"))
	case len(synced) > 0:
		fmt.Fprintf(out, "%s %s %s  %s\n", display.Dim("synced    "), display.Green("✔"), strings.Join(synced, ", "), display.Dim("(hooks · mcp · skill)"))
	default:
		fmt.Fprintf(out, "%s %s\n", display.Dim("synced    "), display.Dim("no wired agents (run 'oberth hooks' anytime)"))
	}
	return nil
}

type onboardingState struct {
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

func (s onboardingState) summaryFields(includeAgents, includeAttn, includeFeedback bool) []terminal.Field {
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

func runOnboardingWizardWith(cmd *cobra.Command, deps onboardingDeps, ui onboardingPrompter) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	const (
		stepAgents = iota
		stepAttn
		stepFeedback
		stepReady
	)

	state := onboardingState{
		agentsSkipped: deps.noHooks,
		fbDisabledEnv: deps.feedbackDisabledByEnv(),
	}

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

	fbConsent, fbPresent, fbErr := deps.loadFeedback()
	if fbErr == nil && fbPresent && fbConsent.Enabled() && !state.fbDisabledEnv {
		state.fbEnabled = true
	}
	ghProbed := false
	var ghAccount feedback.GHAccount

	step := stepAgents
	if deps.noHooks {
		step = stepAttn
	}

	for {
		switch step {
		case stepAgents:
			choices := make([]terminal.Choice, 0, len(probes))
			for _, p := range probes {
				choices = append(choices, terminal.Choice{
					Value:  p.Slug,
					Label:  p.DisplayName,
					Detail: hooksProbeDetail(p),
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
				Title:      "Welcome",
				Subtitle:   "option-berth",
				Steps:      onboardWizardSteps,
				ActiveStep: 0,
				Notice:     notice,
				Prompt:     "Connect coding agents (hooks · MCP · bundled skill)",
				Help:       "Detected agents start checked. Uncheck all to skip. Reversible via 'oberth hooks remove'.",
				AllowBack:  false,
			}
			nextSel, err := ui.MultiSelect(page, choices, selected)
			if err != nil {
				return onboardingWizardStop(cmd, deps, ui, err)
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
			step = stepAttn

		case stepAttn:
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
				Title:      "Welcome",
				Subtitle:   "option-berth",
				Steps:      onboardWizardSteps,
				ActiveStep: 1,
				Summary:    state.summaryFields(true, false, false),
				Notice:     notice,
				Prompt:     "Configure Attention model triage?",
				AllowBack:  allowBack,
			}
			picked, err := ui.Select(page, choices, initial)
			if errors.Is(err, terminal.ErrBack) && allowBack {
				step = stepAgents
				continue
			}
			if err != nil {
				return onboardingWizardStop(cmd, deps, ui, err)
			}
			switch choices[picked].Value {
			case "config":
				nextCfg, probe, subErr := runAttnConfigSubflow(ctx, attnCfg, ui, deps.probeAttn, attnSubflowOptions{
					Subtitle:           "option-berth",
					AllowBackFromStart: true,
					AutoEnableOnVerify: true,
				})
				if errors.Is(subErr, terminal.ErrBack) {
					continue
				}
				if subErr != nil {
					return onboardingWizardStop(cmd, deps, ui, subErr)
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
			step = stepFeedback

		case stepFeedback:
			if state.fbDisabledEnv {
				step = stepReady
				continue
			}
			if !ghProbed {
				checkingPage := terminal.Page{
					Title:      "Welcome",
					Subtitle:   "option-berth",
					Steps:      onboardWizardSteps,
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
				Title:      "Welcome",
				Subtitle:   "option-berth",
				Steps:      onboardWizardSteps,
				ActiveStep: 2,
				Summary:    state.summaryFields(true, true, false),
				Notice:     notice,
				Prompt:     "Help improve option-berth? (optional, redacted only)",
				AllowBack:  true,
			}
			picked, err := ui.Select(page, choices, initial)
			if errors.Is(err, terminal.ErrBack) {
				step = stepAttn
				continue
			}
			if err != nil {
				return onboardingWizardStop(cmd, deps, ui, err)
			}
			decision := feedback.DecisionDeclined
			state.fbEnabled = false
			if choices[picked].Value == "on" {
				decision = feedback.DecisionEnabled
				state.fbEnabled = true
			}
			nowFn := deps.now
			if nowFn == nil {
				nowFn = time.Now
			}
			record := feedback.Decide(decision, firstNonEmptyString(deps.version, buildinfo.VersionValue()), nowFn())
			if err := deps.saveFeedback(record); err != nil {
				ui.Clear()
				return err
			}
			step = stepReady

		case stepReady:
			if deps.writeOnboarding != nil {
				_ = deps.writeOnboarding(onboardingStatusCompleted)
			}
			online, pid := deps.probeRuntime(ctx)
			pal := display.PaletteForWriter(os.Stderr)
			body := renderOnboardingReadyBody(pal, state, online, pid)
			donePage := terminal.Page{
				Title:      "Welcome",
				Subtitle:   "option-berth",
				Steps:      onboardWizardSteps,
				ActiveStep: len(onboardWizardSteps),
				Notice: &terminal.Notice{
					Kind:   terminal.NoticeOK,
					Title:  "option-berth is ready",
					Detail: "Adjust anytime: 'oberth hooks' · 'oberth attn config' · 'oberth feedback'",
				},
			}
			ui.Finish(donePage, body)
			return nil
		}
	}
}

func renderOnboardingReadyBody(pal display.Palette, state onboardingState, runtimeOnline bool, runtimePID int) []string {
	var rows []string
	agentVal := pal.Dim("○ none wired  (run 'oberth hooks' anytime)")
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

func onboardingWizardStop(cmd *cobra.Command, deps onboardingDeps, ui onboardingPrompter, err error) error {
	if ui != nil {
		ui.Clear()
	}
	if errors.Is(err, terminal.ErrCancelled) {
		if deps.writeOnboarding != nil {
			_ = deps.writeOnboarding(onboardingStatusDismissed)
		}
		fmt.Fprintln(cmd.OutOrStdout(), "onboarding stopped; any completed steps were kept (adjust anytime with `oberth hooks`, `oberth attn config`, or `oberth feedback`)")
		return nil
	}
	return err
}
