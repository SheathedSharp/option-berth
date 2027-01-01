package state

// Service is one entry of a group's `oberth.yaml` services list. PortActual is
// the port the service is actually listening on right now, resolved by the
// group resolver (spec 3 needs this join).
type Service struct {
	Name    string `json:"name"`
	Prepare string `json:"prepare,omitempty"`
	// PrepareInputs are the files the prepare step reads, relative to Cwd. When
	// their contents are unchanged, `up` skips the step. Always an array.
	PrepareInputs []string `json:"prepare_inputs"`
	Cmd           string   `json:"cmd"`
	Cwd           string   `json:"cwd"`
	// Sources is the manifest's `sources:` list, relative to Cwd. Null means
	// the service directory (the default); an empty array means the code check
	// is explicitly disabled.
	Sources []string `json:"sources" jsonschema:"nullable"`
	// ReadyTimeout is the effective readiness budget for this service: the
	// manifest's ready_timeout, or the 30s default when it is absent. It is
	// normalized as a Go duration string ("30s").
	ReadyTimeout string `json:"ready_timeout"`
	Port         *int   `json:"port" jsonschema:"nullable"`
	// PortAuto is `port: auto`: the runtime service assigns the port when it starts the
	// service, so Port is null and PortActual says where it is running.
	PortAuto bool `json:"port_auto"`
	// Health is the declared check in its published form: an HTTP path
	// (/healthz), or tcp:<port>, or command:<command line>.
	Health *string `json:"health" jsonschema:"nullable"`
	// HealthStatus is the latest result for the declared health check.
	// Health remains the manifest value; this field is the runtime verdict so a
	// reader never has to join a service back to a listener to answer whether it
	// is ready.
	HealthStatus *Health `json:"health_status" jsonschema:"nullable"`
	// RuntimeCmd and RuntimeCwd are captured from the live run registry. A
	// mismatch flag makes a manifest edit visible without asking a reader to
	// infer it from process metadata.
	RuntimeCmd              *string              `json:"runtime_cmd,omitempty" jsonschema:"nullable"`
	RuntimeCwd              *string              `json:"runtime_cwd,omitempty" jsonschema:"nullable"`
	ManifestHash            *string              `json:"manifest_hash,omitempty" jsonschema:"nullable"`
	RuntimeSpecHash         *string              `json:"runtime_spec_hash,omitempty" jsonschema:"nullable"`
	ManifestRuntimeMismatch bool                 `json:"manifest_runtime_mismatch"`
	Blueprint               *BlueprintComparison `json:"blueprint,omitempty"`
	// CodeHead is the commit checked out when this run started, when the
	// checkout had one. It is start-time evidence, not the current HEAD.
	CodeHead *string `json:"code_head,omitempty" jsonschema:"nullable"`
	// CodeChangedSinceStart is filled by `status` for a running service whose
	// start snapshot is available. Null means unknown: the run predates code
	// tracking, the snapshot is gone, or the sources could not be read. Null is
	// never "unchanged".
	CodeChangedSinceStart *bool `json:"code_changed_since_start" jsonschema:"nullable"`
	// CodeChangedFiles is the exact number of files that differ from the start
	// snapshot, when both snapshots kept per-file evidence. Null means unknown,
	// including when a very large source set was fingerprinted by digest only.
	CodeChangedFiles *int    `json:"code_changed_files,omitempty" jsonschema:"nullable"`
	CodeHint         *string `json:"code_hint,omitempty" jsonschema:"nullable"`
	// ExecutablePath is the resolved program this run started, when the
	// spawner recorded one. ExecutableModifiedAt is that file's modification
	// time read now, and ExecutableChangedSinceStart is true when the file is
	// newer than the run started. They answer the compiled-artifact question
	// that `sources:` cannot: a rebuilt binary run directly. Absent means
	// unknown (the run predates this fact, the path could not be resolved, or
	// the file is gone), never "unchanged".
	ExecutablePath              *string `json:"executable_path,omitempty" jsonschema:"nullable"`
	ExecutableModifiedAt        *string `json:"executable_modified_at,omitempty" jsonschema:"nullable"`
	ExecutableChangedSinceStart *bool   `json:"executable_changed_since_start,omitempty" jsonschema:"nullable"`
	// Presentation metadata the person authored in `oberth.yaml`. The runtime service
	// stores and serves it; what an icon or colour means is the client's
	// business.
	Description *string `json:"description,omitempty" jsonschema:"nullable"`
	Icon        *string `json:"icon,omitempty" jsonschema:"nullable"`
	Color       *string `json:"color,omitempty" jsonschema:"nullable"`

	// What the declaration says and what the runtime answered.
	Optional  bool     `json:"optional,omitempty"`
	DependsOn []string `json:"depends_on"`
	// StateRefs names the manifest `state:` resources referenced via
	// `${state.<name>.<field>}` in prepare, cmd, or env. Omitted when empty so
	// stateless manifests keep the exact wire shape.
	StateRefs  []string `json:"state_refs,omitempty"`
	Running    bool     `json:"running"`
	PortActual *int     `json:"port_actual" jsonschema:"nullable"`
	// PID identifies the observed process when a service is running. RunID and
	// StartedAt identify a live run option-berth owns. They are nullable because
	// a service may be declared but stopped. Keeping these beside Running gives
	// a reader enough evidence to follow a portless worker without consulting a
	// second command.
	PID       *int    `json:"pid" jsonschema:"nullable"`
	RunID     *string `json:"run_id" jsonschema:"nullable"`
	StartedAt *string `json:"started_at" jsonschema:"nullable"`
	// LogPath is where this service's output goes, from the engine's own
	// convention (`paths.ServiceLog`). It is published so a reader never
	// composes the path itself: the client used to keep a copy of the layout,
	// and two copies of a convention drift.
	LogPath *string `json:"log_path" jsonschema:"nullable"`
	// Stats is the running service's CPU and memory: from its listener row
	// when it has one, or from its run's root process when it is a worker with
	// no port. Null until a sample exists, and never kept for a stopped
	// service.
	Stats *Stats `json:"stats,omitempty" jsonschema:"nullable"`
	// LastExit is how this service's last run ended, for a service option-berth
	// started that is not running now: "api crashed with exit code 1".
	LastExit *ServiceExit `json:"last_exit,omitempty" jsonschema:"nullable"`
	// PortHolder is the local listener currently occupying this service's
	// port when that listener is not this service's own live run.
	PortHolder *PortHolder `json:"port_holder,omitempty" jsonschema:"nullable"`
	// Starting is the in-flight start attempt, present only while a
	// `groups.start` is waiting, preparing or spawning this service. It is a
	// transient diagnostic fact owned by the start call: it is never persisted,
	// never a run, and absent before the attempt and after it ends. elapsed_ms
	// is computed when this snapshot is read, not when the attempt changed.
	Starting *ServiceStarting `json:"starting,omitempty" jsonschema:"nullable"`
}

