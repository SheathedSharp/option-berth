package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

func TestObserveWorktreeComposeFactsSurfacesLocalAndSiblingContainers(t *testing.T) {
	base := groups.Canonical(t.TempDir())
	mainDir := filepath.Join(base, "repo")
	peerDir := filepath.Join(base, "repo-peer")
	unrelatedDir := filepath.Join(base, "other-repo")
	if err := os.MkdirAll(filepath.Join(mainDir, ".git", "worktrees", "peer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".git", "worktrees", "peer", "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(peerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(peerDir, ".git"), []byte("gitdir: "+filepath.Join(mainDir, ".git", "worktrees", "peer")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unrelatedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	compose := "services:\n  web:\n    image: nginx\n    container_name: app_web\n    ports: [\"8080:80\"]\n"
	if err := os.WriteFile(filepath.Join(mainDir, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(peerDir, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}

	prev := listDockerContainers
	listDockerContainers = func(_ context.Context) ([]docker.ObservedContainer, error) {
		return []docker.ObservedContainer{
			{
				Name:              "app_web",
				Image:             "nginx",
				Ports:             []int{8080},
				ComposeService:    "web",
				ComposeProject:    "oe-repo-123",
				ComposeWorkingDir: mainDir,
			},
			{
				Name:              "peer_api",
				Image:             "node:20",
				Ports:             []int{9090},
				ComposeService:    "api",
				ComposeProject:    "oe-peer-456",
				ComposeWorkingDir: peerDir,
			},
			{
				Name:              "unrelated_db",
				Image:             "postgres:16",
				Ports:             []int{5432},
				ComposeService:    "db",
				ComposeProject:    "other",
				ComposeWorkingDir: unrelatedDir,
			},
		}, nil
	}
	t.Cleanup(func() { listDockerContainers = prev })

	// Inspecting from peerDir sees peer_api as worktree, app_web as sibling_worktree,
	// and never leaks unrelated_db.
	containers, hazards := observeWorktreeComposeFacts(context.Background(), peerDir, nil)
	if len(containers) != 2 {
		t.Fatalf("containers = %+v, want 2 (sibling + worktree)", containers)
	}
	scopes := map[string]string{}
	for _, c := range containers {
		scopes[c.Name] = c.Scope
	}
	if scopes["app_web"] != "sibling_worktree" || scopes["peer_api"] != "worktree" {
		t.Fatalf("unexpected container scopes: %+v", scopes)
	}
	if len(hazards) != 2 {
		t.Fatalf("hazards = %+v, want hardcoded_container_name + linked_worktree_fixed_port", hazards)
	}

	guidance := composeObservationGuidance(true, true, []mcp.DeclaredCandidate{{Name: "web"}}, containers, nil, hazards)
	for _, want := range []string{"External Docker Compose container(s)", "Sibling worktree", "Compose collision hazard(s)"} {
		if !strings.Contains(guidance, want) {
			t.Fatalf("guidance missing %q: %s", want, guidance)
		}
	}
	if strings.Contains(guidance, "oberth init") || strings.Contains(guidance, "Draft oberth.yaml") {
		t.Fatalf("Compose repo guidance must not push authoring oberth.yaml: %s", guidance)
	}

	// Claimed worktree ports are filtered out so managed services are not duplicated.
	claimed := map[int]struct{}{9090: {}}
	filtered, _ := observeWorktreeComposeFacts(context.Background(), peerDir, claimed)
	if len(filtered) != 1 || filtered[0].Name != "app_web" {
		t.Fatalf("expected claimed worktree container filtered out, got %+v", filtered)
	}
}

func TestInspectSurfacesExitedContainersAndExternalPortConflicts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	root := groups.Canonical(t.TempDir())
	initGit(t, root)
	compose := "services:\n  ztnet:\n    image: ztnet:latest\n    ports:\n      - \"3000:3000\"\n  postgres:\n    image: postgres:16\n    ports:\n      - \"5432:5432\"\n"
	if err := os.WriteFile(filepath.Join(root, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}

	prevDocker := listDockerContainers
	listDockerContainers = func(_ context.Context) ([]docker.ObservedContainer, error) {
		return []docker.ObservedContainer{
			{
				Name:              "ztnet",
				Image:             "ztnet:latest",
				State:             "exited",
				Status:            "Exited (137) 5 seconds ago",
				ComposeService:    "ztnet",
				ComposeProject:    "oe-ztnet",
				ComposeWorkingDir: root,
			},
			{
				Name:              "postgres",
				Image:             "postgres:16",
				State:             "running",
				Status:            "Up 2 minutes",
				Ports:             []int{5432},
				ComposeService:    "postgres",
				ComposeProject:    "oe-ztnet",
				ComposeWorkingDir: root,
			},
		}, nil
	}
	t.Cleanup(func() { listDockerContainers = prevDocker })

	prevScan := scanPorts
	prevProbe := scanProbe
	scanPorts = func() ([]ports.ListeningPort, string, error) {
		return []ports.ListeningPort{
			{
				Port:        3000,
				PID:         206,
				Process:     "python3",
				Command:     "python3 -m http.server 3000",
				Cwd:         "/tmp/squatter",
				BindAddress: "127.0.0.1",
				IPVersion:   "ipv4",
				Type:        ports.PortTypeUser,
			},
			{
				Port:        5432,
				PID:         901,
				Process:     "docker-proxy",
				BindAddress: "0.0.0.0",
				IPVersion:   "ipv4",
				Type:        ports.PortTypeDocker,
			},
		}, "test", nil
	}
	scanProbe = func(context.Context) ports.ProbeResult {
		return ports.ProbeResult{State: ports.ObservationObservable}
	}
	t.Cleanup(func() {
		scanPorts = prevScan
		scanProbe = prevProbe
	})

	backend := newCmdMCPBackend(true)
	snap, err := backend.Inspect(context.Background(), mcp.InspectRequest{WorktreeRoot: root})
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if len(snap.ExternalContainers) != 2 {
		t.Fatalf("ExternalContainers = %+v, want exited ztnet + running postgres", snap.ExternalContainers)
	}
	if snap.ExternalContainers[0].Name != "ztnet" || snap.ExternalContainers[0].State != "exited" {
		t.Fatalf("expected exited ztnet surfaced first, got %+v", snap.ExternalContainers[0])
	}
	// Port 5432 is owned by this worktree's running postgres container (not a conflict);
	// port 3000 is squatted by external_host python3 PID 206.
	if len(snap.PortConflicts) != 1 {
		t.Fatalf("PortConflicts = %+v, want exactly 1 conflict on port 3000", snap.PortConflicts)
	}
	pc := snap.PortConflicts[0]
	if pc.Port != 3000 || pc.Service != "ztnet" || pc.HolderPID != 206 || pc.HolderScope != "external_host" || !strings.Contains(pc.HolderCmd, "python3") {
		t.Fatalf("unexpected PortConflict: %+v", pc)
	}
	if snap.World.Health != runtimecore.WorldBroken {
		t.Fatalf("World.Health = %q, want broken", snap.World.Health)
	}
	if snap.World.Diagnosis.Healthy {
		t.Fatalf("World.Diagnosis.Healthy = true, want false")
	}
	if len(snap.World.Diagnosis.RootCauses) != 2 {
		t.Fatalf("RootCauses = %+v, want port conflict + exited container", snap.World.Diagnosis.RootCauses)
	}
	if strings.Contains(snap.Guidance, "oberth init") || strings.Contains(snap.Guidance, "Draft oberth.yaml") {
		t.Fatalf("Compose fault guidance must not tell agent to author oberth.yaml: %s", snap.Guidance)
	}

	// Verify CLI status --json produces the exact same unified facts.
	doc, err := buildStatusDocumentWith(context.Background(), root, false, nil, true)
	if err != nil {
		t.Fatalf("buildStatusDocumentWith failed: %v", err)
	}
	if len(doc.PortConflicts) != 1 || doc.PortConflicts[0].Port != 3000 {
		t.Fatalf("status doc PortConflicts = %+v, want port 3000", doc.PortConflicts)
	}
	if doc.Diagnosis == nil || doc.Diagnosis.Healthy {
		t.Fatalf("status doc Diagnosis = %+v, want unhealthy diagnosis", doc.Diagnosis)
	}
}

func TestExecLogsReadsWorktreeExternalComposeContainerLogs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	base := groups.Canonical(t.TempDir())
	mainDir := filepath.Join(base, "app")
	peerDir := filepath.Join(base, "app-peer")
	if err := os.MkdirAll(filepath.Join(mainDir, ".git", "worktrees", "peer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".git", "worktrees", "peer", "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(peerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(peerDir, ".git"), []byte("gitdir: "+filepath.Join(mainDir, ".git", "worktrees", "peer")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	compose := "services:\n  enclosed:\n    image: enclosed:latest\n    ports:\n      - \"8787:8787\"\n"
	if err := os.WriteFile(filepath.Join(mainDir, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(peerDir, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}

	prevList := listDockerContainers
	prevLogs := fetchDockerContainerLogs
	listDockerContainers = func(_ context.Context) ([]docker.ObservedContainer, error) {
		return []docker.ObservedContainer{
			{
				Name:              "oe-enclosed-1",
				Image:             "enclosed:latest",
				State:             "exited",
				Status:            "Exited (137) 12 seconds ago",
				ComposeService:    "enclosed",
				ComposeProject:    "oe-enclosed",
				ComposeWorkingDir: mainDir,
			},
		}, nil
	}
	fetchDockerContainerLogs = func(_ context.Context, name string, _ int) ([]byte, error) {
		if name != "oe-enclosed-1" {
			t.Fatalf("unexpected container name %q", name)
		}
		return []byte("booting server\nError: listen EADDRINUSE: address already in use 0.0.0.0:8787\nshutting down\n"), nil
	}
	t.Cleanup(func() {
		listDockerContainers = prevList
		fetchDockerContainerLogs = prevLogs
	})

	backend := newCmdMCPBackend(true)
	tailSnap, err := backend.Logs(context.Background(), mcp.LogsRequest{
		WorktreeRoot: mainDir,
		Service:      "enclosed",
		Run:          "current",
		Mode:         "tail",
		Lines:        2,
	})
	if err != nil {
		t.Fatalf("backend.Logs(tail) failed: %v", err)
	}
	if tailSnap.Source != "docker:oe-enclosed-1" || tailSnap.Status != "exited" || !tailSnap.Truncated || len(tailSnap.Lines) != 2 {
		t.Fatalf("tailSnap = %+v, want docker:oe-enclosed-1 exited truncated 2 lines", tailSnap)
	}

	errSnap, err := backend.Logs(context.Background(), mcp.LogsRequest{
		WorktreeRoot: mainDir,
		Service:      "enclosed",
		Run:          "current",
		Mode:         "first_error",
	})
	if err != nil {
		t.Fatalf("backend.Logs(first_error) failed: %v", err)
	}
	if errSnap.FirstError == nil || !strings.Contains(errSnap.FirstError.Text, "EADDRINUSE") {
		t.Fatalf("first_error = %+v, want EADDRINUSE line", errSnap.FirstError)
	}

	// Sibling worktree must NOT resolve mainDir's container under peerDir's logs.
	if _, peerErr := backend.Logs(context.Background(), mcp.LogsRequest{
		WorktreeRoot: peerDir,
		Service:      "enclosed",
		Run:          "current",
		Mode:         "tail",
	}); peerErr == nil {
		t.Fatal("expected not_found when reading sibling worktree's container from peerDir")
	}
}
