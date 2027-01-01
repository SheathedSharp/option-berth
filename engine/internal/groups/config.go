package groups

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ConfigName is the file a worktree declares at its checkout root to name its
// group and describe its services. It belongs to that directory: the engine
// finds it on the filesystem and never asks git whether it is tracked, so
// committing it is the project's decision. It is what option-berth writes;
// configNames is everything it reads.
const ConfigName = "oberth.yaml"

// LegacyConfigName is an older dotfile spelling of the same file. It is still
// read, and an edit goes back to it, but nothing new is created with it.
const LegacyConfigName = ".oberth.yaml"

// configNames are the spellings a directory is searched for, in order: the
// current name first, then the other extension, then the dotfiles it replaced.
// Only the first one present is used; `oberth doctor` reports the rest.
//
// **Nothing else is read.** Earlier releases also read the spellings this
// project wore under its previous names and one older config prefix; both were
// dropped on 2026-09-24 (decision 0022). A spelling nobody writes is a
// compatibility branch nobody exercises — and a broken one fails *silently*,
// which is the failure this product likes least.
//
// Nothing is ever *created* under the non-current names either: ConfigName is
// the only name a new file gets.
var configNames = []string{
	ConfigName, "oberth.yml", LegacyConfigName, ".oberth.yml",
}

// ConfigNames returns the spellings a directory is searched for, in order.
func ConfigNames() []string { return append([]string(nil), configNames...) }

// IsConfigName reports whether a base name is one option-berth reads as a
// manifest.
func IsConfigName(base string) bool {
	return slices.Contains(configNames, base)
}

// IsLegacyName reports whether a base name is one of the dotfile spellings.
func IsLegacyName(base string) bool {
	return IsConfigName(base) && strings.HasPrefix(base, ".")
}

// FilesIn lists the manifest files present in dir, in lookup order. The first
// is the one option-berth uses; any others are shadowed by it.
func FilesIn(dir string) []string {
	var present []string
	for _, name := range configNames {
		path := filepath.Join(dir, name)
		if isRegularFile(path) {
			present = append(present, path)
		}
	}
	return present
}

// isRegularFile reports whether path exists and is not a directory.
func isRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && !info.IsDir()
}

// TargetIn answers the file a write into dir goes to: the manifest already
// present, in whatever spelling, so an edit never leaves two files side by
// side — or else a fresh ConfigName.
func TargetIn(dir string) string {
	if present := FilesIn(dir); len(present) != 0 {
		return present[0]
	}
	return filepath.Join(dir, ConfigName)
}

// Service is one entry of a config's `services:` list. Description, Icon and
// Color are user-authored metadata the runtime service never infers and never
// interprets: it carries them onto state.Service so a client can render them.
type Service struct {
	Name string `yaml:"name" jsonschema_description:"Short name, unique in this file."`
	// Prepare is an optional foreground command run immediately before Cmd.
	// It is useful for services whose runnable artifact (a jar, generated
	// binary, or bundle) must be rebuilt from the current checkout first.
	Prepare string `yaml:"prepare,omitempty" jsonschema_description:"Optional foreground command run immediately before cmd."`
	// PrepareInputs are the files Prepare reads, relative to the service's
	// cwd. When every one has the same contents as the last successful
	// Prepare, `up` skips the command. An empty list means "always run".
	PrepareInputs []string `yaml:"prepare_inputs,omitempty" jsonschema_description:"Files the prepare command reads, relative to cwd. When their contents are unchanged, up skips prepare."`
	Cmd           string   `yaml:"cmd,omitempty" jsonschema_description:"The command that brings the service back up, run from cwd."`
	Cwd           string   `yaml:"cwd,omitempty" jsonschema_description:"Working directory, relative to the directory holding oberth.yaml."`
	// Sources are the paths whose contents identify the code this service runs,
	// relative to its cwd. A missing key means cwd; an explicit empty list
	// disables the check for a service that reloads its own code.
	Sources []string `yaml:"sources,omitempty" jsonschema_description:"Files or directories whose contents identify the running code, relative to cwd. Omit to use cwd; set to [] to disable the check."`
	// EnvFile is a dotenv-style file read when the service starts. A relative
	// path is resolved against the directory holding the manifest, so
	// `../shared/dev.env` can point outside this checkout; an absolute path is
	// used as written. It is read-only: option-berth never creates or edits it.
	EnvFile string `yaml:"env_file,omitempty" jsonschema_description:"Dotenv-style file read when the service starts. Relative paths are resolved against the manifest's directory; the file is never written."`
	// Port is the port the service binds, or 0 when it declares none or when
	// PortAuto is set.
	Port int `yaml:"port,omitempty" jsonschema_description:"The port the service binds, or auto to let option-berth pick one."`
	// PortAuto is `port: auto`: the runtime service picks the port when it starts the
	// service — the same one every time for the same checkout, and a
	// different one in every other checkout — and hands it over as PORT,
	// BERTH_PORT and ${port}.
	PortAuto    bool   `yaml:"-"`
	Health      string `yaml:"health,omitempty" jsonschema_description:"Health check: an HTTP path, {tcp: port}, or {command: command line}."`
	Description string `yaml:"description,omitempty" jsonschema_description:"User-authored metadata shown by clients."`
	Icon        string `yaml:"icon,omitempty" jsonschema_description:"User-authored metadata shown by clients."`
	Color       string `yaml:"color,omitempty" jsonschema_description:"User-authored metadata shown by clients."`
	// ReadyTimeout is how long a dependent may wait for this service to become
	// ready, and how long `up --wait` gives it after it starts. It is a Go
	// duration string; omitted means DefaultReadyTimeout.
	ReadyTimeout string `yaml:"ready_timeout,omitempty" jsonschema_description:"How long this service may take to become ready: dependency waits and up --wait use it. A Go duration such as 90s; defaults to 30s."`
	// Optional marks an auxiliary or background service whose failure should not
	// escalate the entire worktree to broken when no other service depends on it.
	Optional  bool     `yaml:"optional,omitempty" jsonschema_description:"Mark this service as auxiliary/optional so an isolated failure degrades rather than breaks the worktree."`
	DependsOn []string `yaml:"depends_on,omitempty" jsonschema_description:"Names of services that must be started first."`
	// Env is added to the service's environment when option-berth starts it. Values
	// may refer to ports with ${port}, ${url}, ${<service>.port} and
	// ${<service>.url}, and to this checkout's stable identity with ${worktree}.
	Env map[string]string `yaml:"env,omitempty" jsonschema_description:"Environment added when option-berth starts the service. Values may use ${port}, ${url}, ${worktree}, and another service's port or url as ${name.port} or ${name.url}."`
}

