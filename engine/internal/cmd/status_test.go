package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runs"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
)

// enableAttention writes the settings file that grants consent. Publishing the
// attention artifact is gated on it, so every case that expects a path has to
// state the person enabled the enhancement first.
func enableAttention(t *testing.T) {
	t.Helper()
	path := paths.AttnConfigPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"schema":"oberth.attn-settings/v1","enabled":true,"endpoint":"https://assess.example/decisions","model":"test/model","api_key":"k"}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPublishAttentionWritesFactArtifact(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	enableAttention(t)
	code := 1
	root := t.TempDir()
	doc := statusDocument{
		Scope: display.Scope{Root: root},
		Worktree: state.Group{Services: []state.Service{{
			Name: "api", LastExit: &state.ServiceExit{Code: code, Reason: "start_failed"},
		}}},
	}
	path := publishAttention(&doc)
	if path == "" {
		t.Fatal("publishAttention returned no path")
	}
	artifact, err := attn.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if doc.AttnRevision != artifact.StateRevision {
		t.Fatalf("attn_revision = %q, artifact state_revision = %q", doc.AttnRevision, artifact.StateRevision)
	}
	if artifact.Event.Kind != attn.EventServiceFailed || artifact.Assessment != nil {
		t.Fatalf("artifact = %+v, want fact-only service failure", artifact)
	}
	if err := attn.Clear(home, root); err != nil {
		t.Fatal(err)
	}
	if _, err := attn.Read(path); err == nil {
		t.Fatal("cleared attention artifact still exists")
	}
}

func TestPublishAttentionPreservesAssessmentOnStableRefresh(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	enableAttention(t)
	root := t.TempDir()
	doc := statusDocument{
		Scope: display.Scope{Root: root},
		Worktree: state.Group{Services: []state.Service{{
			Name: "api", LastExit: &state.ServiceExit{Code: 1, Reason: "start_failed", RunID: "run-1"},
		}}},
	}
	path := publishAttention(&doc)
	if path == "" {
		t.Fatal("publishAttention returned no path")
	}
	needsHuman := 0.9
	if err := attn.UpdateAssessment(path, attn.Assessment{NeedsHuman: &needsHuman, NextOption: "restart_service"}); err != nil {
		t.Fatal(err)
	}
	if got := publishAttention(&doc); got != path {
		t.Fatalf("path changed across refresh: %q -> %q", path, got)
	}
	artifact, err := attn.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if artifact.Assessment == nil || artifact.Assessment.NextOption != "restart_service" {
		t.Fatalf("assessment lost across status refresh: %+v", artifact.Assessment)
	}
}

func TestPublishAttentionCarriesScopedPortsAndHistory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	enableAttention(t)
	root := t.TempDir()
	declared, actual := 3000, 3001
	projectRoot := root
	doc := statusDocument{
		Scope: display.Scope{Root: root},
		Worktree: state.Group{Services: []state.Service{{
			Name: "api", Running: true, Port: &declared, PortActual: &actual,
		}}},
		Ports: []state.Port{
			{Port: 9000, Cwd: root, ProjectRoot: &projectRoot},
			{Port: 9001, Cwd: t.TempDir()},
		},
		Exits: []rpc.RunRecord{{Name: "api", ID: "run-1", Reason: "crashed", ExitedAt: "2026-09-27T00:59:00Z"}},
	}
	path := publishAttention(&doc)
	if path == "" {
		t.Fatal("publishAttention returned no path")
	}
	artifact, err := attn.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	// One event, not two: the scoped listener is a fact `status` shows, and an
	// undeclared listener is no longer an anomaly worth a handoff.
	if len(artifact.Events) != 1 || artifact.Events[0].Kind != attn.EventManifestConflict {
		t.Fatalf("events = %+v, want the manifest conflict only", artifact.Events)
	}
}

func TestPublishAttentionClearsAfterRecovery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	enableAttention(t)
	root := t.TempDir()
	failed := statusDocument{
		Scope: display.Scope{Root: root},
		Worktree: state.Group{Services: []state.Service{{
			Name: "api", LastExit: &state.ServiceExit{Reason: "crashed"},
		}}},
	}
	path := publishAttention(&failed)
	if path == "" {
		t.Fatal("publishAttention returned no path")
	}
	recovered := failed
	recovered.Worktree.Services = []state.Service{{Name: "api", Running: true}}
	if got := publishAttention(&recovered); got != "" {
		t.Fatalf("recovery returned attention path %q", got)
	}
	if recovered.AttnPath != "" || recovered.AttnRevision != "" {
		t.Fatalf("recovery left status handoff fields: path=%q revision=%q", recovered.AttnPath, recovered.AttnRevision)
	}
	if _, err := attn.Read(path); err == nil {
		t.Fatal("recovery left stale attention artifact")
	}
}