// BlueprintComparison compares a selected checkout binding to the exact run.
// It says nothing about readiness or code loaded after the run started.
type BlueprintComparison struct {
	Status        string `json:"status"`
	Revision      int64  `json:"revision,omitempty"`
	Generation    int64  `json:"generation,omitempty"`
	RunRevision   int64  `json:"run_revision,omitempty"`
	RunGeneration int64  `json:"run_generation,omitempty"`
}

const (
	BlueprintCurrent   = "current"
	BlueprintDifferent = "different"
	BlueprintUnknown   = "unknown"
)

// ClearCodeFacts removes comparisons from a previous observation. The run's
// executable path and source selection are inputs to the next comparison.
func (s *Service) ClearCodeFacts() {
	s.CodeHead = nil
	s.CodeChangedSinceStart = nil
	s.CodeChangedFiles = nil
	s.CodeHint = nil
	s.ExecutableModifiedAt = nil
	s.ExecutableChangedSinceStart = nil
}

// ServiceStarting is one in-flight start attempt as a reader sees it. The
// phase is waiting_dependency, prepare, or spawning; started_at is when the
// attempt began, elapsed_ms how long ago that was at read time, ready_timeout
// the effective budget this start uses, waiting_on the dependencies this start
// declared to wait for, and last_prepare_ms the previous prepare duration when
// one is known (advisory evidence, never a decision).
type ServiceStarting struct {
	Phase         string   `json:"phase" jsonschema:"enum=waiting_dependency,enum=prepare,enum=spawning"`
	StartedAt     string   `json:"started_at"`
	ReadyTimeout  string   `json:"ready_timeout"`
	ElapsedMS     int64    `json:"elapsed_ms"`
	WaitingOn     []string `json:"waiting_on"`
	LastPrepareMS *int64   `json:"last_prepare_ms" jsonschema:"nullable"`
}

