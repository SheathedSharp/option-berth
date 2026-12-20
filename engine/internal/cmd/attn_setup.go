package cmd

// The guided half of `oberth attn config`: a person at a terminal walks through
// a framed, in-place TUI page (Provider -> Model -> Mode -> Key -> Verify)
// with back navigation, live summary, masked secret feedback, and in-page retry
// if the connectivity probe fails.
//
// The flag form stays the script and CI path — both forms validate the same
// fields, prove the endpoint with model.ProbeOnce, and finish in
// attnFinalizeConfig so neither can skip verification.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
	"github.com/spf13/cobra"
)

// The values the two "none of these" rows carry. They never reach the settings
// file: choosing one asks for the field instead of storing a label.
const (
	attnCustomEndpoint = "custom-endpoint"
	attnCustomModel    = "custom-model"
)

var attnWizardSteps = []string{"Provider", "Model", "Mode", "Key", "Verify"}

// tuiPrompter is the minimal surface driven by multi-step terminal flows,
// backed by *terminal.Session in production and by a scripted fake in tests.
type tuiPrompter interface {
	Select(page terminal.Page, choices []terminal.Choice, initial int) (int, error)
	Input(page terminal.Page, label, initial string) (string, error)
	Secret(page terminal.Page, label string, hasStored bool) (string, error)
	Status(page terminal.Page, statusLine string)
	Spin(ctx context.Context, page terminal.Page, label string, work func(context.Context))
	Finish(page terminal.Page, body []string)
	Clear()
}

// attnConfigWizardApplies is the whole gate for the guided form: a person at a
// terminal, no explicit field, and no JSON. Any flag means the caller already
// decided; a pipe or a Windows build has no picker to draw.
func attnConfigWizardApplies() bool {
	return !attnJSONFlag && noAttnConfigFlags() && terminal.Interactive()
}

func runAttnConfigWizard(cmd *cobra.Command) error {
	current, _, err := model.LoadLocalConfig()
	if err != nil {
		// A malformed file is replaceable: config is the repair path, the same
		// way the flag form treats it.
		current = model.LocalConfig{}
	}
	session := terminal.NewSession(os.Stderr)
	return runAttnConfigWizardWith(cmd, current, session, model.ProbeOnce, attnFinalizeConfig)
}

type wizardStep int

const (
	stepProvider wizardStep = iota
	stepCustomEndpoint
	stepCustomProtocol
	stepModel
	stepCustomModel
	stepMode
	stepKey
	stepVerify
)

func runAttnConfigWizardWith(
	cmd *cobra.Command,
	current model.LocalConfig,
	ui tuiPrompter,
	probeFn func(context.Context, model.LocalConfig) model.ProbeResult,
	commitFn func(*cobra.Command, model.LocalConfig, model.ProbeResult) error,
) error {
	next, probe, err := runAttnConfigSubflow(cmd.Context(), current, ui, probeFn, attnSubflowOptions{
		Subtitle: "oberth",
	})
	if err != nil {
		return attnWizardStop(cmd, ui, err)
	}
	connectedModel := firstNonEmptyString(probe.Model, next.Model)
	doneDetail := "Configuration verified and saved to attn.json (off — run 'oberth attn on' to enable)."
	if next.Enabled {
		doneDetail = "Configuration verified and saved to attn.json — Attention is on."
	}
	donePage := terminal.Page{
		Title:      "Attention setup",
		Subtitle:   "oberth",
		Steps:      attnWizardSteps,
		ActiveStep: len(attnWizardSteps),
		Summary:    attnWizardSummary(next, true, true, true),
		Notice: &terminal.Notice{
			Kind:   terminal.NoticeOK,
			Title:  fmt.Sprintf("Connected to %s (%dms)", connectedModel, probe.Latency.Milliseconds()),
			Detail: doneDetail,
		},
	}
	ui.Finish(donePage, nil)
	return commitFn(cmd, next, probe)
}

type attnSubflowOptions struct {
	Subtitle           string
	AllowBackFromStart bool
	AutoEnableOnVerify bool
}

