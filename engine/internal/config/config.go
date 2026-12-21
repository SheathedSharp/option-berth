package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"gopkg.in/yaml.v3"
)

// Config is the user's preferences file, ~/.option-berth/config.yaml.
type Config struct {
	RuntimeService RuntimeServiceConfig `yaml:"runtime_service"`

	// Color is a pointer so "unset" and an explicit false stay distinct.
	Color *bool `yaml:"color"`

	// Display configures terminal theme adaptation, custom brand colors, and
	// home screen density.
	Display DisplayConfig `yaml:"display"`

	// UpdateCheck controls background release checking and notifications owned
	// by the core Runtime Service.
	UpdateCheck UpdateCheckConfig `yaml:"update_check"`

	// Impact configures local agent-assistance tracking and DIY savings weights.
	Impact ImpactConfig `yaml:"impact"`

	// Attention configures deterministic local focus filtering and DIY mute /
	// priority rules for hooks and MCP alerts (zero keys, zero network).
	Attention AttentionConfig `yaml:"attention"`

	// Services labels custom or unknown ports, merged over the built-in
	// table: port number to display name.
	Services map[int]string `yaml:"services"`

	// Agent configures `oberth init draft`; see agent.go.
	Agent AgentConfig `yaml:"agent"`

	// StateBranch configures automatic host-level governance for per-worktree
	// state branches (reclaiming branches of deleted worktrees and suspending
	// idle dedicated child engines).
	StateBranch StateBranchConfig `yaml:"state_branch"`
}

// StateBranchConfig controls Runtime Service governance of worktree state
// branches. Zero values keep optional limits unlimited / disabled.
type StateBranchConfig struct {
	// AutoPruneGone reclaims orphaned branches under BERTH_HOME/branches/ whose
	// worktree directory no longer exists on disk (`exists: false`). Defaults
	// to true when omitted; never touches master data or existing worktrees.
	AutoPruneGone *bool `yaml:"auto_prune_gone,omitempty"`

	// IdleSuspend is a Go duration (e.g. "30m") after which idle dedicated
	// child middleware processes may be suspended while keeping CoW disk state.
	// Empty or "0" disables host-wide idle auto-suspend (per-resource budgets
	// in oberth.yaml still apply).
	IdleSuspend string `yaml:"idle_suspend,omitempty"`

	// GCInterval is how often Runtime Service checks for gone worktrees and
	// idle child engines. Defaults to DefaultStateGCInterval (5m); floor 30s.
	GCInterval string `yaml:"gc_interval,omitempty"`
}

const (
	DefaultStateGCInterval = 5 * time.Minute
	MinStateGCInterval     = 30 * time.Second
)

// ResolvedAutoPruneGone defaults to true so deleted worktrees' ephemeral state
// clones are reclaimed automatically unless opted out.
func (s StateBranchConfig) ResolvedAutoPruneGone() bool {
	if s.AutoPruneGone == nil {
		return true
	}
	return *s.AutoPruneGone
}