// ExitEndedUnobserved is the terminal reason for a recorded run whose process
// disappeared while no host was watching. The end is a fact; how it ended is
// not. ExitCodeUnknown accompanies it and is not a process status.
const (
	ExitEndedUnobserved = "ended_unobserved"
	ExitCodeUnknown     = -1
)

// ServiceExit is how a run of a service ended. Reason is exited (code 0),
// crashed (any other code), port_occupied (a bind failed because another
// process owns the declared port), start_failed (the command could not be
// started), stopped (option-berth or the user asked it to stop), ready_timeout
// (a readiness wait expired), dependency_timeout (a dependency readiness wait
// expired), dependency_not_ready (a dependency could not be resolved or
// exited before becoming ready), or ended_unobserved (the run was recorded but
// its process was gone when a host next looked; code is ExitCodeUnknown and
// At may be empty when read offline).
type ServiceExit struct {
	Code   int    `json:"code"`
	Reason string `json:"reason" jsonschema:"enum=exited,enum=crashed,enum=port_occupied,enum=start_failed,enum=stopped,enum=ready_timeout,enum=dependency_timeout,enum=dependency_not_ready,enum=ended_unobserved"`
	At     string `json:"at"`
	RunID  string `json:"run_id"`
	// PortHint is the port this run was told to bind. It survives a later
	// manifest edit and is how port_occupied evidence is found again.
	PortHint int `json:"port_hint,omitempty"`
	// PortHolder is present only for port_occupied, when the declared port was
	// observed held at read time.
	PortHolder *PortHolder `json:"port_holder,omitempty" jsonschema:"nullable"`
}

// ServiceRun identifies a live option-berth-owned service. It intentionally
// carries only runtime evidence needed by status and clients; command and cwd
// remain manifest fields on Service. SpecHash fingerprints the executable
// manifest fields used by this run without carrying environment values.
type ServiceRun struct {
	ID        string `json:"id"`
	PID       int    `json:"pid"`
	StartedAt string `json:"started_at"`
	Cmd       string `json:"cmd"`
	Cwd       string `json:"cwd"`
	SpecHash  string `json:"spec_hash,omitempty"`
	// Executable is the resolved program path the spawner recorded. It is
	// runtime evidence, not a manifest field; status compares its current
	// mtime with StartedAt. Hidden from the wire because the service row
	// publishes the resolved facts instead.
	Executable string `json:"-"`
}

// MachineRef is one entry of a manifest's top-level `machine:` list: a service
// on this machine that the project depends on. It is a reference, not a member
// — `up` and `down` never touch it (decision 0010) — and Listening is what
// reality says about it, so the declaration and the fact read side by side.
type MachineRef struct {
	Name      string `json:"name"`
	Port      int    `json:"port"`
	Listening bool   `json:"listening"`
	// ListeningKnown is false when the listener table this row was joined
	// against cannot cover every socket owner (the Darwin lsof fallback cannot
	// see other users' sockets). Listening is then not an observation, not a
	// negative fact; a port that *is* in the table stays known and true.
	ListeningKnown bool `json:"listening_known"`
	// Unit is the service-manager unit the referenced port resolved to, when it
	// resolved to one: the name that carries that service's other ports.
	Unit *string `json:"unit" jsonschema:"nullable"`
}