// runAttnConfigSubflow drives the interactive Provider -> Model -> Mode -> Key
// -> Verify flow inside an existing TUI session and returns the verified
// configuration without writing it or finishing the session. Both standalone
// `oberth attn config` and embedded `oberth setup` share this single flow.
func runAttnConfigSubflow(
	ctx context.Context,
	current model.LocalConfig,
	ui tuiPrompter,
	probeFn func(context.Context, model.LocalConfig) model.ProbeResult,
	opts attnSubflowOptions,
) (model.LocalConfig, model.ProbeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	subtitle := opts.Subtitle
	if subtitle == "" {
		subtitle = "oberth"
	}
	next := current
	next.Schema = model.LocalConfigSchema
	var selectedVendor model.Vendor
	usingCustomEndpoint := false
	usingCustomModel := false
	var notice *terminal.Notice

	if strings.TrimSpace(current.Endpoint) != "" && strings.TrimSpace(current.Model) != "" {
		state := "off"
		if current.Enabled {
			state = "on"
		}
		notice = &terminal.Notice{
			Kind:  terminal.NoticeInfo,
			Title: fmt.Sprintf("Current config: %s (%s)", current.Model, state),
			Detail: fmt.Sprintf("Endpoint %s · mode %s",
				current.Endpoint, model.NormalizeMode(current.Mode)),
		}
	}

	step := stepProvider
	for {
		switch step {
		case stepProvider:
			choices, initial := attnProviderChoices(next)
			page := terminal.Page{
				Title:      "Attention setup",
				Subtitle:   subtitle,
				Steps:      attnWizardSteps,
				ActiveStep: 0,
				Notice:     notice,
				Prompt:     "Choose a model provider",
				Help:       "Used only to triage background service issues. Never sends source code or secrets.",
				AllowBack:  opts.AllowBackFromStart,
			}
			picked, err := ui.Select(page, choices, initial)
			notice = nil
			if err != nil {
				return model.LocalConfig{}, model.ProbeResult{}, err
			}
			if choices[picked].Value == attnCustomEndpoint {
				usingCustomEndpoint = true
				next.Preset = ""
				step = stepCustomEndpoint
				continue
			}
			vendor, ok := model.VendorByName(choices[picked].Value)
			if !ok {
				return model.LocalConfig{}, model.ProbeResult{}, fmt.Errorf("attn: provider %q is not in the catalog", choices[picked].Value)
			}
			usingCustomEndpoint = false
			selectedVendor = vendor
			next.Preset = vendor.Name
			next.Endpoint = vendor.Endpoint
			next.Protocol = model.NormalizeProtocol(model.PresetProtocol(vendor.Name))
			step = stepModel

		case stepCustomEndpoint:
			page := terminal.Page{
				Title:      "Attention setup",
				Subtitle:   subtitle,
				Steps:      attnWizardSteps,
				ActiveStep: 0,
				Summary:    attnWizardSummary(next, false, false, false),
				Notice:     notice,
				Prompt:     "Enter the custom endpoint URL",
				Help:       "Supports OpenAI chat, Anthropic messages, or Decisions endpoints (including local loopback).",
				AllowBack:  true,
			}
			endpoint, err := ui.Input(page, "Endpoint URL", next.Endpoint)
			notice = nil
			if errors.Is(err, terminal.ErrBack) {
				step = stepProvider
				continue
			}
			if err != nil {
				return model.LocalConfig{}, model.ProbeResult{}, err
			}
			endpoint = strings.TrimSpace(endpoint)
			if endpoint == "" {
				notice = &terminal.Notice{
					Kind:   terminal.NoticeErr,
					Title:  "An endpoint URL is required",
					Detail: "Enter an https:// URL or a local loopback address like http://127.0.0.1:11434/v1/chat/completions.",
				}
				continue
			}
			next.Endpoint = endpoint
			step = stepCustomProtocol

		case stepCustomProtocol:
			choices, initial := attnProtocolChoices(next.Endpoint, next.Protocol)
			page := terminal.Page{
				Title:      "Attention setup",
				Subtitle:   subtitle,
				Steps:      attnWizardSteps,
				ActiveStep: 0,
				Summary:    attnWizardSummary(next, true, false, false),
				Notice:     notice,
				Prompt:     "Choose the wire protocol this endpoint speaks",
				AllowBack:  true,
			}
			picked, err := ui.Select(page, choices, initial)
			notice = nil
			if errors.Is(err, terminal.ErrBack) {
				step = stepCustomEndpoint
				continue
			}
			if err != nil {
				return model.LocalConfig{}, model.ProbeResult{}, err
			}
			next.Protocol = choices[picked].Value
			usingCustomModel = true
			step = stepCustomModel

		case stepModel:
			choices, initial := attnModelChoices(selectedVendor, next)
			page := terminal.Page{
				Title:      "Attention setup",
				Subtitle:   subtitle,
				Steps:      attnWizardSteps,
				ActiveStep: 1,
				Summary:    attnWizardSummary(next, true, false, false),
				Notice:     notice,
				Prompt:     fmt.Sprintf("Choose a model for %s", selectedVendor.Label),
				AllowBack:  true,
			}
			picked, err := ui.Select(page, choices, initial)
			notice = nil
			if errors.Is(err, terminal.ErrBack) {
				step = stepProvider
				continue
			}
			if err != nil {
				return model.LocalConfig{}, model.ProbeResult{}, err
			}
			if choices[picked].Value == attnCustomModel {
				usingCustomModel = true
				step = stepCustomModel
				continue
			}
			usingCustomModel = false
			next.Model = choices[picked].Value
			step = stepMode

		case stepCustomModel:
			page := terminal.Page{
				Title:      "Attention setup",
				Subtitle:   subtitle,
				Steps:      attnWizardSteps,
				ActiveStep: 1,
				Summary:    attnWizardSummary(next, true, false, false),
				Notice:     notice,
				Prompt:     "Enter the model identifier",
				Help:       "Exact model name expected by the endpoint.",
				AllowBack:  true,
			}
			modelName, err := ui.Input(page, "Model name", next.Model)
			notice = nil
			if errors.Is(err, terminal.ErrBack) {
				if usingCustomEndpoint {
					step = stepCustomProtocol
				} else {
					step = stepModel
				}
				continue
			}
			if err != nil {
				return model.LocalConfig{}, model.ProbeResult{}, err
			}
			modelName = strings.TrimSpace(modelName)
			if modelName == "" {
				notice = &terminal.Notice{
					Kind:   terminal.NoticeErr,
					Title:  "A model name is required",
					Detail: "Type the exact model ID your endpoint expects, or press Esc to go back.",
				}
				continue
			}
			next.Model = modelName
			step = stepMode

		case stepMode:
			choices, initial := attnModeChoices(next.Mode)
			page := terminal.Page{
				Title:      "Attention setup",
				Subtitle:   subtitle,
				Steps:      attnWizardSteps,
				ActiveStep: 2,
				Summary:    attnWizardSummary(next, true, true, false),
				Notice:     notice,
				Prompt:     "Choose autonomy mode",
				Help:       "Controls how Attention reacts when a background service drifts or fails.",
				AllowBack:  true,
			}
			picked, err := ui.Select(page, choices, initial)
			notice = nil
			if errors.Is(err, terminal.ErrBack) {
				if usingCustomEndpoint || usingCustomModel {
					step = stepCustomModel
				} else {
					step = stepModel
				}
				continue
			}
			if err != nil {
				return model.LocalConfig{}, model.ProbeResult{}, err
			}
			next.Mode = choices[picked].Value
			// Validate shape before asking for credentials.
			if err := attnValidateSelection(next); err != nil {
				notice = &terminal.Notice{
					Kind:   terminal.NoticeErr,
					Title:  "Invalid configuration",
					Detail: err.Error(),
				}
				if usingCustomEndpoint {
					step = stepCustomEndpoint
				} else {
					step = stepProvider
				}
				continue
			}
			if reusableStoredKey(current, next) == "" && model.LoopbackEndpoint(next.Endpoint) {
				next.APIKey = model.LoopbackKeyPlaceholder
				step = stepVerify
				continue
			}
			step = stepKey

		case stepKey:
			stored := reusableStoredKey(current, next)
			help := "Stored in owner-only attn.json (0600). Input is masked and never echoed."
			if stored != "" {
				help = "Press Enter to keep the stored key for this endpoint, or paste a new key."
			}
			page := terminal.Page{
				Title:      "Attention setup",
				Subtitle:   subtitle,
				Steps:      attnWizardSteps,
				ActiveStep: 3,
				Summary:    attnWizardSummary(next, true, true, true),
				Notice:     notice,
				Prompt:     "Enter API key",
				Help:       help,
				AllowBack:  true,
			}
			key, err := ui.Secret(page, "API key", stored != "")
			notice = nil
			if errors.Is(err, terminal.ErrBack) {
				step = stepMode
				continue
			}
			if err != nil {
				return model.LocalConfig{}, model.ProbeResult{}, err
			}
			if strings.TrimSpace(key) == "" {
				if stored != "" {
					next.APIKey = stored
					step = stepVerify
					continue
				}
				notice = &terminal.Notice{
					Kind:   terminal.NoticeErr,
					Title:  "An API key is required for this endpoint",
					Detail: "Paste a key and press Enter, or press Esc to pick a local loopback provider.",
				}
				continue
			}
			next.APIKey = strings.TrimSpace(key)
			step = stepVerify

		case stepVerify:
			if strings.TrimSpace(next.APIKey) == "" && model.LoopbackEndpoint(next.Endpoint) {
				next.APIKey = model.LoopbackKeyPlaceholder
			}
			if err := attnValidateSelection(next); err != nil {
				notice = &terminal.Notice{
					Kind:   terminal.NoticeErr,
					Title:  "Invalid configuration",
					Detail: err.Error(),
				}
				step = stepProvider
				continue
			}
			probingPage := terminal.Page{
				Title:      "Attention setup",
				Subtitle:   subtitle,
				Steps:      attnWizardSteps,
				ActiveStep: 4,
				Summary:    attnWizardSummary(next, true, true, true),
				Notice: &terminal.Notice{
					Kind:   terminal.NoticeInfo,
					Title:  fmt.Sprintf("Verifying %s", next.Model),
					Detail: "Sending one synthetic redacted event to prove the endpoint answers.",
				},
			}

			probeCtx, cancel := context.WithTimeout(ctx, next.Timeout()+time.Second)
			var probe model.ProbeResult
			ui.Spin(probeCtx, probingPage, fmt.Sprintf("Testing %s", next.Model), func(c context.Context) {
				probe = probeFn(c, next)
			})
			cancel()

			if probe.OK {
				connectedModel := firstNonEmptyString(probe.Model, next.Model)
				if opts.AutoEnableOnVerify {
					next.Enabled = true
					return next, probe, nil
				}
				if !next.Enabled {
					enableChoices := []terminal.Choice{
						{
							Value:  "enable",
							Label:  "Save and enable now (recommended)",
							Detail: "writes attn.json and turns Attention on",
						},
						{
							Value:  "save_only",
							Label:  "Save only (keep off)",
							Detail: "writes attn.json; turn on later with oberth attn on",
						},
					}
					enablePage := terminal.Page{
						Title:      "Attention setup",
						Subtitle:   subtitle,
						Steps:      attnWizardSteps,
						ActiveStep: 4,
						Summary:    attnWizardSummary(next, true, true, true),
						Notice: &terminal.Notice{
							Kind:   terminal.NoticeOK,
							Title:  fmt.Sprintf("Connected to %s (%dms)", connectedModel, probe.Latency.Milliseconds()),
							Detail: "Endpoint answered the synthetic redacted check. Never sends source code or secrets.",
						},
						Prompt:    "Save and enable Attention now?",
						AllowBack: true,
					}
					picked, err := ui.Select(enablePage, enableChoices, 0)
					if errors.Is(err, terminal.ErrBack) {
						if model.LoopbackEndpoint(next.Endpoint) {
							step = stepMode
						} else {
							step = stepKey
						}
						continue
					}
					if err != nil {
						return model.LocalConfig{}, model.ProbeResult{}, err
					}
					next.Enabled = enableChoices[picked].Value == "enable"
				}
				return next, probe, nil
			}

			// Probe failed: keep every chosen setting intact and let the person
			// retry, swap the key, edit settings, or cancel right inside the card.
			retryChoices := []terminal.Choice{
				{Value: "retry", Label: "Retry verification", Detail: "send the synthetic check again"},
			}
			if !model.LoopbackEndpoint(next.Endpoint) {
				retryChoices = append(retryChoices, terminal.Choice{
					Value: "key", Label: "Change API key", Detail: "re-enter the secret for this endpoint",
				})
			}
			cancelLabel := "Cancel without saving"
			cancelDetail := "leave existing attn.json untouched"
			if opts.AllowBackFromStart {
				cancelLabel = "Skip Attention for now"
				cancelDetail = "keep Attention off and continue setup"
			}
			retryChoices = append(retryChoices,
				terminal.Choice{Value: "edit", Label: "Edit provider & model", Detail: "return to step 1 with current values kept"},
				terminal.Choice{Value: "cancel", Label: cancelLabel, Detail: cancelDetail},
			)
			failDetail := strings.TrimSpace(probe.Text)
			if failDetail == "" {
				failDetail = "Check the endpoint URL, model name, network access, or API key."
			}
			failPage := terminal.Page{
				Title:      "Attention setup",
				Subtitle:   subtitle,
				Steps:      attnWizardSteps,
				ActiveStep: 4,
				Summary:    attnWizardSummary(next, true, true, true),
				Notice: &terminal.Notice{
					Kind:   terminal.NoticeErr,
					Title:  fmt.Sprintf("Connection check failed (%s)", firstNonEmptyString(probe.Reason, "probe_failed")),
					Detail: failDetail,
				},
				Prompt:    "What would you like to do?",
				AllowBack: true,
			}
			picked, err := ui.Select(failPage, retryChoices, 0)
			if errors.Is(err, terminal.ErrBack) {
				if model.LoopbackEndpoint(next.Endpoint) {
					step = stepMode
				} else {
					step = stepKey
				}
				continue
			}
			if err != nil {
				return model.LocalConfig{}, model.ProbeResult{}, err
			}
			switch retryChoices[picked].Value {
			case "retry":
				continue
			case "key":
				step = stepKey
			case "edit":
				step = stepProvider
			default:
				if opts.AllowBackFromStart {
					return model.LocalConfig{}, model.ProbeResult{}, terminal.ErrBack
				}
				return model.LocalConfig{}, model.ProbeResult{}, terminal.ErrCancelled
			}
		}
	}
}

