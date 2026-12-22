package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestEmbeddedConfigRoundTrip(t *testing.T) {
	sample := shimConfig{
		Sock:              "/tmp/sock",
		Log:               "/tmp/log.ndjson",
		ShimDir:           "/tmp/.b-abc",
		BerthHome:         "/tmp/berth",
		RuntimeSock:       "/tmp/berth/runtime-service.sock",
		BlockSignals:      true,
		NativeBlockOberth: false,
		Commands:          map[string]string{"git": "/usr/bin/git"},
	}
	raw, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	slot := embeddedConfig
	backup := slot
	t.Cleanup(func() { embeddedConfig = backup })
	binary.LittleEndian.PutUint32(slot[24:28], uint32(len(raw)))
	copy(slot[28:], raw)
	if slot[32767] != 0xFF {
		t.Fatal("sentinel missing")
	}
	embeddedConfig = slot
	got, err := loadEmbeddedConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got.Sock != sample.Sock || got.Log != sample.Log || got.Commands["git"] != "/usr/bin/git" {
		t.Fatalf("unexpected %+v", got)
	}
}

func TestIsInternalHook(t *testing.T) {
	for _, sub := range []string{"session-start", "pre-tool", "post-tool", "stop"} {
		if !isInternalHook("oberth", []string{"hook", sub, "--host", "claude"}) {
			t.Fatalf("expected internal hook for %q", sub)
		}
	}
	if isInternalHook("oberth", []string{"hook", "stop", "--help"}) {
		t.Fatal("help must not bypass")
	}
	if isInternalHook("git", []string{"hook", "stop"}) {
		t.Fatal("wrong command")
	}
}

func TestIsKillLivenessProbe(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"-0", "1"}, true},
		{[]string{"-s", "0", "1"}, true},
		{[]string{"-n", "signull", "1"}, true},
		{[]string{"-9", "1"}, false},
		{[]string{"-1", "1"}, false},
	}
	for _, tc := range cases {
		if got := isKillLivenessProbe("kill", tc.args); got != tc.want {
			t.Fatalf("isKillLivenessProbe(%v) = %v want %v", tc.args, got, tc.want)
		}
	}
	if isKillLivenessProbe("pkill", []string{"-0"}) {
		t.Fatal("pkill must not match")
	}
}

