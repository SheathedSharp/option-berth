package cmd

// The person-facing half of `oberth attn`: status, config, on, off and test.
// `config` is the only verb that writes credentials, and it probes once before
// writing; `on` and `off` flip one boolean and never touch the network.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/runner"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
	"github.com/spf13/cobra"
)

var (
	attnConfigPreset   string
	attnConfigEndpoint string
	attnConfigModel    string
	attnConfigProtocol string
	attnConfigMode     string
	attnConfigTimeout  time.Duration
	attnKeyStdinFlag   bool
	attnKeyEnvFlag     string
	attnOffForgetFlag  bool
	attnOnModeFlag     string
)

var attnStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show the resolved assessment state and its local quality data",
	Long: "Report the resolved configuration without contacting a provider: on or off,\n" +
		"endpoint, model, where the key came from, the fixed reason when it cannot be\n" +
		"used, and a summary of the local quality ledger. The key itself is never\n" +
		"printed, only a short fingerprint.\n\n" +
		"With --json an agent gets the decision document: consent plus the quality\n" +
		"counters that say whether a task runner is observing and whether anything is\n" +
		"happening. In a git worktree, status also reports whether committed project\n" +
		"hooks are enabled, whether hook findings were consumed, and whether a\n" +
		"published artifact was followed by an observation. `--quality` adds the full\n" +
		"ledger report (label coverage, calibration, routing and action metrics);\n" +
		"`--since` and `--quality-project` narrow that report, so they imply `--quality`.",
	Args: cobra.NoArgs,
	RunE: runAttnStatus,
}

var attnConfigCmd = &cobra.Command{
	Use:   "config",
	Short: "Store the endpoint, model and key, proving the key answers",
	Long: "Write the owner-only attn.json. With no flags on a terminal it opens a five-step\n" +
		"interactive TUI (Provider -> Model -> Mode -> Key -> Verify) with back navigation,\n" +
		"custom endpoint/model rows, live connectivity probe, in-page retry on failure, and\n" +
		"an explicit choice to save and enable Attention or keep it off.\n\n" +
		"Give --preset or --endpoint/--model to run non-interactively; the key then comes\n" +
		"from standard input (--key-stdin), an environment variable (--key-env NAME), a\n" +
		"hidden terminal prompt, or the already stored key when no key flag is given.\n" +
		"One synthetic redacted request proves the configuration before anything is written;\n" +
		"a failed probe leaves the existing file untouched. Flag-based invocations change\n" +
		"credentials only and never flip consent on their own.\n\n" +
		"--protocol picks the wire shape (decisions, openai_chat or anthropic) and a\n" +
		"preset fills it; --mode stores how much autonomy the assessment may express\n" +
		"(strict, assist or reconcile).",
	Args: cobra.NoArgs,
	RunE: runAttnConfig,
}

var attnOnCmd = &cobra.Command{
	Use:   "on",
	Short: "Turn the assessment on (offline, one boolean)",
	Long: "Set \"enabled\": true in attn.json. This is a consent flip, not a probe: run\n" +
		"`oberth attn config` first to store a working configuration, and\n" +
		"`oberth attn test` afterwards to verify it.\n\n" +
		"--mode stores the autonomy in the same step (strict, assist or reconcile);\n" +
		"without it the stored mode is kept, or assist when none is stored.",
	Args: cobra.NoArgs,
	RunE: runAttnOn,
}

var attnOffCmd = &cobra.Command{
	Use:   "off",
	Short: "Turn the assessment off but keep the stored key",
	Long: "Set \"enabled\": false in attn.json. The key stays unless --forget is given, so\n" +
		"turning it back on does not need it typed again.",
	Args: cobra.NoArgs,
	RunE: runAttnOff,
}

var attnTestCmd = &cobra.Command{
	Use:   "test",
	Short: "Send one synthetic event and report the fixed reason if it fails",
	Long: "Check the current configuration with one network call. It does not change any\n" +
		"setting, and it does not need a running service or a worktree.",
	Args: cobra.NoArgs,
	RunE: runAttnTest,
}

