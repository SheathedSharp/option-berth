package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func TestMCPCommandPublicAndUpdateNoticeDisabled(t *testing.T) {
	if mcpCmd.Hidden {
		t.Fatal("oberth mcp is a public handoff command")
	}
	if mcpCmd.GroupID != commandGroupAgents {
		t.Fatalf("mcp group = %q, want %q", mcpCmd.GroupID, commandGroupAgents)
	}
	if noticeEligible(mcpCmd) {
		t.Fatal("oberth mcp must never trigger background update probe or stderr notice")
	}
}

func TestMCPPrintConfigTargets(t *testing.T) {
	wt := t.TempDir()
	cases := []struct {
		name     string
		args     []string
		contains []string
	}{
		{
			name:     "default generic",
			args:     []string{"mcp", "--print-config"},
			contains: []string{`"mcpServers"`, `"option-berth"`, `"mcp"`},
		},
		{
			name:     "equals claude with flags",
			args:     []string{"mcp", "--print-config=claude", "--worktree", wt, "--read-only"},
			contains: []string{`"mcpServers"`, `"--worktree"`, wt, `"--read-only"`},
		},
		{
			name:     "space separated codex",
			args:     []string{"mcp", "--print-config", "codex"},
			contains: []string{"[mcp_servers.option_berth]", `"mcp"`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			prevWorktree, prevReadOnly, prevPrint := mcpWorktreeFlag, mcpReadOnlyFlag, mcpPrintConfigFlag
			t.Cleanup(func() {
				mcpWorktreeFlag, mcpReadOnlyFlag, mcpPrintConfigFlag = prevWorktree, prevReadOnly, prevPrint
				if f := mcpCmd.Flags().Lookup("print-config"); f != nil {
					f.Changed = false
				}
				rootCmd.SetOut(nil)
				rootCmd.SetArgs(nil)
			})
			mcpWorktreeFlag, mcpReadOnlyFlag, mcpPrintConfigFlag = "", false, ""
			if f := mcpCmd.Flags().Lookup("print-config"); f != nil {
				f.Changed = false
			}
			rootCmd.SetOut(&out)
			rootCmd.SetArgs(tc.args)
			if err := rootCmd.Execute(); err != nil {
				t.Fatalf("Execute(%v): %v", tc.args, err)
			}
			got := out.String()
			for _, want := range tc.contains {
				if !strings.Contains(got, want) {
					t.Fatalf("output missing %q:\n%s", want, got)
				}
			}
		})
	}
}

func TestMCPPrintConfigRejectsUnknownTargetAndStrayArgs(t *testing.T) {
	resetMCPFlags := func(t *testing.T) {
		t.Helper()
		prevWorktree, prevReadOnly, prevPrint := mcpWorktreeFlag, mcpReadOnlyFlag, mcpPrintConfigFlag
		t.Cleanup(func() {
			mcpWorktreeFlag, mcpReadOnlyFlag, mcpPrintConfigFlag = prevWorktree, prevReadOnly, prevPrint
			if f := mcpCmd.Flags().Lookup("print-config"); f != nil {
				f.Changed = false
			}
			rootCmd.SetOut(nil)
			rootCmd.SetArgs(nil)
		})
		mcpWorktreeFlag, mcpReadOnlyFlag, mcpPrintConfigFlag = "", false, ""
		if f := mcpCmd.Flags().Lookup("print-config"); f != nil {
			f.Changed = false
		}
	}

	t.Run("unknown target", func(t *testing.T) {
		resetMCPFlags(t)
		rootCmd.SetArgs([]string{"mcp", "--print-config=bogus"})
		err := rootCmd.Execute()
		var ue usageError
		if !errors.As(err, &ue) {
			t.Fatalf("err = %v, want usageError", err)
		}
	})

	t.Run("stray positional without print-config", func(t *testing.T) {
		resetMCPFlags(t)
		rootCmd.SetArgs([]string{"mcp", "extra"})
		err := rootCmd.Execute()
		var ue usageError
		if !errors.As(err, &ue) {
			t.Fatalf("err = %v, want usageError", err)
		}
	})
}

