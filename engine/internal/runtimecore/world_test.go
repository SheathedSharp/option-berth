package runtimecore

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func testGroup(services ...state.Service) state.Group {
	return state.Group{
		Name:     "shop",
		Identity: "wt_0123456789ab",
		Branch:   "main",
		Services: services,
	}
}

func strPointer(value string) *string { return &value }
func intPointer(value int) *int       { return &value }
func boolPointer(value bool) *bool    { return &value }

func TestReduceWorldCollapsesADependencyCascadeIntoOneRootCause(t *testing.T) {
	port := 3000
	group := testGroup(
		state.Service{
			Name: "auth", Port: intPointer(port), PortAuto: false,
			LastExit: &state.ServiceExit{
				Code: 1, Reason: "port_occupied", RunID: "auth-1", PortHint: port,
				PortHolder: &state.PortHolder{
					Port: port, PID: 4242, Command: "node server.js",
					Kind: state.PortHolderUnknown,
				},
			},
		},
		state.Service{
			Name: "api", DependsOn: []string{"auth"},
			LastExit: &state.ServiceExit{Code: 1, Reason: "dependency_not_ready", RunID: "api-1"},
		},
		state.Service{
			Name: "gateway", DependsOn: []string{"api"},
			LastExit: &state.ServiceExit{Code: 1, Reason: "dependency_not_ready", RunID: "gateway-1"},
		},
	)
	world := ReduceWorld(WorldInput{
		Seq: 7, ObservedAt: "2026-07-01T12:00:00Z", Group: group,
		Observation: &state.Observation{State: state.ObservationObservable},
	})

	if world.Health != WorldBroken {
		t.Fatalf("health = %q, want broken", world.Health)
	}
	if len(world.Diagnosis.RootCauses) != 1 {
		t.Fatalf("root causes = %+v, want exactly the port conflict", world.Diagnosis.RootCauses)
	}
	root := world.Diagnosis.RootCauses[0]
	if root.Service != "auth" || root.Kind != DriftPortOccupied || root.Severity != SeverityCritical {
		t.Fatalf("root cause = %+v, want auth/port_occupied/critical", root)
	}
	if len(root.Impacted) != 2 || root.Impacted[0] != "api" || root.Impacted[1] != "gateway" {
		t.Fatalf("impacted = %v, want [api gateway]", root.Impacted)
	}
	for _, service := range world.Services {
		switch service.Name {
		case "api", "gateway":
			if service.State != ServiceBlockedByDep {
				t.Errorf("%s state = %q, want blocked_by_dep", service.Name, service.State)
			}
			if len(service.BlockedBy) != 1 || service.BlockedBy[0] != "auth" {
				t.Errorf("%s blocked_by = %v, want [auth]", service.Name, service.BlockedBy)
			}
		}
	}
	if len(world.Diagnosis.NextActions) == 0 {
		t.Fatal("no next action for a broken world")
	}
	first := world.Diagnosis.NextActions[0]
	if first.Safety != SafetyHumanDecision || first.Command != "oberth kill 3000 && oberth up --only auth --wait" {
		t.Fatalf("first action = %+v, want an executable human decision on the foreign holder", first)
	}
}

// Several declared services can be down while their ports still answer, each
// held by a different foreign listener. Every one of them is its own root
// cause: collapsing them into one would send the reader to fix one port and
// leave the rest silently unreported.
func TestReduceWorldReportsEveryHeldPortAsItsOwnRootCause(t *testing.T) {
	stopped, ended, idle := 8088, 8089, 8090
	group := testGroup(
		state.Service{
			Name: "billing", Port: intPointer(stopped),
			LastExit: &state.ServiceExit{Code: 0, Reason: "stopped", RunID: "billing-1"},
		},
		state.Service{
			Name: "ledger", Port: intPointer(ended),
			LastExit: &state.ServiceExit{Code: state.ExitCodeUnknown, Reason: state.ExitEndedUnobserved, RunID: "ledger-1"},
		},
		state.Service{Name: "reports", Port: intPointer(idle)},
	)
	ports := []state.Port{
		// A listener the scan could not attribute to any worktree: the shape
		// that left these services reading as merely stopped.
		{Port: stopped, PID: 5101, Command: "java -jar billing.jar"},
		{Port: ended, PID: 5102, Command: "java -jar ledger.jar"},
		{Port: idle, PID: 5103, Command: "java -jar reports.jar"},
	}
	world := ReduceWorld(WorldInput{
		Group: group, Ports: ports,
		Observation: &state.Observation{State: state.ObservationObservable},
	})

	if len(world.Diagnosis.RootCauses) != 3 {
		t.Fatalf("root causes = %+v, want one per held port", world.Diagnosis.RootCauses)
	}
	want := map[string]struct {
		port    int
		command string
	}{
		"billing": {stopped, "oberth kill 8088 && oberth up --only billing --wait"},
		"ledger":  {ended, "oberth kill 8089 && oberth up --only ledger --wait"},
		"reports": {idle, "oberth kill 8090 && oberth up --only reports --wait"},
	}
	seen := map[string]bool{}
	for _, service := range world.Services {
		expected, ok := want[service.Name]
		if !ok {
			continue
		}
		seen[service.Name] = true
		if service.State != ServicePortConflict {
			t.Errorf("%s state = %q, want port_conflict", service.Name, service.State)
		}
		if service.PortHolder == nil || service.PortHolder.Port != expected.port {
			t.Errorf("%s holder = %+v, want the process on %d", service.Name, service.PortHolder, expected.port)
		}
	}
	if len(seen) != len(want) {
		t.Fatalf("services reported = %v, want all three", seen)
	}
	for _, root := range world.Diagnosis.RootCauses {
		expected, ok := want[root.Service]
		if !ok {
			t.Fatalf("unexpected root cause %+v", root)
		}
		if root.Kind != DriftUnownedListener || root.Severity != SeverityHigh {
			t.Errorf("%s root cause = %+v, want a high unowned_listener", root.Service, root)
		}
		if root.Command != expected.command {
			t.Errorf("%s command = %q, want %q", root.Service, root.Command, expected.command)
		}
	}
	for _, action := range world.Diagnosis.NextActions {
		if action.Safety != SafetyHumanDecision {
			continue
		}
		if expected, ok := want[action.Service]; ok && action.Command != expected.command {
			t.Errorf("%s action = %q, want %q", action.Service, action.Command, expected.command)
		}
	}
}

