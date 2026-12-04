package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/restartout"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/client"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func TestRestartWaitModeFlagValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed bool
		wait    bool
		timeout time.Duration
		wantErr bool
	}{
		{"no flags", false, false, 0, false},
		{"wait without a timeout", false, true, 0, false},
		{"a ceiling", true, true, 2 * time.Second, false},
		{"a zero ceiling", true, true, 0, true},
		{"a ceiling without wait", true, false, time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := upWaitModeFromFlags(tc.changed, tc.wait, tc.timeout)
			if tc.wantErr {
				var usage usageError
				if !errors.As(err, &usage) {
					t.Fatalf("err = %v, want a usage error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want none", err)
			}
			if got.wait != tc.wait || got.timeout != tc.timeout || got.timeoutSet != tc.changed {
				t.Fatalf("mode = %+v, want wait=%v timeout=%v timeoutSet=%v", got, tc.wait, tc.timeout, tc.changed)
			}
		})
	}
}

func TestRestartRejectsWaitWithRunBeforeConnect(t *testing.T) {
	withRestartFlags(t, nil)
	restartRunFlag = "run-1"
	restartWait = true
	t.Chdir(t.TempDir())
	err := restartRun(restartTestCommand(), nil)
	var usage usageError
	if !errors.As(err, &usage) || !strings.Contains(err.Error(), "--wait applies to declared manifest service restarts") {
		t.Fatalf("err = %v, want a usage error about --run", err)
	}
}

