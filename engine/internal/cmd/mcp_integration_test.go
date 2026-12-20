//go:build integration && !windows

package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/client"
	"github.com/sheathedsharp/option-berth/engine/internal/testenv"
)

var buildMCPTestBinary = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp(testenv.Root(), "option-berth-mcp-bin")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "oberth")
	engineDir, err := findEngineRoot()
	if err != nil {
		return "", err
	}
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/oberth")
	cmd.Dir = engineDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build oberth: %w\n%s", err, out)
	}
	return bin, nil
})

func findEngineRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for i := 0; i < 8; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		dir = filepath.Dir(dir)
	}
	return "", fmt.Errorf("engine go.mod not found from %s", dir)
}

func reserveFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

type mcpHarness struct {
	t         *testing.T
	bin       string
	home      string
	berthHome string
	socket    string
}

func newMCPHarness(t *testing.T) *mcpHarness {
	t.Helper()
	bin, err := buildMCPTestBinary()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	berthHome := filepath.Join(home, ".berth")
	sockDir, err := os.MkdirTemp("", "obmcp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	h := &mcpHarness{
		t:         t,
		bin:       bin,
		home:      home,
		berthHome: berthHome,
		socket:    filepath.Join(sockDir, "d.sock"),
	}
	t.Cleanup(h.killLeakedServices)
	return h
}

func (h *mcpHarness) env() []string {
	return append(os.Environ(),
		"HOME="+h.home,
		"USERPROFILE="+h.home,
		"BERTH_HOME="+h.berthHome,
		"BERTH_RUNTIME_SERVICE_SOCKET="+h.socket,
		"XDG_RUNTIME_DIR=",
		"BERTH_DB=",
		testenv.ChildEnv(),
	)
}

func (h *mcpHarness) startRuntimeService() {
	h.t.Helper()
	cmd := exec.Command(h.bin, "runtime", "service", "run")
	cmd.Dir = h.home
	cmd.Env = h.env()
	cmd.WaitDelay = 5 * time.Second
	var logBuf bytes.Buffer
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		h.t.Fatalf("start runtime service: %v", err)
	}
	h.t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if h.t.Failed() && logBuf.Len() > 0 {
			h.t.Logf("runtime service log:\n%s", logBuf.String())
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := client.WaitForSocket(ctx, h.socket, 10*time.Second); err != nil {
		h.t.Fatalf("runtime service socket ready: %v\nlog:\n%s", err, logBuf.String())
	}
}

func (h *mcpHarness) killLeakedServices() {
	out, err := exec.Command("ps", "eww", "-axo", "pid=,command=").Output()
	if err != nil {
		return
	}
	needle := "BERTH_RUNTIME_SERVICE_SOCKET=" + h.socket
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, needle) {
			continue
		}
		line = strings.TrimSpace(line)
		space := strings.IndexByte(line, ' ')
		if space < 0 {
			continue
		}
		pid, err := strconv.Atoi(line[:space])
		if err != nil {
			continue
		}
		testenv.KillIfMatches(pid, func(current string) bool {
			return strings.Contains(current, needle)
		})
	}
}

type mcpClient struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr bytes.Buffer
	msgCh  chan mcp.Message
	errCh  chan error
	nextID int
}

