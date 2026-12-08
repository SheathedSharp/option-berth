package groups

import (
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/servicefacts"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

type snapshotRegistry struct {
	NoRuns
	calls int
	facts servicefacts.Snapshot
}

func (r *snapshotRegistry) ServiceFacts() servicefacts.Snapshot {
	r.calls++
	return r.facts
}

func TestGroupsCaptureOneSnapshotForAllWorktrees(t *testing.T) {
	index := NewIndex()
	for _, name := range []string{"left", "right"} {
		index.Add(&Config{Name: name, Dir: "/nonexistent/" + name, Services: []Service{{Name: "worker", Cmd: "worker"}}})
	}
	reg := &snapshotRegistry{facts: servicefacts.Capture([]servicefacts.RunRecord{{
		Key: servicefacts.Key{Group: "left", Service: "worker"}, Run: state.ServiceRun{ID: "left-run", PID: 42},
	}}, []servicefacts.ExitRecord{{
		Key: servicefacts.Key{Group: "right", Service: "worker"}, Exit: state.ServiceExit{RunID: "right-exit", Code: 1},
	}})}
	got := GroupsWith(nil, index, reg, false)
	if reg.calls != 1 || len(got) != 2 {
		t.Fatalf("capture calls=%d groups=%+v", reg.calls, got)
	}
	left, right := got[0].Services[0], got[1].Services[0]
	if !left.Running || left.RunID == nil || *left.RunID != "left-run" || left.PortActual != nil || left.LastExit != nil {
		t.Fatalf("left worker = %+v", left)
	}
	if right.Running || right.RunID != nil || right.LastExit == nil || right.LastExit.RunID != "right-exit" {
		t.Fatalf("right worker = %+v", right)
	}
}

func TestGroupsDoNotJoinAnotherRunsListener(t *testing.T) {
	index := NewIndex()
	index.Add(&Config{Name: "shop", Dir: "/nonexistent/shop", Services: []Service{
		{Name: "api", Port: 8000}, {Name: "worker"},
	}})
	group := "shop"
	listeners := []state.Port{{Group: &group, Port: 8000, PID: 77, Run: &state.Run{Group: group, Name: "worker", ID: "worker-run"}}}
	got := GroupsWith(listeners, index, NoRuns{}, false)[0]
	if got.Services[0].Running || got.Services[0].PID != nil || got.Services[0].PortActual != nil {
		t.Fatalf("api claimed another service's listener: %+v", got.Services[0])
	}
	if !got.Services[1].Running || got.Services[1].RunID != nil {
		t.Fatalf("observed listener should not invent registry-owned identity: %+v", got.Services[1])
	}
}

func TestServiceRowsCopyHealthAndReuseManifestFingerprint(t *testing.T) {
	cfg := &Config{Dir: "/nonexistent/shop", Services: []Service{{Name: "api", Cmd: "serve", Port: 8000}}}
	group := "shop"
	health := &state.Health{Configured: true, Status: state.HealthOK}
	listeners := []state.Port{{Group: &group, Port: 8000, PID: 77, Health: health}}
	for _, mismatch := range []bool{false, true} {
		hash := ServiceSpecHash(cfg.Services[0])
		if mismatch {
			hash = strings.Repeat("d", SpecHashLen)
		}
		facts := servicefacts.Capture([]servicefacts.RunRecord{{
			Key: servicefacts.Key{Group: group, Service: "api"},
			Run: state.ServiceRun{ID: "run", PID: 42, Cmd: " serve ", Cwd: cfg.Dir, SpecHash: hash},
		}}, nil)
		row := serviceRowsWithFacts(cfg, group, servicefacts.NewResolver(facts, listeners))[0]
		if row.ManifestRuntimeMismatch != mismatch || row.PID == nil || *row.PID != 42 || row.HealthStatus == nil {
			t.Fatalf("row = %+v, mismatch=%v", row, mismatch)
		}
		row.HealthStatus.Reason = "changed presentation"
		if health.Reason != "" {
			t.Fatal("output aliases input health")
		}
	}
}

// The executable the spawner recorded is published on the service row; status
// compares its mtime with the run's start time to answer the artifact question.
func TestServiceRowCarriesTheRunExecutable(t *testing.T) {
	cfg := &Config{Dir: "/nonexistent/shop", Services: []Service{{Name: "api", Cmd: "serve"}}}
	facts := servicefacts.Capture([]servicefacts.RunRecord{{
		Key: servicefacts.Key{Group: "shop", Service: "api"},
		Run: state.ServiceRun{ID: "run", PID: 42, Executable: "/work/shop/bin/api"},
	}}, nil)
	row := serviceRowsWithFacts(cfg, "shop", servicefacts.NewResolver(facts, nil))[0]
	if row.ExecutablePath == nil || *row.ExecutablePath != "/work/shop/bin/api" {
		t.Fatalf("executable path = %v, want the run's resolved program", row.ExecutablePath)
	}
}

// TestExpandedRuntimeCommandIsNotDrift: the runtime service expands ${worktree} and
// ${port} before spawning, so the recorded command legitimately differs from
// the manifest spelling. A matching spec hash is the verdict; comparing the
// two strings would call every correctly started Compose service stale.
func TestExpandedRuntimeCommandIsNotDrift(t *testing.T) {
	cfg := &Config{Name: "shop", Dir: "/nonexistent/shop",
		Services: []Service{{Name: "db", Cmd: "docker compose -p app_${worktree} up"}}}
	hash := ServiceSpecHash(cfg.Services[0])
	facts := servicefacts.Capture([]servicefacts.RunRecord{{
		Key: servicefacts.Key{Group: "shop", Service: "db"},
		Run: state.ServiceRun{
			ID: "run", PID: 9, SpecHash: hash, Cwd: cfg.Dir,
			Cmd: "docker compose -p app_wt_0123456789ab up",
		},
	}}, nil)
	row := serviceRowsWithFacts(cfg, "shop", servicefacts.NewResolver(facts, nil))[0]
	if row.ManifestRuntimeMismatch {
		t.Fatalf("expanded command reported as drift: %+v", row)
	}
}

// TestPreUpgradeSpecHashIsNotDrift pins the upgrade window: a run registered
// before the hash encoding changed carries the old format, which differs from
// the current manifest hash by construction. That is not manifest drift — the
// command and the cwd are unchanged — and reporting it would send the user to
// restart every service that survived a runtime service upgrade for nothing.
func TestPreUpgradeSpecHashIsNotDrift(t *testing.T) {
	cfg := &Config{Name: "shop", Dir: "/nonexistent/shop", Path: "/nonexistent/shop/" + ConfigName,
		Services: []Service{{Name: "api", Cmd: "serve"}}}
	index := NewIndex()
	index.Add(cfg)
	legacy := &snapshotRegistry{facts: servicefacts.Capture([]servicefacts.RunRecord{{
		Key: servicefacts.Key{Group: "shop", Service: "api"},
		// A hex-encoded digest: the pre-upgrade format, 64 characters.
		Run: state.ServiceRun{ID: "run", PID: 7, Cmd: "serve", Cwd: cfg.Dir,
			SpecHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	}}, nil)}
	svc := GroupsWith(nil, index, legacy, false)[0].Services[0]
	if svc.RuntimeSpecHash == nil {
		t.Fatalf("runtime spec hash = nil, want the recorded value published")
	}
	if svc.ManifestRuntimeMismatch {
		t.Fatalf("pre-upgrade hash reported as drift: %+v", svc)
	}
}

func TestGroupsWithDockerPortDoesNotInventPortHolder(t *testing.T) {
	index := NewIndex()
	group := "shop"
	port := 5432
	runID := "run-db"
	pid := 42
	index.Add(&Config{Name: group, Dir: "/nonexistent/shop", Services: []Service{{Name: "db", Port: port}}})
	reg := &snapshotRegistry{facts: servicefacts.Capture([]servicefacts.RunRecord{{
		Key: servicefacts.Key{Group: group, Service: "db"},
		Run: state.ServiceRun{ID: runID, PID: pid},
	}}, nil)}
	listeners := []state.Port{{Group: &group, Port: port, Type: state.TypeDocker, PID: 0}}
	gg := GroupsWith(listeners, index, reg, false)
	if svc := gg[0].Services[0]; svc.PortHolder != nil {
		t.Fatalf("db = %+v, want no port holder", svc)
	}
	StampServicePortRuns(listeners, gg)
	if listeners[0].Run == nil || listeners[0].Run.ID != runID {
		t.Fatalf("docker row run = %+v, want %+v", listeners[0].Run, runID)
	}
}

func TestStampServicePortRunsSkipsRowsWithPortHolder(t *testing.T) {
	group, port, runID, pid := "shop", 15432, "run-1", 42
	rows := []state.Port{{Group: &group, Port: port, Type: state.TypeDocker, PID: 0}}
	holder := state.PortHolder{Port: port, Kind: state.PortHolderListener, Group: group}
	services := []state.Group{{
		Name: group,
		Services: []state.Service{{
			Name: "db", Running: true, PortActual: &port, RunID: &runID, PID: &pid, PortHolder: &holder,
		}},
	}}
	StampServicePortRuns(rows, services)
	if rows[0].Run != nil {
		t.Fatalf("stamped run on a foreign port row: %+v", rows[0].Run)
	}
}

func TestStampServicePortRunsJoinsADockerPortToItsService(t *testing.T) {
	group, port, runID, pid := "shop", 15432, "run-1", 42
	rows := []state.Port{
		{Group: &group, Port: port, Type: state.TypeDocker, PID: 900},
		{Group: &group, Port: 15433, Type: state.TypeDocker, PID: 901},
	}
	services := []state.Group{{
		Name: group,
		Services: []state.Service{{
			Name: "db", Running: true, PortActual: &port, RunID: &runID, PID: &pid,
		}},
	}}

	StampServicePortRuns(rows, services)

	if rows[0].Run == nil || rows[0].Run.ID != runID || rows[0].Run.Name != "db" || rows[0].Run.RootPID != pid {
		t.Fatalf("docker row run = %+v, want the service's run", rows[0].Run)
	}
	if rows[1].Run != nil {
		t.Fatalf("an unclaimed docker row was stamped: %+v", rows[1].Run)
	}
}