func attnWizardSummary(cfg model.LocalConfig, showEndpoint, showModel, showMode bool) []terminal.Field {
	var fields []terminal.Field
	if showEndpoint {
		providerLabel := cfg.Preset
		if providerLabel != "" {
			if v, ok := model.VendorByName(providerLabel); ok {
				providerLabel = v.Label
			}
		} else {
			providerLabel = "Custom"
		}
		fields = append(fields, terminal.Field{Label: "provider", Value: providerLabel})
		if cfg.Endpoint != "" {
			fields = append(fields, terminal.Field{Label: "endpoint", Value: cfg.Endpoint})
		}
		if cfg.Protocol != "" && cfg.Preset == "" {
			fields = append(fields, terminal.Field{Label: "protocol", Value: cfg.Protocol})
		}
	}
	if showModel && cfg.Model != "" {
		fields = append(fields, terminal.Field{Label: "model", Value: cfg.Model})
	}
	if showMode {
		fields = append(fields, terminal.Field{Label: "mode", Value: model.NormalizeMode(cfg.Mode)})
	}
	return fields
}

func attnModeChoices(currentMode string) ([]terminal.Choice, int) {
	choices := []terminal.Choice{
		{
			Value:  string(model.ModeAssist),
			Label:  "assist (recommended)",
			Detail: "alerts your agent on issues; never edits files or stops services on its own",
		},
		{
			Value:  string(model.ModeStrict),
			Label:  "strict",
			Detail: "observe and log notes only; lowest interruption",
		},
		{
			Value:  string(model.ModeReconcile),
			Label:  "reconcile",
			Detail: "fuller recovery guidance when services drift or fail",
		},
	}
	want := model.NormalizeMode(currentMode)
	initial := 0
	for i, c := range choices {
		if c.Value == want {
			initial = i
			break
		}
	}
	return choices, initial
}