// A holder that is an earlier generation of the same service is ours to stop,
// so that conflict keeps the restart path instead of asking a person to kill a
// pid option-berth started.
func TestReduceWorldRestartsAPreviousGenerationHoldingThePort(t *testing.T) {
	port := 3000
	group := testGroup(state.Service{
		Name: "api", Port: intPointer(port),
		LastExit: &state.ServiceExit{Code: 0, Reason: "stopped", RunID: "api-2"},
	})
	world := ReduceWorld(WorldInput{
		Group: group,
		Ports: []state.Port{{Port: port, PID: 77,
			Run: &state.Run{ID: "api-1", Group: "shop", Name: "api"}}},
		Observation: &state.Observation{State: state.ObservationObservable},
	})
	if len(world.Diagnosis.RootCauses) != 1 {
		t.Fatalf("root causes = %+v, want the held port", world.Diagnosis.RootCauses)
	}
	root := world.Diagnosis.RootCauses[0]
	if root.Command != "oberth restart --only api" {
		t.Fatalf("command = %q, want the local restart", root.Command)
	}
	if len(world.Diagnosis.NextActions) == 0 || world.Diagnosis.NextActions[0].Safety != SafetyLocalRestart {
		t.Fatalf("next actions = %+v, want a local restart", world.Diagnosis.NextActions)
	}
}

func TestReduceWorldReportsStaleCodeBinaryAndManifestAsDrifts(t *testing.T) {
	group := testGroup(state.Service{
		Name: "api", Running: true, RunID: strPointer("run-1"), PID: intPointer(999),
		CodeChangedSinceStart:       boolPointer(true),
		ExecutableChangedSinceStart: boolPointer(true),
		ManifestRuntimeMismatch:     true,
	})
	world := ReduceWorld(WorldInput{
		Group: group, Observation: &state.Observation{State: state.ObservationObservable},
	})

	if world.Health != WorldDrifted {
		t.Fatalf("health = %q, want drifted", world.Health)
	}
	if world.Services[0].State != ServiceReady {
		t.Fatalf("state = %q, want ready", world.Services[0].State)
	}
	if len(world.Diagnosis.Drifts) != 3 {
		t.Fatalf("drifts = %+v, want code, binary and manifest", world.Diagnosis.Drifts)
	}
	var restarts int
	for _, action := range world.Diagnosis.NextActions {
		if action.Command == "oberth restart --only api" {
			restarts++
		}
	}
	if restarts != 1 {
		t.Fatalf("restart actions = %d, want one deduplicated action: %+v", restarts, world.Diagnosis.NextActions)
	}
	if world.Diagnosis.Healthy {
		t.Fatal("a drifted world must not report the diagnosis as healthy")
	}
}

func TestReduceWorldTreatsAPortlessWorkerAsHealthy(t *testing.T) {
	group := testGroup(state.Service{
		Name: "worker", Running: true, RunID: strPointer("run-1"), PID: intPointer(4242),
	})
	world := ReduceWorld(WorldInput{
		Group: group, Observation: &state.Observation{State: state.ObservationObservable},
	})

	if world.Health != WorldHealthy {
		t.Fatalf("health = %q, want healthy", world.Health)
	}
	if !world.Diagnosis.Healthy {
		t.Fatalf("diagnosis = %+v, want healthy", world.Diagnosis)
	}
	if len(world.Diagnosis.RootCauses) != 0 || len(world.Diagnosis.Drifts) != 0 {
		t.Fatalf("diagnosis = %+v, want no faults", world.Diagnosis)
	}
}

func TestReduceWorldBlindObservationNeverClaimsHealthy(t *testing.T) {
	group := testGroup(state.Service{
		Name: "api", Port: intPointer(3000),
	})
	world := ReduceWorld(WorldInput{
		Group:       group,
		Observation: &state.Observation{State: state.ObservationBlind},
	})

	if world.Coverage != CoverageBlind {
		t.Fatalf("coverage = %q, want blind", world.Coverage)
	}
	if world.Health != WorldBlind {
		t.Fatalf("health = %q, want blind", world.Health)
	}
	if world.Services[0].State != ServiceUnobserved {
		t.Fatalf("state = %q, want unobserved rather than stopped", world.Services[0].State)
	}
	if world.Diagnosis.Healthy {
		t.Fatal("blind observation must not report a healthy diagnosis")
	}
}

