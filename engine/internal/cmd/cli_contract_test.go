package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
)

// The exit codes docs/cli.md documents, and the classification behind them.
// Everything a caller branches on has to come out of here.
func TestExitCodesMatchTheContract(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"failure", errors.New("boom"), exitFail},
		{"usage", usageError{errors.New("unknown flag: --nope")}, exitUsage},
		{"wrapped usage", fmt.Errorf("list: %w", usageError{errors.New("bad arg")}), exitUsage},
		{"coded failure", fail("not_found", "no process on port 3000"), exitFail},
		{"silent", errSilent, exitFail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := exitCodeFor(tc.err); got != tc.want {
				t.Fatalf("exitCodeFor(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

// TestPublicCommandSurfaceLandsInTheDocumentedLayers pins the whole public
// surface: every command, and the layer of docs/cli.md it belongs to. A command
// that lands in no layer, or in the wrong one, is a reader being sent to the
// wrong place — and the layering is the contract, not the help text's taste.
func TestPublicCommandSurfaceLandsInTheDocumentedLayers(t *testing.T) {
	want := map[string]string{
		// 事实
		"status": commandGroupFacts, "logs": commandGroupFacts, "events": commandGroupFacts,
		"worktrees": commandGroupFacts,
		// 操作
		"up": commandGroupOperations, "restart": commandGroupOperations,
		"down": commandGroupOperations, "start": commandGroupOperations, "kill": commandGroupOperations,
		// 代码与声明
		"git": commandGroupCode, "init": commandGroupCode,
		// 交接
		"workplace": commandGroupHandoff, "agent": commandGroupHandoff, "attn": commandGroupHandoff, "mcp": commandGroupHandoff,
		"init-hooks": commandGroupInfra, "uninit-hooks": commandGroupInfra,
		// 基础设施
		"runtime": commandGroupInfra,
		"config":  commandGroupInfra, "version": commandGroupInfra,
		"completion": commandGroupInfra, "doctor": commandGroupInfra,
		"feedback": commandGroupInfra, "setup": commandGroupInfra,
	}
	public := 0
	for _, command := range rootCmd.Commands() {
		if command.Hidden || command.Name() == "help" {
			continue
		}
		public++
		if got, ok := want[command.Name()]; !ok {
			t.Errorf("unexpected public root command %q", command.Name())
		} else if command.GroupID != got {
			t.Errorf("%s group = %q, want %q", command.Name(), command.GroupID, got)
		}
	}
	if public != len(want) {
		t.Fatalf("public command count = %d, want %d", public, len(want))
	}
}

func TestLowLevelCommandSurfacesStayNarrow(t *testing.T) {
	if startCmd.Use != "start [-d] [flags] -- <command> [args...]" {
		t.Fatalf("start usage = %q", startCmd.Use)
	}
	for _, name := range []string{"list", "json"} {
		if flag := startCmd.Flags().Lookup(name); flag != nil {
			t.Errorf("start --%s is a historical flag that should be removed", name)
		}
	}
	for _, name := range []string{"group", "session"} {
		if flag := killCmd.Flags().Lookup(name); flag == nil || !flag.Hidden {
			t.Errorf("kill --%s is part of the public command surface", name)
		}
	}
}

// A runtime service error keeps the code the wire promised: callers branch
// on error.data.code, so the CLI must not flatten it into "internal".
func TestRuntimeServiceErrorKeepsItsCode(t *testing.T) {
	const detail = "no process is listening on 127.0.0.1:3000"
	err := cliError(rpc.NewError(rpc.CodeNotFound, detail, "check the port"))

	var ce *cliErr
	if !errors.As(err, &ce) {
		t.Fatalf("err = %T, want *cliErr", err)
	}
	if ce.Code != "not_found" || ce.Msg != detail || ce.Hint != "check the port" {
		t.Fatalf("cliErr = %+v", ce)
	}
}

// The no-runtime-service direct scan returns a collector error, not an rpc.Error. A
// sandboxed agent must read observation_empty rather than "internal".
func TestObservationErrorKeepsItsCode(t *testing.T) {
	err := &ports.ObservationError{
		Code:   ports.CodeObservationEmpty,
		Detail: "netstat: exited 0 but printed no listening table",
		Hint:   "retry outside the sandbox",
	}
	code, msg, hint := describe(err)
	if code != ports.CodeObservationEmpty || msg != err.Detail || hint != err.Hint {
		t.Fatalf("describe = %q, %q, %q", code, msg, hint)
	}
}

// In JSON mode the error is a document on stderr, so a caller can parse one
// stream without guessing which one it got.
func TestReportErrorWritesJSONToStderr(t *testing.T) {
	prev := jsonMode
	jsonMode = true
	t.Cleanup(func() { jsonMode = prev })

	var buf bytes.Buffer
	code := reportError(&buf, failHint("invalid_config", "line 4: port must be a number", "fix the file"))
	if code != exitFail {
		t.Fatalf("code = %d, want %d", code, exitFail)
	}

	var doc struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		} `json:"error"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("stderr is not JSON: %v\n%s", err, buf.String())
	}
	if doc.Error.Code != "invalid_config" || doc.Error.Message != "line 4: port must be a number" {
		t.Fatalf("error document = %+v", doc.Error)
	}
	if doc.Error.Hint != "fix the file" {
		t.Fatalf("hint = %q", doc.Error.Hint)
	}
}

// The human rendering is the two lines the spec asks for: the detail, then the
// hint beneath it. With color on, the labels are tinted but the shape is the
// same two lines — pinned here with color off.
func TestReportErrorWritesDetailThenHint(t *testing.T) {
	prev, prevColor := jsonMode, display.NoColor
	jsonMode = false
	display.NoColor = true
	t.Cleanup(func() { jsonMode, display.NoColor = prev, prevColor })

	var buf bytes.Buffer
	reportError(&buf, failHint("not_found", "no process is listening", "run `oberth status`"))
	want := "error: no process is listening\nhint: run `oberth status`\n"
	if buf.String() != want {
		t.Fatalf("got %q, want %q", buf.String(), want)
	}
}

// With color on, the shape is unchanged: exactly two lines, the labels tinted
// and the message itself untouched.
func TestReportErrorColorsLabelsButKeepsTwoLines(t *testing.T) {
	prev, prevColor := jsonMode, display.NoColor
	jsonMode = false
	display.NoColor = false
	t.Cleanup(func() { jsonMode, display.NoColor = prev, prevColor })

	var buf bytes.Buffer
	reportError(&buf, failHint("not_found", "no process is listening", "run `oberth status`"))
	out := buf.String()
	if n := strings.Count(out, "\n"); n != 2 {
		t.Fatalf("colored error is %d lines, want 2:\n%q", n, out)
	}
	// Strip the ANSI sequences and compare the words: the color must not
	// change what the error says, only how the two labels look.
	if want := "error: no process is listening\nhint: run `oberth status`\n"; stripANSI(out) != want {
		t.Fatalf("colored error says %q, want %q", stripANSI(out), want)
	}
}

// stripANSI removes the color codes reportError wraps its labels in.
func stripANSI(s string) string {
	out := strings.Builder{}
	inEscape := false
	for _, r := range s {
		switch {
		case r == '\x1b':
			inEscape = true
		case inEscape && r == 'm':
			inEscape = false
		case !inEscape:
			out.WriteRune(r)
		}
	}
	return out.String()
}

// errSilent means "already reported" — non-zero, and quiet.
func TestErrSilentReportsNothing(t *testing.T) {
	var buf bytes.Buffer
	if code := reportError(&buf, errSilent); code != exitFail {
		t.Fatalf("code = %d, want %d", code, exitFail)
	}
	if buf.Len() != 0 {
		t.Fatalf("wrote %q, want nothing", buf.String())
	}
}

// A oberth.yaml at or above the directory names the project outright, and
// that name is what the runtime service resolves ports to — so it is what the scope has
// to carry, not the directory name.
func TestProjectAtPrefersTheConfigName(t *testing.T) {
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "backend")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	config := "name: my-project\nservices: []\n"
	if err := os.WriteFile(filepath.Join(dir, "oberth.yaml"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}

	name, root := projectAt(sub)
	if name != "my-project" || root != dir {
		t.Fatalf("projectAt = (%q, %q), want (my-project, %s)", name, root, dir)
	}
}

// `logs --json` is served by the runtime service only: the direct path execs into tail,
// leaving no output of its own to structure. Saying so beats printing nothing.
func TestLogsJSONWithoutARuntimeServiceIsRefused(t *testing.T) {
	resetRouting(t)
	t.Cleanup(func() { rootCmd.SetArgs(nil) })
	rootCmd.SetArgs([]string{"logs", "3000", "--json"})

	err := rootCmd.Execute()
	var ce *cliErr
	if !errors.As(err, &ce) || ce.Code != "runtime_service_unavailable" {
		t.Fatalf("err = %v, want a runtime_service_unavailable cliErr", err)
	}
}

func TestMCPCommandContract(t *testing.T) {
	for _, name := range []string{"worktree", "read-only", "print-config"} {
		flag := mcpCmd.Flags().Lookup(name)
		if flag == nil {
			t.Fatalf("mcp --%s is missing from the public contract", name)
		}
	}
	if f := mcpCmd.Flags().Lookup("print-config"); f.NoOptDefVal != "generic" {
		t.Fatalf("mcp --print-config NoOptDefVal = %q, want generic", f.NoOptDefVal)
	}
	wt := t.TempDir()
	bin := filepath.Join(t.TempDir(), "oberth")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"generic", "claude", "cursor"} {
		out, err := mcp.RenderClientConfig(target, bin, wt, true)
		if err != nil {
			t.Fatalf("RenderClientConfig(%q): %v", target, err)
		}
		if !json.Valid([]byte(out)) {
			t.Fatalf("%q config is not JSON: %s", target, out)
		}
		if !strings.Contains(out, "mcpServers") || !strings.Contains(out, "option-berth") {
			t.Fatalf("%q config missing option-berth server: %s", target, out)
		}
	}
	codex, err := mcp.RenderClientConfig("codex", bin, "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[mcp_servers.option_berth]", `env_vars = ["BERTH_HOME","BERTH_RUNTIME_SERVICE_SOCKET"]`} {
		if !strings.Contains(codex, want) {
			t.Fatalf("codex config missing %q:\n%s", want, codex)
		}
	}
}

func TestInitPublicSurfaceIsScopedByAction(t *testing.T) {
	for _, name := range []string{"force", "merge", "diff", "service", "agent", "adopt-draft"} {
		flag := initCmd.Flags().Lookup(name)
		if flag != nil {
			t.Errorf("init --%s is a historical flag that should be removed", name)
		}
	}
	for _, name := range []string{"dry-run", "json"} {
		if flag := initCmd.Flags().Lookup(name); flag == nil || flag.Hidden {
			t.Errorf("init --%s is not public", name)
		}
	}
	if initDraftCmd.Flags().Lookup("agent") != nil {
		t.Error("init draft exposes agent selection as a flag; it should be positional")
	}
	for _, name := range []string{"replace", "merge", "dry-run", "diff", "json"} {
		if flag := initAdoptCmd.Flags().Lookup(name); flag == nil || flag.Hidden {
			t.Errorf("init adopt --%s is not public", name)
		}
	}
}