// ResolvedIdleSuspend returns the host-wide idle suspend fallback (0 = off).
func (s StateBranchConfig) ResolvedIdleSuspend() time.Duration {
	raw := strings.TrimSpace(s.IdleSuspend)
	if raw == "" || raw == "0" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// ResolvedGCInterval returns the validated GC cadence (floor MinStateGCInterval).
func (s StateBranchConfig) ResolvedGCInterval() time.Duration {
	raw := strings.TrimSpace(s.GCInterval)
	if raw == "" {
		return DefaultStateGCInterval
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return DefaultStateGCInterval
	}
	if d < MinStateGCInterval {
		return MinStateGCInterval
	}
	return d
}

// DisplayConfig customizes terminal appearance and the bare `oberth` screen.
type DisplayConfig struct {
	// Theme controls logo/brand contrast: auto (default), dark, light, or ansi.
	// BERTH_THEME in the environment overrides this setting.
	Theme string `yaml:"theme"`
	// LogoRail overrides the brand mark rail color (#RRGGBB or "native").
	LogoRail string `yaml:"logo_rail"`
	// LogoAccent overrides the brand mark capsule color (#RRGGBB or "native").
	LogoAccent string `yaml:"logo_accent"`
	// WelcomeCompact trims the bare `oberth` home screen to status + impact.
	WelcomeCompact bool `yaml:"welcome_compact"`
}

// UpdateCheckConfig controls background release detection in Runtime Service.
type UpdateCheckConfig struct {
	// Enabled turns automatic release checks on or off (default true).
	Enabled *bool `yaml:"enabled"`
	// Interval is how often Runtime Service checks for a new release (default
	// 6h, floor 30m).
	Interval string `yaml:"interval"`
	// Notify controls proactive delivery when a newer release is found:
	// auto (default: once-per-release OS notification + instant CLI banner),
	// os, terminal, or off.
	Notify string `yaml:"notify"`
}

// ImpactWeight overrides the per-event estimated savings for one action kind.
type ImpactWeight struct {
	Tokens  int     `yaml:"tokens"`
	Steps   float64 `yaml:"steps"`
	Seconds float64 `yaml:"seconds"`
}

// ImpactConfig configures local agent-assistance tracking and estimation.
type ImpactConfig struct {
	// Enabled toggles local recording in BERTH_HOME/impact/events.ndjson (default true).
	Enabled *bool `yaml:"enabled"`
	// USDPerMillionTokens optionally converts estimated saved tokens into
	// estimated USD using the user's own blended model rate. Zero omits cost.
	USDPerMillionTokens float64 `yaml:"usd_per_million_tokens"`
	// Weights overrides per-action baseline estimates (open map; any action name).
	Weights map[string]ImpactWeight `yaml:"weights"`
}

// AttentionConfig configures deterministic local alert delivery rules for
// hooks and MCP piggybacked alerts without requiring any external LLM.
type AttentionConfig struct {
	// FocusFilter suppresses unrelated isolated leaf alerts once worktree focus
	// is active (default true). Safety human_decision and cascading faults
	// always deliver regardless of focus.
	FocusFilter *bool `yaml:"focus_filter"`
	// SuppressStaleUnfocused suppresses code/binary/manifest staleness notes
	// for services outside the active worktree focus (default true).
	SuppressStaleUnfocused *bool `yaml:"suppress_stale_unfocused"`
	// MuteServices lists service names or filepath.Match globs (e.g.
	// "*-telemetry", "storybook") to silence from mid-turn hooks and MCP
	// piggybacks. Notes remain visible in `oberth attn notes` and `oberth status`.
	MuteServices []string `yaml:"mute_services"`
	// AlwaysAlert lists service names or globs (e.g. "auth*", "payments") that
	// bypass focus deferral and always deliver immediately.
	AlwaysAlert []string `yaml:"always_alert"`
}

// DefaultIdleTimeout is how long `oberth runtime service run` stays up with no clients, no
// subscribers and no keepalive connection.
const DefaultIdleTimeout = 30 * time.Minute

// The cadence bounds for `runtime_service.stats_interval` and `runtime_service.scan_interval`.
// These mirror the scanner's own constants; config does not import the
// scanner, which would drag the whole port pipeline into every CLI command
// that reads a config file.
const (
	// The stats tick: per-process cpu/memory plus the host load row.
	DefaultStatsInterval = 1 * time.Second
	MinStatsInterval     = 250 * time.Millisecond

	// The port-scan cadence and its floor.
	DefaultScanInterval = 2 * time.Second
	MinScanInterval     = 1 * time.Second

	// DefaultObserveSources is how many collectors one scan merges. One: the
	// platform's primary table answers alone, exactly as it always has. A
	// larger number reads that many rungs of the platform's collector chain and
	// publishes every contributor, which is narrower, never wider, than the
	// primary table.
	DefaultObserveSources = 1

	// The breaker that stops a runtime service from paying for a primary
	// collector that never works. Both mirror the scanner's own defaults, for the
	// same reason the cadences above do.
	DefaultObservePrimaryFailures = 3
	DefaultObservePrimaryCooldown = 60 * time.Second

	// Background release check cadence owned by the Runtime Service.
	DefaultUpdateCheckInterval = 6 * time.Hour
	MinUpdateCheckInterval     = 30 * time.Minute
)

// RuntimeServiceConfig holds `oberth runtime service run` settings.
type RuntimeServiceConfig struct {
	// PreviousServiceLockDirs holds safety interlocks for explicitly selected
	// custom v2 endpoint directories. No socket in them is dialled or removed.
	PreviousServiceLockDirs []string `yaml:"previous_service_lock_dirs,omitempty"`

	// IdleTimeout is a Go duration ("30m", "2h"). "0" disables idle
	// shutdown; empty means DefaultIdleTimeout.
	IdleTimeout string `yaml:"idle_timeout"`

	// LogLevel is debug, info, warn or error. Empty means info.
	LogLevel string `yaml:"log_level"`

	// StatsInterval is how often per-process cpu/memory and the host load
	// row refresh while something is subscribed, as a Go duration ("1s",
	// "500ms"). Empty means DefaultStatsInterval; values below
	// MinStatsInterval are clamped. It never changes the port-scan cadence,
	// which is adaptive and owned by the scanner.
	StatsInterval string `yaml:"stats_interval"`

	// ScanInterval is the base cadence of the port scan, as a Go duration
	// ("2s", "5s"). Empty means DefaultScanInterval; values below
	// MinScanInterval are clamped. It sets the base only: the scanner still
	// backs off on unchanged scans, and both ceilings scale with this value,
	// so raising it slows the whole curve rather than only its fastest step.
	ScanInterval string `yaml:"scan_interval"`

	// ObserveSources is how many collectors of the platform's chain one scan
	// merges into its listener table. One (the default) reads the primary table
	// alone; anything larger is clamped to the length of that platform's chain,
	// and a merged table is always published as narrow — its rows are facts and
	// its absences are unknown.
	ObserveSources int `yaml:"observe_sources"`

	// ObservePrimaryFailures is how many failures in a row of the platform's
	// primary listener collector open the breaker that skips it. Zero turns the
	// breaker off, so every scan pays for the primary exactly as it did before
	// the breaker existed.
	ObservePrimaryFailures int `yaml:"observe_primary_failures"`

	// ObservePrimaryCooldown is how long an open breaker skips the primary before
	// one real probe, as a Go duration ("60s", "5m"). Empty means
	// DefaultObservePrimaryCooldown.
	ObservePrimaryCooldown string `yaml:"observe_primary_cooldown"`
}

// newConfig is a Config carrying its non-zero defaults, which a file that omits
// a key must keep. Decoding over it is what tells an absent `observe_sources`
// (the default of one), or an absent `observe_primary_failures` (the default of
// three, and zero meaning "off"), apart from a file that states a number.
func newConfig() *Config {
	return &Config{RuntimeService: RuntimeServiceConfig{
		ObserveSources:         DefaultObserveSources,
		ObservePrimaryFailures: DefaultObservePrimaryFailures,
	}}
}

// ResolvedIdleTimeout returns the parsed idle timeout, falling back to
// DefaultIdleTimeout when the setting is absent or unusable. Zero means
// "never shut down".
func (d RuntimeServiceConfig) ResolvedIdleTimeout() time.Duration {
	raw := strings.TrimSpace(d.IdleTimeout)
	if raw == "" {
		return DefaultIdleTimeout
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value < 0 {
		return DefaultIdleTimeout
	}
	return value
}

// ResolvedStatsInterval returns the stats cadence, defaulting to
// DefaultStatsInterval and never below MinStatsInterval.
func (d RuntimeServiceConfig) ResolvedStatsInterval() time.Duration {
	value, ok := positiveDuration(d.StatsInterval)
	if !ok {
		// Including the unset case. There is no "off": the sampler parks
		// whenever nothing is subscribed, so zero would only be a busy loop.
		return DefaultStatsInterval
	}
	if value < MinStatsInterval {
		return MinStatsInterval
	}
	return value
}

// ResolvedScanInterval returns the base scan cadence, defaulting to
// DefaultScanInterval and never below MinScanInterval.
func (d RuntimeServiceConfig) ResolvedScanInterval() time.Duration {
	value, ok := positiveDuration(d.ScanInterval)
	if !ok {
		// Including the unset case. There is no "off": the loop parks
		// whenever nothing is subscribed and nothing is reading.
		return DefaultScanInterval
	}
	if value < MinScanInterval {
		return MinScanInterval
	}
	return value
}

// ResolvedObserveSources returns how many collectors one scan may merge,
// defaulting to DefaultObserveSources. A value the file should not have carried
// resolves to the default rather than to "read no table at all"; the warning
// about it is validate's job.
func (d RuntimeServiceConfig) ResolvedObserveSources() int {
	if d.ObserveSources < 1 {
		return DefaultObserveSources
	}
	return d.ObserveSources
}

// ResolvedObservePrimaryFailures returns how many failures in a row of the
// platform's primary collector open the breaker that skips it. Zero is a
// decision, not a missing value: it turns the breaker off. That is why an absent
// key is carried by newConfig rather than resolved here, and why a negative
// number — which the file should not have carried — resolves to the default; the
// warning about it is validate's job.
func (d RuntimeServiceConfig) ResolvedObservePrimaryFailures() int {
	if d.ObservePrimaryFailures < 0 {
		return DefaultObservePrimaryFailures
	}
	return d.ObservePrimaryFailures
}

// ResolvedObservePrimaryCooldown returns how long an open breaker skips the
// primary before one real probe, defaulting to DefaultObservePrimaryCooldown.
func (d RuntimeServiceConfig) ResolvedObservePrimaryCooldown() time.Duration {
	value, ok := positiveDuration(d.ObservePrimaryCooldown)
	if !ok {
		// Including the unset case. There is no "off" here: turning the breaker
		// off is observe_primary_failures: 0, and a zero cooldown would only mean
		// probing on every scan, which is the behaviour the breaker exists to
		// avoid.
		return DefaultObservePrimaryCooldown
	}
	return value
}

// ResolvedLogLevel returns the configured level, defaulting to "info".
func (d RuntimeServiceConfig) ResolvedLogLevel() string {
	level := strings.ToLower(strings.TrimSpace(d.LogLevel))
	if !knownLogLevel(level) {
		return "info"
	}
	return level
}

// ResolvedEnabled reports whether background and terminal update checks are
// enabled by config (default true).
func (u UpdateCheckConfig) ResolvedEnabled() bool {
	if u.Enabled == nil {
		return true
	}
	return *u.Enabled
}

// ResolvedInterval returns the background update-check cadence, defaulting to
// DefaultUpdateCheckInterval and clamped to MinUpdateCheckInterval.
func (u UpdateCheckConfig) ResolvedInterval() time.Duration {
	value, ok := positiveDuration(u.Interval)
	if !ok {
		return DefaultUpdateCheckInterval
	}
	if value < MinUpdateCheckInterval {
		return MinUpdateCheckInterval
	}
	return value
}

// ResolvedNotify returns the update notification mode, defaulting to "auto".
func (u UpdateCheckConfig) ResolvedNotify() string {
	switch strings.ToLower(strings.TrimSpace(u.Notify)) {
	case "", "auto":
		return "auto"
	case "os", "terminal", "off":
		return strings.ToLower(strings.TrimSpace(u.Notify))
	default:
		return "auto"
	}
}

// ResolvedEnabled reports whether local impact tracking is enabled (default true).
func (ic ImpactConfig) ResolvedEnabled() bool {
	if ic.Enabled == nil {
		return true
	}
	return *ic.Enabled
}

// ResolvedFocusFilter reports whether opt-in closed-DAG leaf suppression is
// enabled (default false: crashing leaf services may have implicit queue/DB
// coupling and should be judged by the semantic `attn` decision model or
// explicit user rules rather than blindly suppressed by `depends_on` alone).
func (ac AttentionConfig) ResolvedFocusFilter() bool {
	if ac.FocusFilter == nil {
		return false
	}
	return *ac.FocusFilter
}

// ResolvedSuppressStaleUnfocused reports whether unfocused mechanical staleness
// notes are suppressed from mid-turn alerts (default true).
func (ac AttentionConfig) ResolvedSuppressStaleUnfocused() bool {
	if ac.SuppressStaleUnfocused == nil {
		return true
	}
	return *ac.SuppressStaleUnfocused
}

func positiveDuration(raw string) (time.Duration, bool) {
	value, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || value <= 0 {
		return 0, false
	}
	return value, true
}

func knownLogLevel(level string) bool {
	switch level {
	case "debug", "info", "warn", "error":
		return true
	}
	return false
}

// Path returns the absolute config path. The directory layout is spelled out
// exactly once, in internal/paths.
func Path() string { return paths.ConfigPath() }

// Load reads and validates the config file. It never returns an error: a
// missing file yields an empty Config without warnings, while a malformed
// file or invalid values yield a Config with the bad settings dropped plus
// human-readable warnings for the caller to print.
func Load() (*Config, []string) { return LoadFrom(Path()) }

// LoadFrom is Load against an explicit file. `oberth doctor` uses it, because
// its checks read the config path from its own Env and going through Path()
// would read the developer's file instead of the fixture.
func LoadFrom(path string) (*Config, []string) {
	cfg := newConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		// A missing or unreadable file is not an error: run on defaults.
		return cfg, nil
	}
	if err := checkRuntimeServiceConfigNames(data); err != nil {
		return newConfig(), []string{fmt.Sprintf("ignoring %s: %v", path, err)}
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return newConfig(), []string{fmt.Sprintf("ignoring %s: %v", path, err)}
	}
	return cfg, validate(cfg)
}

const template = `# option-berth configuration
#
# Every setting is optional. Uncomment a line to override the built-in
# default. Command-line flags always win over this file.

# runtime_service:
#   # Hold exclusion guards for previous custom endpoint directories; no dial.
#   previous_service_lock_dirs: []
#   # Stop oberth runtime service run after this long without a client, a subscriber or
#   # a keepalive connection. 0 keeps it running until stopped by hand.
#   idle_timeout: 30m
#   # How much the runtime service writes to ~/.option-berth/runtime-service.log.
#   log_level: info     # debug | info | warn | error
#   # How often cpu, memory and the host load row refresh while something
#   # is watching. The floor is 250ms.
#   stats_interval: 1s
#   # Base cadence of the port scan. The scanner still backs off on an
#   # unchanged machine — to 2.5x this while a subscriber is connected and
#   # 5x when only RPC reads are served — so this moves the whole curve.
#   # The floor is 1s. Both cadences are read at startup: restart the
#   # runtime service after changing them; oberth runtime service status shows the values
#   # in effect.
#   scan_interval: 2s
#   # How many collectors of the platform's chain one scan merges. 1 reads the
#   # primary table alone (macOS netstat, Linux ss, Windows netstat -ano); a
#   # larger number is clamped to the chain's length and publishes every
#   # contributor in observation.sources. A merged table is always narrow: its
#   # rows are facts, a port missing from it is unknown rather than free.
#   observe_sources: 1
#   # How many failures in a row of the primary collector open the breaker that
#   # stops running it. While it is open the alternatives answer every scan and
#   # the observation says the primary did not run; after one cooldown the
#   # primary is probed once for real, and that probe closes or reopens the
#   # breaker. 0 turns the breaker off.
#   observe_primary_failures: 3
#   # How long an open breaker skips the primary before that one probe.
#   observe_primary_cooldown: 60s

# color: true       # false turns off colored output

# display:          # terminal theme adaptation & DIY brand colors
#   theme: auto     # auto | dark | light | ansi (BERTH_THEME overrides)
#   # logo_rail: "#F8F6F2"    # #RRGGBB or "native" (terminal foreground)
#   # logo_accent: "#DB9378"  # #RRGGBB or "native"
#   welcome_compact: false    # true trims bare oberth to status + impact

# update_check:     # proactive release reminders owned by Runtime Service
#   enabled: true   # false disables automatic checks (BERTH_NO_UPDATE_CHECK=1)
#   interval: 6h    # background check cadence (minimum 30m)
#   notify: auto    # auto (OS notification + CLI) | os | terminal | off

# impact:           # local agent-assistance ledger & evidence-based savings (oberth stats)
#   enabled: true   # false disables local recording (BERTH_NO_IMPACT=1)
#   # usd_per_million_tokens: 3.0  # optional blended $/1M tokens for est. cost
#   # weights:                     # optional DIY baseline overrides (any action name)
#   #   logs_first_error: { tokens: 4000, steps: 2.0, seconds: 10 }

# attention:        # Runtime-intrinsic hygiene & optional semantic triage rules
#   suppress_stale_unfocused: true  # default true: suppress mechanical staleness outside focus
#   focus_filter: false             # opt-in true only for strict closed-DAG repos (off by default to protect hidden queue/DB consumers)
#   mute_services: []               # service names or globs, e.g. ["*-telemetry", "storybook"]
#   always_alert: []                # service names or globs that never defer, e.g. ["auth*"]

# services:         # labels for custom or unknown ports
#   9000: php-fpm
#   5050: my-dashboard

# agent:            # how oberth init draft runs your own local agent
#                   # option-berth never talks to a model itself; a draft
#                   # becomes the manifest only when a person adopts it
#                   # (oberth init adopt).
#   command: claude # claude | codex. Empty auto-detects the one
#                   # supported CLI on PATH.
#   model: ""       # handed to the CLI (claude --model, codex -m). Empty
#                   # uses its default; names are not portable between CLIs.
#   timeout: 20m    # one drafting run. Minutes, not seconds: the agent
#                   # reads the project and may build and try services.
#   args: []        # extra CLI arguments before the prompt. This is where
#                   # a permission posture you chose goes — option-berth adds
#                   # none, so the run starts with the CLI's own defaults.
#                   # Examples:
#                   #   ["--allowedTools", "Bash"]              (claude)
#                   #   ["--sandbox", "workspace-write"]        (codex)

# Environment overrides (no config key; set them in your shell):
#   BERTH_DB       database for names, pins and history
#                  (default: option-berth.db beside this file)
#   BERTH_RUNTIME_SERVICE_SOCKET   socket the runtime service listens on and clients dial
#                  (default: what oberth runtime service path prints)
#   BERTH_RUNTIME_SERVICE_NO_AUTOSTART
#                  1 stops clients from starting a runtime service that is not
#                  already running; they report it as unavailable
#   BERTH_STRICT_MANIFEST
#                  1 makes an unknown oberth.yaml key a load error with its
#                  line and column instead of a warning
#   BERTH_THEME    auto | dark | light | ansi (overrides display.theme)
#   BERTH_NO_UPDATE_CHECK
#                  1 disables automatic update checks and notifications
#   BERTH_NO_IMPACT
#                  1 disables local usage impact recording
`

// WriteTemplate writes the commented starter config to Path(), creating the
// parent directory when needed. It refuses to overwrite unless force is true.
func WriteTemplate(force bool) error {
	path := Path()
	if err := ensureReplaceable(path, force); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("could not create config directory: %w", err)
	}
	if err := os.WriteFile(path, []byte(template), 0o644); err != nil {
		return fmt.Errorf("could not write config: %w", err)
	}
	return nil
}