func TestLoopTrackerDetectsCrashLoopAndRestartThrash(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	crash := NewLoopTracker()
	for i, runID := range []string{"run-1", "run-2", "run-3"} {
		crash.RecordExit("wt", "api", runID, "crashed", now.Add(-time.Duration(3-i)*time.Minute))
	}
	// A repeated notification for a run already seen is not another crash.
	crash.RecordExit("wt", "api", "run-3", "crashed", now.Add(-time.Minute))
	signals := crash.Signals("wt", now)
	if len(signals) != 1 || signals[0].Kind != LoopCrashLoop || signals[0].Count != 3 {
		t.Fatalf("crash signals = %+v, want one crash_loop of 3", signals)
	}

	thrash := NewLoopTracker()
	for i, runID := range []string{"run-1", "run-2", "run-3"} {
		thrash.RecordStart("wt", "api", runID, "spec-a", "head-a", now.Add(-time.Duration(3-i)*time.Minute))
	}
	signals = thrash.Signals("wt", now)
	if len(signals) != 1 || signals[0].Kind != LoopRestartThrash || signals[0].Count != 3 {
		t.Fatalf("thrash signals = %+v, want one restart_thrash of 3", signals)
	}

	changed := NewLoopTracker()
	changed.RecordStart("wt", "api", "run-1", "spec-a", "head-a", now.Add(-3*time.Minute))
	changed.RecordStart("wt", "api", "run-2", "spec-a", "head-a", now.Add(-2*time.Minute))
	changed.RecordStart("wt", "api", "run-3", "spec-b", "head-b", now.Add(-time.Minute))
	if signals := changed.Signals("wt", now); len(signals) != 0 {
		t.Fatalf("signals = %+v, want none after the spec and code changed", signals)
	}
}

func TestReduceWorldSuppressesRestartThrashOnceServiceIsReady(t *testing.T) {
	port, pid := 3000, 4242
	readyGroup := testGroup(state.Service{
		Name: "api", Running: true, RunID: strPointer("run-3"), PID: &pid,
		Port: &port, PortActual: &port,
		Health:       strPointer("/health"),
		HealthStatus: &state.Health{Status: state.HealthOK, Code: 200},
	})
	ports := []state.Port{{
		Host: "localhost", Port: port, PID: pid,
		Run: &state.Run{ID: "run-3", Group: "shop", Name: "api"},
	}}
	thrash := []LoopSignal{{
		Kind: LoopRestartThrash, Service: "api", Count: 3, WindowSec: 300,
		Summary: "3 starts of the same spec and code in 5m", Recommendation: "oberth logs api --once",
	}}

	readyWorld := ReduceWorld(WorldInput{
		Group:       readyGroup,
		Ports:       ports,
		Observation: &state.Observation{State: state.ObservationObservable},
		Loops:       thrash,
	})
	if len(readyWorld.Diagnosis.Loops) != 0 {
		t.Fatalf("ready service kept restart_thrash loop: %+v", readyWorld.Diagnosis.Loops)
	}
	if !readyWorld.Diagnosis.Healthy || readyWorld.Health != WorldHealthy {
		t.Fatalf("ready service health=(%q, healthy=%v), want healthy/true", readyWorld.Health, readyWorld.Diagnosis.Healthy)
	}
	// Revision must match a world with no stale restart_thrash so expiring the
	// 5-minute window later does not cause spurious revision churn.
	cleanWorld := ReduceWorld(WorldInput{
		Group:       readyGroup,
		Ports:       ports,
		Observation: &state.Observation{State: state.ObservationObservable},
	})
	if readyWorld.Revision != cleanWorld.Revision {
		t.Fatalf("ready revision %q != clean revision %q", readyWorld.Revision, cleanWorld.Revision)
	}

	// When the service is still not ready (e.g. starting or failing health),
	// restart_thrash remains an active signal.
	failingGroup := testGroup(state.Service{
		Name: "api", Running: true, RunID: strPointer("run-3"), PID: &pid,
		Port: &port, PortActual: &port,
		Health:       strPointer("/health"),
		HealthStatus: &state.Health{Status: state.HealthFail, Code: 503, Reason: "unhealthy"},
	})
	failingWorld := ReduceWorld(WorldInput{
		Group:       failingGroup,
		Ports:       ports,
		Observation: &state.Observation{State: state.ObservationObservable},
		Loops:       thrash,
	})
	if len(failingWorld.Diagnosis.Loops) != 1 || failingWorld.Diagnosis.Loops[0].Kind != LoopRestartThrash {
		t.Fatalf("degraded service loops = %+v, want active restart_thrash", failingWorld.Diagnosis.Loops)
	}
}

func TestReduceWorldRevisionIgnoresReadTimeButNotCode(t *testing.T) {
	head := "head-a"
	group := testGroup(state.Service{
		Name: "api", Running: true, RunID: strPointer("run-1"), CodeHead: &head,
	})
	first := ReduceWorld(WorldInput{
		Seq: 1, ObservedAt: "2026-07-01T12:00:00Z", Group: group,
		Observation: &state.Observation{State: state.ObservationObservable},
	})
	second := ReduceWorld(WorldInput{
		Seq: 9, ObservedAt: "2026-07-01T12:05:00Z", Group: group,
		Observation: &state.Observation{State: state.ObservationObservable},
	})
	if first.Revision == "" || first.Revision != second.Revision {
		t.Fatalf("revision = %q and %q, want one stable value", first.Revision, second.Revision)
	}
	head = "head-b"
	third := ReduceWorld(WorldInput{
		Seq: 9, ObservedAt: "2026-07-01T12:05:00Z", Group: group,
		Observation: &state.Observation{State: state.ObservationObservable},
	})
	if third.Revision == first.Revision {
		t.Fatal("revision did not change when the run's code head changed")
	}
}

