package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
)

func TestReadFileLogsFromStartsAtTheRunOffset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.log")
	earlier := "previous run: Shutting down\n"
	current := "booting\nERROR could not connect\nstill running\n"
	if err := os.WriteFile(path, []byte(earlier+current), 0o600); err != nil {
		t.Fatal(err)
	}

	doc, err := readFileLogsFrom(path, logRange{start: int64(len(earlier)), end: -1}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(doc.Lines, "|"), "booting|ERROR could not connect|still running"; got != want {
		t.Fatalf("lines = %q, want %q", got, want)
	}
	if doc.Truncated || doc.RunStartUnknown {
		t.Fatalf("document = %+v, want a complete, known run", doc)
	}

	// The same read with a smaller tail reports only the end of this run.
	doc, err = readFileLogsFrom(path, logRange{start: int64(len(earlier)), end: -1}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(doc.Lines, "|"), "ERROR could not connect|still running"; got != want {
		t.Fatalf("tail = %q, want %q", got, want)
	}
	if !doc.Truncated {
		t.Fatal("a shortened run did not report truncation")
	}
}

func TestReadFileLogsFromReportsARotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.log")
	if err := os.WriteFile(path, []byte("only current contents\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := readFileLogsFrom(path, logRange{start: 1 << 20, end: -1}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !doc.RunStartUnknown {
		t.Fatal("an offset past the end did not mark the run start unknown")
	}
	if got := strings.Join(doc.Lines, "|"); got != "only current contents" {
		t.Fatalf("lines = %q, want the readable file", got)
	}
}

func TestRunTailStartIsTheLastLinesOfTheRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.log")
	earlier := "old run\n"
	current := "one\ntwo\nthree\n"
	if err := os.WriteFile(path, []byte(earlier+current), 0o600); err != nil {
		t.Fatal(err)
	}
	start, err := runTailStart(path, logRange{start: int64(len(earlier)), end: -1}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(len(earlier + "one\n")); start != want {
		t.Fatalf("tail start = %d, want %d", start, want)
	}
	if got := string(mustReadAt(t, path, start, 1<<10)); got != "two\nthree\n" {
		t.Fatalf("from tail start = %q, want this run's last two lines", got)
	}

	// A run shorter than the tail starts at its own offset, not at the file top.
	start, err = runTailStart(path, logRange{start: int64(len(earlier)), end: -1}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if start != int64(len(earlier)) {
		t.Fatalf("short-run tail start = %d, want the run offset %d", start, len(earlier))
	}
}

func TestFindFirstErrorUsesTheFixedVocabulary(t *testing.T) {
	lines := []string{
		"booting",
		"listening on 3000",
		"ERROR could not connect to db",
		"Traceback (most recent call last)",
	}
	match := findFirstError(lines)
	if match == nil || match.Line != 3 || match.Text != "ERROR could not connect to db" {
		t.Fatalf("match = %+v, want line 3", match)
	}
	if got := findFirstError([]string{"all good", "errors: 0"}); got == nil || got.Line != 2 {
		t.Fatalf("match = %+v, want the fixed substring rule to include errors", got)
	}
	if got := findFirstError([]string{"all good"}); got != nil {
		t.Fatalf("match = %+v, want none", got)
	}
}

func TestLogsFirstErrorDocumentIsRunScoped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.log")
	earlier := "old ERROR from the previous run\n"
	current := "booting\nboom: Exception in worker\nstill running\n"
	if err := os.WriteFile(path, []byte(earlier+current), 0o600); err != nil {
		t.Fatal(err)
	}
	offset := int64(len(earlier))
	meta := logMetadata{Service: "api", RunID: "run-2", LogOffset: &offset}

	prev := logsJSONFlag
	logsJSONFlag = true
	t.Cleanup(func() { logsJSONFlag = prev })

	out := captureStdout(t, func() {
		if err := logsFirstErrorFromFile(path, logRange{start: offset, end: -1}, meta); err != nil {
			t.Fatal(err)
		}
	})
	var doc logsDocument
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if doc.FirstError == nil || doc.FirstError.Line != 2 {
		t.Fatalf("first_error = %+v, want line 2 of this run", doc.FirstError)
	}
	if doc.FirstError.Text != "boom: Exception in worker" {
		t.Fatalf("first_error text = %q", doc.FirstError.Text)
	}
	if doc.RunID != "run-2" || doc.LogOffset == nil || *doc.LogOffset != offset {
		t.Fatalf("metadata = run %q offset %v, want run-2 at %d", doc.RunID, doc.LogOffset, offset)
	}
	if doc.Lines == nil || len(doc.Lines) != 0 {
		t.Fatalf("lines = %v, want an empty array in first-error mode", doc.Lines)
	}
}

func TestLogsFirstErrorReportsNoMatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.log")
	if err := os.WriteFile(path, []byte("booting\nlistening\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := logsJSONFlag
	logsJSONFlag = true
	t.Cleanup(func() { logsJSONFlag = prev })

	out := captureStdout(t, func() {
		if err := logsFirstErrorFromFile(path, logRange{start: 0, end: -1}, logMetadata{Service: "api"}); err != nil {
			t.Fatal(err)
		}
	})
	var doc logsDocument
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if doc.FirstError != nil || !doc.NoFirstError {
		t.Fatalf("document = %+v, want no_first_error", doc)
	}
}

// A run's read must stop where the next generation of the same service began
// writing: the file is shared, and bytes past that point are another run's
// output — including the error that a later run crashed on.
func TestReadFileLogsFromStopsWhereTheNextRunBegan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.log")
	first := "booting\nlistening on 3000\n"
	second := "ERROR could not connect\n"
	if err := os.WriteFile(path, []byte(first+second), 0o600); err != nil {
		t.Fatal(err)
	}

	doc, err := readFileLogsFrom(path, logRange{start: 0, end: int64(len(first))}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(doc.Lines, "|"), "booting|listening on 3000"; got != want {
		t.Fatalf("lines = %q, want %q", got, want)
	}
	if doc.RunStartUnknown {
		t.Fatal("a range that is present in the file was reported as unknown")
	}
}

func TestLogsFirstErrorDoesNotBorrowALaterRunsLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.log")
	first := "booting\nlistening on 3000\n"
	second := "ERROR could not connect\n"
	if err := os.WriteFile(path, []byte(first+second), 0o600); err != nil {
		t.Fatal(err)
	}
	offset := int64(0)
	prev := logsJSONFlag
	logsJSONFlag = true
	t.Cleanup(func() { logsJSONFlag = prev })

	out := captureStdout(t, func() {
		if err := logsFirstErrorFromFile(path, logRange{start: offset, end: int64(len(first))},
			logMetadata{Service: "api", RunID: "run-1", LogOffset: &offset}); err != nil {
			t.Fatal(err)
		}
	})
	var doc logsDocument
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if doc.FirstError != nil {
		t.Fatalf("first_error = %+v, want none: that line belongs to the next run", doc.FirstError)
	}
	if !doc.NoFirstError {
		t.Fatalf("document = %+v, want no_first_error", doc)
	}
}

// runLogRange is the rule the read above depends on: a finished run ends where
// the next generation started, and a run that is still writing has no end.
func TestRunLogRangeEndsWhereTheNextGenerationStarted(t *testing.T) {
	first := rpc.RunRecord{ID: "r1", Group: "shop", Name: "api", Status: "exited",
		LogPath: "/logs/api.log", StartedAt: "2026-11-01T10:00:00Z", ExitedAt: "2026-11-01T10:02:00Z",
		LogOffset: int64Ptr(0)}
	second := rpc.RunRecord{ID: "r2", Group: "shop", Name: "api", Status: "exited",
		LogPath: "/logs/api.log", StartedAt: "2026-11-01T10:05:00Z", ExitedAt: "2026-11-01T10:07:00Z",
		LogOffset: int64Ptr(40)}
	live := rpc.RunRecord{ID: "r3", Group: "shop", Name: "api", Status: "running",
		LogPath: "/logs/api.log", StartedAt: "2026-11-01T10:08:00Z", LogOffset: int64Ptr(90)}
	records := []rpc.RunRecord{live, second, first}

	if got := runLogRange(first, records); got != (logRange{start: 0, end: 40, ended: true}) {
		t.Fatalf("first run range = %+v, want [0,40)", got)
	}
	if got := runLogRange(second, records); got != (logRange{start: 40, end: 90, ended: true}) {
		t.Fatalf("second run range = %+v, want [40,90)", got)
	}
	// The run that is still writing owns everything after its own start.
	if got := runLogRange(live, records); got != (logRange{start: 90, end: -1}) {
		t.Fatalf("live run range = %+v, want [90,EOF)", got)
	}
}

func TestRunLogRangeIgnoresRunsThatDidNotWriteAfterThisOne(t *testing.T) {
	first := rpc.RunRecord{ID: "r1", Group: "shop", Name: "api", Status: "exited",
		LogPath: "/logs/api.log", StartedAt: "2026-11-01T10:00:00Z", ExitedAt: "2026-11-01T10:02:00Z",
		LogOffset: int64Ptr(0)}
	// Started while the first run was still alive: its bytes are interleaved
	// with this run's, so no byte position separates the two.
	overlapping := rpc.RunRecord{ID: "r2", Group: "shop", Name: "api", Status: "exited",
		LogPath: "/logs/api.log", StartedAt: "2026-11-01T10:01:00Z", ExitedAt: "2026-11-01T10:03:00Z",
		LogOffset: int64Ptr(10)}
	// Another file entirely, and a record whose offset was never written down.
	elsewhere := rpc.RunRecord{ID: "r3", Group: "shop@old", Name: "api", Status: "exited",
		LogPath: "/other/api.log", StartedAt: "2026-11-01T10:05:00Z", ExitedAt: "2026-11-01T10:06:00Z",
		LogOffset: int64Ptr(5)}
	unrecorded := rpc.RunRecord{ID: "r4", Group: "shop", Name: "api", Status: "exited",
		LogPath: "/logs/api.log", StartedAt: "2026-11-01T10:07:00Z", ExitedAt: "2026-11-01T10:08:00Z"}

	records := []rpc.RunRecord{first, overlapping, elsewhere, unrecorded}
	if got := runLogRange(first, records); got != (logRange{start: 0, end: -1, ended: true}) {
		t.Fatalf("range = %+v, want an ended range: nothing recorded where this run's bytes end, but it cannot write more", got)
	}
}

// The newest finished run has no successor to record where it took over. It has
// ended all the same, so its range stops at the file as it is when read: a
// follow reads and returns instead of waiting for a generation that does not
// exist yet.
func TestRunLogRangeOfANewestFinishedRunEndsAtTheFile(t *testing.T) {
	ended := rpc.RunRecord{ID: "r1", Group: "shop", Name: "api", Status: "exited",
		LogPath: "/logs/api.log", StartedAt: "2026-11-01T10:00:00Z", ExitedAt: "2026-11-01T10:02:00Z",
		LogOffset: int64Ptr(120)}
	got := runLogRange(ended, []rpc.RunRecord{ended})
	if !got.bounded() {
		t.Fatalf("range = %+v, want a bound: the run has ended and cannot append", got)
	}
	if got.start != 120 || got.end != -1 {
		t.Fatalf("range = %+v, want the run's own bytes up to the file end", got)
	}
}

// A rotation between two runs leaves a later run's offset behind this one's:
// the file no longer holds this run at all, and the read says so instead of
// showing the newer generation.
func TestReadFileLogsFromReportsARotationBehindTheRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.log")
	if err := os.WriteFile(path, []byte("a fresh generation\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := readFileLogsFrom(path, logRange{start: 40, end: 10}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !doc.RunStartUnknown {
		t.Fatal("a range that ends behind its start was not reported as unknown")
	}
}

// Following a run that has ended prints its lines and returns: nothing that
// arrives later can belong to that run, so waiting would only show the next
// generation's output under this run's name.
func TestFollowOfAFinishedRunPrintsItsLinesAndStops(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.log")
	first := "booting\nlistening on 3000\n"
	second := "ERROR could not connect\n"
	if err := os.WriteFile(path, []byte(first+second), 0o600); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		if err := streamFileLogsFrom(context.Background(), path,
			logRange{start: 0, end: int64(len(first))}, false, 10, logMetadata{Service: "api"}); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "booting") || !strings.Contains(out, "listening on 3000") {
		t.Fatalf("output = %q, want this run's lines", out)
	}
	if strings.Contains(out, "ERROR") {
		t.Fatalf("output = %q, want nothing from the next run", out)
	}
}