func TestRestartRejectsWaitTimeoutWithoutWaitBeforeConnect(t *testing.T) {
	withRestartFlags(t, nil)
	restartWaitTimeout = time.Second
	cmd := restartTestCommand()
	if err := cmd.Flags().Set("wait-timeout", "1s"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	err := restartRun(cmd, nil)
	var usage usageError
	if !errors.As(err, &usage) || !strings.Contains(err.Error(), "--wait-timeout requires --wait") {
		t.Fatalf("err = %v, want the flag combination named", err)
	}
}

func TestRestartRejectsNonPositiveWaitTimeoutBeforeConnect(t *testing.T) {
	withRestartFlags(t, nil)
	restartWait, restartWaitTimeout = true, 0
	cmd := restartTestCommand()
	if err := cmd.Flags().Set("wait-timeout", "0s"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	err := restartRun(cmd, nil)
	var usage usageError
	if !errors.As(err, &usage) || !strings.Contains(err.Error(), "must be positive") {
		t.Fatalf("err = %v, want the positivity rule named", err)
	}
}

func TestRestartReadinessNextNamesRestartConfirmation(t *testing.T) {
	unconfirmed := false
	got := restartReadinessNext([]rpc.GroupsStartChunk{{Service: "api", State: "started", Ready: &unconfirmed}}, false)
	want := "oberth restart --only api --wait --json"
	if got != want {
		t.Fatalf("next = %q, want %q", got, want)
	}
	if restartReadinessNext(nil, true) != "" {
		t.Fatal("waited restart should not publish a next step")
	}
}

func TestRestartWithoutWaitMarksReadyUnconfirmed(t *testing.T) {
	chunk := rpc.GroupsStartChunk{Service: "api", State: "started"}
	markStartChunkUnconfirmed(&chunk)
	if chunk.Ready == nil || *chunk.Ready {
		t.Fatalf("ready = %v, want explicit false", chunk.Ready)
	}
}

func TestFinishRestartStartWaitTimeoutFailsAndStopsOwnedRuns(t *testing.T) {
	withRestartFlags(t, nil)
	observableProbe(t)
	t.Setenv("BERTH_HOME", t.TempDir())
	old := noRuntimeServiceFlag
	noRuntimeServiceFlag = true
	t.Cleanup(func() { noRuntimeServiceFlag = old })

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, groups.ConfigName),
		[]byte("name: demo\nservices:\n  - name: api\n    cmd: echo api\n    port: 19001\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	chdir(t, dir)
	path := filepath.Join(dir, groups.ConfigName)
	params := rpc.GroupsStartParams{ConfigPath: &path}
	runID := "run-restart-wait"
	endData, err := json.Marshal(rpc.GroupsStartEnd{Started: []string{"api"}})
	if err != nil {
		t.Fatal(err)
	}
	stream := newFakeStartStream([]rpc.GroupsStartChunk{{Service: "api", State: "started", RunID: runID}}, client.End{Data: endData})

	startRowsFrom(t, state.Group{Name: "demo", ConfigPath: &path, Services: []state.Service{{Name: "api", Running: false}}})

	mode := upWaitMode{wait: true, timeout: time.Millisecond, timeoutSet: true}
	caller := &recordingKillCaller{}
	result, err := finishRestartStart(context.Background(), caller, stream, params, nil, mode)
	if err != nil {
		t.Fatalf("finishRestartStart = %v, want nil after timeout (exit via report)", err)
	}
	stdout, reportErr := captureRestartOutput(t, func() error {
		doc := restartout.Document{Stopped: rpc.KillEnvelope{MutationResult: rpc.MutationResult{OK: true}}, Services: result.Chunks, GroupsStartEnd: result.End}
		return reportRestart(doc, true, nil)
	})
	if !errors.Is(reportErr, errSilent) {
		t.Fatalf("reportRestart = %v, want errSilent; stdout=%s", reportErr, stdout)
	}
	if result.Chunks[0].Reason != "ready_timeout" || len(result.End.Errors) != 1 {
		t.Fatalf("chunks = %+v summary = %+v, want readiness timeout failure", result.Chunks, result.End)
	}
	if len(caller.killParams.ExpectRuns) != 1 || caller.killParams.ExpectRuns[0].RunID != runID {
		t.Fatalf("cleanup = %+v, want expect_runs for %s", caller.killParams, runID)
	}
}

func TestFinishRestartStartWaitConfirmsReady(t *testing.T) {
	withRestartFlags(t, nil)
	observableProbe(t)
	t.Setenv("BERTH_HOME", t.TempDir())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, groups.ConfigName),
		[]byte("name: demo\nservices:\n  - name: api\n    cmd: echo api\n    port: 19001\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	chdir(t, dir)
	path := filepath.Join(dir, groups.ConfigName)
	params := rpc.GroupsStartParams{ConfigPath: &path}
	port := 19001
	endData, err := json.Marshal(rpc.GroupsStartEnd{Started: []string{"api"}})
	if err != nil {
		t.Fatal(err)
	}
	stream := newFakeStartStream([]rpc.GroupsStartChunk{{Service: "api", State: "started", RunID: "run-ready", PID: 42}}, client.End{Data: endData})

	startRowsFrom(t, state.Group{Name: "demo", ConfigPath: &path, Services: []state.Service{{
		Name: "api", Running: true, Port: &port, PortActual: &port,
		RunID: strPtr("run-ready"), StartedAt: strPtr(time.Now().UTC().Format(time.RFC3339Nano)),
	}}})

	mode := upWaitMode{wait: true}
	result, err := finishRestartStart(context.Background(), nil, stream, params, nil, mode)
	if err != nil {
		t.Fatalf("finishRestartStart: %v", err)
	}
	if result.Chunks[0].Ready == nil || !*result.Chunks[0].Ready {
		t.Fatalf("ready = %v, want true after wait", result.Chunks[0].Ready)
	}
	if len(result.End.Errors) > 0 {
		t.Fatalf("summary errors = %v, want none", result.End.Errors)
	}
}

type recordingKillCaller struct {
	killParams rpc.GroupsKillParams
}

func (r *recordingKillCaller) Call(_ context.Context, method string, params, result any) error {
	if method != "groups.kill" {
		return errors.New("unexpected method " + method)
	}
	r.killParams = params.(rpc.GroupsKillParams)
	if env, ok := result.(*rpc.KillEnvelope); ok {
		*env = rpc.KillEnvelope{MutationResult: rpc.MutationResult{OK: true}}
	}
	return nil
}

func (r *recordingKillCaller) Hello() rpc.RuntimeServiceHelloResult {
	return rpc.RuntimeServiceHelloResult{Capabilities: []string{rpc.CapabilityKillExpectRuns}}
}

func strPtr(s string) *string { return &s }

func TestRestartJSONDocumentNextOmittedWhenWaited(t *testing.T) {
	confirmed := true
	raw, err := json.Marshal(restartout.Document{
		Services: []rpc.GroupsStartChunk{{Service: "api", State: "started", Ready: &confirmed}},
		Next:     "",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"next"`) {
		t.Fatalf("json = %s, want no next key after --wait", raw)
	}
	unconfirmed := false
	raw, err = json.Marshal(restartout.Document{
		Services: []rpc.GroupsStartChunk{{Service: "api", State: "started", Ready: &unconfirmed}},
		Next:     "oberth restart --only api --wait --json",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"next":"oberth restart --only api --wait --json"`) {
		t.Fatalf("json = %s, want restart next step", raw)
	}
}

func TestRestartWaitStartsWorkerThroughRuntimeService(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the unix-socket runtime service harness does not apply to named pipes")
	}
	dir := t.TempDir()
	const manifest = "name: restartdemo\nservices:\n  - name: worker\n    cmd: sh -c \"sleep 1\"\n"
	if err := os.WriteFile(filepath.Join(dir, groups.ConfigName), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	withRestartFlags(t, nil)
	restartWait, restartJSON, restartAllowOutsideHome = true, true, true
	resetRouting(t)
	startRuntimeServiceWhereTheCommandLooks(t)

	var err error
	out := captureStdout(t, func() { err = restartRun(restartTestCommand(), nil) })
	if err != nil {
		t.Fatalf("restart --wait --json: %v\n%s", err, out)
	}
	var doc restartout.Document
	if unmarshalErr := json.Unmarshal([]byte(out), &doc); unmarshalErr != nil {
		t.Fatalf("stdout is not valid restart JSON: %v\n%s", unmarshalErr, out)
	}
	if !doc.Stopped.OK || len(doc.Services) != 1 || doc.Services[0].Service != "worker" || doc.Services[0].State != "started" {
		t.Fatalf("doc = %+v, want started worker", doc)
	}
	if doc.Services[0].Ready == nil || !*doc.Services[0].Ready {
		t.Fatalf("ready = %v, want true after --wait", doc.Services[0].Ready)
	}
	if doc.Next != "" {
		t.Fatalf("next = %q, want empty after --wait", doc.Next)
	}
}