func TestReduceWorldDependencyBlockedFrontierPromotesOberthUp(t *testing.T) {
	catalogReady := state.Service{
		Name: "svc-catalog", Running: true, RunID: strPointer("catalog-1"), PID: intPointer(100),
	}
	depExit := func(name, runID string, deps ...string) state.Service {
		return state.Service{
			Name: name, DependsOn: deps,
			LastExit: &state.ServiceExit{Code: 1, Reason: "dependency_not_ready", RunID: runID},
		}
	}
	group := testGroup(
		catalogReady,
		depExit("svc-pricing", "pricing-1", "svc-catalog"),
		depExit("svc-orders", "orders-1", "svc-pricing"),
		depExit("bff-store", "bff-1", "svc-orders"),
		depExit("web-store", "web-1", "bff-store"),
	)
	world := ReduceWorld(WorldInput{
		Group: group, Observation: &state.Observation{State: state.ObservationObservable},
	})
	if len(world.Diagnosis.RootCauses) != 1 {
		t.Fatalf("root causes = %+v, want one frontier svc-pricing", world.Diagnosis.RootCauses)
	}
	root := world.Diagnosis.RootCauses[0]
	if root.Service != "svc-pricing" || root.Kind != DriftDependencyBlocked {
		t.Fatalf("root cause = %+v, want svc-pricing dependency_blocked", root)
	}
	wantCmd := "oberth up --only svc-pricing,bff-store,svc-orders,web-store --wait"
	if root.Command != wantCmd {
		t.Fatalf("command = %q, want %q", root.Command, wantCmd)
	}
	if root.Summary != "dependencies are now ready; previously stopped with dependency_not_ready" {
		t.Fatalf("summary = %q, want deps-ready phrasing", root.Summary)
	}
	wantImpacted := []string{"bff-store", "svc-orders", "web-store"}
	if len(root.Impacted) != len(wantImpacted) {
		t.Fatalf("impacted = %v, want %v", root.Impacted, wantImpacted)
	}
	for i, name := range wantImpacted {
		if root.Impacted[i] != name {
			t.Fatalf("impacted = %v, want %v", root.Impacted, wantImpacted)
		}
	}
	var hasUp, hasRestart bool
	for _, action := range world.Diagnosis.NextActions {
		if action.Command == wantCmd {
			hasUp = true
			if action.Safety != SafetyLocalRestart {
				t.Errorf("up action safety = %q, want local_restart", action.Safety)
			}
		}
		if action.Command == "oberth restart --only svc-pricing" {
			hasRestart = true
		}
		if action.Summary == "diagnose svc-pricing: blocked by a dependency that has not become ready" {
			t.Fatalf("stale diagnose action still present: %+v", action)
		}
	}
	if !hasUp {
		t.Fatalf("next actions = %+v, want %q", world.Diagnosis.NextActions, wantCmd)
	}
	if hasRestart {
		t.Fatalf("next actions = %+v, must not suggest restart for an unstarted frontier", world.Diagnosis.NextActions)
	}
}

func TestReduceWorldDependencyBlockedWaitsOnStartingDependency(t *testing.T) {
	group := testGroup(
		state.Service{Name: "svc-catalog", Starting: &state.ServiceStarting{Phase: "spawning"}},
		state.Service{
			Name: "svc-pricing", DependsOn: []string{"svc-catalog"},
			LastExit: &state.ServiceExit{Code: 1, Reason: "dependency_not_ready", RunID: "pricing-1"},
		},
	)
	world := ReduceWorld(WorldInput{
		Group: group, Observation: &state.Observation{State: state.ObservationObservable},
	})
	if len(world.Diagnosis.RootCauses) != 1 {
		t.Fatalf("root causes = %+v, want svc-pricing", world.Diagnosis.RootCauses)
	}
	root := world.Diagnosis.RootCauses[0]
	if root.Service != "svc-pricing" || root.Command != "oberth status --json" {
		t.Fatalf("root cause = %+v, want read-only status on pricing", root)
	}
	if root.Summary != "waiting for dependency svc-catalog to become ready" {
		t.Fatalf("summary = %q, want to name svc-catalog", root.Summary)
	}
	if len(world.Diagnosis.NextActions) == 0 || world.Diagnosis.NextActions[0].Safety != SafetyReadOnly {
		t.Fatalf("next actions = %+v, want read-only status first", world.Diagnosis.NextActions)
	}
}