func TestPrintStatusFailureShowsTheNewestExitPerService(t *testing.T) {
	code1, code2 := 127, 7
	out := captureStdout(t, func() {
		printStatusFailure(statusDocument{Exits: []rpc.RunRecord{
			{Name: "missing", Reason: "start_failed", ExitCode: &code1,
				LastLines: []string{"exec: command not found"}, Hint: "oberth logs missing --once",
				ExitedAt: "2026-10-30T12:02:00Z"},
			{Name: "crashed", Reason: "crashed", ExitCode: &code2,
				LastLines: []string{"worker exited"}, Hint: "oberth logs crashed --once",
				ExitedAt: "2026-10-30T12:01:00Z"},
			// An older generation of the same service must not add a second row.
			{Name: "crashed", Reason: "crashed", ExitCode: &code2,
				LastLines: []string{"worker exited earlier"}, ExitedAt: "2026-10-30T11:00:00Z"},
		}})
	})
	if !strings.Contains(out, "missing") || !strings.Contains(out, "crashed") {
		t.Fatalf("failure output = %q, want both service failures", out)
	}
	if strings.Count(out, "failed") != 2 {
		t.Fatalf("failure output = %q, want one failure row per service", out)
	}
	if strings.Count(out, "next") != 2 || !strings.Contains(out, "oberth logs missing --once") {
		t.Fatalf("failure output = %q, want one actionable next step per failure", out)
	}
}

func TestCurrentFailuresSkipsRunningAndSuperseded(t *testing.T) {
	doc := statusDocument{
		Worktree: state.Group{Services: []state.Service{
			{Name: "api", Running: true},
			{Name: "worker", LastExit: &state.ServiceExit{Reason: "crashed", Code: 1, RunID: "worker-2"}},
		}},
		Exits: []rpc.RunRecord{
			{ID: "api-run", Name: "api", Reason: "crashed", ExitedAt: "2026-10-30T12:03:00Z"},
			{ID: "worker-2", Name: "worker", Reason: "crashed", ExitedAt: "2026-10-30T12:02:00Z"},
			{ID: "worker-1", Name: "worker", Reason: "crashed", ExitedAt: "2026-10-30T12:01:00Z"},
		},
	}
	got := currentFailures(doc)
	if len(got) != 1 || got[0].ID != "worker-2" {
		t.Fatalf("current failures = %+v, want only the current worker exit", got)
	}

	// A newer routine stop is the service's current last_exit; the older crash
	// stays history and is not shown as a current failure.
	doc.Worktree.Services[1].LastExit = &state.ServiceExit{Reason: "stopped", RunID: "worker-3"}
	doc.Exits = append([]rpc.RunRecord{
		{ID: "worker-3", Name: "worker", Reason: "stopped", ExitedAt: "2026-10-30T12:04:00Z"},
	}, doc.Exits...)
	if got := currentFailures(doc); len(got) != 0 {
		t.Fatalf("current failures = %+v, want none after a routine stop", got)
	}
}

func TestPrintStatusFailureNamesThePortHolder(t *testing.T) {
	code := 1
	out := captureStdout(t, func() {
		printStatusFailure(statusDocument{
			Worktree: state.Group{Name: "shop"},
			Exits: []rpc.RunRecord{{
				Name: "api", Reason: "port_occupied", ExitCode: &code,
				PortHolder: &state.PortHolder{
					Port: 3000, PID: 4242, Command: "node server.js",
					Kind: state.PortHolderRun, Group: "shop@other", Name: "api",
				},
			}},
		})
	})
	for _, want := range []string{"port 3000", "4242", "node server.js", "another worktree"} {
		if !strings.Contains(out, want) {
			t.Fatalf("failure output = %q, want %q", out, want)
		}
	}
}

func TestPrintStatusFailureSkipsRoutineStops(t *testing.T) {
	code := 137
	out := captureStdout(t, func() {
		printStatusFailure(statusDocument{Exits: []rpc.RunRecord{
			{Name: "forced", Reason: "stopped", ExitCode: &code, LastLines: []string{"last line before SIGKILL"}},
			{Name: "clean", Reason: "exited", ExitCode: &code, LastLines: []string{"finished"}},
		}})
	})
	if out != "" {
		t.Fatalf("routine stop output = %q, want no failure or next-step rows", out)
	}
}

