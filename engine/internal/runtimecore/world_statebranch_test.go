package runtimecore

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func TestReduceWorldCollapsesMultiHopCascadeOntoBrokenStateBranch(t *testing.T) {
	pAPI, pBFF, pWeb := 8081, 8082, 8083
	runAPI, runBFF, runWeb := "r-api", "r-bff", "r-web"
	pidAPI, pidBFF, pidWeb := 101, 102, 103
	healthPath := "/healthz"
	root := "/repo/wt-a"
	cfg := "/repo/wt-a/oberth.yaml"

	group := state.Group{
		Name:       "shop@wt-a",
		RootDir:    &root,
		ConfigPath: &cfg,
		Services: []state.Service{
			{
				Name:         "api",
				StateRefs:    []string{"db"},
				Running:      true,
				Port:         &pAPI,
				PortActual:   &pAPI,
				RunID:        &runAPI,
				PID:          &pidAPI,
				Health:       &healthPath,
				HealthStatus: &state.Health{Status: state.HealthFail, Reason: "503 database unavailable"},
			},
			{
				Name:         "bff",
				DependsOn:    []string{"api"},
				Running:      true,
				Port:         &pBFF,
				PortActual:   &pBFF,
				RunID:        &runBFF,
				PID:          &pidBFF,
				Health:       &healthPath,
				HealthStatus: &state.Health{Status: state.HealthFail, Reason: "502 upstream error"},
			},
			{
				Name:         "web",
				DependsOn:    []string{"bff"},
				Running:      true,
				Port:         &pWeb,
				PortActual:   &pWeb,
				RunID:        &runWeb,
				PID:          &pidWeb,
				Health:       &healthPath,
				HealthStatus: &state.Health{Status: state.HealthFail, Reason: "502 bff unreachable"},
			},
		},
	}

	ports := []state.Port{
		{Port: pAPI, PID: pidAPI, Run: &state.Run{ID: runAPI, Group: group.Name, Name: "api"}},
		{Port: pBFF, PID: pidBFF, Run: &state.Run{ID: runBFF, Group: group.Name, Name: "bff"}},
		{Port: pWeb, PID: pidWeb, Run: &state.Run{ID: runWeb, Group: group.Name, Name: "web"}},
	}

	for _, tc := range []struct {
		name        string
		branchState string
		detail      string
		wantCommand string
		wantSafety  string
	}{
		{
			name:        "dedicated postgres exited unexpectedly (stopped)",
			branchState: "stopped",
			detail:      "child postgres process exited",
			wantCommand: "oberth up --wait",
			wantSafety:  SafetyLocalRestart,
		},
		{
			name:        "dedicated postgres suspended while services still running",
			branchState: "suspended",
			wantCommand: "oberth state wake",
			wantSafety:  SafetyLocalRestart,
		},
		{
			name:        "dedicated postgres PGDATA missing (broken)",
			branchState: "broken",
			detail:      "branch PGDATA missing on disk",
			wantCommand: "oberth state status --json",
			wantSafety:  SafetyReadOnly,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := ReduceWorld(WorldInput{
				Group: group,
				Ports: ports,
				StateBranches: []state.StateBranchFact{
					{
						Name:    "db",
						Driver:  "postgres",
						Mode:    "branch",
						Compute: "dedicated",
						State:   tc.branchState,
						Port:    55432,
						Detail:  tc.detail,
					},
				},
			})

			if world.Health != WorldBroken {
				t.Fatalf("health = %s, want broken", world.Health)
			}
			if world.Diagnosis.Healthy {
				t.Fatal("diagnosis.healthy = true, want false")
			}
			if len(world.Diagnosis.RootCauses) != 1 {
				t.Fatalf("root_causes = %+v, want exactly 1 collapsed state root cause", world.Diagnosis.RootCauses)
			}
			rc := world.Diagnosis.RootCauses[0]
			if rc.Service != "state:db" || rc.Kind != DriftStateBranchBroken {
				t.Fatalf("root cause = %+v, want state:db / state_branch_broken", rc)
			}
			wantImpacted := []string{"api", "bff", "web"}
			if !slices.Equal(rc.Impacted, wantImpacted) {
				t.Fatalf("impacted = %v, want %v", rc.Impacted, wantImpacted)
			}
			if rc.Command != tc.wantCommand {
				t.Fatalf("root cause command = %q, want %q", rc.Command, tc.wantCommand)
			}
			if len(world.Diagnosis.NextActions) == 0 {
				t.Fatal("expected at least one next action")
			}
			if world.Diagnosis.NextActions[0].Command != tc.wantCommand || world.Diagnosis.NextActions[0].Safety != tc.wantSafety {
				t.Fatalf("first next action = %+v, want command=%q safety=%q", world.Diagnosis.NextActions[0], tc.wantCommand, tc.wantSafety)
			}
			for _, act := range world.Diagnosis.NextActions {
				if strings.Contains(act.Command, "restart --only state:") {
					t.Fatalf("invalid restart command emitted for state branch: %q", act.Command)
				}
			}
		})
	}
}

