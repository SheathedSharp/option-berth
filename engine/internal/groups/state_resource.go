package groups

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// Isolation modes for a `state:` resource in oberth.yaml.
const (
	StateModeBranch    = "branch"
	StateModeEphemeral = "ephemeral"
	StateModeShared    = "shared"
	StateModeReadonly  = "readonly"
)

// Compute isolation axes for a `state:` resource.
const (
	StateComputeDedicated = "dedicated"
	StateComputeShared    = "shared"
	StateComputeNone      = "none"
)

// StateSource locates the master baseline a branched or read-only state
// resource clones from. Fields are optional depending on the driver: a
// dedicated Postgres branch can point at `url` (for safe pg_basebackup) or a
// clean stopped `snapshot_dir`; a Redis branch can point at `url`, `data_dir`,
// or `snapshot_dir`; a generic `fs` branch points at `data_dir`.
type StateSource struct {
	URL         string `yaml:"url,omitempty" jsonschema_description:"Master connection URL or DSN (for example postgres://... or redis://...)."`
	DataDir     string `yaml:"data_dir,omitempty" jsonschema_description:"Master data directory to snapshot or clone from (safety-checked before CoW clone)."`
	SnapshotDir string `yaml:"snapshot_dir,omitempty" jsonschema_description:"Clean immutable golden snapshot directory to CoW-clone directly."`
	ConfigFile  string `yaml:"config_file,omitempty" jsonschema_description:"Master base configuration file included by the minimal per-worktree config delta overlay."`
	SnapshotCmd string `yaml:"snapshot_cmd,omitempty" jsonschema_description:"Optional custom command that populates a safe golden base snapshot directory (receives BERTH_SNAPSHOT_DIR)."`
}

// StateProvider configures an external executable speaking the 5-primitive
// option-berth state provider JSON protocol (snapshot/fork/status/rewind/destroy).
type StateProvider struct {
	Exec string   `yaml:"exec" jsonschema_description:"Executable path or command implementing the option-berth state provider JSON protocol."`
	Args []string `yaml:"args,omitempty" jsonschema_description:"Optional static arguments passed before the primitive subcommand."`
}

// StateBudget declares optional host resource governance for one state branch.
// Zero values mean unlimited / disabled — never an arbitrary built-in cap.
type StateBudget struct {
	MaxDeltaBytes int64  `yaml:"max_delta_bytes,omitempty" jsonschema_description:"Optional soft/alert delta budget in bytes for this branch (0 means unlimited)."`
	IdleSuspend   string `yaml:"idle_suspend,omitempty" jsonschema_description:"Optional Go duration (for example 30m) after which an idle dedicated child engine may be suspended while keeping CoW disk state."`
}

// StateResource is one entry of a manifest's top-level `state:` list: a
// stateful middleware or data dependency managed as part of the worktree's
// coordinated state unit.
//
// `driver` is intentionally an open string (built-ins: fs, redis, postgres,
// command; or any external `oberth-state-<driver>` executable on PATH), and
// `options` is an open string map so third-party or DIY middleware adapters
// never wait on a schema bump.
type StateResource struct {
	Name        string            `yaml:"name" jsonschema_description:"Short name unique across services, machine, workspace and state; referenced by services as ${state.<name>.<field>}."`
	Driver      string            `yaml:"driver" jsonschema_description:"State driver name (built-in: fs, redis, postgres, command; or any oberth-state-<driver> provider on PATH)."`
	Mode        string            `yaml:"mode,omitempty" jsonschema_description:"Isolation mode: branch (default CoW clone from master), ephemeral (empty isolated), shared (direct master), or readonly."`
	Compute     string            `yaml:"compute,omitempty" jsonschema_description:"Compute isolation axis: dedicated (child engine + auto port + config overlay), shared (logical namespace/DB on master), or none (filesystem/data only)."`
	Source      StateSource       `yaml:"source,omitempty" jsonschema_description:"Master source location and base config used to construct or reference the baseline."`
	ConfigDelta map[string]string `yaml:"config_delta,omitempty" jsonschema_description:"Minimal per-worktree configuration overrides layered atop source.config_file without mutating master."`
	Provider    *StateProvider    `yaml:"provider,omitempty" jsonschema_description:"External provider executable when driver is command (or to override a driver executable)."`
	Options     map[string]string `yaml:"options,omitempty" jsonschema_description:"Open driver-specific key/value options."`
	Budget      *StateBudget      `yaml:"budget,omitempty" jsonschema_description:"Optional delta quota and idle suspend governance for this resource."`
}

// EffectiveMode returns the resource's isolation mode, defaulting to "branch".
func (r StateResource) EffectiveMode() string {
	m := strings.ToLower(strings.TrimSpace(r.Mode))
	if m == "" {
		return StateModeBranch
	}
	return m
}