func TestCmdMCPBackendInspectOfflineAndPiggybackNotes(t *testing.T) {
	berthHome := t.TempDir()
	t.Setenv("BERTH_HOME", berthHome)
	isolateScan(t)

	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	writeMinimalManifest(t, root, "mcp-offline")

	notesDir := filepath.Join(berthHome, attn.AttentionDir, "notes")
	if err := os.MkdirAll(notesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	noteDoc := `{
		"worktree_root": "` + root + `",
		"world_revision": "wr-1",
		"notes": [
			{"id":"n-open","status":"open","severity":"critical","service":"api","summary":"api crashed","first_error":"panic: boom","world_revision":"wr-1"},
			{"id":"n-done","status":"resolved","severity":"high","service":"api","summary":"old","world_revision":"wr-0"}
		]
	}`
	if err := os.WriteFile(filepath.Join(notesDir, attn.WorktreeID(root)+".json"), []byte(noteDoc), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := mcp.NewServer(mcp.Options{
		Backend:        newCmdMCPBackend(true),
		PinnedWorktree: root,
		Version:        "test",
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ctx, serverIn, serverOut) }()

	msgCh := make(chan mcp.Message, 16)
	go func() {
		dec := json.NewDecoder(bufio.NewReader(clientIn))
		for {
			var m mcp.Message
			if err := dec.Decode(&m); err != nil {
				close(msgCh)
				return
			}
			msgCh <- m
		}
	}()
	send := func(m mcp.Message) {
		b, _ := json.Marshal(m)
		if _, err := clientOut.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	recv := func() mcp.Message {
		select {
		case m, ok := <-msgCh:
			if !ok {
				t.Fatal("mcp stream closed early")
			}
			return m
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for mcp reply")
			return mcp.Message{}
		}
	}
	call := func(id int, args map[string]any) (mcp.CallToolResult, map[string]any) {
		rawArgs, _ := json.Marshal(args)
		rawParams, _ := json.Marshal(mcp.CallToolParams{Name: "oberth_inspect", Arguments: rawArgs})
		idRaw, _ := json.Marshal(id)
		send(mcp.Message{JSONRPC: "2.0", ID: idRaw, Method: "tools/call", Params: rawParams})
		resp := recv()
		if resp.Error != nil {
			t.Fatalf("rpc error: %+v", resp.Error)
		}
		var res mcp.CallToolResult
		if err := json.Unmarshal(resp.Result, &res); err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		b, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(b, &body)
		return res, body
	}

	initParams, _ := json.Marshal(map[string]any{"protocolVersion": mcp.ProtocolVersionLatest, "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "unit"}})
	send(mcp.Message{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "initialize", Params: initParams})
	if initResp := recv(); initResp.Error != nil {
		t.Fatalf("initialize: %+v", initResp.Error)
	}
	send(mcp.Message{JSONRPC: "2.0", Method: "notifications/initialized", Params: json.RawMessage(`{}`)})

	res1, body1 := call(2, map[string]any{})
	if res1.IsError {
		t.Fatalf("inspect 1 failed: %v", body1)
	}
	if body1["open_notes"] != float64(1) {
		t.Fatalf("open_notes = %v, want 1", body1["open_notes"])
	}
	alerts, ok := body1["alerts"].([]any)
	if !ok || len(alerts) != 1 {
		t.Fatalf("alerts = %#v, want single n-open alert", body1["alerts"])
	}
	firstAlert, _ := alerts[0].(map[string]any)
	if firstAlert["id"] != "n-open" || firstAlert["first_error"] != "panic: boom" {
		t.Fatalf("first alert = %#v", firstAlert)
	}
	// MCP inspect must never move the human CLI's seen-cli mark.
	if _, err := os.Stat(paths.SeenCLI()); !os.IsNotExist(err) {
		t.Fatalf("MCP inspect unexpectedly touched seen-cli mark: err=%v", err)
	}

	rev, _ := body1["revision"].(string)
	if rev == "" {
		t.Fatalf("missing revision in inspect result: %v", body1)
	}
	res2, body2 := call(3, map[string]any{"since_revision": rev})
	if res2.IsError {
		t.Fatalf("inspect 2 failed: %v", body2)
	}
	if body2["unchanged"] != true {
		t.Fatalf("want unchanged=true, got %v", body2)
	}
	if _, hasAlerts := body2["alerts"]; hasAlerts {
		t.Fatalf("want zero repeated alerts on same revision, got %v", body2["alerts"])
	}

	_ = clientOut.Close()
	cancel()
	if err := <-serveErr; err != nil {
		t.Fatalf("Serve exit: %v", err)
	}
}

func TestCmdMCPBackendErrorTranslationAndProgress(t *testing.T) {
	if env := mcp.ClassifyError(mcpError(failHint("not_found", "missing", "inspect first"))); env.Code != "not_found" || env.Hint != "inspect first" || env.Category != "refusal" {
		t.Fatalf("cliErr translation = %+v", env)
	}
	obsErr := &ports.ObservationError{Code: ports.CodeObservationBlind, Detail: "sandbox", Hint: "retry"}
	if env := mcp.ClassifyError(mcpError(obsErr)); env.Code != ports.CodeObservationBlind || env.Category != "condition" {
		t.Fatalf("observation error translation = %+v", env)
	}
	if env := mcp.ClassifyError(mcpError(context.DeadlineExceeded)); env.Code != "timeout" || env.Category != "condition" {
		t.Fatalf("deadline error translation = %+v", env)
	}

	if startChunkProgressAdapter(nil) != nil {
		t.Fatal("nil onProgress must produce nil adapter")
	}
	var ticks []mcp.StartProgress
	adapter := startChunkProgressAdapter(func(p mcp.StartProgress) { ticks = append(ticks, p) })
	adapter(rpc.GroupsStartChunk{Service: "api", Phase: "waiting_dependency", WaitingOn: []string{"db"}})
	adapter(rpc.GroupsStartChunk{Service: "api", State: "started"})
	if len(ticks) != 2 || ticks[0].Progress != 1 || ticks[1].Progress != 2 {
		t.Fatalf("ticks = %+v", ticks)
	}
	if ticks[0].Message != "api: waiting_dependency (db)" || ticks[1].Message != "api: started" {
		t.Fatalf("messages = %q, %q", ticks[0].Message, ticks[1].Message)
	}
}

func TestCmdMCPBackendEmitDeltaChanges(t *testing.T) {
	rootA := "/tmp/wt-a"
	rootB := "/tmp/wt-b"
	known := seedSubscribedGroups([]state.Group{
		{Host: "localhost", Name: "alpha", Identity: "wt_a", RootDir: &rootA},
	})

	var changes []mcp.WorktreeChange
	onChange := func(c mcp.WorktreeChange) { changes = append(changes, c) }

	// Group added + updated + removed should emit exact worktree identities.
	emitDeltaChanges(state.Delta{
		Groups: state.Change[state.Group]{
			Added:   []state.Group{{Host: "localhost", Name: "beta", Identity: "wt_b", RootDir: &rootB}},
			Removed: []string{state.Group{Host: "localhost", Name: "alpha"}.Key()},
		},
	}, known, onChange)

	if len(changes) != 2 {
		t.Fatalf("changes = %+v, want 2", changes)
	}
	if changes[0].Identity != "wt_b" || changes[0].Root != rootB {
		t.Fatalf("changes[0] = %+v", changes[0])
	}
	if changes[1].Identity != "wt_a" || changes[1].Root != rootA {
		t.Fatalf("changes[1] = %+v", changes[1])
	}

	// Port update belonging to beta maps to wt_b even when Groups delta is empty.
	changes = nil
	beta := "beta"
	emitDeltaChanges(state.Delta{
		Ports: state.Change[state.Port]{
			Added: []state.Port{{Host: "localhost", Port: 8080, Group: &beta}},
		},
	}, known, onChange)
	if len(changes) != 1 || changes[0].Identity != "wt_b" {
		t.Fatalf("port-attributed changes = %+v, want [wt_b]", changes)
	}
}

func TestCmdMCPBackendInspectManifestlessReturnsLiveFacts(t *testing.T) {
	t.Setenv("BERTH_HOME", t.TempDir())

	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	// Make it a manifest-less directory with a package.json declaration and a live listener.
	pkgJSON := `{"name":"demo-app","scripts":{"dev":"vite --port 5173"}}`
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(pkgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	prevScan := scanPorts
	scanPorts = func() ([]ports.ListeningPort, string, error) {
		return []ports.ListeningPort{
			{
				Port:        5173,
				PID:         9001,
				Process:     "node",
				Command:     "node ./node_modules/.bin/vite --port 5173",
				Cwd:         root,
				BindAddress: "127.0.0.1",
				IPVersion:   "ipv4",
				Type:        ports.PortTypeUser,
			},
			{
				Port:        9999,
				PID:         9002,
				Process:     "other",
				Command:     "other-server",
				Cwd:         filepath.Dir(root),
				BindAddress: "127.0.0.1",
				IPVersion:   "ipv4",
				Type:        ports.PortTypeUser,
			},
		}, "test", nil
	}
	t.Cleanup(func() { scanPorts = prevScan })

	backend := newCmdMCPBackend(true)
	snap, err := backend.Inspect(context.Background(), mcp.InspectRequest{WorktreeRoot: root})
	if err != nil {
		t.Fatalf("Inspect on manifest-less dir with listener failed: %v", err)
	}
	if !snap.ManifestMissing {
		t.Fatalf("ManifestMissing = false, want true")
	}
	if len(snap.UnownedPorts) != 1 || snap.UnownedPorts[0].Port != 5173 {
		t.Fatalf("UnownedPorts = %+v, want single port 5173 from this worktree", snap.UnownedPorts)
	}
	if len(snap.DeclaredCandidates) != 1 || snap.DeclaredCandidates[0].Name != "dev" {
		t.Fatalf("DeclaredCandidates = %+v, want package.json dev script", snap.DeclaredCandidates)
	}
	if !strings.Contains(snap.Guidance, "oberth init") || !strings.Contains(snap.Guidance, "oberth start -d") {
		t.Fatalf("Guidance = %q, want actionable init/start instructions", snap.Guidance)
	}
	if snap.World.Revision == "" {
		t.Fatalf("expected non-empty World.Revision for delta caching")
	}

	// Idle empty directory without manifest, declarations, or listeners also returns live facts (not not_found).
	emptyRoot := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(emptyRoot); err == nil {
		emptyRoot = resolved
	}
	emptySnap, err := backend.Inspect(context.Background(), mcp.InspectRequest{WorktreeRoot: emptyRoot})
	if err != nil {
		t.Fatalf("Inspect on empty manifest-less dir failed: %v", err)
	}
	if !emptySnap.ManifestMissing || len(emptySnap.UnownedPorts) != 0 || len(emptySnap.DeclaredCandidates) != 0 {
		t.Fatalf("unexpected empty manifest-less snapshot: %+v", emptySnap)
	}
	if !strings.Contains(emptySnap.Guidance, "oberth start -d") {
		t.Fatalf("empty Guidance = %q, want ad-hoc start instruction", emptySnap.Guidance)
	}

	// Nonexistent directory must still return not_found error.
	_, err = backend.Inspect(context.Background(), mcp.InspectRequest{WorktreeRoot: filepath.Join(root, "does-not-exist")})
	if err == nil {
		t.Fatal("expected not_found error for nonexistent directory")
	}
	if env := mcp.ClassifyError(err); env.Code != "not_found" {
		t.Fatalf("nonexistent error = %+v, want not_found", env)
	}
}
