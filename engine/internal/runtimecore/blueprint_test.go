package runtimecore

import (
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func TestBlueprintFaultActionsRespectRunSource(t *testing.T) {
	for _, status := range []string{state.BlueprintCurrent, state.BlueprintDifferent, state.BlueprintUnknown} {
		api := runningHealthFailing("api", 8080, nil)
		api.Blueprint = &state.BlueprintComparison{Status: status}
		other := runningHealthFailing("worker", 8081, nil)
		for _, holder := range []*state.PortHolder{nil, {Kind: state.PortHolderPrevious, PID: 928}, {Kind: state.PortHolderUnknown, PID: 929}} {
			api.PortHolder = holder
			w := ReduceWorld(WorldInput{Group: testGroup(api, other)})
			if len(w.Diagnosis.RootCauses) != 2 {
				t.Fatalf("independent faults lost: %+v", w.Diagnosis)
			}
			check := func(cmd string) {
				t.Helper()
				if strings.Contains(cmd, "restart --only api") || strings.Contains(cmd, "oberth kill") || strings.Contains(cmd, "up --only api") {
					t.Fatalf("binding %s suggested %q", status, cmd)
				}
			}
			for _, r := range w.Diagnosis.RootCauses {
				check(r.Command)
			}
			for _, svc := range w.Services {
				for _, d := range svc.Drifts {
					check(d.Command)
				}
			}
			var binding, worker bool
			for _, a := range w.Diagnosis.NextActions {
				check(a.Command)
				binding = binding || (a.Command == blueprintInspect && a.Safety == SafetyReadOnly)
				worker = worker || a.Command == "oberth restart --only worker"
			}
			if !binding || !worker {
				t.Fatalf("actions = %+v", w.Diagnosis.NextActions)
			}
		}
	}
}

func TestBlueprintRunWithoutServiceRow(t *testing.T) {
	run := BlueprintRun{Name: "api", RunID: "active", Blueprint: state.BlueprintComparison{Status: state.BlueprintCurrent, Generation: 1}}
	in := WorldInput{Group: testGroup(), BlueprintRuns: []BlueprintRun{run}}
	first := ReduceWorld(in)
	if first.Diagnosis.Healthy || len(first.Services) != 0 || len(first.Diagnosis.Drifts) != 1 || first.Diagnosis.Drifts[0].Kind != DriftBlueprintUnobserved {
		t.Fatalf("ledger evidence became a readiness verdict: %+v", first)
	}
	in.BlueprintRuns[0].Blueprint.Status = state.BlueprintDifferent
	next := ReduceWorld(in)
	if next.Revision == first.Revision || next.Diagnosis.Drifts[0].Kind != DriftBlueprintStale || first.BlueprintRuns[0].Blueprint.Status != state.BlueprintCurrent {
		t.Fatalf("lost comparison after host restart: %+v", next)
	}
}

func TestBlueprintDriftKeepsReadiness(t *testing.T) {
	pin := &state.BlueprintComparison{Status: state.BlueprintCurrent, Revision: 1, Generation: 1, RunRevision: 1, RunGeneration: 1}
	in := WorldInput{Group: testGroup(state.Service{Name: "api", Running: true, RunID: strPointer("run"), PID: intPointer(12), Blueprint: pin})}
	first := ReduceWorld(in)
	if first.Health != WorldHealthy {
		t.Fatal(first.Health)
	}
	pin.Status = state.BlueprintDifferent
	pin.Generation = 3
	next := ReduceWorld(in)
	if first.Services[0].Blueprint.Generation != 1 || next.Revision == first.Revision || next.Health != WorldDrifted || !next.Services[0].Ready {
		t.Fatalf("drift did not preserve independent observations: %+v", next)
	}
	if len(next.Diagnosis.Drifts) != 1 || next.Diagnosis.Drifts[0].Kind != DriftBlueprintStale {
		t.Fatalf("drifts = %+v", next.Diagnosis.Drifts)
	}
	pin.Generation++
	if ReduceWorld(in).Revision == next.Revision {
		t.Fatal("unchanged revision after another binding change")
	}
	pin.Status = state.BlueprintUnknown
	in.Group.Services[0].CodeChangedSinceStart = boolPointer(true)
	unknown := ReduceWorld(in)
	if unknown.Diagnosis.Healthy || len(unknown.Diagnosis.Drifts) != 2 || unknown.Diagnosis.Drifts[1].Kind != DriftBlueprintUnknown {
		t.Fatalf("lost missing evidence: %+v", unknown.Diagnosis)
	}
	actions := unknown.Diagnosis.NextActions
	if len(actions) != 1 || actions[0].Safety != SafetyReadOnly || actions[0].Command != "oberth blueprint show --json" {
		t.Fatalf("actions = %+v", actions)
	}
}