func (h *mcpHarness) startMCP(args ...string) *mcpClient {
	h.t.Helper()
	fullArgs := append([]string{"mcp"}, args...)
	cmd := exec.Command(h.bin, fullArgs...)
	cmd.Dir = h.home
	cmd.Env = h.env()
	cmd.WaitDelay = 5 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		h.t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		h.t.Fatalf("stdout pipe: %v", err)
	}
	mc := &mcpClient{
		t:     h.t,
		cmd:   cmd,
		stdin: stdin,
		msgCh: make(chan mcp.Message, 64),
		errCh: make(chan error, 1),
	}
	cmd.Stderr = &mc.stderr
	if err := cmd.Start(); err != nil {
		h.t.Fatalf("start oberth mcp: %v", err)
	}
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var msg mcp.Message
			if err := json.Unmarshal(line, &msg); err != nil {
				mc.errCh <- fmt.Errorf("non-JSON line on stdout: %q (%w)", string(line), err)
				close(mc.msgCh)
				return
			}
			mc.msgCh <- msg
		}
		if err := scanner.Err(); err != nil {
			mc.errCh <- err
		} else {
			mc.errCh <- nil
		}
		close(mc.msgCh)
	}()
	h.t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if h.t.Failed() && mc.stderr.Len() > 0 {
			h.t.Logf("oberth mcp stderr:\n%s", mc.stderr.String())
		}
	})
	return mc
}

func (c *mcpClient) send(msg mcp.Message) {
	c.t.Helper()
	b, err := json.Marshal(msg)
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := c.stdin.Write(append(b, '\n')); err != nil {
		c.t.Fatalf("write stdin: %v", err)
	}
}

func (c *mcpClient) sendReq(method string, params any) string {
	c.t.Helper()
	c.nextID++
	idRaw, _ := json.Marshal(c.nextID)
	rawParams, _ := json.Marshal(params)
	c.send(mcp.Message{JSONRPC: "2.0", ID: idRaw, Method: method, Params: rawParams})
	return string(idRaw)
}

func (c *mcpClient) sendNotif(method string, params any) {
	c.t.Helper()
	rawParams, _ := json.Marshal(params)
	c.send(mcp.Message{JSONRPC: "2.0", Method: method, Params: rawParams})
}

func (c *mcpClient) sendResp(id json.RawMessage, result any) {
	c.t.Helper()
	rawRes, _ := json.Marshal(result)
	c.send(mcp.Message{JSONRPC: "2.0", ID: id, Result: rawRes})
}

func (c *mcpClient) nextMsg(timeout time.Duration) mcp.Message {
	c.t.Helper()
	select {
	case msg, ok := <-c.msgCh:
		if !ok {
			if err := <-c.errCh; err != nil {
				c.t.Fatalf("stdout reader error: %v", err)
			}
			c.t.Fatal("stdout closed unexpectedly")
		}
		return msg
	case <-time.After(timeout):
		c.t.Fatalf("timed out after %s waiting for MCP message", timeout)
		return mcp.Message{}
	}
}

func (c *mcpClient) waitResponse(id string, timeout time.Duration, onServerMsg func(mcp.Message)) mcp.Message {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			c.t.Fatalf("timed out waiting for response id=%s", id)
		}
		msg := c.nextMsg(remaining)
		if string(msg.ID) == id && msg.Method == "" {
			return msg
		}
		if onServerMsg != nil {
			onServerMsg(msg)
		}
	}
}

func (c *mcpClient) callTool(name string, args map[string]any, meta *mcp.CallToolMeta, timeout time.Duration, onServerMsg func(mcp.Message)) (mcp.CallToolResult, map[string]any) {
	c.t.Helper()
	rawArgs, _ := json.Marshal(args)
	params := mcp.CallToolParams{Name: name, Arguments: rawArgs, Meta: meta}
	id := c.sendReq("tools/call", params)
	resp := c.waitResponse(id, timeout, onServerMsg)
	if resp.Error != nil {
		c.t.Fatalf("tools/call %s JSON-RPC error: %+v", name, resp.Error)
	}
	var res mcp.CallToolResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		c.t.Fatalf("unmarshal CallToolResult: %v\n%s", err, resp.Result)
	}
	var body map[string]any
	if res.StructuredContent != nil {
		b, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(b, &body)
	}
	return res, body
}