func init() {
	attnConfigCmd.Flags().StringVar(&attnConfigPreset, "preset", "",
		"Fill endpoint and model from a preset ("+model.PresetNames()+"); optional")
	attnConfigCmd.Flags().StringVar(&attnConfigEndpoint, "endpoint", "", "Endpoint URL (required unless --preset fills it)")
	attnConfigCmd.Flags().StringVar(&attnConfigModel, "model", "", "Model name (required unless --preset fills it)")
	attnConfigCmd.Flags().StringVar(&attnConfigProtocol, "protocol", "",
		"Wire shape the endpoint speaks: decisions, openai_chat or anthropic (a preset fills it)")
	attnConfigCmd.Flags().StringVar(&attnConfigMode, "mode", "",
		"Autonomy to store: strict, assist or reconcile (default assist)")
	attnConfigCmd.Flags().DurationVar(&attnConfigTimeout, "timeout", 0, "Request timeout (default 10s)")
	attnConfigCmd.Flags().BoolVar(&attnKeyStdinFlag, "key-stdin", false,
		"Read the key from the first line of standard input")
	attnConfigCmd.Flags().StringVar(&attnKeyEnvFlag, "key-env", "",
		"Read the key from this environment variable")

	attnOnCmd.Flags().StringVar(&attnOnModeFlag, "mode", "",
		"Autonomy to store while turning the assessment on: strict, assist or reconcile")
	attnOffCmd.Flags().BoolVar(&attnOffForgetFlag, "forget", false, "Also delete the stored key")
}

// attnPrint prints the document a script reads, or a short human block. Setup
// verbs are run by a person, so the default is human; JSON exists for the client
// and for tests.
func attnPrint(value any, human func() string) error {
	if attnJSONFlag {
		return writeAttnValue(os.Stdout, value)
	}
	fmt.Fprintln(os.Stdout, human())
	return nil
}

func runAttnStatus(cmd *cobra.Command, _ []string) error {
	consent := attnResolvedConsent()
	state := consent.RedactedState()
	cfg, present, err := model.LoadLocalConfig()
	state["settings_present"] = present
	state["settings_valid"] = err == nil
	if present && err == nil {
		isLoopbackDefault := consent.KeySource == model.SourceLoopback ||
			(model.LoopbackEndpoint(cfg.Endpoint) && cfg.APIKey == model.LoopbackKeyPlaceholder)
		if !isLoopbackDefault {
			if fingerprint := model.KeyFingerprint(cfg.APIKey); fingerprint != "" {
				state["key_fingerprint"] = fingerprint
			}
		}
	}
	if attnStatusSinceFlag < 0 {
		return usageError{errors.New("--since must not be negative")}
	}
	report, err := runner.QualityReport(attnStatusSinceFlag, attnQualityProjectFlag)
	if err != nil {
		return err
	}
	state["quality"] = attnStatusQuality(cmd, report)
	loop := collectAttnLoopFacts(attnProjectFlag, report.Activity)
	applyAttnLoopJSON(state, loop)
	notes := attnNoteSummary(attnProjectFlag)
	if notes != nil {
		state["notes"] = notes
	}
	return attnPrint(state, func() string {
		var b strings.Builder
		switch {
		case consent.Enabled && loop.inRepo:
			// Two separate decisions share this word "on": consent covers model
			// triage, while hook wiring is a committed file in each project.
			// Naming both keeps "on" from reading as "an agent will receive
			// findings here".
			fmt.Fprintf(&b, "Attention: on (triage consent via %s; hooks configured per project)\n", consent.ConsentSource)
		case consent.Enabled:
			// Outside a git worktree there is no project hook to configure, so
			// the second half of the sentence would name something that cannot
			// exist here.
			fmt.Fprintf(&b, "Attention: on (triage consent via %s)\n", consent.ConsentSource)
		case !present:
			// An empty file and an empty endpoint/model table say nothing a
			// reader can act on; name the state and the one next step instead.
			b.WriteString("Attention: not configured\n")
		default:
			fmt.Fprintf(&b, "Attention: off (%s)\n", firstNonEmptyString(consent.Reason, model.ReasonDisabled))
		}
		// The three-step link summary sits directly under the verdict: which
		// parts of the loop are carrying, at a glance, before the detail rows.
		fmt.Fprintf(&b, "  loop      %s\n", attnLoopPipeline(loop, consent, notes))
		if consent.Preset != "" {
			fmt.Fprintf(&b, "  preset    %s\n", consent.Preset)
		}
		if consent.Endpoint != "" {
			fmt.Fprintf(&b, "  endpoint  %s\n", consent.Endpoint)
		}
		if consent.Model != "" {
			fmt.Fprintf(&b, "  model     %s\n", consent.Model)
		}
		showDetails := present || consent.Enabled || attnStatusShowsFullQuality(cmd) || report.AssessmentRecords > 0
		if showDetails {
			fmt.Fprintf(&b, "  protocol  %s\n", model.NormalizeProtocol(consent.Protocol))
			fmt.Fprintf(&b, "  mode      %s\n", model.NormalizeMode(consent.Mode))
		}
		if present {
			fmt.Fprintf(&b, "  key       %s\n", keySourceLine(consent.KeySource, state["key_fingerprint"]))
		}
		if notes != nil {
			fmt.Fprintf(&b, "  notes     %s\n", attnNotesSummaryLine(notes))
		}
		if showDetails {
			fmt.Fprintf(&b, "  quality   %s\n", qualitySummary(report, attnStatusSinceFlag))
			if consent.Enabled && consent.Reason != "" {
				fmt.Fprintf(&b, "  assessment unavailable (%s)\n", consent.Reason)
			}
			fmt.Fprintf(&b, "  activity  %s\n", model.ActivitySummary(report.Activity))
		}
		if attnStatusShowsFullQuality(cmd) {
			writeQualityLedgerText(&b, report)
		}
		writeAttnLoopText(&b, loop)
		if next := attnLoopNext(loop, consent, report.Activity); next != "" {
			fmt.Fprintf(&b, "  next      %s\n", next)
		}
		return strings.TrimRight(b.String(), "\n")
	})
}

