package kernel

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
)

func isolateKernelEnv(t *testing.T) (sockPath, lockPath string) {
	t.Helper()
	// Keep Unix socket paths short (<104 chars on macOS) under a temp dir.
	dir, err := os.MkdirTemp("", "obk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("BERTH_HOME", dir)
	t.Setenv("HOME", dir)
	return filepath.Join(dir, "kernel.sock"), filepath.Join(dir, "kernel.lock")
}

func TestKernelProxyRoutesByHostHeaderAndServes404Inventory(t *testing.T) {
	backendA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("backend-auth:" + r.URL.Path))
	}))
	defer backendA.Close()
	backendB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("backend-pay:" + r.URL.Path))
	}))
	defer backendB.Close()

	proxy, err := StartProxy(0)
	if err != nil {
		t.Fatalf("StartProxy failed: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close(context.Background()) })

	proxy.SetRoutes([]RouteEntry{
		{Host: "web.feat-auth.localhost", Target: backendA.URL, WorktreeID: "wt_a", Slug: "feat-auth", Node: "web"},
		{Host: "feat-auth.localhost", Target: backendA.URL, WorktreeID: "wt_a", Slug: "feat-auth", Node: "web"},
		{Host: "api.feat-pay.localhost", Target: backendB.URL, WorktreeID: "wt_b", Slug: "feat-pay", Node: "api"},
	})

	reqA, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/hello", proxy.Port()), nil)
	reqA.Host = fmt.Sprintf("web.feat-auth.localhost:%d", proxy.Port())
	respA, err := http.DefaultClient.Do(reqA)
	if err != nil {
		t.Fatalf("proxy request A failed: %v", err)
	}
	bodyA, _ := io.ReadAll(respA.Body)
	_ = respA.Body.Close()
	if respA.StatusCode != 200 || string(bodyA) != "backend-auth:/hello" {
		t.Fatalf("unexpected response A: code=%d body=%q", respA.StatusCode, string(bodyA))
	}

	reqB, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/v1/pay", proxy.Port()), nil)
	reqB.Host = "api.feat-pay.localhost"
	respB, err := http.DefaultClient.Do(reqB)
	if err != nil {
		t.Fatalf("proxy request B failed: %v", err)
	}
	bodyB, _ := io.ReadAll(respB.Body)
	_ = respB.Body.Close()
	if respB.StatusCode != 200 || string(bodyB) != "backend-pay:/v1/pay" {
		t.Fatalf("unexpected response B: code=%d body=%q", respB.StatusCode, string(bodyB))
	}

	// Unknown host returns 404 listing active routes.
	req404, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", proxy.Port()), nil)
	req404.Host = "missing.localhost"
	resp404, err := http.DefaultClient.Do(req404)
	if err != nil {
		t.Fatalf("proxy request 404 failed: %v", err)
	}
	body404, _ := io.ReadAll(resp404.Body)
	_ = resp404.Body.Close()
	if resp404.StatusCode != 404 || !strings.Contains(string(body404), "web.feat-auth.localhost") {
		t.Fatalf("expected 404 with active routes, got code=%d body=%s", resp404.StatusCode, string(body404))
	}
}

func TestBuildRoutesSkipsUDPPortsAndUnstartedRecordAllocations(t *testing.T) {
	records := []berth.BerthRecord{
		{
			WorktreeID: "wt_zt",
			Slug:       "sinamics-ztnet",
			NodeModes: map[string]berth.NodeMode{
				"dev":      berth.ModeObserve,
				"zerotier": berth.ModeIsolate,
				"ztnet":    berth.ModeIsolate,
			},
			PortAllocations: map[string][]int{
				"dev":      {13000},
				"zerotier": {9993},
				"ztnet":    {14000},
			},
		},
	}
	live := map[string]berth.BerthState{
		"wt_zt": {
			Worktree: berth.WorktreeMeta{ID: "wt_zt", Slug: "sinamics-ztnet"},
			Nodes: []berth.NodeState{
				{Name: "dev", Lifecycle: berth.LifecycleStopped, Ready: false},
				{Name: "zerotier", Lifecycle: berth.LifecycleReady, Ready: true, Ports: []int{9993}, UDPPorts: []int{9993}},
				{Name: "ztnet", Lifecycle: berth.LifecycleReady, Ready: true, Ports: []int{14000}},
			},
		},
	}

	routes := BuildRoutesFromRecords(records, live)
	byHost := map[string]RouteEntry{}
	for _, r := range routes {
		byHost[r.Host] = r
	}
	if got, ok := byHost["sinamics-ztnet.localhost"]; !ok || got.Node != "ztnet" || got.Target != "http://127.0.0.1:14000" {
		t.Fatalf("primary route = %+v (ok=%v), want ztnet -> 14000", got, ok)
	}
	if _, leakedUDP := byHost["zerotier.sinamics-ztnet.localhost"]; leakedUDP {
		t.Fatalf("UDP-only service zerotier must not have an HTTP proxy route: %+v", routes)
	}
	if _, leakedDead := byHost["dev.sinamics-ztnet.localhost"]; leakedDead {
		t.Fatalf("unstarted dev service must not leak dead proxy route: %+v", routes)
	}
}

func TestKernelServerIPCRoundtripSSEAndSingleWriterLock(t *testing.T) {
	sock, lock := isolateKernelEnv(t)
	srv, err := Start(context.Background(), Options{
		SocketPath:         sock,
		LockPath:           lock,
		ProxyPort:          0,
		DisableDockerWatch: true,
		IdleTimeout:        -1,
	})
	if err != nil {
		t.Fatalf("Start kernel failed: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	// Second kernel instance on the same lock must fail cleanly with errAlreadyRunning.
	if _, dupErr := Start(context.Background(), Options{
		SocketPath:         sock,
		LockPath:           lock,
		DisableProxy:       true,
		DisableDockerWatch: true,
		IdleTimeout:        -1,
	}); dupErr == nil {
		t.Fatalf("expected duplicate kernel start to fail lock contention")
	}

	client := NewClient(sock)
	health, err := client.Health(context.Background())
	if err != nil || !health.OK || health.ProxyPort <= 0 {
		t.Fatalf("Health failed: err=%v health=%+v", err, health)
	}

	// Subscribe to SSE before mutating so we observe real-time push.
	evCtx, evCancel := context.WithCancel(context.Background())
	defer evCancel()
	received := make(chan Event, 8)
	go func() {
		_ = client.StreamEvents(evCtx, func(ev Event) {
			received <- ev
		})
	}()

	// Wait for connected handshake.
	select {
	case ev := <-received:
		if ev.Type != "kernel.connected" {
			t.Fatalf("expected kernel.connected, got %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for SSE handshake")
	}

	// Run Sense & Verify over IPC against an isolated repo.
	repo := t.TempDir()
	st, err := client.Sense(context.Background(), berth.SenseRequest{WorktreeRoot: repo})
	if err != nil || st.ProxyPort != health.ProxyPort {
		t.Fatalf("Sense over IPC failed: err=%v st=%+v", err, st)
	}

	// Trigger Apply(up) with an ad-hoc command and confirm SSE broadcasts `berth.applied`.
	appRec, err := client.Apply(context.Background(), berth.ApplyRequest{
		WorktreeRoot: repo,
		Action:       berth.ActionUp,
		AdHocName:    "demo",
		AdHocCmd:     "sleep 30",
		Wait:         false,
	})
	if err != nil || !appRec.OK {
		t.Fatalf("Apply over IPC failed: err=%v rec=%+v", err, appRec)
	}
	t.Cleanup(func() {
		_, _ = client.Apply(context.Background(), berth.ApplyRequest{WorktreeRoot: repo, Action: berth.ActionDown, Force: true})
	})

	select {
	case ev := <-received:
		if ev.Type != "berth.applied" || ev.WorktreeID != appRec.WorktreeID {
			t.Fatalf("unexpected SSE event: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for berth.applied SSE event")
	}

	// Shutdown over IPC cleanly terminates the kernel.
	evCancel()
	if err := client.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown over IPC failed: %v", err)
	}
	select {
	case <-srv.Done():
	case <-time.After(3 * time.Second):
		t.Fatalf("kernel did not exit after Shutdown")
	}
}

func TestKernelIdleAutoExitWhenZeroActiveBerths(t *testing.T) {
	sock, lock := isolateKernelEnv(t)
	srv, err := Start(context.Background(), Options{
		SocketPath:         sock,
		LockPath:           lock,
		DisableProxy:       true,
		DisableDockerWatch: true,
		IdleTimeout:        250 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	select {
	case <-srv.Done():
	case <-time.After(3 * time.Second):
		t.Fatalf("expected idle kernel with 0 active berths to auto-exit")
	}
}