func TestMCPEndToEndRuntimeServiceLifecycle(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required for throwaway HTTP fixture")
	}

	h := newMCPHarness(t)
	h.startRuntimeService()

	wt := filepath.Join(h.home, "sample-wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPort := reserveFreePort(t)
	apiPort := reserveFreePort(t)

	serverScript := filepath.Join(wt, "srv.py")
	scriptBody := `import http.server, sys
port = int(sys.argv[1])
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"ok")
    def log_message(self, *args):
        pass
print(f"listening on {port}", flush=True)
http.server.HTTPServer(("127.0.0.1", port), H).serve_forever()
`
	if err := os.WriteFile(serverScript, []byte(scriptBody), 0o600); err != nil {
		t.Fatal(err)
	}
	crashScript := filepath.Join(wt, "crash.py")
	crashBody := `import sys
print("booting broken service", flush=True)
print("ERROR: intentional crash in fixture", flush=True)
sys.exit(1)
`
	if err := os.WriteFile(crashScript, []byte(crashBody), 0o600); err != nil {
		t.Fatal(err)
	}

	manifest := fmt.Sprintf(`name: mcp-e2e
services:
  - name: db
    port: %d
    cmd: %s %s %d
    health: /health
  - name: api
    port: %d
    depends_on: [db]
    cmd: %s %s %d
    health: /health
  - name: broken
    cmd: %s %s
`, dbPort, py, serverScript, dbPort, apiPort, py, serverScript, apiPort, py, crashScript)
	if err := os.WriteFile(filepath.Join(wt, "oberth.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	// Ensure services are stopped even if assertions fail mid-test.
	t.Cleanup(func() {
		down := exec.Command(h.bin, "down", "--force", "--worktree", wt)
		down.Dir = wt
		down.Env = h.env()
		_ = down.Run()
	})

	mc := h.startMCP()

	// 1. Handshake with roots capability (no --worktree pin -> proves dynamic roots/list!).
	initID := mc.sendReq("initialize", map[string]any{
		"protocolVersion": mcp.ProtocolVersionLatest,
		"capabilities":    map[string]any{"roots": map[string]any{"listChanged": true}},
		"clientInfo":      map[string]any{"name": "e2e-test"},
	})
	initResp := mc.waitResponse(initID, 5*time.Second, nil)
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}
	mc.sendNotif("notifications/initialized", map[string]any{})

	// Expect server's roots/list request and reply with wt.
	rootsReq := mc.nextMsg(5 * time.Second)
	if rootsReq.Method != "roots/list" {
		t.Fatalf("expected roots/list from server, got %+v", rootsReq)
	}
	mc.sendResp(rootsReq.ID, map[string]any{
		"roots": []map[string]any{{"uri": "file://" + wt, "name": "sample-wt"}},
	})
	// Ping guarantees server processed our roots/list response before tool calls.
	pingID := mc.sendReq("ping", map[string]any{})
	_ = mc.waitResponse(pingID, 5*time.Second, nil)

	// 2. tools/list must return exactly 5 tools under 4096 bytes.
	listID := mc.sendReq("tools/list", map[string]any{})
	listResp := mc.waitResponse(listID, 5*time.Second, nil)
	if listResp.Error != nil || len(listResp.Result) > 4096 {
		t.Fatalf("tools/list err=%+v bytes=%d", listResp.Error, len(listResp.Result))
	}
	var toolsList mcp.ListToolsResult
	if err := json.Unmarshal(listResp.Result, &toolsList); err != nil || len(toolsList.Tools) != 5 {
		t.Fatalf("tools count = %d err=%v", len(toolsList.Tools), err)
	}

	// 3. Subscribe to oberth://worktrees to verify live runtime service push notifications.
	subID := mc.sendReq("resources/subscribe", map[string]any{"uri": "oberth://worktrees"})
	if subResp := mc.waitResponse(subID, 5*time.Second, nil); subResp.Error != nil {
		t.Fatalf("subscribe error: %+v", subResp.Error)
	}

	// 4. oberth_up(["api"]) with progressToken: depends_on pulls in db, both become ready!
	var progressTicks []mcp.ProgressParams
	var resourceUpdates []string
	collectServerMsg := func(msg mcp.Message) {
		switch msg.Method {
		case "notifications/progress":
			var p mcp.ProgressParams
			if json.Unmarshal(msg.Params, &p) == nil {
				progressTicks = append(progressTicks, p)
			}
		case "notifications/resources/updated":
			var u mcp.ResourceUpdatedParams
			if json.Unmarshal(msg.Params, &u) == nil {
				resourceUpdates = append(resourceUpdates, u.URI)
			}
		}
	}

	upRes, upBody := mc.callTool("oberth_up",
		map[string]any{"services": []string{"api"}, "wait": true, "wait_timeout": "20s"},
		&mcp.CallToolMeta{ProgressToken: "up-tok-1"},
		30*time.Second, collectServerMsg)
	if upRes.IsError || upBody["ok"] != true {
		t.Fatalf("oberth_up failed: isError=%v body=%v", upRes.IsError, upBody)
	}
	if len(progressTicks) == 0 {
		t.Fatal("expected at least one notifications/progress frame during oberth_up")
	}

	// 5. oberth_inspect (omitting worktree -> proves roots/list scoping) shows db + api healthy.
	inspRes, inspBody := mc.callTool("oberth_inspect", map[string]any{"services": []string{"db", "api"}}, nil, 15*time.Second, collectServerMsg)
	if inspRes.IsError {
		t.Fatalf("oberth_inspect error: %v", inspBody)
	}
	if inspBody["health"] != "healthy" {
		t.Fatalf("expected healthy for db+api, got %v", inspBody)
	}
	healthyList, _ := inspBody["healthy_services"].([]any)
	if len(healthyList) != 2 {
		t.Fatalf("expected 2 collapsed healthy_services, got %v", inspBody["healthy_services"])
	}
	rev1, _ := inspBody["revision"].(string)
	if rev1 == "" {
		t.Fatalf("missing revision: %v", inspBody)
	}

	// 6. since_revision shortcut returns unchanged=true.
	unchRes, unchBody := mc.callTool("oberth_inspect",
		map[string]any{"services": []string{"db", "api"}, "since_revision": rev1},
		nil, 10*time.Second, collectServerMsg)
	if unchRes.IsError || unchBody["unchanged"] != true {
		t.Fatalf("expected unchanged=true for rev1=%q, got %v", rev1, unchBody)
	}

	// 7. Start crashing service and verify oberth_logs first_error extracts the exact error line!
	_, _ = mc.callTool("oberth_up", map[string]any{"services": []string{"broken"}, "wait": false}, nil, 15*time.Second, collectServerMsg)
	var logsBody map[string]any
	deadline := time.Now().Add(5 * time.Second)
	for {
		logsRes, body := mc.callTool("oberth_logs", map[string]any{"service": "broken"}, nil, 10*time.Second, collectServerMsg)
		logsBody = body
		if !logsRes.IsError {
			if firstErr, _ := body["first_error"].(map[string]any); firstErr != nil && strings.Contains(fmt.Sprint(firstErr["text"]), "intentional crash in fixture") {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected first_error match for broken service before deadline, last=%v", logsBody)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 8. oberth_restart(["api"]) stops and restarts api cleanly.
	rstRes, rstBody := mc.callTool("oberth_restart",
		map[string]any{"services": []string{"api"}, "wait": true, "wait_timeout": "20s"},
		nil, 30*time.Second, collectServerMsg)
	if rstRes.IsError || rstBody["ok"] != true {
		t.Fatalf("oberth_restart failed: isError=%v body=%v", rstRes.IsError, rstBody)
	}

	// 9. Piggyback Attention alert delivered ONCE on next inspect, zero on repeat.
	notesDir := filepath.Join(h.berthHome, attn.AttentionDir, "notes")
	if err := os.MkdirAll(notesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	notePayload := `{"worktree_root":"` + wt + `","world_revision":"e2e-rev","notes":[{"id":"e2e-n1","status":"open","severity":"high","service":"broken","summary":"broken exited 1","world_revision":"e2e-rev"}]}`
	if err := os.WriteFile(filepath.Join(notesDir, attn.WorktreeID(wt)+".json"), []byte(notePayload), 0o600); err != nil {
		t.Fatal(err)
	}
	alertRes1, alertBody1 := mc.callTool("oberth_inspect", map[string]any{"services": []string{"db", "api"}}, nil, 10*time.Second, collectServerMsg)
	if alertRes1.IsError {
		t.Fatalf("inspect with note failed: %v", alertBody1)
	}
	if _, ok := alertBody1["alerts"]; !ok {
		t.Fatalf("expected piggybacked alerts on first call, got %v", alertBody1)
	}
	_, alertBody2 := mc.callTool("oberth_inspect", map[string]any{"services": []string{"db", "api"}}, nil, 10*time.Second, collectServerMsg)
	if _, ok := alertBody2["alerts"]; ok {
		t.Fatalf("expected zero repeated alerts on second call, got %v", alertBody2)
	}

	// 10. oberth_down stops the worktree cleanly.
	downRes, downBody := mc.callTool("oberth_down", map[string]any{}, nil, 15*time.Second, collectServerMsg)
	if downRes.IsError || downBody["ok"] != true {
		t.Fatalf("oberth_down failed: isError=%v body=%v", downRes.IsError, downBody)
	}

	// Give live resource subscription a short window if notification is still in transit.
	if len(resourceUpdates) == 0 {
		deadline := time.After(2 * time.Second)
	waitUpdate:
		for len(resourceUpdates) == 0 {
			select {
			case msg, ok := <-mc.msgCh:
				if !ok {
					break waitUpdate
				}
				collectServerMsg(msg)
			case <-deadline:
				break waitUpdate
			}
		}
	}
	if len(resourceUpdates) == 0 {
		t.Fatal("expected at least one notifications/resources/updated event from real runtime service")
	}

	// 11. Closing stdin shuts down oberth mcp cleanly with exit 0 and zero stdout corruption.
	if err := mc.stdin.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	if err := mc.cmd.Wait(); err != nil {
		t.Fatalf("oberth mcp exit error: %v\nstderr:\n%s", err, mc.stderr.String())
	}
	if readErr := <-mc.errCh; readErr != nil {
		t.Fatalf("stdout stream error: %v", readErr)
	}
}

func TestMCPReadOnlyBinaryRefusesMutations(t *testing.T) {
	h := newMCPHarness(t)
	wt := filepath.Join(h.home, "ro-wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	mc := h.startMCP("--read-only", "--worktree", wt)

	initID := mc.sendReq("initialize", map[string]any{
		"protocolVersion": mcp.ProtocolVersionLatest,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "ro-test"},
	})
	_ = mc.waitResponse(initID, 5*time.Second, nil)
	mc.sendNotif("notifications/initialized", map[string]any{})

	listID := mc.sendReq("tools/list", map[string]any{})
	listResp := mc.waitResponse(listID, 5*time.Second, nil)
	var toolsList mcp.ListToolsResult
	if err := json.Unmarshal(listResp.Result, &toolsList); err != nil || len(toolsList.Tools) != 2 {
		t.Fatalf("read-only tools = %d err=%v", len(toolsList.Tools), err)
	}

	res, body := mc.callTool("oberth_up", map[string]any{}, nil, 5*time.Second, nil)
	if !res.IsError {
		t.Fatalf("expected read-only refusal for oberth_up, got %v", body)
	}
	_ = mc.stdin.Close()
	if err := mc.cmd.Wait(); err != nil {
		t.Fatalf("read-only oberth mcp exit: %v", err)
	}
}