// StateBranchFact is the read-only runtime health observation of one declared
// worktree `state:` resource passed into Runtime World causal reduction.
type StateBranchFact struct {
	Name         string `json:"name"`
	Driver       string `json:"driver"`
	Mode         string `json:"mode,omitempty"`
	Compute      string `json:"compute,omitempty"`
	State        string `json:"state"` // not_created | ready | running | suspended | stopped | broken | unknown
	Port         int    `json:"port,omitempty"`
	PID          int    `json:"pid,omitempty"`
	BudgetStatus string `json:"budget_status,omitempty"` // unlimited | ok | warning | exceeded
	Detail       string `json:"detail,omitempty"`
	Hint         string `json:"hint,omitempty"`
}

// Group is one project's set of ports. Members are port numbers; a client joins
// them against the ports collection.
type Group struct {
	// Which machine this group belongs to (see Port.Host), and its name.
	Host string `json:"host"`
	Name string `json:"name"`

	// Repo is the shared project of every checkout of one repository: the
	// main checkout's group name. A group that is not a checkout is its own
	// project, so Repo equals Name.
	Repo string `json:"repo"`

	// Worktree is a linked worktree's name, the half after `@` in a
	// `<repo>@<worktree>` group. Empty for the main checkout and for a group
	// that is not a checkout at all.
	Worktree string `json:"worktree"`
	// Identity is the stable `${worktree}` token of the checkout this group
	// lives in (`wt_` plus twelve hex digits). It is the value a manifest can
	// embed in a database name or data directory, published here so a reader
	// never has to re-derive it from the root path.
	Identity string `json:"identity"`
	// Branch is the branch checked out in the group's checkout, read from its
	// HEAD. It is empty when HEAD is detached or cannot be read.
	Branch     string      `json:"branch"`
	Source     GroupSource `json:"source" jsonschema:"enum=auto,enum=file,enum=start"`
	RootDir    *string     `json:"root_dir" jsonschema:"nullable"`
	ConfigPath *string     `json:"config_path" jsonschema:"nullable"`

	// The group's observed state and its membership.
	Status   string    `json:"status"` // running | partial | stopped
	Members  []int     `json:"members"`
	Services []Service `json:"services"`
	// Machine is what the manifest declares as depending on services of this
	// machine, joined against what is listening. Always an array.
	Machine []MachineRef `json:"machine"`
	// RunningServices is how many declared services are running now. It is a
	// count, present even when no resource sample exists.
	RunningServices int `json:"running_services"`
	// Resources is the sum across this worktree's sampled running services.
	// Null when no service has a sample.
	Resources *Resources `json:"resources" jsonschema:"nullable"`
}

// Resources is a worktree-level sum. Service-level samples stay in
// Service.Stats; uptime, state and connections do not add up across services,
// so they are not repeated here.
type Resources struct {
	CPUPercent float64 `json:"cpu_percent"`
	MemoryRSS  int64   `json:"memory_rss_bytes"`
	// Services is how many running services contributed a sample.
	Services int `json:"services"`
}

// RunningServiceCount counts declared services that are running now.
func (g Group) RunningServiceCount() int {
	count := 0
	for _, svc := range g.Services {
		if svc.Running {
			count++
		}
	}
	return count
}

// ResourceTotals sums the samples of this worktree's running services. It
// returns nil when nothing was sampled, so "no measurement" does not read as a
// measured zero.
func (g Group) ResourceTotals() *Resources {
	var total Resources
	for _, svc := range g.Services {
		if !svc.Running || svc.Stats == nil {
			continue
		}
		total.CPUPercent += svc.Stats.CPUPercent
		total.MemoryRSS += svc.Stats.MemoryRSS
		total.Services++
	}
	if total.Services == 0 {
		return nil
	}
	return &total
}

// Key is the stable delta identity for the group.
func (g Group) Key() string { return PrefixKey(g.Host, g.Name) }

// SessionRecord is a Session with the aggregate counts the sessions
// collection publishes.
type SessionRecord struct {
	Session

	// Where it was seen.
	Host      string `json:"host"`
	FirstSeen string `json:"first_seen"`
	LastSeen  string `json:"last_seen"`

	// What it has done and whether it is still live.
	Runs   int  `json:"runs"`
	Ports  int  `json:"ports"`
	Groups int  `json:"groups"`
	Active bool `json:"active"`
}

// Key is the delta identity: the session id, namespaced by host.
func (s SessionRecord) Key() string { return PrefixKey(s.Host, s.ID) }