func TestReduceWorldDependencyBlockedWaitsOnStoppedDependency(t *testing.T) {
	group := testGroup(
		state.Service{
			Name:     "svc-catalog",
			LastExit: &state.ServiceExit{Code: 0, Reason: "stopped", RunID: "catalog-1"},
		},
		state.Service{
			Name: "svc-pricing", DependsOn: []string{"svc-catalog"},
			LastExit: &state.ServiceExit{Code: 1, Reason: "dependency_not_ready", RunID: "pricing-1"},
		},
		state.Service{
			Name: "svc-orders", DependsOn: []string{"svc-pricing"},
			LastExit: &state.ServiceExit{Code: 1, Reason: "dependency_not_ready", RunID: "orders-1"},
		},
	)
	world := ReduceWorld(WorldInput{
		Group: group, Observation: &state.Observation{State: state.ObservationObservable},
	})
	if len(world.Diagnosis.RootCauses) != 1 || world.Diagnosis.RootCauses[0].Service != "svc-pricing" {
		t.Fatalf("root causes = %+v, want single frontier svc-pricing", world.Diagnosis.RootCauses)
	}
	root := world.Diagnosis.RootCauses[0]
	if root.Command != "oberth up --only svc-pricing,svc-orders --wait" {
		t.Fatalf("command = %q, want up on pricing+orders closure", root.Command)
	}
	if root.Summary != "blocked by stopped dependency svc-catalog" {
		t.Fatalf("summary = %q, want stopped dependency named", root.Summary)
	}
	if len(root.Impacted) != 1 || root.Impacted[0] != "svc-orders" {
		t.Fatalf("impacted = %v, want [svc-orders]", root.Impacted)
	}
	if len(world.Diagnosis.NextActions) == 0 {
		t.Fatalf("next actions empty")
	}
	action := world.Diagnosis.NextActions[0]
	if strings.Contains(action.Summary, "now that") {
		t.Fatalf("next action falsely claimed dependencies are ready: %+v", action)
	}
	if !strings.Contains(action.Summary, "stopped dependency svc-catalog") {
		t.Fatalf("next action summary = %q, want stopped dependency wording", action.Summary)
	}
}

func TestReduceWorldDependencyBlockedDiamondAndCycleInvariants(t *testing.T) {
	ready := state.Service{Name: "svc-core", Running: true, RunID: strPointer("core-1"), PID: intPointer(101)}
	depExit := func(name, runID string, deps ...string) state.Service {
		return state.Service{
			Name: name, DependsOn: deps,
			LastExit: &state.ServiceExit{Code: 1, Reason: "dependency_not_ready", RunID: runID},
		}
	}
	// Diamond: web-store depends on two ready-to-start frontiers; both frontiers
	// stay root causes and both record web-store as impacted.
	diamond := ReduceWorld(WorldInput{
		Group: testGroup(
			ready,
			depExit("svc-billing", "b-1", "svc-core"),
			depExit("svc-pricing", "p-1", "svc-core"),
			depExit("web-store", "w-1", "svc-billing", "svc-pricing"),
		),
		Observation: &state.Observation{State: state.ObservationObservable},
	})
	if len(diamond.Diagnosis.RootCauses) != 2 {
		t.Fatalf("diamond root causes = %+v, want 2 frontiers", diamond.Diagnosis.RootCauses)
	}
	if got := diamond.Diagnosis.Summary; got != "2 root cause(s), 1 impacted service(s)" {
		t.Fatalf("diamond summary = %q, want web-store counted once", got)
	}
	for _, root := range diamond.Diagnosis.RootCauses {
		if len(root.Impacted) != 1 || root.Impacted[0] != "web-store" {
			t.Fatalf("diamond root %s impacted = %v, want [web-store]", root.Service, root.Impacted)
		}
	}

	// Synthetic blocked_by_dep cycle must never collapse to zero root causes.
	cycle := ReduceWorld(WorldInput{
		Group: testGroup(
			depExit("a", "a-1", "b"),
			depExit("b", "b-1", "a"),
		),
		Observation: &state.Observation{State: state.ObservationObservable},
	})
	if len(cycle.Diagnosis.RootCauses) != 2 {
		t.Fatalf("cycle root causes = %+v, want 2 (must never collapse to 0)", cycle.Diagnosis.RootCauses)
	}
	if cycle.Diagnosis.Healthy {
		t.Fatal("cycle world unexpectedly marked healthy")
	}
}

func TestReduceWorldDependencyBlockedStillCollapsesUnderFaultedAncestor(t *testing.T) {
	port := 3001
	group := testGroup(
		state.Service{
			Name: "svc-catalog", Port: intPointer(port),
			LastExit: &state.ServiceExit{
				Code: 1, Reason: "crashed", RunID: "catalog-1",
			},
		},
		state.Service{
			Name: "svc-pricing", DependsOn: []string{"svc-catalog"},
			LastExit: &state.ServiceExit{Code: 1, Reason: "dependency_not_ready", RunID: "pricing-1"},
		},
		state.Service{
			Name: "svc-orders", DependsOn: []string{"svc-pricing"},
			LastExit: &state.ServiceExit{Code: 1, Reason: "dependency_not_ready", RunID: "orders-1"},
		},
	)
	world := ReduceWorld(WorldInput{
		Group: group, Observation: &state.Observation{State: state.ObservationObservable},
	})
	if len(world.Diagnosis.RootCauses) != 1 || world.Diagnosis.RootCauses[0].Service != "svc-catalog" {
		t.Fatalf("root causes = %+v, want svc-catalog crash", world.Diagnosis.RootCauses)
	}
	root := world.Diagnosis.RootCauses[0]
	if len(root.Impacted) != 2 || root.Impacted[0] != "svc-orders" || root.Impacted[1] != "svc-pricing" {
		t.Fatalf("impacted = %v, want [svc-orders svc-pricing]", root.Impacted)
	}
}