func TestPrintStatusFailureStillSuggestsLogsWithoutTail(t *testing.T) {
	code := 1
	out := captureStdout(t, func() {
		printStatusFailure(statusDocument{Exits: []rpc.RunRecord{
			{Name: "silent", Reason: "start_failed", ExitCode: &code, Hint: "oberth logs silent --once"},
			{Name: "nolog", Reason: "start_failed", ExitCode: &code},
		}})
	})
	if !strings.Contains(out, "silent") || !strings.Contains(out, "no log lines kept") ||
		!strings.Contains(out, "oberth logs silent --once") {
		t.Fatalf("failure output = %q, want evidence placeholder and next step", out)
	}
	if strings.Contains(out, "oberth logs nolog --once") {
		t.Fatalf("failure output = %q, want no next step without a real log", out)
	}
}

func TestExitHintOnlyForARealLog(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "api.log")
	if err := os.WriteFile(log, []byte("boom\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := exitHint(rpc.RunRecord{Name: "api", Reason: "crashed", LogPath: log}); got != "oberth logs api --once" {
		t.Fatalf("hint = %q, want the log command", got)
	}
	for name, run := range map[string]rpc.RunRecord{
		"routine stop": {Name: "api", Reason: "stopped", LogPath: log},
		"no name":      {Reason: "crashed", LogPath: log},
		"missing file": {Name: "api", Reason: "crashed", LogPath: filepath.Join(dir, "gone.log")},
		"directory":    {Name: "api", Reason: "crashed", LogPath: dir},
		"no log path":  {Name: "api", Reason: "crashed"},
	} {
		if got := exitHint(run); got != "" {
			t.Fatalf("%s: hint = %q, want none", name, got)
		}
	}
}

func TestApplyExitHintsKeepsRuntimeServiceHintAndFillsEmpty(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "api.log")
	if err := os.WriteFile(log, []byte("boom\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	records := []rpc.RunRecord{
		{Name: "api", Reason: "crashed", LogPath: log},
		{Name: "other", Reason: "crashed", LogPath: log, Hint: "a richer runtime service hint"},
	}
	applyExitHints(records)
	if records[0].Hint != "oberth logs api --once" {
		t.Fatalf("filled hint = %q", records[0].Hint)
	}
	if records[1].Hint != "a richer runtime service hint" {
		t.Fatalf("runtime service hint overwritten: %q", records[1].Hint)
	}
}

func TestPrintStatusServicesUsesOneRowPerService(t *testing.T) {
	port := 18121
	autoPort := 22000
	crashCode := 17
	out := captureStdout(t, func() {
		printStatusServices(statusDocument{Worktree: state.Group{Services: []state.Service{
			{Name: "api", Running: true, PortActual: &port},
			{Name: "worker", Running: true, PID: intPtr(4242)},
			{Name: "gateway", PortAuto: true},
			{Name: "crashed", LastExit: &state.ServiceExit{Reason: "crashed", Code: crashCode}},
			{Name: "stopped", LastExit: &state.ServiceExit{Reason: "stopped", Code: 137}},
			{Name: "auto-running", Running: true, PortActual: &autoPort, PortAuto: true},
		}}})
	})
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 6 {
		t.Fatalf("service output = %q, want one row for each service", out)
	}
	// One aligned row per service: the columns are padded now, so each assertion
	// is made against that service's own row instead of a joined fragment.
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"api", []string{"running", "listening on 18121"}},
		{"worker", []string{"running", "no port", "pid 4242"}},
		{"gateway", []string{"not running", "auto port unassigned"}},
		{"crashed", []string{"failed", "crashed", "exit 17"}},
		{"stopped", []string{"stopped"}},
		{"auto-running", []string{"running", "listening on 22000"}},
	} {
		row := serviceRow(t, out, tc.name)
		for _, want := range tc.want {
			if !strings.Contains(row, want) {
				t.Errorf("%s row = %q, want %q", tc.name, row, want)
			}
		}
	}
	if row := serviceRow(t, out, "stopped"); strings.Contains(row, "exit") {
		t.Errorf("stopped row = %q, stopped rows should not surface a signal code", row)
	}
}

