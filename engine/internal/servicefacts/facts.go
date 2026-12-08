// Package servicefacts reduces declared services and observed runtime facts.
// It performs no I/O and owns no persistent state: each caller supplies one
// registry snapshot and one listener batch for a single publication.
package servicefacts

import (
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

// Key scopes a service name to its resolved worktree group.
type Key struct {
	Group   string
	Service string
}

// RunRecord is a projection of an existing registry entry, not a second run
// registry. Stopping records still reserve their identity and suppress old exits.
type RunRecord struct {
	Key      Key
	Run      state.ServiceRun
	PortHint int
	Stopping bool
	// StartedAt retains source precision for overlapping runs without changing
	// the published Run.StartedAt string. Zero falls back to parsing that string.
	StartedAt time.Time
}

type ExitRecord struct {
	Key  Key
	Exit state.ServiceExit
}

// Evidence belongs to one service in one capture. A stopping Run is not live,
// but its listener may remain observable until the process actually exits.
type Evidence struct {
	Run       *state.ServiceRun
	PortHint  int
	Stopping  bool
	LastExit  *state.ServiceExit
	startedAt time.Time
}

// Snapshot is an ephemeral, detached view of registry facts. Treat it as
// read-only after Capture; it is never written back to the registry.
type Snapshot map[Key]Evidence

// Provider captures all service facts once, rather than querying the registry
// separately for each service and each kind of evidence.
type Provider interface {
	ServiceFacts() Snapshot
}

// Capture detaches facts from their inputs. Exits must be newest first, as in
// both the runtime service history and the direct reader's store query. Overlapping live
// runs select the newest non-stopping run, with stable identity tie-breakers;
// a port hint always belongs to that same selected run.
func Capture(runs []RunRecord, exits []ExitRecord) Snapshot {
	collector := NewCollector(len(runs) + len(exits))
	for _, record := range runs {
		collector.AddRun(record)
	}
	for _, record := range exits {
		collector.AddExit(record)
	}
	return collector.Snapshot()
}

// Collector builds one detached snapshot without materializing projection
// arrays. Callers hold their source lock while adding records; no source
// pointers escape. The zero value is usable, but not safe for concurrent writes.
type Collector struct {
	facts Snapshot
}

func NewCollector(capacity int) Collector {
	return Collector{facts: make(Snapshot, capacity)}
}

func (c *Collector) AddRun(record RunRecord) {
	if record.Key.Group == "" || record.Key.Service == "" {
		return
	}
	if record.StartedAt.IsZero() {
		record.StartedAt, _ = time.Parse(time.RFC3339Nano, record.Run.StartedAt)
	}
	if previous := c.facts[record.Key]; previous.Run != nil && !preferRun(record, previous) {
		return
	}
	if c.facts == nil {
		c.facts = make(Snapshot)
	}
	run := record.Run
	c.facts[record.Key] = Evidence{Run: &run, PortHint: record.PortHint, Stopping: record.Stopping, startedAt: record.StartedAt}
}

// AddExit consumes newest-first history. Any registered run, including one
// being stopped, takes precedence even if it is added after the exit.
func (c *Collector) AddExit(record ExitRecord) {
	if record.Key.Group == "" || record.Key.Service == "" {
		return
	}
	if _, exists := c.facts[record.Key]; exists {
		return
	}
	if c.facts == nil {
		c.facts = make(Snapshot)
	}
	exit := record.Exit
	c.facts[record.Key] = Evidence{LastExit: &exit}
}

// Snapshot transfers the collected map. Reusing the collector starts a new
// map rather than mutating any previously published snapshot.
func (c *Collector) Snapshot() Snapshot {
	out := c.facts
	c.facts = nil
	return out
}

func preferRun(candidate RunRecord, previous Evidence) bool {
	if candidate.Stopping != previous.Stopping {
		return !candidate.Stopping
	}
	if !candidate.StartedAt.Equal(previous.startedAt) {
		return candidate.StartedAt.After(previous.startedAt)
	}
	if candidate.Run.ID != previous.Run.ID {
		return candidate.Run.ID > previous.Run.ID
	}
	return candidate.Run.PID > previous.Run.PID
}

type Declaration struct {
	Key      Key
	Port     int
	PortAuto bool
}

// Result references read-only evidence from the supplied batch. Running means
// a live registered run OR an eligible observed listener, not proof of process
// ownership. Only Run carries registry-owned identity.
type Result struct {
	Running  bool
	Run      *state.ServiceRun
	Listener *state.Port
	LastExit *state.ServiceExit
	// PortHolder is the process observed on the service's own declared port
	// when its own run does not hold it: a port_occupied exit, a service that
	// is not running while the port still answers, or a listener this run does
	// not own. It is separate from LastExit so the captured registry fact stays
	// untouched; the reduction adds this read-time observation on top. Nil
	// means no holder was observed, never that the port is free.
	PortHolder *state.PortHolder
}

type portKey struct {
	group string
	port  int
}

// Summarize starts with declared services and their run evidence, then routes
// listeners to candidate services through scoped indexes. It never discovers
// services or infers run ownership from a port number. The first eligible
// listener in input order wins, preserving the public join's tie-breaker.
func Summarize(declarations []Declaration, facts Snapshot, listeners []state.Port) []Result {
	resolver := NewResolver(facts, listeners)
	out := make([]Result, len(declarations))
	for i, declaration := range declarations {
		out[i] = resolver.Resolve(declaration)
	}
	return out
}

// Resolver is a read-only index for one listener batch. Index memory scales
// with observations, not declarations: thousands of portless workers need no
// listener index at all. Next links use one-based offsets; zero ends a chain.
type Resolver struct {
	facts                       Snapshot
	listeners                   []state.Port
	byPort                      map[portKey]int
	byName                      map[Key]int
	byRun                       map[Key]int
	nextPort, nextName, nextRun []int
}

func NewResolver(facts Snapshot, listeners []state.Port) Resolver {
	r := Resolver{facts: facts, listeners: listeners}
	if len(listeners) == 0 {
		return r
	}
	r.byPort = make(map[portKey]int, len(listeners))
	r.nextPort = make([]int, len(listeners))
	for i := len(listeners) - 1; i >= 0; i-- {
		listener := &listeners[i]
		if listener.Group == nil || *listener.Group == "" {
			continue
		}
		group := *listener.Group
		port := portKey{group, listener.Port}
		r.nextPort[i], r.byPort[port] = r.byPort[port], i+1
		if listener.DisplayName != "" {
			if r.byName == nil {
				r.byName = make(map[Key]int, len(listeners))
				r.nextName = make([]int, len(listeners))
			}
			name := Key{group, listener.DisplayName}
			r.nextName[i], r.byName[name] = r.byName[name], i+1
		}
		if listener.Run != nil && listener.Run.Name != "" {
			if r.byRun == nil {
				r.byRun = make(map[Key]int, len(listeners))
				r.nextRun = make([]int, len(listeners))
			}
			name := Key{group, listener.Run.Name}
			r.nextRun[i], r.byRun[name] = r.byRun[name], i+1
		}
	}
	return r
}

// Resolve computes one declared service without allocating a request/result
// slice. It never mutates the snapshot, observations, or reusable index.
func (r Resolver) Resolve(declaration Declaration) Result {
	evidence := r.facts[declaration.Key]
	out := Result{}
	if evidence.Run != nil && !evidence.Stopping {
		out.Run, out.Running = evidence.Run, true
	} else if evidence.Run == nil {
		out.LastExit = evidence.LastExit
	}
	best := len(r.listeners) + 1
	consider := func(at int, next []int) {
		for at != 0 && at < best {
			if eligible(declaration.Key, evidence, &r.listeners[at-1]) {
				best = at
				return
			}
			at = next[at-1]
		}
	}
	if declaration.Port != 0 {
		consider(r.byPort[portKey{declaration.Key.Group, declaration.Port}], r.nextPort)
	}
	if declaration.PortAuto && evidence.PortHint != 0 {
		consider(r.byPort[portKey{declaration.Key.Group, evidence.PortHint}], r.nextPort)
	}
	consider(r.byName[declaration.Key], r.nextName)
	consider(r.byRun[declaration.Key], r.nextRun)
	if best <= len(r.listeners) {
		out.Listener, out.Running, out.LastExit = &r.listeners[best-1], true, nil
	}
	// A bind failure names the one port the service tried to hold. Publish the
	// process observed there as evidence, but never guess beyond that port.
	// The exit's own port hint survives a later manifest edit; the declaration
	// is only the fallback for a record that predates it.
	//
	// Every other state needs the same answer: a service reported as stopped,
	// exited or ended-unobserved while its declared port still answers is how a
	// reader concludes nothing is running and starts a duplicate. The holder is
	// a positive observation scoped to this service's own port.
	switch {
	case !out.Running && out.LastExit != nil && out.LastExit.Reason == "port_occupied":
		port := out.LastExit.PortHint
		if port == 0 {
			port = declaration.Port
		}
		if port == 0 && declaration.PortAuto {
			port = evidence.PortHint
		}
		out.PortHolder = FindPortHolder(r.listeners, PortHolderQuery{
			Port:    port,
			Group:   declaration.Key.Group,
			Service: declaration.Key.Service,
			RunID:   out.LastExit.RunID,
		})
	case !out.Running && declaration.Port > 0:
		runID := ""
		if out.LastExit != nil {
			runID = out.LastExit.RunID
		}
		out.PortHolder = FindPortHolder(r.listeners, PortHolderQuery{
			Port:    declaration.Port,
			Group:   declaration.Key.Group,
			Service: declaration.Key.Service,
			RunID:   runID,
		})
	case out.Running && out.Listener != nil && !listenerOwnedBy(out.Run, out.Listener, declaration.Key.Group):
		// Running because a listener answers, but not one this run owns: the
		// row is running and the process behind it is named, so "running" is
		// never read as "option-berth started it".
		out.PortHolder = buildPortHolder(out.Listener, PortHolderQuery{
			Port:    out.Listener.Port,
			Group:   declaration.Key.Group,
			Service: declaration.Key.Service,
		})
	}
	return out
}

// listenerOwnedBy reports whether the listener belongs to this service's managed
// run. Docker host ports are held outside the compose CLI process tree, so a
// same-worktree TypeDocker listener with no stamped run still counts as owned
// when a live registry run exists. Unmanaged containers and foreign generations
// stay unowned.
func listenerOwnedBy(run *state.ServiceRun, listener *state.Port, group string) bool {
	if run == nil {
		return false
	}
	if listener.Run != nil {
		return listener.Run.ID == run.ID
	}
	if listener.Type == state.TypeDocker && listenerGroup(listener) == group {
		return true
	}
	return false
}

// PortHolderQuery scopes a holder lookup to one failed service and the port its
// run was told to bind. RunID identifies the failed run so a surviving child of
// the same run is not mistaken for a separate generation.
type PortHolderQuery struct {
	Port    int
	Group   string
	Service string
	RunID   string
}

// FindPortHolder finds the local listener holding the failed service's port and
// classifies it by the ownership facts already on the row. It looks at one port
// only; this is not a machine-wide scan. Same-worktree listeners win over other
// worktrees, and input order breaks a remaining tie.
//
// A nil result means no holder was observed at read time, never that the port
// is free. The three provenance kinds are about what option-berth knows, not
// about which manifest declares the listener: a run it started (oberth_run), a
// previous generation of the same service (previous_run), a listener attributed
// to a worktree without a managed run (worktree_listener), or neither (unknown).
func FindPortHolder(ports []state.Port, q PortHolderQuery) *state.PortHolder {
	if q.Port <= 0 {
		return nil
	}
	var fallback *state.Port
	for i := range ports {
		p := &ports[i]
		if p.Port != q.Port || !state.IsLocalhost(p.Host) {
			continue
		}
		if listenerGroup(p) == q.Group {
			return buildPortHolder(p, q)
		}
		if fallback == nil {
			fallback = p
		}
	}
	if fallback != nil {
		return buildPortHolder(fallback, q)
	}
	return nil
}

func buildPortHolder(p *state.Port, q PortHolderQuery) *state.PortHolder {
	holder := &state.PortHolder{
		Port:        p.Port,
		BindAddress: p.BindAddress,
		PID:         p.PID,
		Command:     p.Command,
		Cwd:         p.Cwd,
	}
	if holder.Command == "" {
		holder.Command = p.DisplayName
	}
	group := listenerGroup(p)
	switch {
	case p.Run != nil:
		holder.Group, holder.Name, holder.RunID = p.Run.Group, p.Run.Name, p.Run.ID
		if holder.Group == "" {
			holder.Group = group
		}
		if holder.Group == q.Group && holder.Name == q.Service {
			// The same service's earlier generation, or a surviving child of
			// the failed run itself; RunID says which.
			holder.Kind = state.PortHolderPrevious
		} else {
			holder.Kind = state.PortHolderRun
		}
	case group != "":
		holder.Kind = state.PortHolderListener
		holder.Group = group
	default:
		holder.Kind = state.PortHolderUnknown
	}
	return holder
}

// listenerGroup is the worktree a listener is attributed to. A managed run's
// own group wins; the listener's inferred group is the legacy fallback for
// `oberth run --tag`.
func listenerGroup(p *state.Port) string {
	if p.Run != nil && p.Run.Group != "" {
		return p.Run.Group
	}
	if p.Group != nil {
		return *p.Group
	}
	return ""
}

func eligible(key Key, evidence Evidence, listener *state.Port) bool {
	owner := listener.Run
	if owner == nil {
		return true // observed listener, without claiming a managed run
	}
	if (owner.Group != "" && owner.Group != key.Group) || (owner.Name != "" && owner.Name != key.Service) {
		return false
	}
	if owner.ID != "" {
		if evidence.Run != nil && evidence.Run.ID != "" && owner.ID != evidence.Run.ID {
			return false // a listener from a different generation is not this run
		}
		if evidence.LastExit != nil && owner.ID == evidence.LastExit.RunID {
			return false // stale listener evidence cannot resurrect a finished run
		}
	}
	return true
}