// The same follow for a run that has ended with no successor recorded yet — the
// newest finished run. The file is still there to grow when the next generation
// starts, so the read must stop at the file rather than follow it: bytes that
// arrive afterwards belong to whichever run writes them, not to this one.
func TestFollowOfAFinishedRunWithoutASuccessorReturns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.log")
	if err := os.WriteFile(path, []byte("booting\nlistening on 3000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ended := rpc.RunRecord{ID: "r1", Group: "shop", Name: "api", Status: "exited",
		LogPath: path, StartedAt: "2026-11-01T10:00:00Z", ExitedAt: "2026-11-01T10:02:00Z",
		LogOffset: int64Ptr(0)}
	rng := runLogRange(ended, []rpc.RunRecord{ended})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	followed := make(chan error, 1)
	done := make(chan struct{})
	out := captureStdout(t, func() {
		go func() {
			defer close(done)
			followed <- streamFileLogsFrom(ctx, path, rng, false, 10, logMetadata{Service: "api", RunID: "r1"})
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			// The follow had no end and started waiting for a future run's
			// bytes: cancel it so the test can report it instead of hanging.
			cancel()
			<-done
			t.Error("following a run that has ended did not return")
		}
	})
	if err := <-followed; err != nil && !t.Failed() {
		t.Fatal(err)
	}
	if !t.Failed() && !strings.Contains(out, "listening on 3000") {
		t.Fatalf("output = %q, want the run's lines before returning", out)
	}
}