// cloneStrings keeps nil and an explicit empty slice distinct: for `sources`
// nil means "the service directory" and [] means "do not check".
func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// PortAutoValue is the `port:` value that asks the runtime service to pick the port.
const PortAutoValue = "auto"

// DefaultReadyTimeout is how long a service gets to become ready when its
// manifest does not declare ready_timeout.
const DefaultReadyTimeout = 30 * time.Second

// EffectiveReadyTimeout is the readiness budget this service's declaration
// asks for: ready_timeout when present, DefaultReadyTimeout otherwise. Load
// has already rejected non-positive and unparseable values; this fallback
// keeps a hand-built Service harmless.
func (s Service) EffectiveReadyTimeout() time.Duration {
	if strings.TrimSpace(s.ReadyTimeout) == "" {
		return DefaultReadyTimeout
	}
	d, err := time.ParseDuration(s.ReadyTimeout)
	if err != nil || d <= 0 {
		return DefaultReadyTimeout
	}
	return d
}

// HasPort answers whether the service fixes a port or asks for one.
func (s Service) HasPort() bool { return s.Port != 0 || s.PortAuto }

// UnmarshalYAML reads `port: auto` into PortAuto and leaves other keys to the
// usual decoding. Any other string port is refused with a message naming both
// accepted forms, instead of the decoder's "cannot unmarshal !!str".
func (s *Service) UnmarshalYAML(node *yaml.Node) error {
	type plain Service
	if node.Kind != yaml.MappingNode {
		var p plain
		if err := node.Decode(&p); err != nil {
			return err
		}
		*s = Service(p)
		return nil
	}
	auto := false
	portLine, healthLine := 0, 0
	var health HealthCheck
	pairs := make([]*yaml.Node, 0, len(node.Content))
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		switch key.Value {
		case "port":
			// Checked before `auto` is removed: otherwise the custom decoder
			// hides a duplicate key.
			if portLine != 0 {
				return duplicateKey("port", key.Line, portLine)
			}
			portLine = key.Line
			if value.Kind == yaml.ScalarNode {
				switch tag := value.ShortTag(); {
				case tag == "!!int" || tag == "!!null":
				case value.Value == PortAutoValue:
					auto = true
					continue
				default:
					return fmt.Errorf("line %d: port must be a number or %s, not %q", value.Line, PortAutoValue, value.Value)
				}
			}
		case "health":
			if healthLine != 0 {
				return duplicateKey("health", key.Line, healthLine)
			}
			healthLine = key.Line
			parsed, err := decodeHealthNode(value)
			if err != nil {
				return err
			}
			health = parsed
			continue
		}
		pairs = append(pairs, key, value)
	}
	stripped := *node
	stripped.Content = pairs
	var decoded plain
	if err := stripped.Decode(&decoded); err != nil {
		return err
	}
	*s = Service(decoded)
	s.PortAuto = auto
	s.Health = health.Canonical()
	return nil
}

// duplicateKey is the error for a mapping that carries the same key twice.
func duplicateKey(key string, line, first int) error {
	return fmt.Errorf("line %d: mapping key %q already defined at line %d", line, key, first)
}