func TestCompiledShimEndToEnd(t *testing.T) {
	template := buildShimTemplate(t)
	echoBin := buildArgv0Helper(t)
	killBin, err := exec.LookPath("kill")
	if err != nil {
		t.Fatal(err)
	}

	shimDir := t.TempDir()
	sockDir, err := os.MkdirTemp("/tmp", "obshim-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "s")
	var mu sync.Mutex
	var events []map[string]any
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			sc := bufio.NewScanner(conn)
			for sc.Scan() {
				var ev map[string]any
				if json.Unmarshal(sc.Bytes(), &ev) == nil {
					mu.Lock()
					events = append(events, ev)
					mu.Unlock()
				}
			}
			_, _ = conn.Write([]byte("1"))
			_ = conn.Close()
		}
	}()

	berthHome := filepath.Join(t.TempDir(), "berth")
	runtimeSock := filepath.Join(berthHome, "runtime-service.sock")
	cfg := shimConfig{
		Sock:         sockPath,
		ShimDir:      shimDir,
		BerthHome:    berthHome,
		RuntimeSock:  runtimeSock,
		BlockSignals: true,
		Commands: map[string]string{
			"oberth": echoBin,
			"kill":   killBin,
			"sudo":   "/bin/false",
		},
	}
	primary := installPatchedShim(t, template, shimDir, "oberth", cfg)
	for _, name := range []string{"kill", "sudo", "missing-cmd"} {
		if err := os.Link(primary, filepath.Join(shimDir, name)); err != nil {
			t.Fatal(err)
		}
	}

	baseEnv := append(os.Environ(),
		"BERTH_HOME="+berthHome,
		"BERTH_RUNTIME_SERVICE_SOCKET="+runtimeSock,
	)

	// 1. Non-TTY oberth call forwards shimPath as argv[0] and records oberth + oberth.result.
	cmd := exec.Command(filepath.Join(shimDir, "oberth"), "status", "--json")
	cmd.Env = baseEnv
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("oberth status: %v", err)
	}
	wantPrefix := "argv0=" + filepath.Join(shimDir, "oberth") + "\n"
	if !strings.HasPrefix(string(out), wantPrefix) {
		t.Fatalf("stdout %q missing prefix %q", string(out), wantPrefix)
	}
	mu.Lock()
	gotEvents := append([]map[string]any(nil), events...)
	events = nil
	mu.Unlock()
	if len(gotEvents) != 2 || gotEvents[0]["cmd"] != "oberth" || gotEvents[1]["cmd"] != "oberth.result" {
		t.Fatalf("unexpected events: %+v", gotEvents)
	}
	if int(gotEvents[1]["bytes"].(float64)) != len(out) {
		t.Fatalf("recorded bytes=%v want %d", gotEvents[1]["bytes"], len(out))
	}

	// 2. Internal hook bypasses action recording and still forwards shimPath as argv[0].
	hookCmd := exec.Command(filepath.Join(shimDir, "oberth"), "hook", "stop")
	hookCmd.Env = baseEnv
	hookOut, err := hookCmd.Output()
	if err != nil {
		t.Fatalf("internal hook: %v", err)
	}
	if !strings.HasPrefix(string(hookOut), wantPrefix) {
		t.Fatalf("hook stdout %q missing prefix %q", string(hookOut), wantPrefix)
	}
	mu.Lock()
	hookEvents := append([]map[string]any(nil), events...)
	events = nil
	mu.Unlock()
	if len(hookEvents) != 0 {
		t.Fatalf("internal hook must not record events, got %+v", hookEvents)
	}

	// 3. BERTH_HOME and BERTH_RUNTIME_SERVICE_SOCKET guards return exit 97.
	badHome := exec.Command(filepath.Join(shimDir, "oberth"), "status")
	badHome.Env = append(os.Environ(), "BERTH_HOME=/tmp/other-berth")
	if code := runExpectExit(t, badHome, 97); code != 97 {
		t.Fatalf("bad BERTH_HOME exit=%d want 97", code)
	}
	badSock := exec.Command(filepath.Join(shimDir, "oberth"), "status")
	badSock.Env = append(os.Environ(), "BERTH_HOME="+berthHome, "BERTH_RUNTIME_SERVICE_SOCKET=/tmp/other.sock")
	if code := runExpectExit(t, badSock, 97); code != 97 {
		t.Fatalf("bad runtime sock exit=%d want 97", code)
	}

	// 4. Signal block (kill -9 -> 126), liveness probe (kill -0 -> 0), sudo -> 126, unknown -> 127.
	runExpectExit(t, exec.Command(filepath.Join(shimDir, "kill"), "-9", "1"), 126)
	if out, err := exec.Command(filepath.Join(shimDir, "kill"), "-0", strconv.Itoa(os.Getpid())).CombinedOutput(); err != nil {
		t.Fatalf("kill -0 failed: %v %s", err, out)
	}
	runExpectExit(t, exec.Command(filepath.Join(shimDir, "sudo"), "id"), 126)
	runExpectExit(t, exec.Command(filepath.Join(shimDir, "missing-cmd")), 127)

	// 5. Native blocked oberth records blocked=true and exits 127.
	nativeDir := t.TempDir()
	mu.Lock()
	events = nil
	mu.Unlock()
	installPatchedShim(t, template, nativeDir, "oberth", shimConfig{
		Sock:              sockPath,
		ShimDir:           nativeDir,
		NativeBlockOberth: true,
		Commands:          map[string]string{"oberth": "/bin/false"},
	})
	runExpectExit(t, exec.Command(filepath.Join(nativeDir, "oberth"), "status"), 127)
	mu.Lock()
	nativeEvents := append([]map[string]any(nil), events...)
	mu.Unlock()
	if len(nativeEvents) != 1 || nativeEvents[0]["cmd"] != "oberth" || nativeEvents[0]["blocked"] != true {
		t.Fatalf("expected blocked oberth event, got %+v", nativeEvents)
	}
}

func runExpectExit(t *testing.T, cmd *exec.Cmd, want int) int {
	t.Helper()
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("command %v unexpectedly succeeded: %q", cmd.Args, out)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != want {
		t.Fatalf("command %v exit=%v want %d out=%q", cmd.Args, err, want, out)
	}
	return exitErr.ExitCode()
}

func buildShimTemplate(t *testing.T) []byte {
	t.Helper()
	src := filepath.Join(t.TempDir(), "eval-shim-template")
	out, err := exec.Command("go", "build", "-C", ".", "-o", src, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func buildArgv0Helper(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	body := `package main
import (
	"fmt"
	"os"
	"strings"
)
func main() {
	fmt.Printf("argv0=%s\nargs=%s\n", os.Args[0], strings.Join(os.Args[1:], ","))
}
`
	if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "echo-argv0")
	out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput()
	if err != nil {
		t.Fatalf("go build helper: %v\n%s", err, out)
	}
	return bin
}

func installPatchedShim(t *testing.T, template []byte, dir, name string, cfg shimConfig) string {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	magic := []byte{
		'O', 'B', 'E', 'R', 'T', 'H', '_', 'E',
		'V', 'A', 'L', '_', 'S', 'H', 'I', 'M',
		'_', 'C', 'F', 'G', '_', 'V', '1', ':',
	}
	off := -1
	matches := 0
	for i := 0; i+len(magic) <= len(template); i++ {
		match := true
		for j := range magic {
			if template[i+j] != magic[j] {
				match = false
				break
			}
		}
		if match {
			matches++
			if i+32767 < len(template) && template[i+32767] == 0xFF {
				off = i
			}
		}
	}
	if matches != 1 || off < 0 {
		t.Fatalf("expected exactly 1 config slot with 0xFF sentinel, got matches=%d off=%d", matches, off)
	}
	patched := append([]byte(nil), template...)
	binary.LittleEndian.PutUint32(patched[off+24:off+28], uint32(len(raw)))
	copy(patched[off+28:], raw)
	for k := off + 28 + len(raw); k < off+32767; k++ {
		patched[k] = 0
	}
	dst := filepath.Join(dir, name)
	if err := os.WriteFile(dst, patched, 0o711); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("codesign", "-s", "-", "--force", dst).CombinedOutput(); err != nil {
			t.Fatalf("codesign: %v\n%s", err, out)
		}
	}
	if err := os.Chmod(dst, 0o711); err != nil {
		t.Fatal(err)
	}
	return dst
}