func TestReduceWorldIdleSuspendedStateBranchIsHealthyIdle(t *testing.T) {
	root := "/repo/wt-idle"
	cfg := "/repo/wt-idle/oberth.yaml"
	group := state.Group{
		Name:       "shop@wt-idle",
		RootDir:    &root,
		ConfigPath: &cfg,
		Services: []state.Service{
			{Name: "api", StateRefs: []string{"db"}, Running: false},
		},
	}

	world := ReduceWorld(WorldInput{
		Group: group,
		StateBranches: []state.StateBranchFact{
			{Name: "db", Driver: "postgres", Mode: "branch", Compute: "dedicated", State: "suspended"},
			{Name: "cache", Driver: "redis", Mode: "branch", Compute: "dedicated", State: "stopped"},
			{Name: "blobs", Driver: "fs", Mode: "branch", Compute: "none", State: "not_created"},
		},
	})

	if world.Health != WorldIdle {
		t.Fatalf("health = %s, want idle", world.Health)
	}
	if !world.Diagnosis.Healthy {
		t.Fatalf("diagnosis.healthy = false, want true for quiet idle suspended state branches: %+v", world.Diagnosis)
	}
	if len(world.Diagnosis.RootCauses) != 0 || len(world.Diagnosis.Drifts) != 0 {
		t.Fatalf("expected zero root causes and drifts on idle worktree, got %+v", world.Diagnosis)
	}
}

func TestReduceWorldIdleBrokenStateBranchStillSurfaces(t *testing.T) {
	root := "/repo/wt-broken"
	cfg := "/repo/wt-broken/oberth.yaml"
	group := state.Group{
		Name:       "shop@wt-broken",
		RootDir:    &root,
		ConfigPath: &cfg,
		Services: []state.Service{
			{Name: "api", StateRefs: []string{"db"}, Running: false},
		},
	}

	world := ReduceWorld(WorldInput{
		Group: group,
		StateBranches: []state.StateBranchFact{
			{Name: "db", Driver: "postgres", Mode: "branch", Compute: "dedicated", State: "broken", Detail: "branch PGDATA missing on disk"},
		},
	})

	if world.Health != WorldDegraded {
		t.Fatalf("health = %s, want degraded", world.Health)
	}
	if len(world.Diagnosis.RootCauses) != 1 || world.Diagnosis.RootCauses[0].Service != "state:db" {
		t.Fatalf("root_causes = %+v, want state:db broken", world.Diagnosis.RootCauses)
	}
}