func ensureReplaceable(path string, force bool) error {
	if force {
		return nil
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("config already exists at %s (use --force to overwrite)", path)
	}
	return nil
}

// durationRule describes how one duration setting is repaired after parsing.
type durationRule struct {
	key      string
	fallback time.Duration
	// allowZero keeps an explicit "0" meaningful (idle shutdown off).
	allowZero bool
	// floor, when positive, is the minimum accepted value.
	floor time.Duration
}

// repairDuration drops or clamps one setting and appends the warning that
// explains what happened. Valid neighbouring settings are untouched.
func repairDuration(raw *string, rule durationRule, warnings *[]string) {
	value := strings.TrimSpace(*raw)
	if value == "" {
		return
	}
	parsed, err := time.ParseDuration(value)
	switch {
	case err != nil, parsed < 0, !rule.allowZero && parsed == 0:
		*warnings = append(*warnings, fmt.Sprintf(
			"config: invalid %s %q — using %s", rule.key, value, rule.fallback))
		*raw = ""
	case rule.floor > 0 && parsed < rule.floor:
		*warnings = append(*warnings, fmt.Sprintf(
			"config: %s %q is below the %s minimum — using %s",
			rule.key, value, rule.floor, rule.floor))
		*raw = rule.floor.String()
	}
}