// serviceRow is the printed line for one service: the row whose name cell
// carries it. The table pads its columns, so a fact and the service it belongs
// to are checked on the same row rather than in one joined fragment.
func serviceRow(t *testing.T, out, name string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, " "+name+" ") {
			return line
		}
	}
	t.Fatalf("no row for %q in:\n%s", name, out)
	return ""
}

// The artifact is a local fact, not a consent decision: an agent can use the
// fact-only handoff and offer the enhancement before any model is configured.
func TestPublishAttentionDoesNotDependOnConsent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	root := t.TempDir()
	doc := statusDocument{
		Scope: display.Scope{Root: root},
		Worktree: state.Group{Services: []state.Service{{
			Name: "api", LastExit: &state.ServiceExit{Code: 1, Reason: "start_failed"},
		}}},
	}
	if path := publishAttention(&doc); path == "" {
		t.Fatal("no artifact was published without consent")
	}
	if doc.AttnPath == "" || doc.AttnRevision == "" || doc.Attn == nil {
		t.Fatalf("doc is missing the handoff: %+v", doc)
	}
	if doc.Attn.Enabled || doc.Attn.Assessment != "unavailable" || doc.Attn.Reason == "" {
		t.Fatalf("attn state without consent = %+v", doc.Attn)
	}

	// Storing consent changes the state, not whether the facts are published.
	enableAttention(t)
	if path := publishAttention(&doc); path == "" {
		t.Fatal("enabled model published no artifact")
	}
	if doc.Attn == nil || !doc.Attn.Enabled || doc.Attn.Assessment != "pending" || doc.Attn.Reason != "" {
		t.Fatalf("attn state with consent = %+v", doc.Attn)
	}
}

// Turning the assessment off must not take the fact-only handoff away.
func TestPublishAttentionSurvivesTurningItOff(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	root := t.TempDir()
	doc := statusDocument{
		Scope: display.Scope{Root: root},
		Worktree: state.Group{Services: []state.Service{{
			Name: "api", LastExit: &state.ServiceExit{Code: 1, Reason: "start_failed"},
		}}},
	}
	enableAttention(t)
	path := publishAttention(&doc)
	if path == "" {
		t.Fatal("enabled model published no artifact")
	}
	if err := os.Remove(paths.AttnConfigPath()); err != nil {
		t.Fatal(err)
	}
	if got := publishAttention(&doc); got != path {
		t.Fatalf("path after disabling = %q, want %q", got, path)
	}
	if _, err := attn.Read(path); err != nil {
		t.Fatalf("the fact-only artifact disappeared with consent: %v", err)
	}
	if doc.Attn == nil || doc.Attn.Enabled {
		t.Fatalf("attn state after disabling = %+v", doc.Attn)
	}
}