// MarshalYAML writes PortAuto back as `port: auto`, where a number would be,
// and the TCP/command health forms back as mappings rather than their
// canonical wire strings.
//
// `sources: []` is an explicit opt-out, but `omitempty` would drop it as an
// empty slice. The key is written back by hand when the list is non-nil so a
// round-trip cannot silently re-enable the check.
func (s Service) MarshalYAML() (any, error) {
	type plain Service
	var n yaml.Node
	if s.Sources != nil {
		// Encode through a copy without the slice so omitempty stays quiet,
		// then insert the sequence explicitly below.
		copy := s
		copy.Sources = nil
		if err := n.Encode(plain(copy)); err != nil {
			return nil, err
		}
		seq := &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
		for _, source := range s.Sources {
			seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: source})
		}
		setKeyIn(&n, "sources", seq, keyOrder)
	} else if err := n.Encode(plain(s)); err != nil {
		return nil, err
	}
	if s.PortAuto {
		// `port: auto` goes where a number would: after the last of the keys
		// that describe the command, and before anything metadata-shaped.
		at := 0
		for i := 0; i+1 < len(n.Content); i += 2 {
			if slices.Contains([]string{"name", "cmd", "cwd"}, n.Content[i].Value) {
				at = i + 2
			}
		}
		n.Content = slices.Insert(n.Content, at, keyNode("port"), strNode(PortAutoValue))
	}
	if h := ParseHealth(s.Health); h.Kind == HealthTCP || h.Kind == HealthCommand {
		if at := pairIndex(&n, "health"); at >= 0 {
			n.Content[at+1] = healthNode(h)
		}
	}
	return &n, nil
}

// MaxWorktreePorts caps the block `worktree_ports` may request. The same cap
// applies to a claim's explicit count, so a config cannot ask for a block the
// claims manager would refuse.
const MaxWorktreePorts = 100

// FieldWorktreePorts is the top-level key that names a worktree's block size.
const FieldWorktreePorts = "worktree_ports"

// MachineRef is one entry of the file's top-level `machine:` list: a service
// that runs on this machine, which the project depends on but does not own.
//
// It is a reference, not a member: `up` and `down` never touch it, and it
// carries no cmd, because starting it is not this project's business (decision
// 0010). Declaring it is what lets the project show what it depends on, say
// whether that is listening, and mark the machine's rows with the projects
// that need them.
type MachineRef struct {
	// Name is what a reader calls the service ("mysql").
	Name string `yaml:"name" jsonschema_description:"How a reader calls the service, for example mysql."`
	// Port anchors the reference: it is what the dependency is aligned
	// against, and the row whose service-manager unit carries the rest of that
	// service's ports — mysql's 3306 and 33060 are one service, and one
	// declaration covers both.
	Port int `yaml:"port" jsonschema_description:"The port the dependency listens on. Required: it is what the reference is matched by."`
}

// WorkspaceRef is one entry of the file's top-level `workspace:` list: a
// service in another checkout, which this worktree's commands and environment
// may address but does not own.
//
// It is a reference, not a member: like `machine:`, `up` and `down` never
// touch it, and it carries no cmd. Unlike `machine:` the address is not fixed —
// the referenced checkout's own manifest decides the port, including
// `port: auto`. Resolution reads the other checkout's manifest and the runtime service's
// runtime facts; it never starts or stops that service.
type WorkspaceRef struct {
	// Name is what this file calls the reference: `${backend.port}`,
	// `${backend.url}`. It must not collide with a service or machine name.
	Name string `yaml:"name" jsonschema_description:"Name this file uses for the reference, as in ${backend.port} or ${backend.url}."`
	// Worktree is the other checkout's root directory, relative to the
	// directory holding this manifest or absolute. A path to that checkout's
	// manifest is accepted too.
	Worktree string `yaml:"worktree" jsonschema_description:"The other checkout's root directory (or its manifest path), relative to this manifest's directory or absolute."`
	// Service names the service in the other checkout's manifest.
	Service string `yaml:"service" jsonschema_description:"The service name in the other checkout's manifest."`
}

