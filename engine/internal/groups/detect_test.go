package groups

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeAt(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func requireDeclared(t *testing.T, got, want []Declared) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Detect = %#v, want %#v", got, want)
	}
}

func TestDetectNodeScript(t *testing.T) {
	for _, tc := range []struct {
		name, scripts, lock, wantName, wantCmd, wantSource string
	}{
		{"dev with npm", `{"dev":"vite","build":"vite build"}`, "", "dev", "npm run dev", "package.json (scripts.dev)"},
		{"start when there is no dev", `{"start":"node server.js"}`, "", "start", "npm run start", "package.json (scripts.start)"},
		{"dev wins over start", `{"start":"node server.js","dev":"vite"}`, "", "dev", "npm run dev", "package.json (scripts.dev)"},
		{"pnpm from the lockfile", `{"dev":"vite"}`, "pnpm-lock.yaml", "dev", "pnpm run dev", "package.json (scripts.dev)"},
		{"yarn from the lockfile", `{"dev":"vite"}`, "yarn.lock", "dev", "yarn run dev", "package.json (scripts.dev)"},
		{"bun from the lockfile", `{"dev":"vite"}`, "bun.lock", "dev", "bun run dev", "package.json (scripts.dev)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.lock != "" {
				writeAt(t, dir, tc.lock, "")
			}
			writeAt(t, dir, "package.json", `{"scripts":`+tc.scripts+`}`)
			requireDeclared(t, Detect(dir), []Declared{{
				Name: tc.wantName, Cmd: tc.wantCmd, Source: tc.wantSource,
			}})
		})
	}
}

func TestDetectIgnoresAPackageWithNothingToRun(t *testing.T) {
	dir := t.TempDir()
	writeAt(t, dir, "package.json", `{"scripts":{"build":"tsc","test":"vitest"}}`)
	requireDeclared(t, Detect(dir), nil)
	writeAt(t, dir, "package.json", "not json at all")
	requireDeclared(t, Detect(dir), nil)
}

func TestDetectCompose(t *testing.T) {
	dir := t.TempDir()
	writeAt(t, dir, "compose.yaml", `
services:
  frontend:
    image: nginx:alpine
    ports: ["8081:80"]
    depends_on: [backend]
  backend:
    image: ghcr.io/acme/api:2
    ports:
      - "127.0.0.1:8100:8100"
  postgres:
    image: postgres:16
    ports:
      - target: 5432
        published: 5433
  worker:
    image: busybox:1.36
  probe:
    image: probe
    ports: ["9001"]
  redis:
    image: redis:7
    ports: ["${CACHE_PORT:-6391}:6379"]
`)
	requireDeclared(t, Detect(dir), []Declared{
		{Name: "backend", Cmd: "docker compose up backend", Port: 8100, Source: "compose.yaml"},
		{Name: "frontend", Cmd: "docker compose up frontend", Port: 8081, Source: "compose.yaml"},
		{Name: "postgres", Cmd: "docker compose up postgres", Port: 5433, Source: "compose.yaml"},
		{Name: "probe", Cmd: "docker compose up probe", Source: "compose.yaml"},
		{Name: "redis", Cmd: "docker compose up redis", Port: 6391, Source: "compose.yaml"},
		{Name: "worker", Cmd: "docker compose up worker", Source: "compose.yaml"},
	})
}

func TestDetectPrefersTheComposeFileComposeWouldUse(t *testing.T) {
	dir := t.TempDir()
	writeAt(t, dir, "compose.yaml", "services:\n  first:\n    image: a\n")
	writeAt(t, dir, "docker-compose.yml", "services:\n  second:\n    image: b\n")
	requireDeclared(t, Detect(dir), []Declared{
		{Name: "first", Cmd: "docker compose up first", Source: "compose.yaml"},
	})
}

// A declaration is material for whoever writes the file, never a service: it
// shows up in the comment block with its source, and the list stays empty.
func TestDeclarationsAreCommentMaterial(t *testing.T) {
	dir := mkdir(t, tempTree(t), "shop")
	writeAt(t, dir, "compose.yaml", "services:\n  db:\n    image: postgres\n    ports: [\"5432:5432\"]\n")
	writeAt(t, dir, "package.json", `{"scripts":{"dev":"vite"}}`)

	declared := Detect(dir)
	requireDeclared(t, declared, []Declared{
		{Name: "dev", Cmd: "npm run dev", Source: "package.json (scripts.dev)"},
		{Name: "db", Cmd: "docker compose up db", Port: 5432, Source: "compose.yaml"},
	})

	cfg := Propose(dir, nil, nil)
	if cfg.Name != "shop" || cfg.Path != filepath.Join(dir, ConfigName) || cfg.Dir != dir {
		t.Fatalf("Propose = name %q dir %q path %q, want shop in %s", cfg.Name, cfg.Dir, cfg.Path, dir)
	}
	if cfg.Services != nil || cfg.Candidates != nil {
		t.Fatalf("Propose started with services %#v candidates %#v, want nil", cfg.Services, cfg.Candidates)
	}

	cfg.Declared = declared
	data, err := Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	out := string(data)
	parsed, err := Parse(filepath.Join(dir, ConfigName), data)
	if err != nil {
		t.Fatalf("the file does not load: %v\n%s", err, out)
	}
	if parsed.Name != "shop" || len(parsed.Services) != 0 || parsed.Declared != nil {
		t.Errorf("parsed name=%q services=%#v declared=%#v; want shop, no services, declarations not loaded",
			parsed.Name, parsed.Services, parsed.Declared)
	}
	for _, want := range []string{
		"name: shop\nservices: []\n",
		"# Stated by this project's own files. A command, but again not a declaration:\n# a compose service is one line of somebody else's file, and copying it up is\n# your call — `docker compose up <one service>` starts that service's\n# dependencies too, and those may be services you declare yourself.\n#\n#   dev  npm run dev  [package.json (scripts.dev)]\n#   db   docker compose up db  —  port 5432  [compose.yaml]\n#\n# Nothing was listening inside this project when this file was written.\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing from the generated file:\n%s", want, out)
		}
	}
}

