package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/client"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
)

func writeMinimalManifest(t *testing.T, dir, name string) {
	t.Helper()
	body := "name: " + name + "\nservices:\n  - name: api\n    cmd: sleep 3600\n"
	if err := os.WriteFile(filepath.Join(dir, groups.ConfigName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func isolateScan(t *testing.T) {
	t.Helper()
	prev := scanPorts
	scanPorts = func() ([]ports.ListeningPort, string, error) {
		return nil, "", nil
	}
	t.Cleanup(func() { scanPorts = prev })
}

func TestExecInspectRequiresWorktreeDir(t *testing.T) {
	_, err := execInspect(context.Background(), inspectExecOpts{})
	var usage usageError
	if !errors.As(err, &usage) {
		t.Fatalf("err = %v, want usageError", err)
	}
}

func TestExecInspectConcurrentWorktrees(t *testing.T) {
	t.Setenv("BERTH_HOME", t.TempDir())
	isolateScan(t)

	dirA := t.TempDir()
	dirB := t.TempDir()
	writeMinimalManifest(t, dirA, "alpha")
	writeMinimalManifest(t, dirB, "beta")

	ctx := context.Background()
	type out struct {
		res inspectExecResult
		err error
	}
	ch := make(chan out, 2)
	var wg sync.WaitGroup
	for _, tc := range []struct {
		dir  string
		want string
	}{
		{dirA, "alpha"},
		{dirB, "beta"},
	} {
		wg.Add(1)
		go func(dir, want string) {
			defer wg.Done()
			res, err := execInspect(ctx, inspectExecOpts{
				WorktreeDir:      dir,
				NoRuntimeService: true,
				Mark:             false,
			})
			ch <- out{res, err}
			if err != nil {
				return
			}
			if res.Status.Worktree.Name != want {
				t.Errorf("worktree name = %q, want %q", res.Status.Worktree.Name, want)
			}
			if res.Brief.Worktree.Name != want {
				t.Errorf("brief name = %q, want %q", res.Brief.Worktree.Name, want)
			}
			if res.World.Worktree.Group != want {
				t.Errorf("world group = %q, want %q", res.World.Worktree.Group, want)
			}
		}(tc.dir, tc.want)
	}
	wg.Wait()
	close(ch)
	for item := range ch {
		if item.err != nil {
			t.Fatal(item.err)
		}
	}
	if _, err := os.Stat(paths.SeenCLI()); err == nil {
		t.Fatal("seen-cli.json was written with Mark false")
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat seen-cli.json: %v", err)
	}
}

func TestExecLogsANSITruncationAndMaxBytes(t *testing.T) {
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "api.log")
	colored := "\x1b[31mhello\x1b[0m\nline-two\n"
	if err := os.WriteFile(logPath, []byte(colored), 0o644); err != nil {
		t.Fatal(err)
	}
	wt := t.TempDir()
	writeMinimalManifest(t, wt, "demo")
	offset := int64(0)
	rec := rpc.RunRecord{
		ID: "run-1", Name: "api", Group: "demo", Status: "exited",
		LogPath: logPath, LogOffset: &offset,
		StartedAt: "2020-01-01T00:00:00Z", ExitedAt: "2020-01-01T00:01:00Z",
	}
	prev := display.NoColor
	display.NoColor = false
	t.Cleanup(func() { display.NoColor = prev })

	doc, err := readRunLogDocument(rec, nil, false, 10, true, 8)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(doc.Lines[len(doc.Lines)-1], "\x1b[") {
		t.Fatalf("line still has ANSI: %q", doc.Lines[len(doc.Lines)-1])
	}
	if !doc.Truncated {
		t.Fatal("want Truncated true under byte cap")
	}
}

func TestExecLogsFirstErrorAndPreSpawn(t *testing.T) {
	wt := t.TempDir()
	writeMinimalManifest(t, wt, "demo")
	rec := rpc.RunRecord{
		ID: "run-x", Name: "api", Group: "demo", Status: "exited", PID: 0,
		Reason: "dependency_timeout", StartedAt: "2020-01-01T00:00:00Z",
	}
	handled, err := preSpawnFailureApplies(rec, nil)
	if !handled || err == nil {
		t.Fatalf("pre-spawn handled=%v err=%v", handled, err)
	}

	logPath := filepath.Join(t.TempDir(), "e.log")
	offset := int64(0)
	rec2 := rpc.RunRecord{
		ID: "run-y", Name: "api", Group: "demo", Status: "exited",
		LogPath: logPath, LogOffset: &offset,
		StartedAt: "2020-01-01T00:00:00Z", ExitedAt: "2020-01-01T00:01:00Z",
	}
	if err := os.WriteFile(logPath, []byte("INFO ok\nERROR boom\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	doc, err := readRunLogDocument(rec2, nil, true, 0, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if doc.FirstError == nil || !strings.Contains(doc.FirstError.Text, "ERROR") {
		t.Fatalf("first_error = %+v", doc.FirstError)
	}

	dirA := t.TempDir()
	dirB := t.TempDir()
	writeMinimalManifest(t, dirA, "aa")
	writeMinimalManifest(t, dirB, "bb")
	_, err = execLogs(context.Background(), logsExecOpts{
		WorktreeDir: dirA, Service: "api", NoRuntimeService: true,
	})
	if err == nil {
		t.Fatal("expected error without run records")
	}
	_, err = execLogs(context.Background(), logsExecOpts{
		WorktreeDir: "", Service: "api",
	})
	if !errors.As(err, &usageError{}) {
		t.Fatalf("empty worktree err = %v", err)
	}
}

func TestExecUpOnProgressWithoutStdout(t *testing.T) {
	endData, err := json.Marshal(rpc.GroupsStartEnd{Started: []string{"api"}})
	if err != nil {
		t.Fatal(err)
	}
	stream := newFakeStartStream([]rpc.GroupsStartChunk{
		{Service: "api", State: "starting", Phase: "prepare"},
		{Service: "api", State: "started", PID: 42},
	}, client.End{Data: endData})

	var progress []string
	chunks, end, err := collectStartChunksWith(stream, false, func(c rpc.GroupsStartChunk) {
		progress = append(progress, c.State)
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(progress) != 1 || progress[0] != "starting" {
		t.Fatalf("progress = %v, want one starting chunk", progress)
	}
	if len(chunks) != 1 || len(end.Started) != 1 {
		t.Fatalf("chunks=%d end=%+v", len(chunks), end)
	}
}

func TestExecRestartMultiServiceRefusal(t *testing.T) {
	dir := t.TempDir()
	body := "name: multi\nservices:\n  - name: api\n    cmd: sleep 1\n  - name: worker\n    cmd: sleep 1\n"
	if err := os.WriteFile(filepath.Join(dir, groups.ConfigName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := execRestart(context.Background(), restartExecOpts{
		WorktreeDir: dir,
		All:         false,
	})
	if code, _, _ := describe(err); code != "invalid_params" {
		t.Fatalf("err = %v, want multi-service refusal", err)
	}
}

func TestRestartCodeWarningsInScopesOnly(t *testing.T) {
	warnings := restartWarnings([]rpc.ServiceCode{
		{Name: "api", Changed: boolPtr(true)},
		{Name: "worker", Changed: boolPtr(true)},
	}, []string{"api"})
	if len(warnings) != 1 || warnings[0].Service != "api" {
		t.Fatalf("warnings = %+v", warnings)
	}
}

func TestExecDownSelectorRouting(t *testing.T) {
	dir := t.TempDir()
	writeMinimalManifest(t, dir, "demo")

	params, _, err := downParamsFromExec(downExecOpts{
		ManifestDir: dir,
		Force:       true,
	})
	if err != nil || params.ConfigPath == nil {
		t.Fatalf("manifest down: params=%+v err=%v", params, err)
	}

	_, _, err = downParamsFromExec(downExecOpts{
		WorktreeDir: "/tmp/wt",
		Identity:    "wt_abcd",
	})
	if !errors.As(err, &usageError{}) {
		t.Fatalf("combined selectors err = %v", err)
	}

	params, _, err = downParamsFromExec(downExecOpts{WorktreeDir: "relative/wt"})
	if err != nil || params.WorktreePath == nil || !filepath.IsAbs(*params.WorktreePath) {
		t.Fatalf("worktree params = %+v err=%v", params, err)
	}
}

func TestExecInspectNoRuntimeServiceNeverDials(t *testing.T) {
	t.Setenv("BERTH_HOME", t.TempDir())
	isolateScan(t)

	prevDial := dialRuntimeService
	dialRuntimeService = func(context.Context) (*client.Client, error) {
		t.Error("dialRuntimeService must not be called when NoRuntimeService is true")
		return nil, errors.New("unexpected dial")
	}
	t.Cleanup(func() { dialRuntimeService = prevDial })

	dir := t.TempDir()
	writeMinimalManifest(t, dir, "isolated")

	res, err := execInspect(context.Background(), inspectExecOpts{
		WorktreeDir:      dir,
		NoRuntimeService: true,
		SkipWorld:        true,
	})
	if err != nil {
		t.Fatalf("execInspect: %v", err)
	}
	if res.World.Schema != "" {
		t.Fatalf("SkipWorld=true still populated World: %+v", res.World)
	}
	if res.Brief.Worktree.Name != "isolated" {
		t.Fatalf("brief name = %q, want isolated", res.Brief.Worktree.Name)
	}
}

func TestCapLogDocumentBytesExactBoundsAndUTF8(t *testing.T) {
	under := capLogDocumentBytes(logsDocument{Lines: []string{"ab", "cd"}}, 10, true)
	if under.Truncated {
		t.Fatal("under-budget document must not set Truncated")
	}
	if len(under.Lines) != 2 {
		t.Fatalf("under-budget lines = %v", under.Lines)
	}

	// Single oversized multi-byte UTF-8 line must be truncated cleanly within maxBytes.
	single := capLogDocumentBytes(logsDocument{Lines: []string{"你好世界abc"}}, 7, true)
	if !single.Truncated {
		t.Fatal("oversized single line must set Truncated")
	}
	if len(single.Lines) != 1 || len(single.Lines[0]) > 7 || !utf8.ValidString(single.Lines[0]) {
		t.Fatalf("oversized single line = %q (len=%d, valid=%v)", single.Lines, len(single.Lines[0]), utf8.ValidString(single.Lines[0]))
	}
	if single.Lines[0] != "你好" {
		t.Fatalf("oversized single line = %q, want %q", single.Lines[0], "你好")
	}
}

func TestExecUpAndRestartOptionValidation(t *testing.T) {
	_, err := execUp(context.Background(), upExecOpts{
		WorktreeDir:    t.TempDir(),
		Wait:           false,
		WaitTimeout:    5 * time.Second,
		WaitTimeoutSet: true,
	})
	if !errors.As(err, &usageError{}) {
		t.Fatalf("execUp wait-timeout without wait err = %v, want usageError", err)
	}

	_, err = execRestart(context.Background(), restartExecOpts{
		WorktreeDir: t.TempDir(),
		All:         true,
		Only:        []string{"api"},
	})
	if !errors.As(err, &usageError{}) {
		t.Fatalf("execRestart all+only err = %v, want usageError", err)
	}
}

func TestRunRestartDocumentWireShapeUnchanged(t *testing.T) {
	raw, err := json.Marshal(runRestartDocument{
		RestartedOf: "run-1",
		RunID:       "run-2",
		PID:         99,
		LogPath:     "/tmp/x.log",
	})
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"service", "group"} {
		if _, ok := obj[forbidden]; ok {
			t.Fatalf("runRestartDocument leaked unexpected wire field %q: %s", forbidden, raw)
		}
	}
}

func boolPtr(v bool) *bool { return &v }