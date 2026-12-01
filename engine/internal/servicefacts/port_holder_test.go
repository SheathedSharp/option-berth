package servicefacts

import (
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func strPtr(s string) *string { return &s }

func TestFindPortHolderClassifiesTheFailedPort(t *testing.T) {
	const group, other = "shop@wt", "shop@other"
	cases := []struct {
		name      string
		port      state.Port
		kind      state.PortHolderKind
		group     string
		service   string
		runID     string
	}{
		{
			name: "another worktree's managed run",
			port: state.Port{Host: "localhost", Port: 3000, PID: 7, Command: "node",
				Group: strPtr(other), Run: &state.Run{ID: "run-9", Group: other, Name: "api"}},
			kind: state.PortHolderRun, group: other, service: "api", runID: "run-9",
		},
		{
			name: "previous generation of the same service",
			port: state.Port{Host: "localhost", Port: 3000, PID: 7, Command: "node",
				Group: strPtr(group), Run: &state.Run{ID: "run-0", Group: group, Name: "api"}},
			kind: state.PortHolderPrevious, group: group, service: "api", runID: "run-0",
		},
		{
			name: "worktree listener without a managed run",
			port: state.Port{Host: "localhost", Port: 3000, PID: 7, Command: "node",
				Group: strPtr(other)},
			kind: state.PortHolderListener, group: other,
		},
		{
			name: "no worktree attribution",
			port: state.Port{Host: "localhost", Port: 3000, PID: 7, Command: "node"},
			kind: state.PortHolderUnknown,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			holder := FindPortHolder([]state.Port{tt.port}, PortHolderQuery{
				Port: 3000, Group: group, Service: "api", RunID: "run-0",
			})
			if holder == nil {
				t.Fatal("no holder")
			}
			if holder.Kind != tt.kind || holder.Group != tt.group || holder.Name != tt.service || holder.RunID != tt.runID {
				t.Fatalf("holder = %+v, want kind=%s group=%q name=%q run=%q",
					holder, tt.kind, tt.group, tt.service, tt.runID)
			}
			if holder.Port != 3000 || holder.PID != 7 {
				t.Fatalf("holder port/pid = %d/%d", holder.Port, holder.PID)
			}
		})
	}
}

func TestFindPortHolderPrefersTheSameWorktree(t *testing.T) {
	const group, other = "shop@wt", "shop@other"
	ports := []state.Port{
		{Host: "localhost", Port: 3000, PID: 1, Command: "first", Group: strPtr(other)},
		{Host: "localhost", Port: 3000, PID: 2, Command: "second", Group: strPtr(group)},
	}
	holder := FindPortHolder(ports, PortHolderQuery{Port: 3000, Group: group, Service: "api"})
	if holder == nil || holder.PID != 2 {
		t.Fatalf("holder = %+v, want the same-worktree listener", holder)
	}
	// No same-group row: the first listener in input order still answers.
	holder = FindPortHolder(ports[:1], PortHolderQuery{Port: 3000, Group: group, Service: "api"})
	if holder == nil || holder.PID != 1 {
		t.Fatalf("holder = %+v, want the input-order fallback", holder)
	}
}

func TestResolveAttachesTheHolderWithoutMutatingTheSnapshot(t *testing.T) {
	key := Key{Group: "shop", Service: "api"}
	facts := Capture(nil, []ExitRecord{{
		Key: key,
		Exit: state.ServiceExit{Code: 1, Reason: "port_occupied", RunID: "run-1",
			PortHint: 3000},
	}})
	listeners := []state.Port{{
		Host: "localhost", Port: 3000, PID: 7, Command: "node",
		Group: strPtr("shop@other"),
	}}
	result := NewResolver(facts, listeners).Resolve(Declaration{
		Key: key, Port: 4000, // the manifest changed after the failure
	})
	if result.PortHolder == nil || result.PortHolder.Port != 3000 {
		t.Fatalf("holder = %+v, want the exit's own port hint", result.PortHolder)
	}
	if facts[key].LastExit.PortHolder != nil {
		t.Fatal("Resolve mutated the captured exit")
	}
}