// EffectiveCompute returns the resource's compute isolation axis, deriving the
// natural default for the driver and mode when omitted.
func (r StateResource) EffectiveCompute() string {
	if c := strings.ToLower(strings.TrimSpace(r.Compute)); c != "" {
		return c
	}
	if r.EffectiveMode() == StateModeShared {
		return StateComputeShared
	}
	switch strings.ToLower(strings.TrimSpace(r.Driver)) {
	case "fs":
		return StateComputeNone
	case "redis", "postgres":
		return StateComputeDedicated
	default:
		return StateComputeNone
	}
}

// EffectiveIdleSuspend returns the parsed idle suspend duration (0 when unset).
func (r StateResource) EffectiveIdleSuspend() time.Duration {
	if r.Budget == nil || strings.TrimSpace(r.Budget.IdleSuspend) == "" {
		return 0
	}
	d, err := time.ParseDuration(strings.TrimSpace(r.Budget.IdleSuspend))
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// ResolvePath resolves a manifest-relative state source path against cfg.Dir,
// preserving absolute paths as cleaned. Empty stays empty.
func (c *Config) ResolveStatePath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if c == nil || c.Dir == "" {
		return filepath.Clean(filepath.FromSlash(p))
	}
	return filepath.Join(c.Dir, filepath.FromSlash(p))
}

// StateNamed returns the state resource with this name.
func (c *Config) StateNamed(name string) (StateResource, bool) {
	for i := range c.State {
		if c.State[i].Name == name {
			return c.State[i], true
		}
	}
	return StateResource{}, false
}

// UsesStateBranches reports whether the manifest declares any `state:`
// resources. Older runtime services without the state-branching capability
// refuse rather than silently starting services without branching state.
func (c *Config) UsesStateBranches() bool {
	return len(c.State) > 0
}

func (c *Config) stateProblems(services, machines, workspaces map[string]bool) []string {
	declared := newDeclarationNames("state")
	var problems []string
	for position, res := range c.State {
		where, naming := declared.register(res.Name, position,
			declarationNames{"service", services},
			declarationNames{"machine reference", machines},
			declarationNames{"workspace reference", workspaces},
		)
		problems = append(problems, naming...)
		if strings.ContainsAny(res.Name, ". /\\\t\n") {
			problems = append(problems, fmt.Sprintf("%s: name %q may not contain dots, slashes, or whitespace", where, res.Name))
		}
		driver := strings.ToLower(strings.TrimSpace(res.Driver))
		if driver == "" {
			problems = append(problems, where+": driver is required")
		} else if strings.ContainsAny(driver, " /\\\t\n") {
			problems = append(problems, fmt.Sprintf("%s: driver %q may not contain slashes or whitespace", where, res.Driver))
		}
		mode := strings.ToLower(strings.TrimSpace(res.Mode))
		switch mode {
		case "", StateModeBranch, StateModeEphemeral, StateModeShared, StateModeReadonly:
		default:
			problems = append(problems, fmt.Sprintf("%s: mode %q must be one of branch, ephemeral, shared, readonly", where, res.Mode))
		}
		compute := strings.ToLower(strings.TrimSpace(res.Compute))
		switch compute {
		case "", StateComputeDedicated, StateComputeShared, StateComputeNone:
		default:
			problems = append(problems, fmt.Sprintf("%s: compute %q must be one of dedicated, shared, none", where, res.Compute))
		}
		if driver == "command" && (res.Provider == nil || strings.TrimSpace(res.Provider.Exec) == "") {
			problems = append(problems, where+": driver \"command\" requires provider.exec")
		}
		if res.Provider != nil && strings.TrimSpace(res.Provider.Exec) == "" {
			problems = append(problems, where+": provider.exec must not be empty")
		}
		if res.Budget != nil {
			if res.Budget.MaxDeltaBytes < 0 {
				problems = append(problems, fmt.Sprintf("%s: budget.max_delta_bytes (%d) must not be negative", where, res.Budget.MaxDeltaBytes))
			}
			if raw := strings.TrimSpace(res.Budget.IdleSuspend); raw != "" {
				d, err := time.ParseDuration(raw)
				if err != nil || d <= 0 {
					problems = append(problems, fmt.Sprintf("%s: budget.idle_suspend %q must be a positive duration (e.g. 30m)", where, res.Budget.IdleSuspend))
				}
			}
		}
		for _, field := range []struct {
			label string
			val   string
		}{
			{"source.url", res.Source.URL},
			{"source.data_dir", res.Source.DataDir},
			{"source.snapshot_dir", res.Source.SnapshotDir},
			{"source.config_file", res.Source.ConfigFile},
		} {
			if strings.ContainsRune(field.val, 0) {
				problems = append(problems, fmt.Sprintf("%s: %s contains a NUL byte", where, field.label))
			}
		}
	}
	return problems
}