func TestUpAndRestartHelpMentionPrepare(t *testing.T) {
	for name, long := range map[string]string{"up": upCmd.Long, "restart": restartCmd.Long} {
		if !strings.Contains(long, "prepare:") {
			t.Errorf("%s Long missing prepare:", name)
		}
		if !strings.Contains(long, "prepare_inputs:") {
			t.Errorf("%s Long missing prepare_inputs:", name)
		}
	}
}

func TestLogsFromRunRecordsPreSpawnFailure(t *testing.T) {
	cases := []struct {
		name   string
		rec    rpc.RunRecord
		reason string
	}{
		{
			name: "dependency_not_ready without log path",
			rec: rpc.RunRecord{
				ID: "run-deps", Group: "shop", Name: "api", Status: "exited", PID: 0,
				Reason: "dependency_not_ready",
			},
			reason: "dependency_not_ready",
		},
		{
			name: "port_occupied without log path",
			rec: rpc.RunRecord{
				ID: "run-port", Group: "shop", Name: "web", Status: "exited", PID: 0,
				Reason: "port_occupied",
			},
			reason: "port_occupied",
		},
		{
			name: "log path set but offset never recorded",
			rec: rpc.RunRecord{
				ID: "run-path", Group: "shop", Name: "api", Status: "exited", PID: 0,
				Reason: "start_failed", LogPath: "/logs/api.log",
			},
			reason: "start_failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := logsFromRunRecords(context.Background(), tc.rec, nil)
			msg, hint := mustFailHint(t, err)
			if !strings.Contains(msg, tc.rec.ID) || !strings.Contains(msg, "before starting a process") {
				t.Fatalf("msg = %q, want run id and pre-spawn wording", msg)
			}
			if !strings.Contains(msg, tc.reason) {
				t.Fatalf("msg = %q, want reason %q", msg, tc.reason)
			}
			if !strings.Contains(hint, "oberth status --json") {
				t.Fatalf("hint = %q, want status --json", hint)
			}
			if strings.Contains(hint, "listener") || strings.Contains(hint, "with this version") {
				t.Fatalf("hint = %q, want no listener or legacy offset hint", hint)
			}
		})
	}
}