// A checkout can keep its runtime facts after its manifest is deleted, and the
// runtime service's row keeps the path it last read. An empty service list there means
// nothing was read, not that nothing was declared, so the document has to say
// which one it is.
func TestMissingManifestDistinguishesAbsentFromEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "oberth.yaml")
	if err := os.WriteFile(path, []byte("name: demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if missingManifest(state.Group{ConfigPath: &path}) {
		t.Fatal("an existing manifest reads as missing")
	}
	if !missingManifest(state.Group{}) {
		t.Fatal("a group with no config path is not reported as missing")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if !missingManifest(state.Group{ConfigPath: &path}) {
		t.Fatal("a deleted manifest still reads as present")
	}
}

func TestBuildStatusDocumentSurfacesManifestlessAdHocRunsAndExits(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	repo := filepath.Join(t.TempDir(), "adhoc-repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit := exec.Command("git", "init", "-q")
	initGit.Dir = repo
	if out, err := initGit.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, string(out))
	}

	origScanPorts := scanPorts
	origScanProbe := scanProbe
	scanPorts = func() ([]ports.ListeningPort, string, error) { return nil, "test", nil }
	scanProbe = func(context.Context) ports.ProbeResult { return ports.ProbeResult{State: ports.ObservationObservable} }
	t.Cleanup(func() {
		scanPorts = origScanPorts
		scanProbe = origScanProbe
	})

	// Empty git checkout without oberth.yaml, listeners, live runs, or exits still returns not_found.
	if _, err := buildStatusDocumentWith(context.Background(), repo, false, nil, true); err == nil {
		t.Fatal("expected not_found for idle manifest-less repo with no runs or exits")
	} else if code, _, _ := describe(err); code != "not_found" {
		t.Fatalf("error code = %q, want not_found (err=%v)", code, err)
	}

	// Register a live portless ad-hoc run (using our own live PID so offline liveness keeps it).
	name, _, err := statusProject(repo)
	if err != nil {
		t.Fatalf("statusProject: %v", err)
	}
	liveEntry := runs.Entry{
		ID:        "adhoc-live-1",
		PID:       os.Getpid(),
		Group:     name,
		Name:      "who-dat-peer",
		Cmd:       "env PORT=18080 go run ./cmd/server",
		Cwd:       repo,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := runs.Add(liveEntry); err != nil {
		t.Fatalf("runs.Add: %v", err)
	}

	doc, err := buildStatusDocumentWith(context.Background(), repo, false, nil, true)
	if err != nil {
		t.Fatalf("buildStatusDocumentWith(live ad-hoc): %v", err)
	}
	if !doc.manifestMissing {
		t.Fatal("expected manifestMissing=true for ad-hoc manifest-less checkout")
	}
	if doc.Worktree.Repo != name || doc.Worktree.Source != state.SourceStart {
		t.Fatalf("worktree = Repo:%q Source:%q, want Repo:%q Source:%q", doc.Worktree.Repo, doc.Worktree.Source, name, state.SourceStart)
	}
	brief := briefStatusFrom(doc)
	if !brief.Worktree.ManifestMissing {
		t.Fatal("expected brief.Worktree.ManifestMissing=true")
	}
	if len(brief.Worktree.AdHocRuns) != 1 || brief.Worktree.AdHocRuns[0].RunID != "adhoc-live-1" || brief.Worktree.AdHocRuns[0].Name != "who-dat-peer" {
		t.Fatalf("ad_hoc_runs = %+v, want who-dat-peer (adhoc-live-1)", brief.Worktree.AdHocRuns)
	}

	// Clear live runs and record an exited ad-hoc run in the durable store; status must still surface the exit.
	if err := runs.Remove(liveEntry.PID); err != nil {
		t.Fatalf("runs.Remove: %v", err)
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := st.AppendRunExit(store.RunExitRow{
		ID:       "adhoc-exit-1",
		Group:    name,
		Name:     "who-dat-peer",
		Code:     1,
		Reason:   "crashed",
		ExitedAt: time.Now().UTC(),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("AppendRunExit: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	docExit, err := buildStatusDocumentWith(context.Background(), repo, false, nil, true)
	if err != nil {
		t.Fatalf("buildStatusDocumentWith(exited ad-hoc): %v", err)
	}
	if !docExit.manifestMissing || len(docExit.Exits) != 1 || docExit.Exits[0].ID != "adhoc-exit-1" {
		t.Fatalf("docExit = manifestMissing:%v exits:%+v, want adhoc-exit-1", docExit.manifestMissing, docExit.Exits)
	}

	// Linked worktree without oberth.yaml must also populate Repo, Worktree, Branch, and Identity consistently.
	runGit := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	runGit(repo, "config", "user.name", "option-berth test")
	runGit(repo, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", "README.md")
	runGit(repo, "commit", "-qm", "init")
	peer := filepath.Join(filepath.Dir(repo), "adhoc-peer")
	t.Cleanup(func() { _ = os.RemoveAll(peer) })
	runGit(repo, "worktree", "add", "-q", "-b", "feat-peer", peer)

	peerName, _, err := statusProject(peer)
	if err != nil {
		t.Fatalf("statusProject(peer): %v", err)
	}
	peerEntry := runs.Entry{
		ID:        "adhoc-peer-1",
		PID:       os.Getpid(),
		Group:     peerName,
		Name:      "peer-svc",
		Cmd:       "go run ./cmd/server",
		Cwd:       peer,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := runs.Add(peerEntry); err != nil {
		t.Fatalf("runs.Add(peer): %v", err)
	}
	t.Cleanup(func() { _ = runs.Remove(peerEntry.PID) })

	peerDoc, err := buildStatusDocumentWith(context.Background(), peer, false, nil, true)
	if err != nil {
		t.Fatalf("buildStatusDocumentWith(peer): %v", err)
	}
	if peerDoc.Worktree.Repo != "adhoc-repo" || peerDoc.Worktree.Worktree != "adhoc-peer" || peerDoc.Worktree.Branch != "feat-peer" || peerDoc.Worktree.Identity == "" {
		t.Fatalf("peer worktree = Repo:%q Worktree:%q Branch:%q Identity:%q", peerDoc.Worktree.Repo, peerDoc.Worktree.Worktree, peerDoc.Worktree.Branch, peerDoc.Worktree.Identity)
	}
}