// Config is a parsed `.oberth.yaml`. Path and Dir are filled by Load and are
// not part of the file format.
type Config struct {
	Name     string       `yaml:"name" jsonschema_description:"The group this project is known by. Defaults to the directory name when absent."`
	Services []Service    `yaml:"services,omitempty" jsonschema_description:"Services option-berth starts and stops for this project."`
	Machine  []MachineRef `yaml:"machine,omitempty" jsonschema_description:"Services the machine already runs that the project depends on. References only: option-berth never starts or stops them."`
	// Workspace are services in other checkouts this worktree may address by
	// ${<name>.port} and ${<name>.url}. They are read-only references: nothing
	// here starts or stops the other worktree.
	Workspace []WorkspaceRef  `yaml:"workspace,omitempty" jsonschema_description:"Services in other checkouts, addressable by ${name.port} and ${name.url}. Read-only references: option-berth never starts or stops them."`
	State     []StateResource `yaml:"state,omitempty" jsonschema_description:"Stateful middleware or data resources branched per worktree as a coordinated state unit, addressable by services as ${state.<name>.<field>}."`
	Ports     []int           `yaml:"ports,omitempty" jsonschema_description:"Extra ports the project claims beyond its services."`
	// WorktreePorts is how many ports a claim for this project takes when the
	// caller does not name a count. Nil means the key is absent
	// and the claims default applies.
	WorktreePorts *int `yaml:"worktree_ports,omitempty" jsonschema_description:"How many ports a linked-worktree claim takes by default."`

	Path string `yaml:"-"` // absolute path of the file it was read from
	Dir  string `yaml:"-"` // directory containing the file

	// Candidates are the listeners a scan found inside this project. They are
	// evidence for whoever writes the file, never a declaration: no field of
	// this struct is written to disk, and Marshal renders them as a comment.
	//
	// They exist because a port a scan saw is a fact, while the command that
	// would bring its service back is not — a process's argv is a snapshot of
	// one run. Propose used to turn the first into the second and wrote files
	// that looked complete and started nothing.
	Candidates []Candidate `yaml:"-"`

	// Declared are the services the project's *own* files state outright — a
	// package.json dev script, a compose service (internal/groups.Detect reads
	// them). Like Candidates they are material for whoever writes the file, and
	// Marshal renders them as a comment.
	//
	// `init` used to fold them into Services instead, on the argument that a
	// declaration states a command outright. It does — in a file that is not
	// this one. A command borrowed from a compose service starts the wrong
	// thing for a project that turned out to need `docker compose up db` and
	// its dependencies, and it arrived looking finished. Nothing becomes a
	// service but a line a person wrote here.
	Declared []Declared `yaml:"-"`

	// Observation is the listener scan's own verdict, set only when that scan
	// could not be trusted. Nil means the scan read the table it reports.
	//
	// Without it a failed scan and an idle machine render the same comment —
	// "nothing was listening" — and a starter written in a sandbox would state
	// a fact the process never established. Marshal says "unknown" instead.
	Observation *ListenerObservation `yaml:"-"`
}

// ObservationPartial is the state of a scan that read some rows and could not
// read others. The readable rows are facts; the rest of the table is unknown.
// It matches state.ObservationPartial, the value `oberth status` publishes.
const ObservationPartial = "partial"

// ListenerObservation is what a proposal's scan could establish about this
// machine. State and Code carry the collector's own vocabulary (the values
// `oberth status` publishes), so the comment and the status read agree.
type ListenerObservation struct {
	// State is ObservationPartial when some rows were readable, or the probe's
	// verdict ("blind", "bind_denied") when no row could be trusted.
	State string
	// Code is the observation error code, e.g. observation_blind.
	Code string
	// Detail is what the collector or the probe reported, in one line.
	Detail string
	// Hint is the next step from the same source.
	Hint string
}

// Unknown reports whether the scan established nothing about which services
// are up — the case where an empty candidate list is ignorance, not an idle
// machine.
func (o *ListenerObservation) Unknown() bool {
	return o != nil && o.State != ObservationPartial
}

// Candidate is one listener found inside a project's directory. Process is a
// label for a reader — a Compose service name, a run's tag, or the process.
// Cwd is relative to the project root, and empty when the process works in the
// root itself.
//
// PID and Command are there to tell candidates apart, which is the whole job of
// this list: a project running five JVMs showed five identical lines (same
// process, same directory, only the port differing) and a reader had no way to
// know which was which. The command line says — it is what the process *was
// started with*, which is identification, not an instruction (the file's header
// says why it must not be copied into `cmd:`).
type Candidate struct {
	Port    int
	Process string
	Cwd     string
	PID     int
	Command string
}

// UsesAssignedPorts reports whether this file needs a runtime service that knows the
// format v0.8.0 introduced: a `port: auto` service, or an `env:`, `prepare:`,
// `cmd:` or `health:` value carrying a ${...} reference (a port or the
// worktree identity).
func (c *Config) UsesAssignedPorts() bool {
	for _, s := range c.Services {
		if s.PortAuto || len(s.Env) > 0 {
			return true
		}
		if refPattern.MatchString(s.Prepare) || refPattern.MatchString(s.Cmd) || refPattern.MatchString(s.Health) {
			return true
		}
	}
	return false
}

// UsesManifestExtras reports whether the file uses a field an older runtime service
// would silently ignore: `env_file` (the service would start without it) or
// `workspace` references (their addresses would stay unexpanded). The CLI
// checks the running runtime service's capability before handing it such a file.
func (c *Config) UsesManifestExtras() bool {
	if len(c.Workspace) > 0 {
		return true
	}
	for _, s := range c.Services {
		if strings.TrimSpace(s.EnvFile) != "" {
			return true
		}
	}
	return false
}

// UsesReadyTimeout reports whether any service declares `ready_timeout:`. An
// older runtime service ignores the field and keeps its fixed 30s dependency wait, so
// the CLI checks its capability before handing it such a file instead of
// letting the declared budget silently not apply.
func (c *Config) UsesReadyTimeout() bool {
	for _, s := range c.Services {
		if strings.TrimSpace(s.ReadyTimeout) != "" {
			return true
		}
	}
	return false
}