// attnStatusQuality decides which document the `quality` field carries. The
// default is the summary, because a task-entry read came for "is a runner
// observing, and is anything happening". A window or a project filter narrows
// the ledger, and a filter with no subject is meaningless, so asking for either
// asks for the full report they narrow.
func attnStatusQuality(cmd *cobra.Command, report model.QualityReport) any {
	if attnQualityFlag || cmd.Flags().Changed("since") || cmd.Flags().Changed("quality-project") {
		return report
	}
	return report.Summary()
}

func qualitySummary(report model.QualityReport, since time.Duration) string {
	window := "all"
	if since > 0 {
		window = strings.TrimSuffix(strings.TrimSuffix(since.String(), "0m0s"), "0s")
	}
	bound := ""
	if report.LegacyCountsUnallocated {
		bound = ">="
	}
	parts := []string{
		fmt.Sprintf("window %s", window),
		fmt.Sprintf("assessments %d", report.AssessmentRecords),
		fmt.Sprintf("model calls %s%d", bound, report.ModelCalls),
		fmt.Sprintf("cache hits %s%d", bound, report.CacheHits),
		fmt.Sprintf("labeled %d/%d", report.LabeledCases, report.UniqueCases),
	}
	if report.LegacyCountsUnallocated {
		parts = append(parts, "legacy session totals cannot be allocated to this window")
	}
	if report.HumanDecision.Precision != nil && report.HumanDecision.Recall != nil {
		parts = append(parts, fmt.Sprintf("precision %.2f recall %.2f",
			*report.HumanDecision.Precision, *report.HumanDecision.Recall))
	}
	return strings.Join(parts, " · ")
}

func keySourceLine(source model.Source, fingerprint any) string {
	if source == model.SourceNone {
		return "not configured"
	}
	if text, ok := fingerprint.(string); ok && text != "" {
		return fmt.Sprintf("%s (…%s)", source, text)
	}
	return string(source)
}