// attnValidateSelection requires a complete endpoint and model even when the
// stored consent bit is off: a configuration that cannot run is not something
// to save, whatever the person has decided about turning it on.
func attnValidateSelection(cfg model.LocalConfig) error {
	if err := cfg.Validate(); err != nil {
		return usageError{err}
	}
	if strings.TrimSpace(cfg.Endpoint) == "" {
		return usageError{errors.New("an endpoint is required; rerun `oberth attn config`")}
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return usageError{errors.New("a model is required; rerun `oberth attn config`")}
	}
	return nil
}

// attnWizardStop turns a cancelled question into "nothing was changed" rather
// than an error: walking away from a setup prompt is a choice, not a failure.
func attnWizardStop(cmd *cobra.Command, ui tuiPrompter, err error) error {
	if ui != nil {
		ui.Clear()
	}
	if errors.Is(err, terminal.ErrCancelled) {
		fmt.Fprintln(cmd.OutOrStdout(), "cancelled; nothing was changed")
		return nil
	}
	return err
}

// attnProviderChoices is the provider list and the row that should start
// highlighted: the stored vendor when one is known, the custom row for an
// endpoint no preset names, and the first row for a fresh setup.
func attnProviderChoices(current model.LocalConfig) ([]terminal.Choice, int) {
	vendors := model.Vendors()
	choices := make([]terminal.Choice, 0, len(vendors)+1)
	initial := -1
	for _, vendor := range vendors {
		if vendor.Name == current.Preset {
			initial = len(choices)
		}
		choices = append(choices, terminal.Choice{
			Value: vendor.Name, Label: vendor.Label, Detail: vendor.Summary,
		})
	}
	choices = append(choices, terminal.Choice{
		Value: attnCustomEndpoint, Label: "Custom endpoint",
		Detail: "any endpoint that speaks decisions, OpenAI chat or Anthropic messages",
	})
	if initial < 0 {
		if current.Endpoint == "" {
			initial = 0
		} else {
			// A stored endpoint that no preset names is a custom deployment:
			// land on the row that keeps it.
			initial = len(choices) - 1
		}
	}
	return choices, initial
}

