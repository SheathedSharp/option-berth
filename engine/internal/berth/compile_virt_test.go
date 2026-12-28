package berth

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestCompileZeroConfigComposeNativeAndTrackedSQLite(t *testing.T) {
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	runGit("init", "-q", "-b", "feat/ui-polish")
	runGit("config", "user.name", "test")
	runGit("config", "user.email", "test@example.com")

	// Tracked SQLite file + monorepo frontend + nested deploy compose + static vite proxy.
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data", "notes.db"), []byte("sqlite-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "frontend"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "frontend", "package.json"), []byte(`{"scripts":{"dev":"vite --port 5173"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "frontend", "vite.config.ts"), []byte("export default { server: { proxy: { '/api': 'http://localhost:3000' } } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "deploy"), 0o755); err != nil {
		t.Fatal(err)
	}
	composeYAML := `
services:
  postgres:
    image: postgres:16
    container_name: fixed_pg
    ports:
      - "5432:5432"
    volumes:
      - pgdata:/var/lib/postgresql/data
  api:
    image: myapi:dev
    depends_on: [postgres]
    ports:
      - "3000:3000"
    environment:
      DATABASE_URL: postgres://user:pass@postgres:5432/app
`
	if err := os.WriteFile(filepath.Join(dir, "deploy", "docker-compose.yml"), []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "data/notes.db")
	runGit("commit", "-q", "-m", "init")

	prevRunner := composeConfigRunner
	composeConfigRunner = func(_ context.Context, _, _ string) ([]byte, error) {
		return nil, os.ErrNotExist // force raw YAML fallback deterministically
	}
	t.Cleanup(func() { composeConfigRunner = prevRunner })

	graph, err := Compile(context.Background(), dir)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if graph.Slug != "feat-ui-polish" {
		t.Fatalf("Slug = %q, want feat-ui-polish", graph.Slug)
	}
	if graph.ComposeFile != "deploy/docker-compose.yml" {
		t.Fatalf("ComposeFile = %q, want deploy/docker-compose.yml", graph.ComposeFile)
	}

	nodesByName := map[string]GraphNode{}
	for _, n := range graph.Nodes {
		nodesByName[n.Name] = n
	}
	if _, ok := nodesByName["postgres"]; !ok || !nodesByName["postgres"].Stateful || nodesByName["postgres"].StateDriver != "postgres" {
		t.Fatalf("postgres node missing or not stateful: %+v", nodesByName["postgres"])
	}
	if _, ok := nodesByName["api"]; !ok {
		t.Fatalf("api node missing: %+v", graph.Nodes)
	}
	if fe, ok := nodesByName["frontend"]; !ok || fe.Framework != "vite" || len(fe.Ports) != 1 || fe.Ports[0].HostPort != 5173 {
		t.Fatalf("frontend native node = %+v, want vite:5173", fe)
	}

	foundTrackedDB := false
	for _, m := range graph.StateMounts {
		if m.TrackedByGit && m.Driver == "sqlite" && strings.HasSuffix(m.TargetPath, "data/notes.db") {
			foundTrackedDB = true
		}
	}
	if !foundTrackedDB {
		t.Fatalf("tracked SQLite mount not discovered: %+v", graph.StateMounts)
	}
	if len(graph.StaticRefs) != 1 || graph.StaticRefs[0].Port != 3000 || graph.StaticRefs[0].Rewritable {
		t.Fatalf("StaticRefs = %+v, want non-rewritable vite.config.ts port 3000", graph.StaticRefs)
	}
}

func TestVirtualizeComposeIsolatesNamesPortsVolumesShieldAndBorrowsParentDB(t *testing.T) {
	resolvedJSON := []byte(`{
		"name": "demo",
		"services": {
			"db": {
				"image": "postgres:16",
				"container_name": "demo_postgres",
				"ports": [{"published": "5432", "target": 5432, "protocol": "tcp"}],
				"volumes": [{"type": "volume", "source": "pgdata", "target": "/var/lib/postgresql/data"}]
			},
			"api": {
				"image": "demo/api:latest",
				"container_name": "demo_api",
				"depends_on": {"db": {"condition": "service_started"}},
				"ports": [{"published": "3000", "target": 3000, "protocol": "tcp"}],
				"environment": {
					"DATABASE_URL": "postgres://app:pw@db:5432/demo",
					"PUBLIC_URL": "http://localhost:3000",
					"DB_HOST": "db",
					"DB_PORT": "5432"
				},
				"volumes": [
					{"type": "bind", "source": "/repo/data/notes.db", "target": "/app/data/notes.db"}
				]
			}
		},
		"volumes": {
			"pgdata": {}
		}
	}`)

	res, err := VirtualizeCompose(resolvedJSON, VirtualizeOptions{
		WorktreeID:        "wt_peer12345678",
		RepoRoot:          "/repo",
		ProjectName:       "berth-wt_peer12345678",
		NodeModes:         map[string]NodeMode{"db": ModeBorrow, "api": ModeIsolate},
		PortRemap:         map[int]int{3000: 13000},
		BorrowedEndpoints: map[string]int{"db": 15432},
		BorrowedOrigPorts: map[string]int{"db": 5432},
		ShieldRedirects:   map[string]string{"/repo/data/notes.db": "/berth/shield/notes.db"},
	})
	if err != nil {
		t.Fatalf("VirtualizeCompose: %v", err)
	}
	if len(res.BorrowedNodes) != 1 || res.BorrowedNodes[0] != "db" {
		t.Fatalf("BorrowedNodes = %v, want [db]", res.BorrowedNodes)
	}
	if len(res.ActiveNodes) != 1 || res.ActiveNodes[0] != "api" {
		t.Fatalf("ActiveNodes = %v, want [api]", res.ActiveNodes)
	}
	if res.RemappedPorts[3000] != 13000 {
		t.Fatalf("RemappedPorts = %+v, want 3000->13000", res.RemappedPorts)
	}
	if len(res.StrippedNames) != 1 || res.StrippedNames[0] != "api:demo_api" {
		t.Fatalf("StrippedNames = %v, want [api:demo_api]", res.StrippedNames)
	}

	var parsed map[string]any
	if err := yaml.Unmarshal(res.YAMLBytes, &parsed); err != nil {
		t.Fatalf("output YAML invalid: %v\n%s", err, string(res.YAMLBytes))
	}
	if _, hasTopName := parsed["name"]; hasTopName {
		t.Fatalf("top-level name should be stripped: %s", string(res.YAMLBytes))
	}
	svcs := parsed["services"].(map[string]any)
	if _, hasDB := svcs["db"]; hasDB {
		t.Fatalf("borrowed db service should be omitted from peer compose stack")
	}
	api := svcs["api"].(map[string]any)
	if _, hasCName := api["container_name"]; hasCName {
		t.Fatalf("api container_name must be stripped")
	}
	if _, hasDeps := api["depends_on"]; hasDeps {
		t.Fatalf("depends_on referencing only borrowed service must be pruned")
	}
	env := api["environment"].(map[string]any)
	if env["DATABASE_URL"] != "postgres://app:pw@host.docker.internal:15432/demo" {
		t.Fatalf("DATABASE_URL = %v", env["DATABASE_URL"])
	}
	if env["PUBLIC_URL"] != "http://localhost:13000" {
		t.Fatalf("PUBLIC_URL = %v", env["PUBLIC_URL"])
	}
	if env["DB_HOST"] != "host.docker.internal" || env["DB_PORT"] != "15432" {
		t.Fatalf("DB_HOST/DB_PORT = %v / %v", env["DB_HOST"], env["DB_PORT"])
	}
	vols := api["volumes"].([]any)
	vol0 := vols[0].(map[string]any)
	if vol0["source"] != "/berth/shield/notes.db" {
		t.Fatalf("bind mount not redirected to shield: %+v", vol0)
	}
	topVols := parsed["volumes"].(map[string]any)
	pgVol := topVols["pgdata"].(map[string]any)
	if pgVol["name"] != "berth-wt_peer12345678_pgdata" {
		t.Fatalf("isolated volume name = %v", pgVol["name"])
	}
}

func TestVirtualizeComposeIsolatesNetworksAndRemapsOverlappingIPAMSubnet(t *testing.T) {
	// Mirrors sinamics/ztnet: static /29 IPAM subnet + management CIDR env var + static ipv4_address.
	resolvedJSON := []byte(`{
		"name": "sinamics-ztnet-peer",
		"networks": {
			"app-network": {
				"name": "sinamics-ztnet-peer_app-network",
				"driver": "bridge",
				"ipam": {
					"driver": "default",
					"config": [
						{"subnet": "172.31.255.0/29", "gateway": "172.31.255.1"}
					]
				}
			}
		},
		"services": {
			"zerotier": {
				"image": "zyclonite/zerotier:1.14.2",
				"environment": {
					"ZT_ALLOW_MANAGEMENT_FROM": "172.31.255.0/29",
					"PEER_TARGET": "172.31.255.3"
				},
				"networks": {
					"app-network": {
						"ipv4_address": "172.31.255.3"
					}
				}
			}
		}
	}`)

	res, err := VirtualizeCompose(resolvedJSON, VirtualizeOptions{
		WorktreeID:  "wt_peer999",
		RepoRoot:    "/repo",
		ProjectName: "berth-wt_peer999",
		UsedSubnets: []string{"172.17.0.0/16", "172.31.255.0/29"},
	})
	if err != nil {
		t.Fatalf("VirtualizeCompose: %v", err)
	}
	newCIDR := res.RemappedSubnets["172.31.255.0/29"]
	if newCIDR == "" || newCIDR == "172.31.255.0/29" {
		t.Fatalf("expected overlapping subnet remapped, got %+v", res.RemappedSubnets)
	}
	if !strings.HasSuffix(newCIDR, "/29") {
		t.Fatalf("expected preserved /29 prefix length, got %q", newCIDR)
	}

	var parsed map[string]any
	if err := yaml.Unmarshal(res.YAMLBytes, &parsed); err != nil {
		t.Fatalf("invalid yaml: %v", err)
	}
	nets := parsed["networks"].(map[string]any)
	appNet := nets["app-network"].(map[string]any)
	if appNet["name"] != "berth-wt_peer999_app-network" {
		t.Fatalf("network name = %v, want berth-wt_peer999_app-network", appNet["name"])
	}
	ipamCfg := appNet["ipam"].(map[string]any)["config"].([]any)[0].(map[string]any)
	if ipamCfg["subnet"] != newCIDR {
		t.Fatalf("subnet = %v, want %s", ipamCfg["subnet"], newCIDR)
	}
	if ipamCfg["gateway"] != "10.200.0.1" {
		t.Fatalf("gateway = %v, want 10.200.0.1", ipamCfg["gateway"])
	}
	zt := parsed["services"].(map[string]any)["zerotier"].(map[string]any)
	ztNet := zt["networks"].(map[string]any)["app-network"].(map[string]any)
	if ztNet["ipv4_address"] != "10.200.0.3" {
		t.Fatalf("ipv4_address = %v, want 10.200.0.3", ztNet["ipv4_address"])
	}
	env := zt["environment"].(map[string]any)
	if env["ZT_ALLOW_MANAGEMENT_FROM"] != newCIDR {
		t.Fatalf("ZT_ALLOW_MANAGEMENT_FROM = %v, want %s", env["ZT_ALLOW_MANAGEMENT_FROM"], newCIDR)
	}
	if env["PEER_TARGET"] != "10.200.0.3" {
		t.Fatalf("PEER_TARGET = %v, want 10.200.0.3", env["PEER_TARGET"])
	}
}