func runAttnConfig(cmd *cobra.Command, _ []string) error {
	if attnKeyStdinFlag && attnKeyEnvFlag != "" {
		return usageError{errors.New("--key-stdin and --key-env are mutually exclusive")}
	}
	// A person at a terminal with no fields to set gets the guided form. Any
	// flag, --json, a pipe or Windows keeps the flag form below, so every
	// scripted path behaves exactly as before.
	if attnConfigWizardApplies() {
		return runAttnConfigWizard(cmd)
	}
	current, present, err := model.LoadLocalConfig()
	if err != nil {
		// A malformed file is replaceable: config is the repair path.
		current = model.LocalConfig{}
	}
	if noAttnConfigFlags() {
		return attnPrint(current.RedactedSettings(), func() string {
			if !present {
				return "Attention: not configured.\n" + attnProviderList()
			}
			return humanSettings(current)
		})
	}
	options := model.EnableOptions{
		Preset: attnConfigPreset, Endpoint: attnConfigEndpoint,
		Model: attnConfigModel, Protocol: attnConfigProtocol, Mode: attnConfigMode,
		Timeout: attnConfigTimeout,
	}
	next := options.SettingsFrom(current)
	// Validate the endpoint and model before asking for a secret: a person who
	// forgot --preset should not type a key only to be told the shape is wrong.
	if err := attnValidateSelection(next); err != nil {
		return err
	}
	key, keyErr := attnConfigKey(reusableStoredKey(current, next), next.Endpoint)
	if keyErr != nil {
		return keyErr
	}
	next.APIKey = key
	return attnCommitConfig(cmd, next)
}

// reusableStoredKey returns the previously stored key only when it belongs to
// the same endpoint origin and is not the keyless loopback placeholder. That
// prevents leaking a cloud provider's API key onto a local loopback runtime or
// another provider when switching presets, and avoids reusing the loopback
// placeholder when moving to a remote provider.
func reusableStoredKey(prev, next model.LocalConfig) string {
	if model.LoopbackEndpoint(next.Endpoint) {
		return ""
	}
	key := strings.TrimSpace(prev.APIKey)
	if key == "" || key == model.LoopbackKeyPlaceholder {
		return ""
	}
	if endpointOrigin(prev.Endpoint) == "" || endpointOrigin(prev.Endpoint) != endpointOrigin(next.Endpoint) {
		return ""
	}
	return key
}

func endpointOrigin(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	return strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host)
}

// attnCommitConfig is the one end of every setup path: validate, prove the key
// with one synthetic redacted assessment, and only then write. A new way of
// choosing the fields cannot skip the proof, and a failed probe leaves an
// existing configuration untouched.
func attnCommitConfig(cmd *cobra.Command, next model.LocalConfig) error {
	if err := attnValidateSelection(next); err != nil {
		return err
	}
	if strings.TrimSpace(next.APIKey) == "" {
		// A loopback runtime normally has no key to give. The stored value is
		// the documented placeholder, never a real secret and never printed.
		if !model.LoopbackEndpoint(next.Endpoint) {
			return usageError{errors.New("an API key is required; rerun `oberth attn config`")}
		}
		next.APIKey = model.LoopbackKeyPlaceholder
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), next.Timeout()+time.Second)
	defer cancel()
	probe := model.ProbeOnce(ctx, next)
	if !probe.OK {
		// Nothing is written: a configuration that does not work must not replace
		// one that might.
		return failHint("attn_probe_failed",
			fmt.Sprintf("the endpoint did not accept this key (%s)", probe.Reason), probe.Text)
	}
	return attnFinalizeConfig(cmd, next, probe)
}

// attnFinalizeConfig writes a probe-verified config and prints the standard
// machine or human confirmation to stdout. Both the flag path and the TUI
// wizard finish here so credentials and output share one implementation.
func attnFinalizeConfig(cmd *cobra.Command, next model.LocalConfig, probe model.ProbeResult) error {
	path := paths.AttnConfigPath()
	if err := model.WriteSettings(path, next); err != nil {
		return err
	}
	keySource := model.SourceSettings
	if next.APIKey == model.LoopbackKeyPlaceholder && model.LoopbackEndpoint(next.Endpoint) {
		keySource = model.SourceLoopback
	}
	state := model.Resolved{
		Enabled: next.Enabled, ConsentSource: model.SourceSettings, Preset: next.Preset,
		Endpoint: next.Endpoint, Model: next.Model, Key: next.APIKey,
		KeySource: keySource, Timeout: next.Timeout(),
		Protocol: next.EffectiveProtocol(), Mode: next.EffectiveMode(),
		IncludeErrorLine: next.AllowsErrorLine(),
	}
	return attnPrint(map[string]any{
		"status":   "configured",
		"path":     path,
		"settings": state.RedactedState(),
		"probe":    map[string]any{"ok": true, "model": probe.Model, "latency_ms": probe.Latency.Milliseconds()},
		"sends":    model.SendsSummary(),
	}, func() string {
		var b strings.Builder
		var fp any
		if keySource != model.SourceLoopback {
			fp = model.KeyFingerprint(next.APIKey)
		}
		fmt.Fprintf(&b, "Attention: configured (%s, key %s)\n",
			next.Model, keySourceLine(keySource, fp))
		fmt.Fprintf(&b, "  %s\n", path)
		fmt.Fprintf(&b, "  consent   %s\n\n", attnConsentLine(next.Enabled))
		b.WriteString(model.HumanSendsSummary())
		b.WriteString("\n\n  next      oberth attn test   send one synthetic event")
		if !next.Enabled {
			b.WriteString("\n            oberth attn on     allow assessments")
		}
		return b.String()
	})
}