func TestReduceWorldDistinguishesSingleCrashFromCrashLoop(t *testing.T) {
	group := testGroup(state.Service{
		Name:     "api",
		LastExit: &state.ServiceExit{Code: 1, Reason: "crashed", RunID: "run-1"},
	})
	single := ReduceWorld(WorldInput{
		Group:       group,
		Observation: &state.Observation{State: state.ObservationObservable},
	})
	if len(single.Diagnosis.RootCauses) != 1 || single.Diagnosis.RootCauses[0].Kind != DriftServiceCrashed {
		t.Fatalf("single crash root causes = %+v, want service_crashed", single.Diagnosis.RootCauses)
	}

	looped := ReduceWorld(WorldInput{
		Group:       group,
		Observation: &state.Observation{State: state.ObservationObservable},
		Loops: []LoopSignal{{
			Kind: LoopCrashLoop, Service: "api", Count: 3, WindowSec: 600,
			Summary: "3 crashes in 10m", Recommendation: "oberth logs api --once",
		}},
	})
	if len(looped.Diagnosis.RootCauses) != 1 || looped.Diagnosis.RootCauses[0].Kind != DriftRepeatedCrash {
		t.Fatalf("crash loop root causes = %+v, want repeated_crash", looped.Diagnosis.RootCauses)
	}
}

func healthHTTPEndpoint(port int) string {
	return fmt.Sprintf("http://127.0.0.1:%d/health", port)
}

func runningHealthFailing(name string, port int, deps []string) state.Service {
	health := healthHTTPEndpoint(port)
	return state.Service{
		Name: name, DependsOn: deps,
		Running: true, RunID: strPointer(name + "-1"), PID: intPointer(port + 1000),
		Port: intPointer(port), PortActual: intPointer(port),
		Health:       &health,
		HealthStatus: &state.Health{Status: state.HealthFail, Reason: "upstream"},
	}
}

func runningHealthy(name string, port int) state.Service {
	health := healthHTTPEndpoint(port)
	return state.Service{
		Name:    name,
		Running: true, RunID: strPointer(name + "-1"), PID: intPointer(port + 1000),
		Port: intPointer(port), PortActual: intPointer(port),
		Health:       &health,
		HealthStatus: &state.Health{Status: state.HealthOK, Code: 200},
	}
}

func assertNoRestartOnly(t *testing.T, diagnosis CausalDiagnosis, names ...string) {
	t.Helper()
	for _, name := range names {
		command := "oberth restart --only " + name
		for _, action := range diagnosis.NextActions {
			if action.Command == command {
				t.Fatalf("unexpected restart for %s in next actions: %+v", name, diagnosis.NextActions)
			}
		}
	}
}

func rootCauseByService(diagnosis CausalDiagnosis) map[string]RootCause {
	out := make(map[string]RootCause, len(diagnosis.RootCauses))
	for _, root := range diagnosis.RootCauses {
		out[root.Service] = root
	}
	return out
}

func TestReduceWorldCollapsesMultiHopHealthDegradedCascade(t *testing.T) {
	group := testGroup(
		state.Service{
			Name:     "svc-identity",
			LastExit: &state.ServiceExit{Code: 1, Reason: "crashed", RunID: "id-1"},
		},
		runningHealthFailing("svc-catalog", 3002, []string{"svc-identity"}),
		runningHealthFailing("bff-admin", 3003, []string{"svc-identity", "svc-catalog"}),
		runningHealthFailing("web-admin", 3004, []string{"bff-admin"}),
	)
	world := ReduceWorld(WorldInput{
		Group: group, Observation: &state.Observation{State: state.ObservationObservable},
	})

	roots := rootCauseByService(world.Diagnosis)
	if len(roots) != 1 {
		t.Fatalf("root causes = %+v, want only svc-identity", world.Diagnosis.RootCauses)
	}
	root := roots["svc-identity"]
	if root.Kind != DriftServiceCrashed {
		t.Fatalf("svc-identity root = %+v, want service_crashed", root)
	}
	if len(root.Impacted) != 3 {
		t.Fatalf("impacted = %v, want [bff-admin svc-catalog web-admin]", root.Impacted)
	}
	for _, name := range []string{"bff-admin", "svc-catalog", "web-admin"} {
		svc := serviceRuntimeByName(world.Services, name)
		if len(svc.BlockedBy) != 1 || svc.BlockedBy[0] != "svc-identity" {
			t.Errorf("%s blocked_by = %v, want [svc-identity]", name, svc.BlockedBy)
		}
	}
	assertNoRestartOnly(t, world.Diagnosis, "bff-admin", "svc-catalog", "web-admin")
}

