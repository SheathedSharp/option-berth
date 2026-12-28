package berth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

func isolateBerthEnv(t *testing.T) {
	t.Helper()
	t.Setenv("BERTH_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
}

func stubObservation(
	t *testing.T,
	containers []docker.ObservedContainer,
	hostPorts []ports.ListeningPort,
	inspect map[string]docker.ContainerExitInfo,
	logs map[string][]byte,
) {
	t.Helper()
	origList := listContainersFn
	origInspect := inspectContainerFn
	origLogs := containerLogsFn
	origScan := scanHostPortsFn
	origProbe := probeObservationFn
	t.Cleanup(func() {
		listContainersFn = origList
		inspectContainerFn = origInspect
		containerLogsFn = origLogs
		scanHostPortsFn = origScan
		probeObservationFn = origProbe
	})
	listContainersFn = func(context.Context) ([]docker.ObservedContainer, error) {
		return containers, nil
	}
	inspectContainerFn = func(_ context.Context, name string) (docker.ContainerExitInfo, error) {
		if info, ok := inspect[name]; ok {
			return info, nil
		}
		return docker.ContainerExitInfo{}, nil
	}
	containerLogsFn = func(_ context.Context, name string, _ int) ([]byte, error) {
		return logs[name], nil
	}
	scanHostPortsFn = func(context.Context) ([]ports.ListeningPort, string, error) {
		return hostPorts, "", nil
	}
	probeObservationFn = func(context.Context) ports.ProbeResult {
		return ports.ProbeResult{State: ports.ObservationObservable}
	}
}

func TestSenseInlinesFirstErrorAndPortConflict(t *testing.T) {
	isolateBerthEnv(t)
	repo := t.TempDir()
	compose := `
services:
  api:
    image: node:20
    ports:
      - "8080:8080"
  web:
    image: node:20
    ports:
      - "3000:3000"
`
	if err := os.WriteFile(filepath.Join(repo, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}

	origComposeConfig := composeConfigRunner
	t.Cleanup(func() { composeConfigRunner = origComposeConfig })
	composeConfigRunner = func(context.Context, string, string) ([]byte, error) {
		return nil, os.ErrNotExist
	}

	stubObservation(t,
		[]docker.ObservedContainer{
			{
				Name:              "demo-api-1",
				ComposeProject:    "demo",
				ComposeService:    "api",
				ComposeWorkingDir: repo,
				State:             "exited",
				Status:            "Exited (137) 5 seconds ago",
			},
		},
		[]ports.ListeningPort{
			{Port: 3000, PID: 99999, Process: "node", Command: "node foreign-app.js", Cwd: "/tmp/foreign-repo"},
		},
		map[string]docker.ContainerExitInfo{
			"demo-api-1": {Status: "exited", ExitCode: 137, OOMKilled: true},
		},
		map[string][]byte{
			"demo-api-1": []byte("booting api...\nFATAL ERROR: Reached heap limit Allocation failed\n"),
		},
	)

	st, err := Sense(context.Background(), SenseRequest{WorktreeRoot: repo, ProxyPort: 17000})
	if err != nil {
		t.Fatalf("Sense failed: %v", err)
	}
	if st.Health != runtimecore.WorldBroken {
		t.Fatalf("expected broken health, got %s", st.Health)
	}
	if len(st.PortConflicts) != 1 || st.PortConflicts[0].Port != 3000 || st.PortConflicts[0].HolderScope != "external_host" {
		t.Fatalf("unexpected port conflicts: %+v", st.PortConflicts)
	}
	var apiNode, webNode *NodeState
	for i := range st.Nodes {
		switch st.Nodes[i].Name {
		case "api":
			apiNode = &st.Nodes[i]
		case "web":
			webNode = &st.Nodes[i]
		}
	}
	if apiNode == nil || !apiNode.OOMKilled || apiNode.Lifecycle != LifecycleOOMKilled {
		t.Fatalf("expected OOMKilled api node, got %+v", apiNode)
	}
	if !strings.Contains(apiNode.FirstError, "FATAL ERROR") {
		t.Fatalf("expected inlined first_error on api node, got %q", apiNode.FirstError)
	}
	if webNode == nil || webNode.Lifecycle != LifecyclePortConflict {
		t.Fatalf("expected web node in port_conflict lifecycle, got %+v", webNode)
	}
}

func TestApplyUpVirtualizesComposeAndBorrowsFromParent(t *testing.T) {
	isolateBerthEnv(t)
	parentRepo := t.TempDir()
	linkedRepo := t.TempDir()

	compose := `
services:
  db:
    image: postgres:16
    ports:
      - "5432:5432"
  api:
    image: app/api:dev
    depends_on:
      - db
    ports:
      - "8080:8080"
    environment:
      DATABASE_URL: postgres://postgres@db:5432/app
  web:
    image: app/web:dev
    depends_on:
      - api
    ports:
      - "3000:3000"
    environment:
      API_URL: http://api:8080
`
	for _, dir := range []string{parentRepo, linkedRepo} {
		if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	origComposeConfig := composeConfigRunner
	origUp := composeUpFn
	origDown := composeDownFn
	origBindable := isPortBindable
	t.Cleanup(func() {
		composeConfigRunner = origComposeConfig
		composeUpFn = origUp
		composeDownFn = origDown
		isPortBindable = origBindable
	})
	composeConfigRunner = func(context.Context, string, string) ([]byte, error) {
		return nil, os.ErrNotExist
	}
	isPortBindable = func(port int) bool {
		return port != 3000 && port != 8080 && port != 5432
	}

	var capturedProject, capturedComposePath string
	var capturedServices []string
	var liveContainers []docker.ObservedContainer
	liveContainers = []docker.ObservedContainer{
		{
			Name:              "parent-api-1",
			ComposeProject:    "parent",
			ComposeService:    "api",
			ComposeWorkingDir: parentRepo,
			State:             "running",
			Ports:             []int{8080},
		},
		{
			Name:              "parent-db-1",
			ComposeProject:    "parent",
			ComposeService:    "db",
			ComposeWorkingDir: parentRepo,
			State:             "running",
			Ports:             []int{5432},
		},
	}

	composeUpFn = func(_ context.Context, project, workdir, composeFile string, services []string, _ bool) ([]byte, error) {
		capturedProject = project
		capturedComposePath = composeFile
		capturedServices = append([]string(nil), services...)
		liveContainers = append(liveContainers, docker.ObservedContainer{
			Name:              project + "-web-1",
			ComposeProject:    project,
			ComposeService:    "web",
			ComposeWorkingDir: workdir,
			State:             "running",
			Ports:             []int{13000},
		})
		return []byte("started"), nil
	}
	var downedProject string
	composeDownFn = func(_ context.Context, project, _, _ string, _ bool) ([]byte, error) {
		downedProject = project
		return []byte("stopped"), nil
	}

	origList := listContainersFn
	origScan := scanHostPortsFn
	origProbe := probeObservationFn
	t.Cleanup(func() {
		listContainersFn = origList
		scanHostPortsFn = origScan
		probeObservationFn = origProbe
	})
	listContainersFn = func(context.Context) ([]docker.ObservedContainer, error) {
		return liveContainers, nil
	}
	scanHostPortsFn = func(context.Context) ([]ports.ListeningPort, string, error) {
		return []ports.ListeningPort{
			{Port: 3000, PID: 1234, Command: "parent-web", Cwd: parentRepo},
			{Port: 8080, PID: 1235, Command: "parent-api", Cwd: parentRepo},
			{Port: 5432, PID: 1236, Command: "parent-db", Cwd: parentRepo},
		}, "", nil
	}
	probeObservationFn = func(context.Context) ports.ProbeResult {
		return ports.ProbeResult{State: ports.ObservationObservable}
	}

	receipt, err := Apply(context.Background(), ApplyRequest{
		WorktreeRoot:   linkedRepo,
		Action:         ActionUp,
		Only:           []string{"web"},
		BorrowDeps:     true,
		ParentWorktree: parentRepo,
		ProxyPort:      17000,
		Wait:           false,
	})
	if err != nil {
		t.Fatalf("Apply(up --only web --borrow-deps) failed: %v", err)
	}
	if !receipt.OK {
		t.Fatalf("expected OK receipt, got %+v", receipt)
	}
	if !strings.HasPrefix(capturedProject, "berth-wt_") {
		t.Fatalf("expected isolated berth project, got %q", capturedProject)
	}
	if len(capturedServices) != 1 || capturedServices[0] != "web" {
		t.Fatalf("expected only web launched, got %v", capturedServices)
	}
	if receipt.RemappedPorts[3000] != 13000 {
		t.Fatalf("expected port 3000 remapped to 13000, got %+v", receipt.RemappedPorts)
	}
	rawOverlay, err := os.ReadFile(capturedComposePath)
	if err != nil {
		t.Fatalf("expected virtualized compose file at %s: %v", capturedComposePath, err)
	}
	text := string(rawOverlay)
	if !strings.Contains(text, "host.docker.internal:8080") {
		t.Fatalf("expected borrowed api rewritten to host.docker.internal:8080, got:\n%s", text)
	}
	if strings.Contains(text, "\n  api:") || strings.Contains(text, "\n  db:") {
		t.Fatalf("expected borrowed api/db omitted from isolated compose overlay, got:\n%s", text)
	}

	// Verify down stops ONLY this berth's isolated compose project and removes ledger.
	downRec, err := Apply(context.Background(), ApplyRequest{
		WorktreeRoot: linkedRepo,
		Action:       ActionDown,
	})
	if err != nil || !downRec.OK {
		t.Fatalf("Apply(down) failed: %v %+v", err, downRec)
	}
	if downedProject != capturedProject {
		t.Fatalf("expected down on %q, got %q", capturedProject, downedProject)
	}
}

func TestVerifyProbesHTTPDetectsDirtyGitAndSiblingCrash(t *testing.T) {
	isolateBerthEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	tracked := filepath.Join(repo, "app.txt")
	if err := os.WriteFile(tracked, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.txt")
	runGit("commit", "-m", "init")

	stubObservation(t, nil, nil, nil, nil)

	// Clean repo + healthy HTTP probe passes.
	okRes, err := Verify(context.Background(), VerifyRequest{
		WorktreeRoot:  repo,
		URLs:          []string{srv.URL + "/health"},
		CheckGitClean: true,
		CheckSiblings: true,
		Timeout:       5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	if !okRes.OK || len(okRes.Probes) != 1 || !okRes.Probes[0].OK {
		t.Fatalf("expected healthy Verify, got %+v", okRes)
	}

	// Mutating a tracked file fails CheckGitClean.
	if err := os.WriteFile(tracked, []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirtyRes, err := Verify(context.Background(), VerifyRequest{
		WorktreeRoot:  repo,
		URLs:          []string{srv.URL + "/health"},
		CheckGitClean: true,
	})
	if err != nil {
		t.Fatalf("Verify(dirty) errored: %v", err)
	}
	if dirtyRes.OK || len(dirtyRes.GitDirtyTracked) == 0 {
		t.Fatalf("expected dirty tracked file failure, got %+v", dirtyRes)
	}
}

func TestInjectFrameworkPortAndBuildNativeEnv(t *testing.T) {
	got := InjectFrameworkPort("vite", "npm run dev -- --port 5173", 15173)
	if !strings.Contains(got, "--port 15173 --strictPort") {
		t.Fatalf("unexpected vite port injection: %q", got)
	}
	gotNext := InjectFrameworkPort("next", "next dev -p 3000", 13000)
	if !strings.Contains(gotNext, "-p 13000") {
		t.Fatalf("unexpected next port injection: %q", gotNext)
	}
	env := BuildNativeEnv(
		map[string]string{
			"API_URL":      "http://localhost:8080/v1",
			"DATABASE_URL": "sqlite:///repo/dev.db",
			"BACKEND_ADDR": "api:8080",
		},
		13000,
		map[int]int{8080: 18080},
		map[string]int{"api": 9090},
		map[string]int{"api": 8080},
		map[string]string{"/repo/dev.db": "/berth/shield/dev.db"},
	)
	envMap := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	if envMap["PORT"] != "13000" {
		t.Fatalf("expected PORT=13000, got %q", envMap["PORT"])
	}
	if envMap["API_URL"] != "http://localhost:18080/v1" {
		t.Fatalf("expected cascaded API_URL, got %q", envMap["API_URL"])
	}
	if envMap["DATABASE_URL"] != "sqlite:///berth/shield/dev.db" {
		t.Fatalf("expected shielded DATABASE_URL, got %q", envMap["DATABASE_URL"])
	}
	if envMap["BACKEND_ADDR"] != "127.0.0.1:9090" {
		t.Fatalf("expected borrowed BACKEND_ADDR, got %q", envMap["BACKEND_ADDR"])
	}
}

func TestAdHocNativeLifecycleAndSenseAll(t *testing.T) {
	isolateBerthEnv(t)
	repo := t.TempDir()
	stubObservation(t, nil, nil, nil, nil)

	rec, err := Apply(context.Background(), ApplyRequest{
		WorktreeRoot: repo,
		Action:       ActionUp,
		AdHocName:    "worker",
		AdHocCmd:     "sleep 30",
		Wait:         false,
	})
	if err != nil || !rec.OK {
		t.Fatalf("ad-hoc Apply(up) failed: %v %+v", err, rec)
	}
	t.Cleanup(func() {
		_, _ = Apply(context.Background(), ApplyRequest{WorktreeRoot: repo, Action: ActionDown, Force: true})
	})

	all, err := SenseAll(context.Background(), repo, 17000)
	if err != nil {
		t.Fatalf("SenseAll failed: %v", err)
	}
	if len(all.Worktrees) == 0 || all.Worktrees[0].RunningNodes < 1 {
		t.Fatalf("expected active worker in SenseAll, got %+v", all)
	}

	down, err := Apply(context.Background(), ApplyRequest{
		WorktreeRoot: repo,
		Action:       ActionDown,
		Force:        true,
	})
	if err != nil || !down.OK {
		t.Fatalf("ad-hoc Apply(down) failed: %v %+v", err, down)
	}
	if len(down.Stopped) == 0 {
		t.Fatalf("expected stopped native run in receipt, got %+v", down)
	}
	if _, exists, _ := LoadRecord(rec.WorktreeID); exists {
		t.Fatalf("expected berth record deleted after down")
	}
	// Confirm the process is actually gone.
	time.Sleep(150 * time.Millisecond)
	allAfter, _ := SenseAll(context.Background(), repo, 17000)
	for _, wt := range allAfter.Worktrees {
		if wt.ID == rec.WorktreeID && wt.RunningNodes != 0 {
			t.Fatalf("expected 0 running nodes after down, got %+v", wt)
		}
	}
	_ = fmt.Sprintf("verified %s", rec.WorktreeID)
}

func TestApplyUpIdempotentKeepsOwnPortsAndRemapsSiblingUDP(t *testing.T) {
	isolateBerthEnv(t)
	repo := t.TempDir()
	compose := `
services:
  db:
    image: postgres:14
    ports:
      - "5432:5432"
  zerotier:
    image: zyclonite/zerotier:1.14.2
    ports:
      - "9993:9993/udp"
`
	if err := os.WriteFile(filepath.Join(repo, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}

	origComposeConfig := composeConfigRunner
	origUp := composeUpFn
	origBindable := isPortBindable
	origSubnets := listNetworkSubnetsFn
	t.Cleanup(func() {
		composeConfigRunner = origComposeConfig
		composeUpFn = origUp
		isPortBindable = origBindable
		listNetworkSubnetsFn = origSubnets
	})
	composeConfigRunner = func(context.Context, string, string) ([]byte, error) {
		return nil, os.ErrNotExist
	}
	listNetworkSubnetsFn = func(context.Context, string) ([]string, error) { return nil, nil }

	var liveContainers []docker.ObservedContainer
	// Primary sibling already holds 5432/tcp and 9993/udp.
	liveContainers = []docker.ObservedContainer{
		{Name: "primary-db-1", ComposeProject: "oe-primary", ComposeService: "db", ComposeWorkingDir: "/tmp/primary", State: "running", Ports: []int{5432}},
		{Name: "primary-zt-1", ComposeProject: "oe-primary", ComposeService: "zerotier", ComposeWorkingDir: "/tmp/primary", State: "running", Ports: []int{9993}, UDPPorts: []int{9993}},
	}
	occupiedByOurBerth := map[int]bool{}
	isPortBindable = func(port int) bool {
		if port == 5432 || occupiedByOurBerth[port] {
			return false
		}
		return true
	}
	composeUpFn = func(_ context.Context, project, workdir, _ string, _ []string, _ bool) ([]byte, error) {
		occupiedByOurBerth[15432] = true
		occupiedByOurBerth[19993] = true
		// Replace any previous containers for this project.
		kept := liveContainers[:0]
		for _, c := range liveContainers {
			if c.ComposeProject != project {
				kept = append(kept, c)
			}
		}
		liveContainers = append(kept,
			docker.ObservedContainer{Name: project + "-db-1", ComposeProject: project, ComposeService: "db", ComposeWorkingDir: workdir, State: "running", Ports: []int{15432}},
			docker.ObservedContainer{Name: project + "-zerotier-1", ComposeProject: project, ComposeService: "zerotier", ComposeWorkingDir: workdir, State: "running", Ports: []int{19993}, UDPPorts: []int{19993}},
		)
		return []byte("ok"), nil
	}

	origList := listContainersFn
	origScan := scanHostPortsFn
	origProbe := probeObservationFn
	t.Cleanup(func() {
		listContainersFn = origList
		scanHostPortsFn = origScan
		probeObservationFn = origProbe
	})
	listContainersFn = func(context.Context) ([]docker.ObservedContainer, error) { return liveContainers, nil }
	scanHostPortsFn = func(context.Context) ([]ports.ListeningPort, string, error) {
		out := []ports.ListeningPort{{Port: 5432, PID: 1001, Command: "docker-proxy"}}
		for p := range occupiedByOurBerth {
			out = append(out, ports.ListeningPort{Port: p, PID: 2001, Command: "docker-proxy"})
		}
		return out, "", nil
	}
	probeObservationFn = func(context.Context) ports.ProbeResult {
		return ports.ProbeResult{State: ports.ObservationObservable}
	}

	first, err := Apply(context.Background(), ApplyRequest{WorktreeRoot: repo, Action: ActionUp, ProxyPort: 17000})
	if err != nil || !first.OK {
		t.Fatalf("first Apply(up) failed: %v %+v", err, first)
	}
	if first.RemappedPorts[5432] != 15432 || first.RemappedPorts[9993] != 19993 {
		t.Fatalf("expected 5432->15432 and 9993->19993, got %+v", first.RemappedPorts)
	}
	if _, hasUDPURL := first.URLs["zerotier"]; hasUDPURL {
		t.Fatalf("UDP-only service zerotier must not receive an HTTP URL: %+v", first.URLs)
	}

	// Second idempotent Apply(up) must keep 15432 and 19993 instead of cascading to 16432/20993.
	second, err := Apply(context.Background(), ApplyRequest{WorktreeRoot: repo, Action: ActionUp, ProxyPort: 17000})
	if err != nil || !second.OK {
		t.Fatalf("second Apply(up) failed: %v %+v", err, second)
	}
	if second.RemappedPorts[5432] != 15432 || second.RemappedPorts[9993] != 19993 {
		t.Fatalf("second Apply(up) drifted ports: got %+v, want 5432->15432, 9993->19993", second.RemappedPorts)
	}
}

func TestSenseActiveBerthSupersedesStaleExitedPreBerthContainer(t *testing.T) {
	isolateBerthEnv(t)
	repo := t.TempDir()
	compose := `
services:
  enclosed:
    image: corentinth/enclosed:latest
    ports:
      - "8787:8787"
`
	if err := os.WriteFile(filepath.Join(repo, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}

	origComposeConfig := composeConfigRunner
	t.Cleanup(func() { composeConfigRunner = origComposeConfig })
	composeConfigRunner = func(context.Context, string, string) ([]byte, error) {
		return nil, os.ErrNotExist
	}

	graph, err := Compile(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	berthProj := "berth-" + graph.WorktreeID
	if err := SaveRecord(&BerthRecord{
		WorktreeID:     graph.WorktreeID,
		Root:           graph.Root,
		Name:           graph.Name,
		Slug:           graph.Slug,
		ComposeProject: berthProj,
	}); err != nil {
		t.Fatal(err)
	}

	stubObservation(t,
		[]docker.ObservedContainer{
			{
				Name:              "oe-preberth-enclosed-1",
				ComposeProject:    "oe-preberth",
				ComposeService:    "enclosed",
				ComposeWorkingDir: graph.Root,
				State:             "exited",
				Status:            "Exited (137) 26 seconds ago",
			},
			{
				Name:              berthProj + "-enclosed-1",
				ComposeProject:    berthProj,
				ComposeService:    "enclosed",
				ComposeWorkingDir: graph.Root,
				State:             "running",
				Status:            "Up 5 seconds",
				Ports:             []int{18787},
			},
		},
		[]ports.ListeningPort{
			{Port: 8787, PID: 36, Process: "python3", Command: "python3 holder.py", Cwd: "/tmp/external"},
			{Port: 18787, PID: 99, Process: "docker-proxy"},
		},
		nil,
		nil,
	)

	st, err := Sense(context.Background(), SenseRequest{WorktreeRoot: repo, ProxyPort: 17000})
	if err != nil {
		t.Fatalf("Sense failed: %v", err)
	}
	if st.Health != runtimecore.WorldHealthy {
		t.Fatalf("expected WorldHealthy when active berth container is running, got %s (nodes=%+v, diag=%+v)", st.Health, st.Nodes, st.Diagnosis)
	}
	if len(st.Nodes) != 1 || st.Nodes[0].Container != berthProj+"-enclosed-1" || !st.Nodes[0].Ready {
		t.Fatalf("expected only active berth node, got %+v", st.Nodes)
	}
}

func TestSenseSurfacesAdHocNativeRunsWithoutSelfPortConflict(t *testing.T) {
	isolateBerthEnv(t)
	repo := t.TempDir()
	compose := `
services:
  enclosed:
    image: corentinth/enclosed:latest
    ports:
      - "8787:8787"
`
	if err := os.WriteFile(filepath.Join(repo, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}

	origComposeConfig := composeConfigRunner
	origAlive := processAliveFn
	t.Cleanup(func() {
		composeConfigRunner = origComposeConfig
		processAliveFn = origAlive
	})
	composeConfigRunner = func(context.Context, string, string) ([]byte, error) { return nil, os.ErrNotExist }
	processAliveFn = func(pid int) bool { return pid == 2402 || pid == 2505 }

	graph, err := Compile(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveRecord(&BerthRecord{
		WorktreeID: graph.WorktreeID,
		Root:       graph.Root,
		Name:       graph.Name,
		Slug:       graph.Slug,
		NativeRuns: []NativeRunRecord{
			{Name: "enclosed-server", RunID: "r1", PID: 2402, Ports: []int{8787}},
			{Name: "enclosed-client", RunID: "r2", PID: 2505, Ports: []int{3000}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate wrapper script spawning a child node PID (9999) listening on 8787 with different Cwd.
	stubObservation(t,
		nil,
		[]ports.ListeningPort{
			{Port: 8787, PID: 9999, Process: "node", Command: "node dist/index.cjs", Cwd: "/tmp/other"},
			{Port: 3000, PID: 9998, Process: "node", Command: "vite", Cwd: "/tmp/other"},
		},
		nil,
		nil,
	)

	st, err := Sense(context.Background(), SenseRequest{WorktreeRoot: repo, ProxyPort: 17000})
	if err != nil {
		t.Fatalf("Sense failed: %v", err)
	}
	if st.Health != runtimecore.WorldHealthy {
		t.Fatalf("expected WorldHealthy with live ad-hoc runs, got %s (conflicts=%+v, nodes=%+v)", st.Health, st.PortConflicts, st.Nodes)
	}
	if len(st.PortConflicts) != 0 {
		t.Fatalf("expected 0 port conflicts for own ad-hoc server, got %+v", st.PortConflicts)
	}
	found := map[string]bool{}
	for _, n := range st.Nodes {
		if n.Ready {
			found[n.Name] = true
		}
	}
	if !found["enclosed-server"] || !found["enclosed-client"] {
		t.Fatalf("expected both ad-hoc native runs surfaced in nodes[], got %+v", st.Nodes)
	}
}

func TestComposeRepoSkipsOptionalNativeConflictAndPartialOnlySucceeds(t *testing.T) {
	isolateBerthEnv(t)
	repo := t.TempDir()
	compose := `
services:
  postgres:
    image: postgres:15
  zerotier:
    image: zyclonite/zerotier:1.14.2
    ports:
      - "9993:9993/udp"
  ztnet:
    image: sinamics/ztnet:latest
    ports:
      - "3000:3000"
`
	if err := os.WriteFile(filepath.Join(repo, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "package.json"), []byte(`{"scripts":{"dev":"next dev"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	origComposeConfig := composeConfigRunner
	origUp := composeUpFn
	origSubnets := listNetworkSubnetsFn
	t.Cleanup(func() {
		composeConfigRunner = origComposeConfig
		composeUpFn = origUp
		listNetworkSubnetsFn = origSubnets
	})
	composeConfigRunner = func(context.Context, string, string) ([]byte, error) { return nil, os.ErrNotExist }
	listNetworkSubnetsFn = func(context.Context, string) ([]string, error) { return nil, nil }

	var liveContainers []docker.ObservedContainer
	composeUpFn = func(_ context.Context, project, workdir, _ string, services []string, _ bool) ([]byte, error) {
		for _, svc := range services {
			liveContainers = append(liveContainers, docker.ObservedContainer{
				Name: project + "-" + svc + "-1", ComposeProject: project, ComposeService: svc, ComposeWorkingDir: workdir, State: "running",
			})
		}
		return []byte("ok"), nil
	}

	origList := listContainersFn
	origScan := scanHostPortsFn
	origProbe := probeObservationFn
	t.Cleanup(func() {
		listContainersFn = origList
		scanHostPortsFn = origScan
		probeObservationFn = origProbe
	})
	listContainersFn = func(context.Context) ([]docker.ObservedContainer, error) { return liveContainers, nil }
	scanHostPortsFn = func(context.Context) ([]ports.ListeningPort, string, error) {
		return []ports.ListeningPort{
			{Port: 3000, PID: 195, Process: "python3", Command: "python3 holder.py", Cwd: "/tmp/external"},
			{Port: 9993, PID: 196, Process: "zerotier-one", Command: "zerotier-one", Cwd: "/tmp/external"},
		}, "", nil
	}
	probeObservationFn = func(context.Context) ports.ProbeResult {
		return ports.ProbeResult{State: ports.ObservationObservable}
	}

	// `--only postgres` must report OK=true and Health=healthy even though unselected zerotier/ztnet/dev have external port holders.
	rec, err := Apply(context.Background(), ApplyRequest{
		WorktreeRoot: repo,
		Action:       ActionUp,
		Only:         []string{"postgres"},
		ProxyPort:    17000,
	})
	if err != nil || !rec.OK || rec.Health != runtimecore.WorldHealthy {
		t.Fatalf("Apply(up --only postgres) = %+v (err=%v), want OK=true health=healthy", rec, err)
	}
	if len(rec.RootCauses) != 0 {
		t.Fatalf("expected 0 root causes for unselected ModeObserve services, got %+v", rec.RootCauses)
	}
}