// validate checks every setting and service port, dropping each invalid
// value and returning one warning per repair. It expects a Config that carries
// its defaults (see newConfig), so a value it repairs is one the file stated.
// `command` is deliberately not validated here: the supported set lives with
// the invocation matrix (internal/draft), and an unknown name is reported where
// the list can be shown — see cmd.resolveAgent.
func validate(cfg *Config) []string {
	var warnings []string

	repairDuration(&cfg.RuntimeService.IdleTimeout, durationRule{
		key: "runtime_service.idle_timeout", fallback: DefaultIdleTimeout, allowZero: true,
	}, &warnings)
	repairDuration(&cfg.RuntimeService.StatsInterval, durationRule{
		key: "runtime_service.stats_interval", fallback: DefaultStatsInterval, floor: MinStatsInterval,
	}, &warnings)
	repairDuration(&cfg.RuntimeService.ScanInterval, durationRule{
		key: "runtime_service.scan_interval", fallback: DefaultScanInterval, floor: MinScanInterval,
	}, &warnings)
	repairDuration(&cfg.RuntimeService.ObservePrimaryCooldown, durationRule{
		key: "runtime_service.observe_primary_cooldown", fallback: DefaultObservePrimaryCooldown,
	}, &warnings)
	repairDuration(&cfg.Agent.Timeout, durationRule{
		key: "agent.timeout", fallback: DefaultAgentTimeout,
	}, &warnings)
	repairDuration(&cfg.StateBranch.IdleSuspend, durationRule{
		key: "state_branch.idle_suspend", fallback: 0, allowZero: true,
	}, &warnings)
	repairDuration(&cfg.StateBranch.GCInterval, durationRule{
		key: "state_branch.gc_interval", fallback: DefaultStateGCInterval, floor: MinStateGCInterval,
	}, &warnings)

	if level := strings.TrimSpace(cfg.RuntimeService.LogLevel); level != "" && !knownLogLevel(strings.ToLower(level)) {
		warnings = append(warnings, fmt.Sprintf("config: invalid runtime_service.log_level %q — using info", level))
		cfg.RuntimeService.LogLevel = ""
	}

	if cfg.RuntimeService.ObserveSources < 1 {
		warnings = append(warnings, fmt.Sprintf("config: invalid runtime_service.observe_sources %d — using %d",
			cfg.RuntimeService.ObserveSources, DefaultObserveSources))
		cfg.RuntimeService.ObserveSources = DefaultObserveSources
	}

	if cfg.RuntimeService.ObservePrimaryFailures < 0 {
		warnings = append(warnings, fmt.Sprintf("config: invalid runtime_service.observe_primary_failures %d — using %d",
			cfg.RuntimeService.ObservePrimaryFailures, DefaultObservePrimaryFailures))
		cfg.RuntimeService.ObservePrimaryFailures = DefaultObservePrimaryFailures
	}

	for port := range cfg.Services {
		if !validPort(port) {
			warnings = append(warnings, fmt.Sprintf("config: invalid service port %d — ignoring", port))
			delete(cfg.Services, port)
		}
	}

	validateDisplay(&cfg.Display, &warnings)
	validateUpdateCheck(&cfg.UpdateCheck, &warnings)
	validateImpact(&cfg.Impact, &warnings)
	validateAttention(&cfg.Attention, &warnings)
	return warnings
}

