package groups

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStateResourceParseValidateAndExpand(t *testing.T) {
	dir := t.TempDir()
	manifest := `name: checkout-demo
state:
  - name: pg
    driver: postgres
    mode: branch
    compute: dedicated
    source:
      url: postgres://localhost:5432/app
      config_file: ./config/postgresql.conf
    config_delta:
      max_connections: "40"
      log_statement: all
    budget:
      max_delta_bytes: 536870912
      idle_suspend: 30m
  - name: cache
    driver: redis
    mode: branch
    source:
      url: redis://127.0.0.1:6379/0
    config_delta:
      maxmemory: 64mb
  - name: blobs
    driver: fs
    mode: ephemeral
    options:
      seed_subdir: fixtures
  - name: custom_mq
    driver: command
    provider:
      exec: ./scripts/mq-branch.sh
services:
  - name: api
    cmd: ./bin/api --db ${state.pg.url} --port ${port}
    port: auto
    env:
      DATABASE_URL: ${state.pg.url}
      REDIS_URL: ${state.cache.url}
      BLOBS_DIR: ${state.blobs.dir}
      MQ_BROKER: ${state.custom_mq.broker_url}
`
	path := filepath.Join(dir, ConfigName)
	if err := os.WriteFile(path, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load valid state manifest failed: %v", err)
	}
	if !cfg.UsesStateBranches() {
		t.Fatal("UsesStateBranches() = false, want true")
	}
	if len(cfg.State) != 4 {
		t.Fatalf("len(State) = %d, want 4", len(cfg.State))
	}
	pg, ok := cfg.StateNamed("pg")
	if !ok || pg.EffectiveMode() != StateModeBranch || pg.EffectiveCompute() != StateComputeDedicated {
		t.Fatalf("pg = %+v", pg)
	}
	cache, ok := cfg.StateNamed("cache")
	if !ok || cache.EffectiveCompute() != StateComputeDedicated {
		t.Fatalf("cache default compute = %q, want dedicated", cache.EffectiveCompute())
	}
	blobs, ok := cfg.StateNamed("blobs")
	if !ok || blobs.EffectiveCompute() != StateComputeNone {
		t.Fatalf("blobs default compute = %q, want none", blobs.EffectiveCompute())
	}

	// Refs() must not confuse ${state.pg.url} with a service reference.
	if refs := Refs(cfg.Services[0].Cmd, "api"); len(refs) != 1 || refs[0] != "api" {
		t.Fatalf("Refs(cmd) = %v, want [api]", refs)
	}
	if refs := Refs(cfg.Services[0].Env["DATABASE_URL"], "api"); len(refs) != 0 {
		t.Fatalf("Refs(state ref) = %v, want []", refs)
	}

	expanded := Expand(cfg.Services[0].Cmd, Values{
		Self:  "api",
		Ports: map[string]int{"api": 4100},
		State: map[string]map[string]string{
			"pg": {"url": "postgres://127.0.0.1:55432/app"},
		},
	})
	want := "./bin/api --db postgres://127.0.0.1:55432/app --port 4100"
	if expanded != want {
		t.Fatalf("Expand = %q, want %q", expanded, want)
	}
	if !MatchesExpanded(cfg.Services[0].Cmd, expanded) {
		t.Fatalf("MatchesExpanded(%q, %q) = false, want true", cfg.Services[0].Cmd, expanded)
	}

	// Open provider binding keys (e.g. broker_url) must also expand.
	mq := Expand(cfg.Services[0].Env["MQ_BROKER"], Values{
		State: map[string]map[string]string{
			"custom_mq": {"broker_url": "nats://127.0.0.1:42222"},
		},
	})
	if mq != "nats://127.0.0.1:42222" {
		t.Fatalf("MQ_BROKER = %q, want nats://127.0.0.1:42222", mq)
	}

	// Schema must accept the complete state manifest as well.
	schema := compileManifestSchema(t)
	if err := validateManifestYAML(t, schema, manifest); err != nil {
		t.Fatalf("manifest schema refused valid state manifest: %v", err)
	}
}

func TestStateResourceValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "missing driver",
			yaml: "name: demo\nstate:\n  - name: db\n",
			want: "driver is required",
		},
		{
			name: "invalid mode",
			yaml: "name: demo\nstate:\n  - name: db\n    driver: fs\n    mode: clone\n",
			want: "must be one of branch, ephemeral, shared, readonly",
		},
		{
			name: "invalid compute",
			yaml: "name: demo\nstate:\n  - name: db\n    driver: fs\n    compute: serverless\n",
			want: "must be one of dedicated, shared, none",
		},
		{
			name: "command driver without exec",
			yaml: "name: demo\nstate:\n  - name: db\n    driver: command\n",
			want: "requires provider.exec",
		},
		{
			name: "negative budget",
			yaml: "name: demo\nstate:\n  - name: db\n    driver: fs\n    budget:\n      max_delta_bytes: -1\n",
			want: "must not be negative",
		},
		{
			name: "bad idle_suspend",
			yaml: "name: demo\nstate:\n  - name: db\n    driver: fs\n    budget:\n      idle_suspend: soon\n",
			want: "must be a positive duration",
		},
		{
			name: "collision with service name",
			yaml: "name: demo\nservices:\n  - name: db\n    cmd: echo hi\nstate:\n  - name: db\n    driver: fs\n",
			want: "already a service",
		},
		{
			name: "unknown state reference in env",
			yaml: "name: demo\nservices:\n  - name: api\n    cmd: echo hi\n    env:\n      DB: ${state.missing.url}\n",
			want: `names no state resource "missing"`,
		},
		{
			name: "state reference in health refused",
			yaml: "name: demo\nstate:\n  - name: db\n    driver: fs\nservices:\n  - name: api\n    cmd: echo hi\n    health:\n      command: curl ${state.db.url}\n",
			want: "state bindings are expanded in prepare, cmd and env only",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, ConfigName)
			if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestServiceStateRefsExtraction(t *testing.T) {
	svc := Service{
		Name:    "api",
		Prepare: "migrate --dir ${state.blobs.dir}",
		Cmd:     "./api --db ${state.pg.url}",
		Env: map[string]string{
			"REDIS_URL": "${state.cache.url}",
			"DB_BACKUP": "${state.pg.dsn}",
		},
	}
	want := []string{"blobs", "cache", "pg"}
	row := ServiceRow(svc)
	if len(row.StateRefs) != len(want) {
		t.Fatalf("StateRefs = %v, want %v", row.StateRefs, want)
	}
	for i := range want {
		if row.StateRefs[i] != want[i] {
			t.Fatalf("StateRefs[%d] = %q, want %q", i, row.StateRefs[i], want[i])
		}
	}

	plain := ServiceRow(Service{Name: "web", Cmd: "npm run dev"})
	if plain.StateRefs != nil {
		t.Fatalf("plain service StateRefs = %v, want nil", plain.StateRefs)
	}
}