// attnModelChoices is the model list for one vendor plus the custom row. A
// stored model that this vendor does not list starts on the custom row, so
// opening the setup never silently replaces a working choice.
func attnModelChoices(vendor model.Vendor, current model.LocalConfig) ([]terminal.Choice, int) {
	choices := make([]terminal.Choice, 0, len(vendor.Models)+1)
	initial := 0
	for _, candidate := range vendor.Models {
		if candidate.ID == current.Model {
			initial = len(choices)
		}
		choices = append(choices, terminal.Choice{
			Value: candidate.ID, Label: candidate.Label, Detail: candidate.Note,
		})
	}
	choices = append(choices, terminal.Choice{
		Value: attnCustomModel, Label: "Custom model",
		Detail: "type the model name this endpoint expects",
	})
	if current.Model != "" && !vendorHasModel(vendor, current.Model) {
		initial = len(choices) - 1
	}
	return choices, initial
}

// attnProtocolChoices offers the three wire shapes a custom endpoint may speak,
// preselecting the stored protocol or inferring the most likely shape from the
// URL path (defaulting to OpenAI Chat Completions for generic custom gateways).
func attnProtocolChoices(endpoint, currentProtocol string) ([]terminal.Choice, int) {
	choices := []terminal.Choice{
		{
			Value:  string(model.ProtocolOpenAIChat),
			Label:  "OpenAI Chat Completions",
			Detail: "DeepSeek, OpenAI-compatible gateways, vLLM, LiteLLM, Ollama",
		},
		{
			Value:  string(model.ProtocolAnthropic),
			Label:  "Anthropic Messages",
			Detail: "Claude / Anthropic-compatible /v1/messages endpoints",
		},
		{
			Value:  string(model.ProtocolDecisions),
			Label:  "Decisions schema",
			Detail: "OpenRouter alpha/decisions, TypeSafe SystemOne",
		},
	}
	want := strings.ToLower(strings.TrimSpace(currentProtocol))
	if want == "" {
		lower := strings.ToLower(strings.TrimSpace(endpoint))
		switch {
		case strings.Contains(lower, "/messages"):
			want = string(model.ProtocolAnthropic)
		case strings.Contains(lower, "/decisions") || strings.Contains(lower, "/systemone"):
			want = string(model.ProtocolDecisions)
		default:
			want = string(model.ProtocolOpenAIChat)
		}
	}
	initial := 0
	for i, choice := range choices {
		if choice.Value == want {
			initial = i
			break
		}
	}
	return choices, initial
}

func vendorHasModel(vendor model.Vendor, id string) bool {
	for _, candidate := range vendor.Models {
		if candidate.ID == id {
			return true
		}
	}
	return false
}

// attnProviderList is what the non-interactive path shows when nothing is
// configured: the same vendors and models the picker would offer, so a script
// or Windows reader can copy the fields instead of guessing them.
func attnProviderList() string {
	var b strings.Builder
	b.WriteString("  next      run `oberth attn config` in a terminal to choose, or pass\n")
	b.WriteString("            --preset / --endpoint / --model.\n")
	for _, vendor := range model.Vendors() {
		fmt.Fprintf(&b, "\n  %s · %s\n    %s\n", vendor.Name, vendor.Summary, vendor.Endpoint)
		for _, candidate := range vendor.Models {
			fmt.Fprintf(&b, "      %-32s %s\n", candidate.ID, candidate.Label)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