func TestReduceWorldKeepsIndependentFaultsWhenUpstreamAlsoFailed(t *testing.T) {
	bffPort := 3003
	group := testGroup(
		state.Service{
			Name:     "svc-identity",
			LastExit: &state.ServiceExit{Code: 1, Reason: "crashed", RunID: "id-1"},
		},
		state.Service{
			Name:     "worker-fulfillment",
			LastExit: &state.ServiceExit{Code: 1, Reason: "crashed", RunID: "wf-1"},
		},
		state.Service{
			Name: "bff-admin", DependsOn: []string{"svc-identity"},
			Running: true, RunID: strPointer("bff-1"), PID: intPointer(200),
			Port: intPointer(bffPort), PortActual: intPointer(bffPort),
			Health:       strPointer(healthHTTPEndpoint(bffPort)),
			HealthStatus: &state.Health{Status: state.HealthOK, Code: 200},
		},
	)
	world := ReduceWorld(WorldInput{
		Group: group,
		Ports: []state.Port{{
			Port: bffPort, PID: 4242, Command: "node foreign.js",
		}},
		Observation: &state.Observation{State: state.ObservationObservable},
	})

	roots := rootCauseByService(world.Diagnosis)
	if len(roots) != 3 {
		t.Fatalf("root causes = %+v, want identity, worker and bff port holder", world.Diagnosis.RootCauses)
	}
	if roots["svc-identity"].Kind != DriftServiceCrashed {
		t.Errorf("svc-identity = %+v", roots["svc-identity"])
	}
	if roots["worker-fulfillment"].Kind != DriftServiceCrashed {
		t.Errorf("worker-fulfillment = %+v", roots["worker-fulfillment"])
	}
	if roots["bff-admin"].Kind != DriftUnownedListener {
		t.Errorf("bff-admin = %+v, want unowned_listener", roots["bff-admin"])
	}
}

func TestReduceWorldStandaloneHealthFailingChain(t *testing.T) {
	group := testGroup(
		runningHealthy("svc-identity", 3000),
		runningHealthFailing("bff-admin", 3001, []string{"svc-identity"}),
		runningHealthFailing("web-admin", 3002, []string{"bff-admin"}),
	)
	world := ReduceWorld(WorldInput{
		Group: group, Observation: &state.Observation{State: state.ObservationObservable},
	})

	roots := rootCauseByService(world.Diagnosis)
	if len(roots) != 1 {
		t.Fatalf("root causes = %+v, want only bff-admin", world.Diagnosis.RootCauses)
	}
	root := roots["bff-admin"]
	if root.Kind != DriftHealthFailing {
		t.Fatalf("bff-admin root = %+v, want health_failing", root)
	}
	if len(root.Impacted) != 1 || root.Impacted[0] != "web-admin" {
		t.Fatalf("impacted = %v, want [web-admin]", root.Impacted)
	}
	assertNoRestartOnly(t, world.Diagnosis, "web-admin")
}

func TestReduceWorldCyclicDependsOnWithHealthDegradedTerminates(t *testing.T) {
	group := testGroup(
		runningHealthFailing("service-a", 3101, []string{"service-b"}),
		runningHealthFailing("service-b", 3102, []string{"service-a"}),
		runningHealthFailing("service-c", 3103, []string{"service-a"}),
	)
	world := ReduceWorld(WorldInput{
		Group: group, Observation: &state.Observation{State: state.ObservationObservable},
	})

	roots := rootCauseByService(world.Diagnosis)
	if len(roots) != 2 {
		t.Fatalf("root causes = %+v, want cycle members service-a and service-b", world.Diagnosis.RootCauses)
	}
	if _, ok := roots["service-a"]; !ok {
		t.Fatalf("missing root cause for service-a: %+v", world.Diagnosis.RootCauses)
	}
	if _, ok := roots["service-b"]; !ok {
		t.Fatalf("missing root cause for service-b: %+v", world.Diagnosis.RootCauses)
	}
	svcC := serviceRuntimeByName(world.Services, "service-c")
	if len(svcC.BlockedBy) == 0 {
		t.Fatalf("service-c = %+v, want collapse onto a cycle root cause", svcC)
	}
	for _, ancestor := range svcC.BlockedBy {
		if _, ok := roots[ancestor]; !ok {
			t.Fatalf("service-c blocked_by %q is not in root causes %+v", ancestor, roots)
		}
	}
}

func TestReduceWorldPartialObservationDoesNotClaimStarting(t *testing.T) {
	portA, portB := 3000, 3001
	healthOK := &state.Health{Status: state.HealthOK, Code: 200}
	group := testGroup(
		state.Service{
			Name: "api", Running: true, RunID: strPointer("api-1"), PID: intPointer(100),
			Port: intPointer(portA), HealthStatus: healthOK,
		},
		state.Service{
			Name: "web", Running: true, RunID: strPointer("web-1"), PID: intPointer(101),
			Port: intPointer(portB), HealthStatus: healthOK,
		},
	)
	world := ReduceWorld(WorldInput{
		Group:       group,
		Observation: &state.Observation{State: state.ObservationPartial},
		Ports:       nil,
	})
	if world.Coverage != CoveragePartial {
		t.Fatalf("coverage = %q, want partial", world.Coverage)
	}
	if world.Health == WorldStarting {
		t.Fatalf("health = %q, must not claim starting when processes are running", world.Health)
	}
	if world.Health != WorldBlind {
		t.Fatalf("health = %q, want blind when listeners are unobserved", world.Health)
	}
	for _, want := range []string{"api", "web"} {
		sr := serviceRuntimeByName(world.Services, want)
		if sr.State != ServiceUnobserved {
			t.Fatalf("%s state = %q, want unobserved", want, sr.State)
		}
	}
	if strings.Contains(world.Diagnosis.Summary, "still starting") {
		t.Fatalf("summary = %q, must not claim services are still starting", world.Diagnosis.Summary)
	}
	if world.Diagnosis.Summary != "listener observation is partial; missing listeners are not proof of state" {
		t.Fatalf("summary = %q, want partial observation wording", world.Diagnosis.Summary)
	}
}