// attnConsentLine says plainly whether Attention assessments are on or off.
func attnConsentLine(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off; `oberth attn on` turns the assessment on"
}

func noAttnConfigFlags() bool {
	return strings.TrimSpace(attnConfigPreset) == "" && strings.TrimSpace(attnConfigEndpoint) == "" &&
		strings.TrimSpace(attnConfigModel) == "" && strings.TrimSpace(attnConfigProtocol) == "" &&
		strings.TrimSpace(attnConfigMode) == "" && attnConfigTimeout == 0 &&
		!attnKeyStdinFlag && strings.TrimSpace(attnKeyEnvFlag) == ""
}

// attnConfigKey answers which secret to store. An explicit source wins; no key
// flag keeps the stored key, and a loopback endpoint needs no key at all, so
// the prompt only appears where a key is actually required.
func attnConfigKey(stored, endpoint string) (string, error) {
	switch {
	case attnKeyStdinFlag:
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil {
			return "", err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return "", usageError{errors.New("standard input did not contain a key")}
		}
		return line, nil
	case attnKeyEnvFlag != "":
		value := strings.TrimSpace(os.Getenv(attnKeyEnvFlag))
		if value == "" {
			return "", usageError{fmt.Errorf("environment variable %s is empty", attnKeyEnvFlag)}
		}
		return value, nil
	case strings.TrimSpace(stored) != "":
		return strings.TrimSpace(stored), nil
	case model.LoopbackEndpoint(endpoint):
		return "", nil
	default:
		key, err := terminal.ReadSecret(os.Stderr, "API key (input hidden)")
		if errors.Is(err, terminal.ErrNotInteractive) {
			return "", usageError{errors.New("standard input is not a terminal; use --key-stdin or --key-env")}
		}
		if err != nil {
			return "", err
		}
		return key, nil
	}
}

func humanSettings(cfg model.LocalConfig) string {
	var b strings.Builder
	state := "off"
	if cfg.Enabled {
		state = "on"
	}
	fmt.Fprintf(&b, "Attention: %s\n", state)
	if cfg.Preset != "" {
		fmt.Fprintf(&b, "  preset    %s\n", cfg.Preset)
	}
	fmt.Fprintf(&b, "  endpoint  %s\n", cfg.Endpoint)
	fmt.Fprintf(&b, "  model     %s\n", cfg.Model)
	fmt.Fprintf(&b, "  protocol  %s\n", cfg.EffectiveProtocol())
	fmt.Fprintf(&b, "  mode      %s\n", cfg.EffectiveMode())
	if model.LoopbackEndpoint(cfg.Endpoint) && cfg.APIKey == model.LoopbackKeyPlaceholder {
		fmt.Fprintf(&b, "  key       %s\n", keySourceLine(model.SourceLoopback, nil))
	} else {
		fmt.Fprintf(&b, "  key       %s\n", keySourceLine(model.SourceSettings, model.KeyFingerprint(cfg.APIKey)))
	}
	return strings.TrimRight(b.String(), "\n")
}

