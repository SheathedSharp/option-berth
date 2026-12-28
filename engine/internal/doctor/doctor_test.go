package doctor

import (
	"context"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/ports"
)

func TestDoctorListenerObservationAndFiltering(t *testing.T) {
	t.Setenv("BERTH_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	origProbe := probeListenersFn
	origDocker := dockerInfoFn
	t.Cleanup(func() {
		probeListenersFn = origProbe
		dockerInfoFn = origDocker
	})
	probeListenersFn = func(context.Context) ports.ProbeResult {
		return ports.ProbeResult{State: ports.ObservationObservable}
	}
	dockerInfoFn = func(context.Context) (string, error) {
		return "27.0.0", nil
	}

	rep := Run(context.Background(), Options{Only: []string{"listener_observation"}})
	if !rep.OK || len(rep.Checks) != 1 || rep.Checks[0].ID != "listener_observation" || rep.Checks[0].Status != StatusOK {
		t.Fatalf("unexpected listener_observation report: %+v", rep)
	}
	if !strings.Contains(rep.Checks[0].Detail, "cli: observable") {
		t.Fatalf("expected cli: observable detail, got %q", rep.Checks[0].Detail)
	}

	// Blind probe must fail report honestly.
	probeListenersFn = func(context.Context) ports.ProbeResult {
		return ports.ProbeResult{State: ports.ObservationBlind, Hint: "run outside sandbox"}
	}
	blindRep := Run(context.Background(), Options{Only: []string{"listener_observation"}})
	if blindRep.OK || blindRep.Checks[0].Status != StatusFail {
		t.Fatalf("expected failed report on blind probe, got %+v", blindRep)
	}
}