// EnvFilePath is the absolute file a service's `env_file:` names. A relative
// path is resolved against the directory holding the manifest, which is what
// lets a worktree reference a shared file outside its own checkout.
func (c *Config) EnvFilePath(s Service) string {
	path := strings.TrimSpace(s.EnvFile)
	if path == "" {
		return ""
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(c.Dir, filepath.FromSlash(path))
}

// MachineNamed returns the machine reference with this name.
func (c *Config) MachineNamed(name string) (MachineRef, bool) {
	for _, m := range c.Machine {
		if m.Name == name {
			return m, true
		}
	}
	return MachineRef{}, false
}

// WorkspaceNamed returns the workspace reference with this name.
func (c *Config) WorkspaceNamed(name string) (WorkspaceRef, bool) {
	for _, w := range c.Workspace {
		if w.Name == name {
			return w, true
		}
	}
	return WorkspaceRef{}, false
}

// ConfigError reports all problems found in one file together, so a person
// fixing a config sees the complete list rather than one error per attempt.
type ConfigError struct {
	Path     string   // the file that carries the problems
	Problems []string // every problem found in that file
}

func (e *ConfigError) Error() string {
	head := e.Path + ": "
	if len(e.Problems) == 1 {
		return head + e.Problems[0]
	}
	return head + strings.Join(e.Problems, "; ")
}

// Load reads and validates an `oberth.yaml`. The returned error is a
// *ConfigError listing every validation problem; callers report it and carry
// on, because an invalid manifest must never be fatal to a scan.
func Load(path string) (*Config, error) {
	abs, err := manifestPath(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	return parse(abs, data)
}

// Parse validates manifest bytes as if they had been read from path. It is what
// a caller rendering a manifest in memory — `groups.init` writing a curated
// proposal — checks before putting anything on disk.
func Parse(path string, data []byte) (*Config, error) {
	abs, err := manifestPath(path)
	if err != nil {
		return nil, err
	}
	return parse(abs, data)
}

// manifestPath canonicalizes once, here: Path and Dir are the keys the index is
// built on, so a manifest read through a symlinked path lands under the same key
// as the same manifest found by walking a process's cwd.
func manifestPath(path string) (string, error) {
	abs := Canonical(path)
	if abs == "" {
		return "", fmt.Errorf("no config path given")
	}
	return abs, nil
}

func parse(abs string, data []byte) (*Config, error) {
	return parseNamed(abs, data, filepath.Base(filepath.Dir(abs)))
}

// ParseBlueprint validates in-memory services without resolving a synthetic
// filename through the filesystem or deriving a project name from a directory.
func ParseBlueprint(root string, data []byte) (*Config, error) {
	if root == "" {
		return nil, fmt.Errorf("no checkout root given")
	}
	return parseNamed(filepath.Join(Canonical(root), ".oberth-blueprint"), data, "blueprint")
}

func parseNamed(abs string, data []byte, defaultName string) (*Config, error) {
	doc, err := manifestDocument(data)
	if err != nil {
		return nil, &ConfigError{Path: abs, Problems: []string{err.Error()}}
	}
	if err := rejectRetiredKeys(doc); err != nil {
		return nil, &ConfigError{Path: abs, Problems: []string{err.Error()}}
	}
	// Optional strict mode: a key this version does not know is an error
	// instead of something to ignore. Off by default so an older installed
	// CLI cannot silently refuse a manifest that only gained fields.
	if StrictManifest() {
		if problems := strictProblems(fieldWarnings(doc)); len(problems) > 0 {
			return nil, &ConfigError{Path: abs, Problems: problems}
		}
	}

	cfg := &Config{Path: abs, Dir: filepath.Dir(abs)}
	if err := doc.Decode(cfg); err != nil {
		return nil, &ConfigError{Path: abs, Problems: []string{err.Error()}}
	}
	cfg.Path, cfg.Dir = abs, filepath.Dir(abs)
	if cfg.Name == "" {
		cfg.Name = defaultName
	}
	if problems := cfg.validate(); len(problems) > 0 {
		return nil, &ConfigError{Path: abs, Problems: problems}
	}
	return cfg, nil
}

// manifestDocument decodes exactly one YAML document. A trailing document is an
// error, never silently discarded service declarations.
func manifestDocument(data []byte) (*yaml.Node, error) {
	var doc yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	var trailing yaml.Node
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		problem := "expected a single YAML document"
		if err != nil {
			problem += ": " + err.Error()
		}
		return nil, errors.New(problem)
	}
	return &doc, nil
}

// validate applies the manifest contract: a usable group name, unique names in
// one namespace, cwd and declared inputs confined to the manifest's directory,
// ports in range, and an acyclic depends_on graph.
func (c *Config) validate() []string {
	problems := c.identityProblems()
	serviceProblems, services := c.serviceProblems()
	problems = append(problems, serviceProblems...)
	machineProblems, machines := c.machineProblems(services)
	problems = append(problems, machineProblems...)
	workspaceProblems, workspaces := c.workspaceProblems(services, machines)
	problems = append(problems, workspaceProblems...)
	problems = append(problems, c.stateProblems(services, machines, workspaces)...)
	problems = append(problems, c.dependencyProblems(services)...)
	sort.Strings(problems)
	return problems
}

// identityProblems checks the file's own name and top-level declarations.
func (c *Config) identityProblems() []string {
	var problems []string
	switch i := strings.IndexAny(c.Name, "/\\ \t\n"); {
	case c.Name == "":
		problems = append(problems, "name is empty")
	case i >= 0:
		problems = append(problems, fmt.Sprintf("name %q contains %q; names may not contain slashes or whitespace", c.Name, c.Name[i:i+1]))
	}
	for _, port := range c.Ports {
		if port < 1 || port > 65535 {
			problems = append(problems, fmt.Sprintf("ports: %d is out of range 1-65535", port))
		}
	}
	if n := c.WorktreePorts; n != nil && (*n < 1 || *n > MaxWorktreePorts) {
		problems = append(problems, fmt.Sprintf("%s: %d is out of range 1-%d", FieldWorktreePorts, *n, MaxWorktreePorts))
	}
	return problems
}

// declarationNames owns one list's names. Reference lists can consult earlier
// lists without merging ownership: machine and workspace entries never become
// runnable services, even when an invalid file repeats a name in all three.
type declarationNames struct {
	kind  string
	names map[string]bool
}

func newDeclarationNames(kind string) declarationNames {
	return declarationNames{kind: kind, names: make(map[string]bool)}
}

func (d declarationNames) register(name string, position int, earlier ...declarationNames) (string, []string) {
	if name == "" {
		list := d.kind
		if list == "service" {
			list = "services"
		}
		where := fmt.Sprintf("%s[%d]", list, position)
		return where, []string{where + ": name is empty"}
	}
	where := d.kind + " " + name
	var problems []string
	for _, prior := range earlier {
		if prior.names[name] {
			problems = append(problems, fmt.Sprintf("%s: %s is already a %s in this file", where, name, prior.kind))
		}
	}
	if d.names[name] {
		problems = append(problems, where+": duplicate name")
	}
	d.names[name] = true
	return where, problems
}

// serviceProblems validates runnable declarations separately from read-only
// references. Every service contributes its diagnostics before dependency checks.
func (c *Config) serviceProblems() ([]string, map[string]bool) {
	declared := newDeclarationNames("service")
	var problems []string
	for position, svc := range c.Services {
		where, naming := declared.register(svc.Name, position)
		problems = append(problems, naming...)
		problems = append(problems, c.serviceValueProblems(svc, where)...)
	}
	return problems, declared.names
}

func (c *Config) serviceValueProblems(s Service, where string) []string {
	problems := c.serviceLocationProblems(s, where)
	for key := range s.Env {
		if !envKey.MatchString(key) {
			problems = append(problems, fmt.Sprintf("%s: env %q is not a variable name", where, key))
		}
	}
	if strings.ContainsRune(s.EnvFile, 0) {
		problems = append(problems, where+": env_file contains a NUL byte")
	}
	problems = append(problems, c.prepareInputProblems(s, where)...)
	problems = append(problems, c.sourceProblems(s, where)...)
	problems = append(problems, c.healthProblems(s, where)...)
	problems = append(problems, c.readyTimeoutProblems(s, where)...)
	return append(problems, c.refProblems(s, where)...)
}

func (c *Config) serviceLocationProblems(s Service, where string) []string {
	var problems []string
	if s.Port != 0 && (s.Port < 1 || s.Port > 65535) {
		problems = append(problems, fmt.Sprintf("%s: port %d is out of range 1-65535", where, s.Port))
	}
	if s.Cwd != "" && !c.cwdInside(s.Cwd) {
		problems = append(problems, fmt.Sprintf("%s: cwd %q escapes the directory holding %s", where, s.Cwd, ConfigName))
	}
	return problems
}

// machineProblems keeps references in their own namespace while checking the
// service names they are forbidden to shadow.
func (c *Config) machineProblems(services map[string]bool) ([]string, map[string]bool) {
	declared := newDeclarationNames("machine")
	var problems []string
	for position, ref := range c.Machine {
		where, naming := declared.register(ref.Name, position, declarationNames{"service", services})
		problems = append(problems, naming...)
		switch {
		case ref.Port == 0:
			problems = append(problems, where+": port is required — it is what the reference is matched by")
		case ref.Port < 1 || ref.Port > 65535:
			problems = append(problems, fmt.Sprintf("%s: port %d is out of range 1-65535", where, ref.Port))
		}
	}
	return problems, declared.names
}

// workspaceProblems checks address references without adding them to the
// services that a start plan may select.
func (c *Config) workspaceProblems(services, machines map[string]bool) ([]string, map[string]bool) {
	declared := newDeclarationNames("workspace")
	var problems []string
	for position, ref := range c.Workspace {
		where, naming := declared.register(ref.Name, position,
			declarationNames{"service", services}, declarationNames{"machine reference", machines})
		problems = append(problems, naming...)
		if strings.TrimSpace(ref.Worktree) == "" {
			problems = append(problems, where+": worktree is required")
		}
		if strings.TrimSpace(ref.Service) == "" {
			problems = append(problems, where+": service is required")
		}
	}
	return problems, declared.names
}

// dependencyProblems checks depends_on: every name must be a service in this
// file, and the graph must not contain a cycle.
func (c *Config) dependencyProblems(services map[string]bool) []string {
	var problems []string
	for _, s := range c.Services {
		for _, dep := range s.DependsOn {
			if !services[dep] {
				problems = append(problems, fmt.Sprintf("service %s: depends_on %q is not a service in this file", s.Name, dep))
			}
		}
	}
	if cycle := c.findCycle(); len(cycle) > 0 {
		problems = append(problems, "depends_on has a cycle: "+strings.Join(cycle, " -> "))
	}
	return problems
}

// cwdInside answers whether a service cwd stays inside the config's directory.
// An absolute path is refused outright: the field is documented as relative to
// the file.
func (c *Config) cwdInside(cwd string) bool {
	if absoluteManifestPath(cwd) {
		return false
	}
	cleaned := filepath.Clean(filepath.FromSlash(cwd))
	return cleaned != ".." && !strings.HasPrefix(cleaned, ".."+string(filepath.Separator))
}

// absoluteManifestPath also recognizes the other platform's root separator.
// This is lexical validation, not a filesystem/symlink containment check.
func absoluteManifestPath(path string) bool {
	return filepath.IsAbs(path) || strings.HasPrefix(path, "/") || strings.HasPrefix(path, `\`)
}

// prepareInputProblems checks command presence before looking at any paths;
// absent inputs do not require prepare, while nonempty inputs always do.
func (c *Config) prepareInputProblems(s Service, where string) []string {
	if len(s.PrepareInputs) == 0 {
		return nil
	}
	if strings.TrimSpace(s.Prepare) == "" {
		return []string{where + ": prepare_inputs needs a prepare command"}
	}
	return c.inputPathProblems(s.Cwd, "prepare_inputs", s.PrepareInputs, where)
}

// sourceProblems preserves the distinction in the declaration itself: nil
// defaults to cwd, [] opts out. Neither form produces a validation problem.
func (c *Config) sourceProblems(s Service, where string) []string {
	return c.inputPathProblems(s.Cwd, "sources", s.Sources, where)
}

// inputPathProblems is the single containment policy for files the manifest
// asks the engine to fingerprint. Inputs are cwd-relative, but may climb from
// a nested cwd as long as they remain inside the manifest directory.
func (c *Config) inputPathProblems(cwd, field string, paths []string, where string) []string {
	var problems []string
	for _, path := range paths {
		if problem := c.inputPathProblem(cwd, field, path, where); problem != "" {
			problems = append(problems, problem)
		}
	}
	return problems
}

func (c *Config) inputPathProblem(cwd, field, path, where string) string {
	switch {
	case strings.TrimSpace(path) == "":
		return where + ": " + field + " has an empty path"
	case absoluteManifestPath(path):
		return fmt.Sprintf("%s: %s path %q must be relative to cwd", where, field, path)
	case !c.cwdInside(filepath.Join(cwd, path)):
		return fmt.Sprintf("%s: %s path %q escapes the directory holding %s", where, field, path, ConfigName)
	default:
		return ""
	}
}

// readyTimeoutProblems checks the declaration as written. An absent value
// means DefaultReadyTimeout; anything present must parse as a Go duration and
// be positive, or a wait could expire before it began.
func (c *Config) readyTimeoutProblems(s Service, where string) []string {
	if strings.TrimSpace(s.ReadyTimeout) == "" {
		return nil
	}
	d, err := time.ParseDuration(s.ReadyTimeout)
	if err != nil {
		return []string{fmt.Sprintf("%s: ready_timeout %q is not a duration (for example 30s, 2m)", where, s.ReadyTimeout)}
	}
	if d <= 0 {
		return []string{fmt.Sprintf("%s: ready_timeout %q must be positive", where, s.ReadyTimeout)}
	}
	return nil
}

// healthProblems checks the parsed declaration against the service it belongs
// to. A scalar that reads like the canonical tcp/command form is refused:
// scalars are HTTP paths, so accepting it here would write a value that parses
// back differently.
func (c *Config) healthProblems(s Service, where string) []string {
	if s.Health == "" {
		return nil
	}
	h := ParseHealth(s.Health)
	if h.Kind == HealthHTTP && healthIsReserved(s.Health) {
		return []string{fmt.Sprintf("%s: health %q starts with a reserved prefix; write it as a mapping", where, s.Health)}
	}
	switch h.Kind {
	case HealthHTTP:
		if !strings.HasPrefix(h.Path, "/") {
			return []string{fmt.Sprintf("%s: health path %q must start with /", where, h.Path)}
		}
	case HealthTCP:
		if h.Port < 1 || h.Port > 65535 {
			return []string{fmt.Sprintf("%s: health tcp port %d is out of range 1-65535", where, h.Port)}
		}
		switch {
		case s.PortAuto:
			return []string{fmt.Sprintf("%s: health tcp needs a fixed port; a port: auto service should use a command check", where)}
		case s.Port == 0:
			return []string{fmt.Sprintf("%s: health tcp needs the service to declare a port", where)}
		case s.Port != h.Port:
			return []string{fmt.Sprintf("%s: health tcp port %d does not match the service's port %d", where, h.Port, s.Port)}
		}
	case HealthCommand:
		if strings.TrimSpace(h.Command) == "" {
			return []string{where + ": health command is empty"}
		}
	}
	return nil
}

// ServiceDir answers the absolute working directory of a service.
func (c *Config) ServiceDir(s Service) string {
	if s.Cwd != "" {
		return filepath.Join(c.Dir, filepath.FromSlash(s.Cwd))
	}
	return c.Dir
}

// findCycle returns one depends_on cycle as a readable chain, or nil. The walk
// is an explicit stack: Load refuses cycles, so this only has to terminate on a
// hand-built Config.
func (c *Config) findCycle() []string {
	deps := make(map[string][]string, len(c.Services))
	for _, s := range c.Services {
		deps[s.Name] = append(deps[s.Name], s.DependsOn...)
	}
	const (
		unvisited = 0
		onPath    = 1
		finished  = 2
	)
	type frame struct {
		name string
		next int
	}
	state := make(map[string]int, len(deps))
	for _, root := range slices.Sorted(maps.Keys(deps)) {
		if state[root] != unvisited {
			continue
		}
		state[root] = onPath
		path := []frame{{name: root}}
		for len(path) > 0 {
			top := &path[len(path)-1]
			edges := deps[top.name]
			if top.next < len(edges) {
				dep := edges[top.next]
				top.next++
				switch state[dep] {
				case onPath:
					// Cut the walk down to the repeated name.
					start := 0
					for i := range path {
						if path[i].name == dep {
							start = i
							break
						}
					}
					chain := make([]string, 0, len(path)-start+1)
					for _, step := range path[start:] {
						chain = append(chain, step.name)
					}
					return append(chain, dep)
				case unvisited:
					state[dep] = onPath
					path = append(path, frame{name: dep})
				}
				continue
			}
			state[top.name] = finished
			path = path[:len(path)-1]
		}
	}
	return nil
}

// A file may name a key this engine used to accept, or one it never will. Both
// are refused rather than ignored: a key that silently does nothing leaves the
// author believing it does something.
//
// The scan covers the top level and every entry of `services:`, because these
// keys were accepted in both places and a file written against the old docs has
// them wherever its author put them.

// retiredKey is one refusal: the keys it covers and what to tell the author.
type retiredKey struct {
	keys  []string
	where string // how a message names the service the key sat on
	story string // why the key is gone and what replaced it
	// article is the indefinite article the message uses for the key: "a
	// `stop:`", "an `expose:`".
	article string
}

// retiredKeys are the refusals, in the order their messages should be tried.
var retiredKeys = []retiredKey{
	{
		keys:    []string{"stop"},
		where:   "service",
		article: "a",
		story: "it was replaced by the top-level `machine:` list. A service the machine " +
			"owns is a reference now — one entry per service, `- name: mysql` with " +
			"`port: 3306` — and `up` does not start it either",
	},
	{
		keys:    []string{"share", "expose"},
		where:   "service",
		article: "a",
		story: "sharing is not configured in " + ConfigName + ". Remote hosts and public " +
			"sharing are outside what this engine does",
	},
}

// rejectRetiredKeys fails a manifest that carries a key this engine no longer
// accepts, naming the service it was on when it was on one.
func rejectRetiredKeys(doc *yaml.Node) error {
	root := documentRoot(doc)
	if root == nil || root.Kind != yaml.MappingNode {
		return nil
	}
	for _, retired := range retiredKeys {
		if key := firstKeyOf(root, retired.keys); key != "" {
			return retiredKeyError(retired, key, "")
		}
	}
	services := mappingValue(root, "services")
	if services == nil || services.Kind != yaml.SequenceNode {
		return nil
	}
	for _, service := range services.Content {
		if service.Kind != yaml.MappingNode {
			continue
		}
		for _, retired := range retiredKeys {
			if key := firstKeyOf(service, retired.keys); key != "" {
				return retiredKeyError(retired, key, mappingName(service))
			}
		}
	}
	return nil
}

// firstKeyOf is the first of keys the mapping carries, or "".
func firstKeyOf(mapping *yaml.Node, keys []string) string {
	for _, key := range keys {
		if mappingValue(mapping, key) != nil {
			return key
		}
	}
	return ""
}

// retiredKeyError says where the key was and what to do instead. `expose:`
// takes "an" rather than "a", so the article comes from the refusal.
func retiredKeyError(retired retiredKey, key, service string) error {
	where := ConfigName
	if service != "" {
		where = retired.where + " " + service
	}
	article := retired.article
	if key == "expose" {
		article = "an"
	}
	return fmt.Errorf("%s has %s `%s:` key: %s", where, article, key, retired.story)
}

// mappingName is the `name:` a service mapping declares, or "".
func mappingName(mapping *yaml.Node) string {
	if value := mappingValue(mapping, "name"); value != nil {
		return value.Value
	}
	return ""
}