// TestUsesAssignedPorts: the CLI asks this before handing a file to a runtime service,
// because one that predates the format parses it and blames the file.
func TestUsesAssignedPorts(t *testing.T) {
	type assignedCase struct {
		what string
		cfg  *Config
		want bool
	}
	cases := []assignedCase{
		{"a fixed port", &Config{Services: []Service{{Name: "db", Cmd: "postgres", Port: 5432}}}, false},
		{"an auto port", &Config{Services: []Service{{Name: "api", PortAuto: true}}}, true},
		{"an env block", &Config{Services: []Service{{Name: "api", Env: map[string]string{"A": "b"}}}}, true},
		{"a ${port} in cmd", &Config{Services: []Service{{Name: "api", Cmd: "api --port ${port}"}}}, true},
		{"a ${port} in prepare", &Config{Services: []Service{{Name: "api", Prepare: "build --port ${port}"}}}, true},
		{"an empty file", &Config{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.what, func(t *testing.T) {
			if got := tc.cfg.UsesAssignedPorts(); got != tc.want {
				t.Errorf("UsesAssignedPorts for %s = %v, want %v", tc.what, got, tc.want)
			}
		})
	}
}

func TestDetectProcfileAndInspectComposeHazards(t *testing.T) {
	dir := mkdir(t, tempTree(t), "multi-stack")
	writeAt(t, dir, "Procfile", "# comment\napi: python3 -u api.py\nworker: python3 -u worker.py\n")
	writeAt(t, dir, "compose.yaml", "services:\n  redis:\n    image: redis:7\n    container_name: fixed_redis\n    ports: [\"6379:6379\"]\n")

	declared := Detect(dir)
	requireDeclared(t, declared, []Declared{
		{Name: "redis", Cmd: "docker compose up redis", Port: 6379, Source: "compose.yaml"},
		{Name: "api", Cmd: "python3 -u api.py", Source: "Procfile"},
		{Name: "worker", Cmd: "python3 -u worker.py", Source: "Procfile"},
	})

	hazards := InspectComposeHazards(dir)
	if len(hazards) != 1 || hazards[0].Kind != "hardcoded_container_name" || hazards[0].Service != "redis" {
		t.Fatalf("hazards = %+v, want hardcoded_container_name for redis", hazards)
	}
}

func TestInspectComposeHazardsFlagsLinkedWorktreeFixedPorts(t *testing.T) {
	base := tempTree(t)
	mainRepo := mkdir(t, base, "app")
	wtGitDir := mkdir(t, mainRepo, ".git", "worktrees", "peer")
	writeAt(t, wtGitDir, "commondir", "../..\n")
	peerDir := mkdir(t, base, "app-peer")
	writeAt(t, peerDir, ".git", "gitdir: "+wtGitDir+"\n")
	writeAt(t, peerDir, "docker-compose.yml", "services:\n  web:\n    image: nginx\n    container_name: app_web\n    ports:\n      - \"8080:80\"\n")

	hazards := InspectComposeHazards(peerDir)
	if len(hazards) != 2 {
		t.Fatalf("hazards = %+v, want hardcoded_container_name and linked_worktree_fixed_port", hazards)
	}
	if hazards[0].Kind != "hardcoded_container_name" || hazards[1].Kind != "linked_worktree_fixed_port" {
		t.Fatalf("unexpected hazard kinds: %+v", hazards)
	}
}

func TestDetectAndInspectNestedComposeFile(t *testing.T) {
	dir := mkdir(t, tempTree(t), "nested-stack")
	deployDir := mkdir(t, dir, "deploy")
	writeAt(t, deployDir, "docker-compose.yml", `
services:
  app:
    image: app:latest
    container_name: fixed_app
    ports:
      - "3000:3000"
      - "9993:9993/udp"
`)
	// Noise inside examples/ must not win over deploy/.
	exDir := mkdir(t, dir, "examples")
	writeAt(t, exDir, "compose.yaml", "services:\n  demo:\n    image: demo\n")

	if !HasComposeFile(dir) {
		t.Fatal("HasComposeFile(dir) = false, want true for deploy/docker-compose.yml")
	}
	requireDeclared(t, Detect(dir), []Declared{
		{Name: "app", Cmd: "docker compose -f deploy/docker-compose.yml up app", Port: 3000, Source: "deploy/docker-compose.yml"},
	})
	ports := ComposePublishedPorts(dir)
	wantPorts := []ComposePortSpec{
		{Service: "app", Port: 3000, Source: "deploy/docker-compose.yml"},
		{Service: "app", Port: 9993, Source: "deploy/docker-compose.yml"},
	}
	if !reflect.DeepEqual(ports, wantPorts) {
		t.Fatalf("ComposePublishedPorts = %+v, want %+v", ports, wantPorts)
	}
	hazards := InspectComposeHazards(dir)
	if len(hazards) != 1 || hazards[0].Kind != "hardcoded_container_name" || hazards[0].Source != "deploy/docker-compose.yml" {
		t.Fatalf("hazards = %+v, want hardcoded_container_name from deploy/docker-compose.yml", hazards)
	}
}
