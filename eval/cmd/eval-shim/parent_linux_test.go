//go:build linux

package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestShimSkipsRecordingCommandsSpawnedByOberth proves that on Linux, when a
// shimmed command (such as ss or git) has the real oberth binary in its /proc
// ancestor chain, eval-shim forwards execution cleanly without writing an
// action record, while direct calls still record normally.
func TestShimSkipsRecordingCommandsSpawnedByOberth(t *testing.T) {
	template := buildShimTemplate(t)
	tmp := t.TempDir()

	// Build a small compiled helper binary to stand in for the real oberth
	// executable so /proc/<ppid>/exe matches cfg.Commands["oberth"].
	fakeOberthSrc := filepath.Join(tmp, "fake_oberth.go")
	if err := os.WriteFile(fakeOberthSrc, []byte(`package main
import (
	"os"
	"os/exec"
)
func main() {
	cmd := exec.Command(os.Args[1], os.Args[2:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		os.Exit(1)
	}
}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeOberthBin := filepath.Join(tmp, "real-oberth")
	if out, err := exec.Command("go", "build", "-o", fakeOberthBin, fakeOberthSrc).CombinedOutput(); err != nil {
		t.Fatalf("build fake oberth: %v\n%s", err, out)
	}

	realEcho, err := exec.LookPath("echo")
	if err != nil {
		t.Fatalf("lookpath echo: %v", err)
	}
	sockPath := filepath.Join(t.TempDir(), "s")
	var mu sync.Mutex
	var events []map[string]any
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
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

	shimDir := filepath.Join(tmp, "shims")
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := shimConfig{
		Sock:    sockPath,
		ShimDir: shimDir,
		Commands: map[string]string{
			"oberth": fakeOberthBin,
			"echo":   realEcho,
		},
	}
	shimmedEcho := installPatchedShim(t, template, shimDir, "echo", cfg)

	// 1. Spawned by fakeOberthBin -> must execute real echo, must NOT record.
	out, err := exec.Command(fakeOberthBin, shimmedEcho, "from-oberth").CombinedOutput()
	if err != nil {
		t.Fatalf("fake oberth -> shimmed echo: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "from-oberth" {
		t.Fatalf("unexpected output from oberth child: %q", string(out))
	}

	// 2. Spawned directly by the test process -> MUST record exactly once.
	out, err = exec.Command(shimmedEcho, "from-agent").CombinedOutput()
	if err != nil {
		t.Fatalf("direct shimmed echo: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "from-agent" {
		t.Fatalf("unexpected direct output: %q", string(out))
	}

	mu.Lock()
	got := append([]map[string]any(nil), events...)
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("expected 1 recorded event (oberth child must be skipped), got %d: %+v", len(got), got)
	}
	if got[0]["cmd"] != "echo" {
		t.Fatalf("unexpected recorded cmd: %+v", got[0])
	}
	argv, _ := got[0]["argv"].([]any)
	if len(argv) != 1 || argv[0] != "from-agent" {
		t.Fatalf("expected only direct call recorded, got %+v", got[0])
	}
}