func validateDisplay(d *DisplayConfig, warnings *[]string) {
	if theme := strings.ToLower(strings.TrimSpace(d.Theme)); theme != "" {
		switch theme {
		case "auto", "dark", "light", "ansi", "native":
		default:
			*warnings = append(*warnings, fmt.Sprintf("config: invalid display.theme %q — using auto", d.Theme))
			d.Theme = ""
		}
	}
	checkColor := func(key string, val *string) {
		raw := strings.TrimSpace(*val)
		if raw == "" {
			return
		}
		lower := strings.ToLower(raw)
		if lower == "default" || lower == "native" || lower == "ansi" || isValidHexColor(raw) {
			return
		}
		*warnings = append(*warnings, fmt.Sprintf("config: invalid %s %q — using auto", key, raw))
		*val = ""
	}
	checkColor("display.logo_rail", &d.LogoRail)
	checkColor("display.logo_accent", &d.LogoAccent)
}

func isValidHexColor(raw string) bool {
	if len(raw) != 7 || raw[0] != '#' {
		return false
	}
	for i := 1; i < 7; i++ {
		c := raw[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func validateUpdateCheck(u *UpdateCheckConfig, warnings *[]string) {
	repairDuration(&u.Interval, durationRule{
		key: "update_check.interval", fallback: DefaultUpdateCheckInterval, floor: MinUpdateCheckInterval,
	}, warnings)
	if notify := strings.ToLower(strings.TrimSpace(u.Notify)); notify != "" {
		switch notify {
		case "auto", "os", "terminal", "off":
		default:
			*warnings = append(*warnings, fmt.Sprintf("config: invalid update_check.notify %q — using auto", u.Notify))
			u.Notify = ""
		}
	}
}

func validateImpact(ic *ImpactConfig, warnings *[]string) {
	if ic.USDPerMillionTokens < 0 {
		*warnings = append(*warnings, fmt.Sprintf("config: invalid impact.usd_per_million_tokens %g — ignoring", ic.USDPerMillionTokens))
		ic.USDPerMillionTokens = 0
	}
	for k, w := range ic.Weights {
		if w.Tokens < 0 || w.Steps < 0 || w.Seconds < 0 {
			*warnings = append(*warnings, fmt.Sprintf("config: invalid negative impact.weights.%s — ignoring", k))
			delete(ic.Weights, k)
		}
	}
}

func validateAttention(ac *AttentionConfig, warnings *[]string) {
	checkGlobs := func(key string, items *[]string) {
		if len(*items) == 0 {
			return
		}
		valid := make([]string, 0, len(*items))
		for _, pat := range *items {
			pat = strings.TrimSpace(pat)
			if pat == "" {
				continue
			}
			if _, err := filepath.Match(pat, "test"); err != nil {
				*warnings = append(*warnings, fmt.Sprintf("config: invalid glob in %s %q — ignoring", key, pat))
				continue
			}
			valid = append(valid, pat)
		}
		*items = valid
	}
	checkGlobs("attention.mute_services", &ac.MuteServices)
	checkGlobs("attention.always_alert", &ac.AlwaysAlert)
}

func validPort(port int) bool {
	return port >= 1 && port <= 65535
}
