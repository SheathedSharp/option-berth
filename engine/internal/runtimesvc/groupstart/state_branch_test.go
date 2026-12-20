package groupstart

import (
	"slices"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

func TestStateEnvVarsAndReferenceExpansion(t *testing.T) {
	bindings := map[string]map[string]string{
		"pg-main": {
			"url":  "postgres://127.0.0.1:41234/app",
			"port": "41234",
		},
		"blobs": {
			"dir": "/tmp/branches/wt_abc/blobs/data",
		},
	}
	got := stateEnvVars(bindings)
	if got["BERTH_STATE_PG_MAIN_URL"] != "postgres://127.0.0.1:41234/app" {
		t.Fatalf("BERTH_STATE_PG_MAIN_URL = %q", got["BERTH_STATE_PG_MAIN_URL"])
	}
	if got["BERTH_STATE_PG_MAIN_PORT"] != "41234" {
		t.Fatalf("BERTH_STATE_PG_MAIN_PORT = %q", got["BERTH_STATE_PG_MAIN_PORT"])
	}
	if got["BERTH_STATE_BLOBS_DIR"] != "/tmp/branches/wt_abc/blobs/data" {
		t.Fatalf("BERTH_STATE_BLOBS_DIR = %q", got["BERTH_STATE_BLOBS_DIR"])
	}

	c := &startCall{
		cfg: &groups.Config{Dir: t.TempDir()},
		book: &addressBook{
			worktree:      "wt_123456789abc",
			stateBindings: bindings,
		},
	}
	svc := groups.Service{
		Name: "api",
		Env: map[string]string{
			"DATABASE_URL": "${state.pg-main.url}",
			"DATA_DIR":     "${state.blobs.dir}",
		},
	}
	env, err := c.serviceEnv(svc, 8080, map[string]int{"api": 8080})
	if err != nil {
		t.Fatalf("serviceEnv failed: %v", err)
	}
	for _, want := range []string{
		"DATABASE_URL=postgres://127.0.0.1:41234/app",
		"DATA_DIR=/tmp/branches/wt_abc/blobs/data",
		"BERTH_STATE_PG_MAIN_URL=postgres://127.0.0.1:41234/app",
	} {
		if !slices.Contains(env, want) {
			t.Errorf("serviceEnv missing %q", want)
		}
	}
}