func TestPreSpawnFailureAppliesRuntimeRecordShape(t *testing.T) {
	dir := t.TempDir()
	assertPreSpawn := func(t *testing.T, rec rpc.RunRecord, records []rpc.RunRecord) {
		t.Helper()
		err := logsFromRunRecords(context.Background(), rec, records)
		msg, hint := mustFailHint(t, err)
		if strings.Contains(msg, "log file does not exist") || strings.Contains(hint, "start the service with `oberth up`") {
			t.Fatalf("msg = %q hint = %q, want pre-spawn not_found not generic file missing", msg, hint)
		}
		if !strings.Contains(hint, "oberth status --json") {
			t.Fatalf("hint = %q, want status --json", hint)
		}
	}

	t.Run("dependency reasons with RecordPreSpawnExit shape and no file", func(t *testing.T) {
		for _, reason := range []string{"dependency_not_ready", "dependency_timeout", "port_occupied"} {
			reason := reason
			t.Run(reason, func(t *testing.T) {
				rec := rpc.RunRecord{
					ID: "run-" + reason, Group: "shop", Name: "api", Status: "exited", PID: 0,
					Reason: reason, LogPath: filepath.Join(dir, "missing.log"), LogOffset: int64Ptr(0),
				}
				assertPreSpawn(t, rec, nil)
			})
		}
	})

	t.Run("dependency_not_ready ignores earlier generation bytes", func(t *testing.T) {
		path := filepath.Join(dir, "stale-deps.log")
		earlier := "old run ERROR stale\n"
		if err := os.WriteFile(path, []byte(earlier), 0o600); err != nil {
			t.Fatal(err)
		}
		rec := rpc.RunRecord{
			ID: "run-stale-deps", Group: "shop", Name: "api", Status: "exited", PID: 0,
			Reason: "dependency_not_ready", LogPath: path, LogOffset: int64Ptr(0),
			StartedAt: "2026-11-01T10:00:00Z", ExitedAt: "2026-11-01T10:01:00Z",
		}
		assertPreSpawn(t, rec, []rpc.RunRecord{rec})
	})

	t.Run("start_failed with no file", func(t *testing.T) {
		rec := rpc.RunRecord{
			ID: "run-no-file", Group: "shop", Name: "api", Status: "exited", PID: 0,
			Reason: "start_failed", LogPath: filepath.Join(dir, "nofile.log"), LogOffset: int64Ptr(0),
		}
		assertPreSpawn(t, rec, nil)
		err := logsFromRunRecords(context.Background(), rec, nil)
		_, hint := mustFailHint(t, err)
		if strings.Contains(hint, "oberth logs api --once") {
			t.Fatalf("hint = %q, must not tell caller to re-read a log file already confirmed missing", hint)
		}
	})

	t.Run("start_failed with only earlier bytes", func(t *testing.T) {
		path := filepath.Join(dir, "prepare-empty.log")
		earlier := "previous generation\n"
		if err := os.WriteFile(path, []byte(earlier), 0o600); err != nil {
			t.Fatal(err)
		}
		off := int64(len(earlier))
		rec := rpc.RunRecord{
			ID: "run-empty-prepare", Group: "shop", Name: "api", Status: "exited", PID: 0,
			Reason: "start_failed", LogPath: path, LogOffset: &off,
			StartedAt: "2026-11-01T10:00:00Z", ExitedAt: "2026-11-01T10:01:00Z",
		}
		assertPreSpawn(t, rec, []rpc.RunRecord{rec})
	})

	t.Run("start_failed returns prepare output", func(t *testing.T) {
		for name, earlier := range map[string]string{"fresh file": "", "after earlier run": "old line\n"} {
			name, earlier := name, earlier
			t.Run(name, func(t *testing.T) {
				path := filepath.Join(dir, "prepare-out-"+strings.ReplaceAll(name, " ", "-")+".log")
				prepare := "prepare wrote this\n"
				if err := os.WriteFile(path, []byte(earlier+prepare), 0o600); err != nil {
					t.Fatal(err)
				}
				off := int64(len(earlier))
				rec := rpc.RunRecord{
					ID: "run-prepare-out", Group: "shop", Name: "api", Status: "exited", PID: 0,
					Reason: "start_failed", LogPath: path, LogOffset: &off,
					StartedAt: "2026-11-01T10:00:00Z", ExitedAt: "2026-11-01T10:01:00Z",
				}
				doc, err := readFileLogsFrom(path, runLogRange(rec, []rpc.RunRecord{rec}), 10)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Join(doc.Lines, "|"); got != strings.TrimSpace(prepare) {
					t.Fatalf("lines = %q, want only prepare output", got)
				}
				prevColor := display.NoColor
				display.NoColor = true
				t.Cleanup(func() { display.NoColor = prevColor })
				out := captureStdout(t, func() {
					if err := logsFromRunRecords(context.Background(), rec, []rpc.RunRecord{rec}); err != nil {
						t.Fatal(err)
					}
				})
				if !strings.Contains(out, strings.TrimSpace(prepare)) {
					t.Fatalf("run logs = %q, want prepare output only", out)
				}
				if earlier != "" && strings.Contains(out, strings.TrimSpace(earlier)) {
					t.Fatalf("run logs = %q, want no earlier-generation line", out)
				}
			})
		}
	})

	t.Run("start_failed prepare output with first-error", func(t *testing.T) {
		path := filepath.Join(dir, "prepare-first-error.log")
		if err := os.WriteFile(path, []byte("ERROR from prepare\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		rec := rpc.RunRecord{
			ID: "run-prepare-fe", Group: "shop", Name: "api", Status: "exited", PID: 0,
			Reason: "start_failed", LogPath: path, LogOffset: int64Ptr(0),
			StartedAt: "2026-11-01T10:00:00Z", ExitedAt: "2026-11-01T10:01:00Z",
		}
		prev := logsFirstErr
		logsFirstErr = true
		t.Cleanup(func() { logsFirstErr = prev })
		out := captureStdout(t, func() {
			if err := logsFromRunRecords(context.Background(), rec, []rpc.RunRecord{rec}); err != nil {
				t.Fatal(err)
			}
		})
		if !strings.Contains(out, "ERROR from prepare") {
			t.Fatalf("output = %q, want the prepare error line", out)
		}
	})

	t.Run("dependency with first-error still pre-spawn", func(t *testing.T) {
		path := filepath.Join(dir, "deps-first-error.log")
		if err := os.WriteFile(path, []byte("ERROR stale\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		rec := rpc.RunRecord{
			ID: "run-deps-fe", Group: "shop", Name: "api", Status: "exited", PID: 0,
			Reason: "dependency_not_ready", LogPath: path, LogOffset: int64Ptr(0),
		}
		prev := logsFirstErr
		logsFirstErr = true
		t.Cleanup(func() { logsFirstErr = prev })
		assertPreSpawn(t, rec, nil)
	})
}

func TestPreSpawnFailureAppliesMatchesLogsFromRunRecords(t *testing.T) {
	dir := t.TempDir()
	rec := rpc.RunRecord{
		ID: "run-check", Group: "shop", Name: "api", Status: "exited", PID: 0,
		Reason: "dependency_not_ready", LogPath: filepath.Join(dir, "x.log"), LogOffset: int64Ptr(0),
	}
	handled, err := preSpawnFailureApplies(rec, nil)
	if !handled || err == nil {
		t.Fatalf("handled = %v err = %v, want pre-spawn", handled, err)
	}
	runErr := logsFromRunRecords(context.Background(), rec, nil)
	msg1, hint1 := mustFailHint(t, err)
	msg2, hint2 := mustFailHint(t, runErr)
	if msg1 != msg2 || hint1 != hint2 {
		t.Fatalf("logsFromRunRecords msg/hint = %q/%q, want %q/%q", msg2, hint2, msg1, hint1)
	}
}

func TestLogsFromRunRecordsUnchangedNotFoundHints(t *testing.T) {
	t.Run("listener-only run without log file", func(t *testing.T) {
		rec := rpc.RunRecord{ID: "live", Group: "shop", Name: "api", Status: "running", PID: 0}
		err := logsFromRunRecords(context.Background(), rec, nil)
		_, hint := mustFailHint(t, err)
		if !strings.Contains(hint, "for its listener") {
			t.Fatalf("hint = %q, want listener guidance", hint)
		}
	})
	t.Run("legacy run without log offset", func(t *testing.T) {
		rec := rpc.RunRecord{
			ID: "legacy", Group: "shop", Name: "api", Status: "exited", PID: 4242,
			LogPath: "/logs/api.log",
		}
		err := logsFromRunRecords(context.Background(), rec, nil)
		_, hint := mustFailHint(t, err)
		if !strings.Contains(hint, "with this version") {
			t.Fatalf("hint = %q, want restart-once hint", hint)
		}
	})
	t.Run("legacy exited run without pid or pre-spawn reason keeps offset hint", func(t *testing.T) {
		rec := rpc.RunRecord{
			ID: "legacy-stopped", Group: "shop", Name: "api", Status: "exited", PID: 0,
			Reason: "stopped", LogPath: "/logs/api.log",
		}
		err := logsFromRunRecords(context.Background(), rec, nil)
		_, hint := mustFailHint(t, err)
		if !strings.Contains(hint, "with this version") {
			t.Fatalf("hint = %q, want restart-once hint", hint)
		}
	})
}

func mustFailHint(t *testing.T, err error) (msg, hint string) {
	t.Helper()
	if err == nil {
		t.Fatal("want an error")
	}
	var ce *cliErr
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *cliErr", err)
	}
	if ce.Code != "not_found" {
		t.Fatalf("code = %q, want not_found", ce.Code)
	}
	return ce.Msg, ce.Hint
}

func TestSelectRunForLogsPicksTheNewestRun(t *testing.T) {
	records := []rpc.RunRecord{
		{ID: "old", Group: "shop", Name: "api", StartedAt: "2026-10-31T09:00:00Z", Status: "exited"},
		{ID: "new", Group: "shop", Name: "api", StartedAt: "2026-10-31T10:00:00Z", Status: "running"},
		// A newer failed run must not become "current" while the older process
		// is still alive.
		{ID: "failed-newer", Group: "shop", Name: "api", StartedAt: "2026-10-31T10:30:00Z", Status: "exited"},
		{ID: "other", Group: "shop", Name: "worker", StartedAt: "2026-10-31T11:00:00Z", Status: "running"},
		{ID: "elsewhere", Group: "shop@other", Name: "api", StartedAt: "2026-10-31T12:00:00Z", Status: "running"},
	}
	rec, err := selectRunForLogs(records, "shop", "api", "current")
	if err != nil {
		t.Fatal(err)
	}
	if rec.ID != "new" {
		t.Fatalf("current = %q, want new", rec.ID)
	}
	rec, err = selectRunForLogs(records, "shop", "api", "old")
	if err != nil {
		t.Fatal(err)
	}
	if rec.ID != "old" {
		t.Fatalf("selected = %q, want old", rec.ID)
	}
	if _, err := selectRunForLogs(records, "shop", "api", "missing"); err == nil {
		t.Fatal("an unknown run ID was accepted")
	}
	if _, err := selectRunForLogs(records, "shop", "api", "elsewhere"); err == nil {
		t.Fatal("a run from another group was selected")
	}
}

func mustReadAt(t *testing.T, path string, offset, length int64) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, length)
	n, err := f.ReadAt(buf, offset)
	if err != nil && n == 0 {
		t.Fatal(err)
	}
	return buf[:n]
}