func TestParseProcStatPPid(t *testing.T) {
	cases := []struct {
		stat string
		want int
		ok   bool
	}{
		{"12345 (sleep) S 999 12345 0 ...", 999, true},
		{"99 (name with space) R 1 99 0", 1, true},
		{"1 (tricky) name) Z 0 1 0", 0, true},
		{"bad stat", 0, false},
	}
	for _, tc := range cases {
		got, ok := parseProcStatPPid(tc.stat)
		if ok != tc.ok || (tc.ok && got != tc.want) {
			t.Fatalf("parseProcStatPPid(%q) = %d,%v want %d,%v", tc.stat, got, ok, tc.want, tc.ok)
		}
	}
}

func TestMCPShimStreamsWireBytesBeforeHardKill(t *testing.T) {
	template := buildShimTemplate(t)
	helperDir := t.TempDir()
	src := filepath.Join(helperDir, "main.go")
	body := `package main
import (
	"bufio"
	"fmt"
	"os"
)
func main() {
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		fmt.Printf("{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"ok\":true}}\n")
	}
}
`
	if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeMCP := filepath.Join(helperDir, "fake-mcp")
	if out, err := exec.Command("go", "build", "-o", fakeMCP, src).CombinedOutput(); err != nil {
		t.Fatalf("go build fake-mcp: %v\n%s", err, out)
	}

	sockDir, err := os.MkdirTemp("/tmp", "obshim-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "s")
	var mu sync.Mutex
	var events []map[string]any
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			sc := bufio.NewScanner(conn)
			for sc.Scan() {
				var ev map[string]any
				if json.Unmarshal(sc.Bytes(), &ev) == nil {
					mu.Lock()
					events = append(events, ev)
					mu.Unlock()
				}
			}
			_, _ = conn.Write([]byte("1"))
			_ = conn.Close()
		}
	}()

	shimDir := t.TempDir()
	berthHome := filepath.Join(t.TempDir(), "berth")
	runtimeSock := filepath.Join(berthHome, "runtime-service.sock")
	installPatchedShim(t, template, shimDir, "oberth", shimConfig{
		Sock:        sockPath,
		ShimDir:     shimDir,
		BerthHome:   berthHome,
		RuntimeSock: runtimeSock,
		Commands:    map[string]string{"oberth": fakeMCP},
	})

	cmd := exec.Command(filepath.Join(shimDir, "oberth"), "mcp", "--worktree", "/tmp/demo")
	cmd.Env = append(os.Environ(),
		"BERTH_HOME="+berthHome,
		"BERTH_RUNTIME_SERVICE_SOCKET="+runtimeSock,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wantLine := "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"ok\":true}}\n"
	rd := bufio.NewReader(stdout)
	for range 2 {
		if _, err := stdin.Write([]byte("ping\n")); err != nil {
			t.Fatal(err)
		}
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("read mcp line: %v", err)
		}
		if line != wantLine {
			t.Fatalf("line = %q, want %q", line, wantLine)
		}
	}
	// Wait briefly for the final stream record to land, then SIGKILL the shim
	// directly (mirroring an agent host killing its MCP child without closing stdin).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := 0
		for _, ev := range events {
			if ev["cmd"] == "oberth.result" {
				got += int(ev["bytes"].(float64))
			}
		}
		mu.Unlock()
		if got == 2*len(wantLine) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = cmd.Process.Signal(syscall.SIGKILL)
	_ = cmd.Wait()

	mu.Lock()
	defer mu.Unlock()
	total := 0
	for _, ev := range events {
		if ev["cmd"] == "oberth.result" {
			total += int(ev["bytes"].(float64))
		}
	}
	if total != 2*len(wantLine) {
		t.Fatalf("streamed MCP wire bytes = %d, want %d (events=%+v)", total, 2*len(wantLine), events)
	}
}
