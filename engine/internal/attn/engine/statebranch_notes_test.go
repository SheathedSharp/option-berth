package attnengine

import (
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func TestAttentionTracksAndResolvesStateBranchRootCause(t *testing.T) {
	home := t.TempDir()
	wtRoot := "/repo/wt-state-attn"
	cfg := "/repo/wt-state-attn/oberth.yaml"
	pAPI := 8081
	runAPI := "r1"
	pidAPI := 42
	healthPath := "/healthz"

	eng := New(Options{Home: home})

	brokenWorld := runtimecore.ReduceWorld(runtimecore.WorldInput{
		ObservedAt: "2026-12-25T00:00:00Z",
		Group: state.Group{
			Name:       "shop@wt-state-attn",
			RootDir:    &wtRoot,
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
					HealthStatus: &state.Health{Status: state.HealthFail, Reason: "503 db down"},
				},
			},
		},
		Ports: []state.Port{
			{Port: pAPI, PID: pidAPI, Run: &state.Run{ID: runAPI, Group: "shop@wt-state-attn", Name: "api"}},
		},
		StateBranches: []state.StateBranchFact{
			{Name: "db", Driver: "postgres", Mode: "branch", Compute: "dedicated", State: "stopped", Detail: "child postgres exited"},
		},
	})

	eng.Observe(brokenWorld)
	doc, err := NoteStore{Home: home}.Load(wtRoot)
	if err != nil {
		t.Fatalf("Load notes after broken state branch: %v", err)
	}
	if len(doc.Notes) != 1 {
		t.Fatalf("notes count = %d, want 1 (%+v)", len(doc.Notes), doc.Notes)
	}
	if doc.Notes[0].Service != "state:db" || doc.Notes[0].Kind != runtimecore.DriftStateBranchBroken || doc.Notes[0].Status != NoteOpen {
		t.Fatalf("unexpected note: %+v", doc.Notes[0])
	}

	// Recover state branch and service health -> Attention auto-resolves the note.
	healthyWorld := runtimecore.ReduceWorld(runtimecore.WorldInput{
		ObservedAt: "2026-12-25T00:01:00Z",
		Group: state.Group{
			Name:       "shop@wt-state-attn",
			RootDir:    &wtRoot,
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
					HealthStatus: &state.Health{Status: state.HealthOK},
				},
			},
		},
		Ports: []state.Port{
			{Port: pAPI, PID: pidAPI, Run: &state.Run{ID: runAPI, Group: "shop@wt-state-attn", Name: "api"}},
		},
		StateBranches: []state.StateBranchFact{
			{Name: "db", Driver: "postgres", Mode: "branch", Compute: "dedicated", State: "running", PID: 900, Port: 55432},
		},
	})
	eng.Observe(healthyWorld)
	doc2, err := NoteStore{Home: home}.Load(wtRoot)
	if err != nil {
		t.Fatalf("Load notes after recovery: %v", err)
	}
	for _, n := range doc2.Notes {
		if n.Status == NoteOpen || n.Status == NoteDelivered {
			t.Fatalf("expected state:db note to auto-resolve, still active: %+v", n)
		}
	}
}
