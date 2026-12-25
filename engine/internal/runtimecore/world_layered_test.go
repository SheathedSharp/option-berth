package runtimecore

import (
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func intPtr(v int) *int { return &v }

func TestIsolatedPortlessLeafCrashDegradesInsteadOfBreakingCoreStack(t *testing.T) {
	group := state.Group{
		Name: "shop",
		Services: []state.Service{
			{Name: "api", Running: true, Port: intPtr(8080), PortActual: intPtr(8080)},
			{Name: "web", Running: true, Port: intPtr(3000), PortActual: intPtr(3000), DependsOn: []string{"api"}},
			{
				Name:      "worker-telemetry",
				Running:   false,
				DependsOn: []string{"web"},
				LastExit:  &state.ServiceExit{Code: 1, Reason: "crashed", RunID: "r-tel"},
			},
		},
	}

	world := ReduceWorld(WorldInput{
		Group:         group,
		Observation:   &state.Observation{State: state.ObservationObservable},
		FocusServices: []string{"api"},
	})
	if world.Health != WorldDegraded {
		t.Fatalf("health = %q, want degraded (not broken)", world.Health)
	}
	if len(world.Diagnosis.RootCauses) != 1 {
		t.Fatalf("root causes = %+v, want 1", world.Diagnosis.RootCauses)
	}
	rc := world.Diagnosis.RootCauses[0]
	if !rc.IsolatedLeaf || rc.Severity != SeverityWarning {
		t.Fatalf("leaf root cause = %+v, want IsolatedLeaf=true Severity=warning", rc)
	}
	if rc.FocusRelation != "unrelated" {
		t.Fatalf("focus_relation = %q, want unrelated", rc.FocusRelation)
	}
	if !strings.Contains(world.Diagnosis.Summary, "isolated background fault") {
		t.Fatalf("summary = %q, want isolated background fault wording", world.Diagnosis.Summary)
	}
}

func TestOptionalServiceCrashWithPortDegradesInsteadOfBreaking(t *testing.T) {
	group := state.Group{
		Name: "shop",
		Services: []state.Service{
			{Name: "api", Running: true, Port: intPtr(8080), PortActual: intPtr(8080)},
			{
				Name:     "metrics",
				Optional: true,
				Port:     intPtr(9100),
				Running:  false,
				LastExit: &state.ServiceExit{Code: 1, Reason: "crashed", RunID: "r-met"},
			},
		},
	}

	world := ReduceWorld(WorldInput{
		Group:       group,
		Observation: &state.Observation{State: state.ObservationObservable},
	})
	if world.Health != WorldDegraded {
		t.Fatalf("health = %q, want degraded", world.Health)
	}
	rc := world.Diagnosis.RootCauses[0]
	if !rc.Optional || !rc.IsolatedLeaf || rc.Severity != SeverityWarning {
		t.Fatalf("optional root cause = %+v", rc)
	}
}

func TestSingleServiceAndCoreServiceCrashRemainCriticalBroken(t *testing.T) {
	single := ReduceWorld(WorldInput{
		Group: state.Group{
			Name: "solo",
			Services: []state.Service{{
				Name:     "worker",
				Running:  false,
				LastExit: &state.ServiceExit{Code: 1, Reason: "crashed", RunID: "r-1"},
			}},
		},
		Observation: &state.Observation{State: state.ObservationObservable},
	})
	if single.Health != WorldBroken || single.Diagnosis.RootCauses[0].Severity != SeverityCritical {
		t.Fatalf("single-service crash = health:%q rc:%+v, want broken/critical", single.Health, single.Diagnosis.RootCauses[0])
	}

	// Port-bearing non-optional core service crash stays critical even in a 3-service stack.
	core := ReduceWorld(WorldInput{
		Group: state.Group{
			Name: "shop",
			Services: []state.Service{
				{Name: "db", Running: true, Port: intPtr(5432), PortActual: intPtr(5432)},
				{Name: "web", Running: true, Port: intPtr(3000), PortActual: intPtr(3000)},
				{Name: "api", Running: false, Port: intPtr(8080), LastExit: &state.ServiceExit{Code: 1, Reason: "crashed", RunID: "r-api"}},
			},
		},
		Observation: &state.Observation{State: state.ObservationObservable},
	})
	if core.Health != WorldBroken || core.Diagnosis.RootCauses[0].Severity != SeverityCritical || core.Diagnosis.RootCauses[0].IsolatedLeaf {
		t.Fatalf("core port-bearing crash = health:%q rc:%+v, want broken/critical non-leaf", core.Health, core.Diagnosis.RootCauses[0])
	}
}

func TestFocusRelationRanksFocusedRootCauseAheadOfUnrelatedSameSeverity(t *testing.T) {
	group := state.Group{
		Name: "shop",
		Services: []state.Service{
			{Name: "auth", Running: false, Port: intPtr(8081), LastExit: &state.ServiceExit{Code: 1, Reason: "crashed", RunID: "r-auth"}},
			{Name: "pricing", Running: false, Port: intPtr(8082), LastExit: &state.ServiceExit{Code: 1, Reason: "crashed", RunID: "r-pricing"}},
			{Name: "orders", Running: false, Port: intPtr(8083), DependsOn: []string{"pricing"}, LastExit: &state.ServiceExit{Code: 1, Reason: "dependency_not_ready", RunID: "r-ord"}},
		},
	}

	world := ReduceWorld(WorldInput{
		Group:         group,
		Observation:   &state.Observation{State: state.ObservationObservable},
		FocusServices: []string{"orders"},
	})
	if len(world.Diagnosis.RootCauses) != 2 {
		t.Fatalf("root causes = %+v, want 2", world.Diagnosis.RootCauses)
	}
	if world.Diagnosis.RootCauses[0].Service != "pricing" || world.Diagnosis.RootCauses[0].FocusRelation != "impacted" {
		t.Fatalf("first root cause = %+v, want pricing (impacted)", world.Diagnosis.RootCauses[0])
	}
	if world.Diagnosis.RootCauses[1].Service != "auth" || world.Diagnosis.RootCauses[1].FocusRelation != "unrelated" {
		t.Fatalf("second root cause = %+v, want auth (unrelated)", world.Diagnosis.RootCauses[1])
	}
}