func TestReduceWorldStateBranchBudgetWarningAndRevisionSensitivity(t *testing.T) {
	pAPI := 8081
	runAPI := "r-api"
	pidAPI := 101
	root := "/repo/wt-budget"
	cfg := "/repo/wt-budget/oberth.yaml"
	group := state.Group{
		Name:       "shop@wt-budget",
		RootDir:    &root,
		ConfigPath: &cfg,
		Services: []state.Service{
			{Name: "api", StateRefs: []string{"db"}, Running: true, Port: &pAPI, PortActual: &pAPI, RunID: &runAPI, PID: &pidAPI},
		},
	}
	ports := []state.Port{
		{Port: pAPI, PID: pidAPI, Run: &state.Run{ID: runAPI, Group: group.Name, Name: "api"}},
	}

	okWorld := ReduceWorld(WorldInput{
		Group: group,
		Ports: ports,
		StateBranches: []state.StateBranchFact{
			{Name: "db", Driver: "postgres", Mode: "branch", Compute: "dedicated", State: "running", PID: 555, Port: 55432, BudgetStatus: "ok"},
		},
	})
	if okWorld.Health != WorldHealthy || !okWorld.Diagnosis.Healthy {
		t.Fatalf("healthy state branch world = %s / healthy=%v", okWorld.Health, okWorld.Diagnosis.Healthy)
	}

	overBudgetWorld := ReduceWorld(WorldInput{
		Group: group,
		Ports: ports,
		StateBranches: []state.StateBranchFact{
			{Name: "db", Driver: "postgres", Mode: "branch", Compute: "dedicated", State: "running", PID: 555, Port: 55432, BudgetStatus: "exceeded"},
		},
	})
	if overBudgetWorld.Health != WorldDrifted {
		t.Fatalf("over-budget health = %s, want drifted (warning, not broken)", overBudgetWorld.Health)
	}
	if len(overBudgetWorld.Diagnosis.RootCauses) != 0 {
		t.Fatalf("over-budget should not emit fatal root causes: %+v", overBudgetWorld.Diagnosis.RootCauses)
	}
	if len(overBudgetWorld.Diagnosis.Drifts) != 1 || overBudgetWorld.Diagnosis.Drifts[0].Kind != DriftStateBranchBudget {
		t.Fatalf("drifts = %+v, want state_branch_budget warning", overBudgetWorld.Diagnosis.Drifts)
	}
	if okWorld.Revision == overBudgetWorld.Revision {
		t.Fatalf("world revision did not change across state branch budget transition: %q", okWorld.Revision)
	}

	// Stateless world must omit state_branches cleanly from JSON.
	stateless := ReduceWorld(WorldInput{
		Group: state.Group{Name: "plain", RootDir: &root, ConfigPath: &cfg, Services: []state.Service{{Name: "api"}}},
	})
	raw, err := json.Marshal(stateless)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "state_branches") || strings.Contains(string(raw), "state_refs") {
		t.Fatalf("stateless world JSON leaked state fields: %s", string(raw))
	}
}

func TestStateObservationGapDoesNotBlockReadyDependents(t *testing.T) {
	group := state.Group{Name: "demo", Services: []state.Service{
		{Name: "api", Running: true, StateRefs: []string{"db"}},
		{Name: "web", Running: true, DependsOn: []string{"api"}},
		{Name: "other", Running: true},
	}}
	w := ReduceWorld(WorldInput{Group: group, StateBranches: []state.StateBranchFact{{Name: "db", State: "unknown", Driver: "unknown", Detail: "cannot read metadata"}}})
	if len(w.Diagnosis.RootCauses) != 1 || w.Health != WorldDegraded {
		t.Fatalf("diagnosis: %+v", w.Diagnosis)
	}
	cause := w.Diagnosis.RootCauses[0]
	if cause.Service != "state:db" || !slices.Equal(cause.Impacted, []string{"api", "web"}) || cause.Command != "oberth state status --json" {
		t.Fatalf("unexpected cause: %+v", cause)
	}
	for _, s := range w.Services {
		if len(s.BlockedBy) > 0 {
			t.Fatalf("unverified block: %+v", s)
		}
	}
}