func TestReduceWorldPartialObservationWithHistoricalExitAndObservedListener(t *testing.T) {
	portA, portB := 3000, 3001
	healthOK := &state.Health{Status: state.HealthOK, Code: 200}
	group := testGroup(
		state.Service{
			Name: "api", Running: true, RunID: strPointer("api-2"), PID: intPointer(200),
			Port: intPointer(portA), HealthStatus: healthOK,
			LastExit: &state.ServiceExit{RunID: "api-1", Reason: "crashed"},
		},
		state.Service{
			Name: "web", Running: true, RunID: strPointer("web-1"), PID: intPointer(201),
			Port: intPointer(portB), PortActual: intPointer(portB), Health: strPointer("/health"),
		},
	)
	world := ReduceWorld(WorldInput{
		Group:       group,
		Observation: &state.Observation{State: state.ObservationPartial},
		Ports:       []state.Port{{Port: portB, PID: 201, Run: &state.Run{ID: "web-1", Group: "shop", Name: "web"}}},
	})
	if world.Health != WorldBlind {
		t.Fatalf("health = %q, want blind when running service with historical exit is unobserved", world.Health)
	}
	if got := serviceRuntimeByName(world.Services, "api").State; got != ServiceUnobserved {
		t.Fatalf("api state = %q, want unobserved", got)
	}
	if got := serviceRuntimeByName(world.Services, "web").State; got != ServiceStarting {
		t.Fatalf("web state = %q, want starting when listener was actually observed", got)
	}
}

func serviceRuntimeByName(services []ServiceRuntime, name string) ServiceRuntime {
	for _, sr := range services {
		if sr.Name == name {
			return sr
		}
	}
	return ServiceRuntime{}
}

func TestReduceWorldSiblingWorktreeAndContainerPortConflictNeverSuggestKill(t *testing.T) {
	t.Run("sibling worktree listener (docker pid 0) never suggests oberth kill", func(t *testing.T) {
		port := 9624
		sibling := "homelab"
		group := state.Group{
			Name: "homelab@peer",
			Services: []state.Service{
				{Name: "homelab-agent", Port: intPointer(port)},
			},
		}
		world := ReduceWorld(WorldInput{
			Group: group,
			Ports: []state.Port{
				{Port: port, PID: 0, Command: "homelab-agent", Group: &sibling},
			},
			Observation: &state.Observation{State: state.ObservationObservable},
		})
		if len(world.Diagnosis.RootCauses) != 1 {
			t.Fatalf("root causes = %+v, want 1", world.Diagnosis.RootCauses)
		}
		rc := world.Diagnosis.RootCauses[0]
		if strings.Contains(rc.Command, "oberth kill") {
			t.Fatalf("sibling worktree conflict must never suggest oberth kill, got %q", rc.Command)
		}
		if rc.Command != "oberth worktrees --json" {
			t.Fatalf("command = %q, want oberth worktrees --json", rc.Command)
		}
		if !strings.Contains(rc.Summary, "sibling worktree homelab") || !strings.Contains(rc.Summary, "port: auto") {
			t.Fatalf("summary = %q, want sibling worktree guidance", rc.Summary)
		}
		for _, act := range world.Diagnosis.NextActions {
			if strings.Contains(act.Command, "oberth kill") {
				t.Fatalf("next action must never suggest oberth kill on sibling worktree: %+v", act)
			}
		}
	})

	t.Run("sibling worktree managed run with real pid never suggests oberth kill", func(t *testing.T) {
		port := 8080
		sibling := "shop"
		group := state.Group{
			Name: "shop@feat",
			Services: []state.Service{
				{Name: "api", Port: intPointer(port)},
			},
		}
		world := ReduceWorld(WorldInput{
			Group: group,
			Ports: []state.Port{
				{
					Port: port, PID: 4444, Command: "go run ./cmd/api", Group: &sibling,
					Run: &state.Run{ID: "api-1", Group: sibling, Name: "api"},
				},
			},
			Observation: &state.Observation{State: state.ObservationObservable},
		})
		if len(world.Diagnosis.RootCauses) != 1 {
			t.Fatalf("root causes = %+v, want 1", world.Diagnosis.RootCauses)
		}
		if strings.Contains(world.Diagnosis.RootCauses[0].Command, "oberth kill") {
			t.Fatalf("sibling managed run must never suggest oberth kill, got %+v", world.Diagnosis.RootCauses[0])
		}
	})

	t.Run("unattributed docker container listener (pid 0) never suggests oberth kill", func(t *testing.T) {
		port := 5432
		group := testGroup(state.Service{Name: "db", Port: intPointer(port)})
		world := ReduceWorld(WorldInput{
			Group: group,
			Ports: []state.Port{
				{Port: port, PID: 0, Command: "postgres:16"},
			},
			Observation: &state.Observation{State: state.ObservationObservable},
		})
		if len(world.Diagnosis.RootCauses) != 1 {
			t.Fatalf("root causes = %+v, want 1", world.Diagnosis.RootCauses)
		}
		rc := world.Diagnosis.RootCauses[0]
		if strings.Contains(rc.Command, "oberth kill") {
			t.Fatalf("pid 0 container conflict must never suggest oberth kill, got %q", rc.Command)
		}
		if rc.Command != "oberth status --json" {
			t.Fatalf("command = %q, want oberth status --json", rc.Command)
		}
	})
}