// A service that is not running for any other reason still publishes the
// process holding its declared port. Reporting "crashed" or "ended" while the
// port answers is what makes a reader start a duplicate process.
func TestResolveReportsTheHolderForEveryNonRunningState(t *testing.T) {
	key := Key{Group: "shop", Service: "api"}
	// Not attributed to this worktree: an eligible listener would make the
	// service running, so the states below are the ones a port the scan could
	// not place leaves behind.
	listeners := []state.Port{{
		Host: "localhost", Port: 3000, PID: 7, Command: "java -jar app.jar",
	}}
	cases := []struct {
		name  string
		exits []ExitRecord
	}{
		{name: "no exit record at all"},
		{name: "crashed", exits: []ExitRecord{{Key: key, Exit: state.ServiceExit{Reason: "crashed", Code: 1, RunID: "run-1"}}}},
		{name: "stopped", exits: []ExitRecord{{Key: key, Exit: state.ServiceExit{Reason: "stopped", RunID: "run-2"}}}},
		{name: "ended unobserved", exits: []ExitRecord{{Key: key, Exit: state.ServiceExit{
			Reason: state.ExitEndedUnobserved, Code: state.ExitCodeUnknown, RunID: "run-3",
		}}}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			result := NewResolver(Capture(nil, tt.exits), listeners).Resolve(Declaration{Key: key, Port: 3000})
			if result.Running {
				t.Fatalf("result = %+v, want a service that is not running", result)
			}
			if result.PortHolder == nil || result.PortHolder.Port != 3000 ||
				result.PortHolder.PID != 7 || result.PortHolder.Kind != state.PortHolderUnknown {
				t.Fatalf("holder = %+v, want the listener observed on the declared port", result.PortHolder)
			}
		})
	}
}

// A declared service without a fixed port has nothing to check: port: auto is
// assigned by the run, so absence from the listener table is not evidence
// about a port this service named.
func TestResolveSkipsHoldersForPortlessDeclarations(t *testing.T) {
	key := Key{Group: "shop", Service: "worker"}
	listeners := []state.Port{{Port: 3000, PID: 7}}
	if got := NewResolver(Capture(nil, nil), listeners).Resolve(Declaration{Key: key}); got.PortHolder != nil {
		t.Fatalf("holder = %+v, want none for a portless declaration", got.PortHolder)
	}
}

// A running service whose eligible listener carries no registry run is running
// because something answers, not because option-berth owns it. The holder keeps
// that difference on one row.
func TestResolveNamesTheHolderOfAnUnownedRunningListener(t *testing.T) {
	key := Key{Group: "shop", Service: "api"}
	group := "shop"
	listeners := []state.Port{{Host: "localhost", Port: 3000, PID: 7, Command: "node", Group: &group}}
	result := NewResolver(Capture(nil, nil), listeners).Resolve(Declaration{Key: key, Port: 3000})
	if !result.Running || result.Listener == nil || result.Run != nil {
		t.Fatalf("result = %+v, want a running row with no registry identity", result)
	}
	if result.PortHolder == nil || result.PortHolder.Kind != state.PortHolderListener || result.PortHolder.PID != 7 {
		t.Fatalf("holder = %+v, want the unowned listener named", result.PortHolder)
	}
}

// The service's own run is the one case with no holder: allocating one here
// would make every healthy service carry a warning on every scan.
func TestResolveLeavesTheServicesOwnRunWithoutAHolder(t *testing.T) {
	key := Key{Group: "shop", Service: "api"}
	facts := Capture([]RunRecord{{Key: key, Run: state.ServiceRun{ID: "run-1", PID: 42}}}, nil)
	listeners := []state.Port{{Host: "localhost", Port: 3000,
		Run: &state.Run{ID: "run-1", Group: "shop", Name: "api"}}}
	if got := NewResolver(facts, listeners).Resolve(Declaration{Key: key, Port: 3000}); got.PortHolder != nil {
		t.Fatalf("holder = %+v, want none for the service's own run", got.PortHolder)
	}
}