func runAttnOn(cmd *cobra.Command, _ []string) error {
	mode := strings.ToLower(strings.TrimSpace(attnOnModeFlag))
	if mode != "" && !model.KnownMode(mode) {
		return usageError{errors.New("--mode must be strict, assist or reconcile")}
	}
	cfg, present, err := model.LoadLocalConfig()
	if err != nil {
		return failHint("attn_invalid_config", "attention settings are not usable",
			"run `oberth attn config` to rewrite them")
	}
	if !present {
		return failHint("attn_not_configured", "attention is not configured",
			"run `oberth attn config` first")
	}
	modeChanged := mode != "" && mode != cfg.Mode
	if cfg.Enabled && !modeChanged {
		return attnPrint(map[string]any{"status": "already_on", "mode": cfg.EffectiveMode()}, func() string {
			return "Attention: already on (mode " + cfg.EffectiveMode() + ")"
		})
	}
	cfg.Enabled = true
	if mode != "" {
		cfg.Mode = mode
	}
	if err := cfg.Validate(); err != nil {
		return failHint("attn_invalid_config", "attention is not fully configured",
			"run `oberth attn config` to supply the endpoint and model")
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		if !model.LoopbackEndpoint(cfg.Endpoint) {
			return failHint("attn_no_key", "no key is stored",
				"run `oberth attn config --key-stdin` (or --key-env) to store one")
		}
		cfg.APIKey = model.LoopbackKeyPlaceholder
	}
	path := paths.AttnConfigPath()
	if err := model.WriteSettings(path, cfg); err != nil {
		return err
	}
	return attnPrint(map[string]any{"status": "enabled", "path": path, "mode": cfg.EffectiveMode()},
		func() string {
			return "Attention: on (mode " + cfg.EffectiveMode() + ")\n  run `oberth attn test` to verify it answers"
		})
}

func runAttnOff(cmd *cobra.Command, _ []string) error {
	cfg, present, err := model.LoadLocalConfig()
	if err != nil {
		cfg = model.LocalConfig{}
	}
	if !present && cfg.APIKey == "" && !attnOffForgetFlag {
		return attnPrint(map[string]any{"status": "already_off"}, func() string {
			return "Attention: already off"
		})
	}
	path := paths.AttnConfigPath()
	if err := model.DisableSettings(path, cfg, attnOffForgetFlag); err != nil {
		return err
	}
	status := "disabled"
	if attnOffForgetFlag {
		status = "disabled_and_forgotten"
	}
	return attnPrint(map[string]any{"status": status, "path": path, "key_kept": !attnOffForgetFlag},
		func() string {
			if attnOffForgetFlag {
				return "Attention: off, stored key removed"
			}
			return "Attention: off, stored key kept (use --forget to remove it)"
		})
}

func runAttnTest(cmd *cobra.Command, _ []string) error {
	consent := attnResolvedConsent()
	if !consent.Enabled {
		return failHint("attn_disabled", "the assessment is off", model.ReasonHint(firstNonEmptyString(consent.Reason, model.ReasonDisabled)))
	}
	cfg, _, err := model.LoadLocalConfig()
	if err != nil {
		return err
	}
	// The probe must use the same effective fields a real assessment would:
	// environment overrides are already merged into the resolved consent.
	cfg.Endpoint, cfg.Model, cfg.APIKey = consent.Endpoint, consent.Model, consent.Key
	cfg.Protocol, cfg.Mode = consent.Protocol, consent.Mode
	if cfg.TimeoutMS == 0 {
		cfg.TimeoutMS = int(consent.Timeout / time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), consent.Timeout+time.Second)
	defer cancel()
	probe := model.ProbeOnce(ctx, cfg)
	document := map[string]any{
		"status": "ok", "endpoint": consent.Endpoint, "model": probe.Model,
		"latency_ms": probe.Latency.Milliseconds(),
	}
	if !probe.OK {
		document["status"] = "unavailable"
		document["reason"] = probe.Reason
		document["hint"] = probe.Text
	}
	if err := attnPrint(document, func() string {
		if probe.OK {
			return fmt.Sprintf("Attention: the endpoint answered (%s, %dms)", probe.Model, probe.Latency.Milliseconds())
		}
		return fmt.Sprintf("Attention: unavailable (%s)\n  next: %s", probe.Reason, probe.Text)
	}); err != nil {
		return err
	}
	if !probe.OK {
		return errSilent
	}
	return nil
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
