package cmd

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

// resetStatusWatchFlags puts the three flags back between cases. The flags are
// package variables, so a test that parsed them would otherwise leak into the
// next one.
func resetStatusWatchFlags(t *testing.T) {
	t.Helper()
	savedWatch, savedJSON, savedInterval := statusWatchFlag, statusJSONFlag, statusIntervalFlag
	t.Cleanup(func() {
		statusWatchFlag, statusJSONFlag, statusIntervalFlag = savedWatch, savedJSON, savedInterval
		rootCmd.SetArgs(nil)
		for _, name := range []string{"watch", "json", "interval"} {
			if flag := statusCmd.Flags().Lookup(name); flag != nil {
				flag.Changed = false
			}
		}
	})
	statusWatchFlag, statusJSONFlag, statusIntervalFlag = false, false, time.Second
	for _, name := range []string{"watch", "json", "interval"} {
		if flag := statusCmd.Flags().Lookup(name); flag != nil {
			flag.Changed = false
		}
	}
}

// The flag contract: a watch frame is not a machine document, --interval only
// means something with --watch, and a refresh faster than the minimum is
// refused rather than silently clamped.
func TestStatusWatchFlagContract(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{"watch with json", []string{"--watch", "--json"}, true},
		{"interval without watch", []string{"--interval", "1s"}, true},
		{"interval below the minimum", []string{"--watch", "--interval", "100ms"}, true},
		{"watch with a legal interval", []string{"--watch", "--interval", "500ms"}, false},
		{"watch alone", []string{"--watch"}, false},
		{"no watch flags", []string{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetStatusWatchFlags(t)
			if err := statusCmd.Flags().Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			err := validateStatusWatchFlags(statusCmd)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("%v was accepted", tc.args)
				}
				if code := exitCodeFor(err); code != exitUsage {
					t.Fatalf("exit code = %d, want usage %d", code, exitUsage)
				}
				return
			}
			if err != nil {
				t.Fatalf("%v was refused: %v", tc.args, err)
			}
		})
	}
}

// The rejection happens before any read, so `status --watch --json` fails as a
// usage error instead of printing a document.
func TestStatusWatchRejectsJSONBeforeReading(t *testing.T) {
	resetStatusWatchFlags(t)
	rootCmd.SetArgs([]string{"status", "--watch", "--json"})
	err := rootCmd.Execute()
	if code := exitCodeFor(err); code != exitUsage {
		t.Fatalf("err = %v (exit %d), want a usage error", err, code)
	}
}

// watchFixture is a worktree whose declared services run, whose runtime service
// answers and whose hook link is live: the "flying" case.
func watchFixture() statusDocument {
	port := 3000
	runID := "api-run"
	return statusDocument{
		Scope: display.Scope{Kind: "worktree", Name: "shop", Root: "/work/shop"},
		Worktree: state.Group{
			Name: "shop", Branch: "main",
			Services: []state.Service{
				{Name: "api", Running: true, Port: &port, PortActual: &port, RunID: &runID,
					Stats: &state.Stats{CPUPercent: 3.5, MemoryRSS: 42 << 20}},
				{Name: "worker"},
			},
			Machine: []state.MachineRef{{Name: "redis", Port: 6379, Listening: true, ListeningKnown: true}},
		},
		Ports: []state.Port{{Port: port, Run: &state.Run{ID: runID, Group: "shop", Name: "api"}}},
		bridge: &statusBridge{
			RuntimeOnline: true, Scanner: "scanning", RuntimeScans: 42, RuntimeSubscribers: 1,
			HooksPresent: true, HooksEnabled: true, HookActive: 1, HookConsumed: 3, HookSessions: 1,
		},
	}
}

// A live frame names the worktree, the three stations and the real metrics; it
// is the screen a person reads while waiting.
func TestRenderWatchFrameShowsTheLiveLink(t *testing.T) {
	noColor(t)
	doc := watchFixture()
	now := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	frame := renderWatchFrame(doc, nil, 0, now, 140)

	for _, want := range []string{
		"oberth", "shop", "[main]", "healthy",
		"WORKTREE", "OBERTH", "AGENT",
		"1/2 services running", "1 hook session",
		"services", "api", "running", "listening on 3000",
		"depends on", "redis 6379 listening",
		"watching for changes...",
		now.Local().Format("15:04:05"),
	} {
		if !strings.Contains(frame, want) {
			t.Errorf("frame is missing %q:\n%s", want, frame)
		}
	}
	// A live hook lease is the flying pose, whose rail marker is the healthy
	// glyph; the alert shape must not appear on a working link.
	if !strings.Contains(frame, "●") {
		t.Errorf("frame has no live marker:\n%s", frame)
	}
	if strings.Contains(frame, "✗") {
		t.Errorf("a working link drew the failure marker:\n%s", frame)
	}
}

// An idle worktree perches: nothing is moving, so the frame says so and the
// alert shape stays away.
func TestRenderWatchFramePerchesOnAnIdleWorktree(t *testing.T) {
	noColor(t)
	doc := statusDocument{
		Worktree: state.Group{Name: "shop", Branch: "main"},
		bridge:   &statusBridge{RuntimeOnline: true, Scanner: "parked", RuntimeScans: 5},
	}
	frame := renderWatchFrame(doc, nil, 3, time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC), 90)
	if !strings.Contains(frame, "◈") {
		t.Errorf("idle frame has no perched marker:\n%s", frame)
	}
	if !strings.Contains(frame, "idle") {
		t.Errorf("idle frame does not say idle:\n%s", frame)
	}
	if !strings.Contains(frame, "parked · scan #5") {
		t.Errorf("idle frame lost the parked packet:\n%s", frame)
	}
	if strings.Contains(frame, "✗") {
		t.Errorf("idle frame drew a failure marker:\n%s", frame)
	}
}

// A broken worktree alerts: the pose, the packet and the cause all come from
// the same diagnosis.
func TestRenderWatchFrameAlertsOnABrokenWorktree(t *testing.T) {
	noColor(t)
	doc := watchFixture()
	doc.Diagnosis = &runtimecore.CausalDiagnosis{
		RootCauses: []runtimecore.RootCause{{
			Service: "api", Kind: runtimecore.DriftServiceCrashed,
			Summary: "the api process exited", Command: "oberth logs api --once",
		}},
	}
	frame := renderWatchFrame(doc, nil, 0, time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC), 100)
	for _, want := range []string{"note: api", "api · service_crashed", "next: oberth logs api --once", "broken"} {
		if !strings.Contains(frame, want) {
			t.Errorf("alert frame is missing %q:\n%s", want, frame)
		}
	}
	if !strings.Contains(frame, "✗") {
		t.Errorf("alert frame drew no failure marker:\n%s", frame)
	}
}

// Colour off means no escape sequence anywhere in the frame: a piped or
// NO_COLOR screen is plain text end to end.
func TestRenderWatchFrameHasNoEscapesUnderNoColor(t *testing.T) {
	noColor(t)
	frame := renderWatchFrame(watchFixture(), nil, 1, time.Now(), 100)
	if strings.Contains(frame, "\x1b") {
		t.Fatalf("frame carries escapes under NoColor:\n%q", frame)
	}
}

// Every line fits the terminal, at the widths the dashboard is expected to run
// in and at a narrow width that forces every optional column out.
func TestRenderWatchFrameFitsItsWidth(t *testing.T) {
	noColor(t)
	doc := watchFixture()
	doc.Diagnosis = &runtimecore.CausalDiagnosis{RootCauses: []runtimecore.RootCause{{
		Service: "api", Kind: runtimecore.DriftServiceCrashed,
		Summary: "a summary long enough to need clipping on a narrow terminal",
		Command: "oberth logs api --once --first-error",
	}}}
	doc.notesSummary = attn.NotesSummary{Active: 1, HighestSeverity: "high", High: 1}
	for _, width := range []int{120, 100, 80, 60} {
		for _, line := range strings.Split(renderWatchFrame(doc, nil, 2, time.Now(), width), "\n") {
			if got := display.DisplayWidth(line); got > width {
				t.Errorf("width %d: line is %d cells: %q", width, got, line)
			}
		}
	}
	if got := strings.Split(renderWatchFrame(doc, nil, 0, time.Now(), 0), "\n"); len(got) < 5 {
		t.Fatalf("a zero width produced %d lines", len(got))
	}
}

// The carrier state is a rule about the facts, not a mood: a critical note or a
// root cause alerts, a live link flies, and a quiet link perches.
func TestWatchCarrierStateFollowsTheFacts(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	cases := []struct {
		name   string
		doc    statusDocument
		events []watchEvent
		want   display.CarrierState
	}{
		{"a root cause", statusDocument{Diagnosis: &runtimecore.CausalDiagnosis{
			RootCauses: []runtimecore.RootCause{{Service: "api"}}}}, nil, display.CarrierAlert},
		{"a critical note", statusDocument{notesSummary: attn.NotesSummary{Critical: 1}}, nil, display.CarrierAlert},
		{"a current failure", statusDocument{
			Worktree: state.Group{Services: []state.Service{{Name: "api",
				LastExit: &state.ServiceExit{Reason: "crashed", Code: 1, RunID: "run-1"}}}},
			Exits: []rpc.RunRecord{{ID: "run-1", Name: "api", Reason: "crashed"}},
		}, nil, display.CarrierAlert},
		{"an active bridge", watchFixture(), nil, display.CarrierFlying},
		{"a just-seen transition", statusDocument{bridge: &statusBridge{}}, []watchEvent{{At: now, Text: "api started"}}, display.CarrierFlying},
		{"an old transition", statusDocument{bridge: &statusBridge{}}, []watchEvent{{At: now.Add(-time.Minute), Text: "api started"}}, display.CarrierPerched},
		{"quiet and unwired", statusDocument{}, nil, display.CarrierPerched},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := watchCarrierState(tc.doc, tc.events, now); got != tc.want {
				t.Fatalf("state = %s, want %s", got, tc.want)
			}
		})
	}
}

// The packet is the one fact being carried, chosen in the same order the screen
// explains the world: an alert's cause first, then the live link.
func TestWatchPacketNamesTheFactBeingCarried(t *testing.T) {
	cases := []struct {
		name string
		doc  statusDocument
		want string
	}{
		{"a root cause", statusDocument{Diagnosis: &runtimecore.CausalDiagnosis{
			RootCauses: []runtimecore.RootCause{{Service: "db"}}}}, "note: db"},
		{"a critical note", statusDocument{notesSummary: attn.NotesSummary{Critical: 1}}, "note: critical"},
		{"a live hook lease", watchFixture(), "hook: observing"},
		{"offline", statusDocument{bridge: &statusBridge{}}, "offline"},
		{"parked", statusDocument{bridge: &statusBridge{RuntimeOnline: true,
			Scanner: "parked", RuntimeScans: 9}}, "parked · scan #9"},
		{"unwired", statusDocument{bridge: &statusBridge{RuntimeOnline: true,
			Scanner: "scanning", RuntimeScans: 9}}, "unwired"},
		{"scanning", statusDocument{bridge: &statusBridge{RuntimeOnline: true,
			Scanner: "scanning", RuntimeScans: 9, HooksEnabled: true}}, "scan #9"},
		{"no bridge", statusDocument{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := watchPacket(tc.doc); got != tc.want {
				t.Fatalf("packet = %q, want %q", got, tc.want)
			}
		})
	}
}

// The ring records real transitions between two reads and stays bounded: this
// is what makes the feed a history of what happened, not a log of everything.
func TestWatchTrackerRecordsTransitionsAndKeepsTheRingBounded(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	tracker := &watchTracker{limit: statusWatchFeedSize}

	first := watchFixture()
	tracker.observe(first, at)
	if got := tracker.events(); len(got) != 0 {
		t.Fatalf("the first read recorded %v, want a baseline", got)
	}

	second := watchFixture()
	second.bridge.RuntimeScans = 43
	second.Worktree.Services[1].Running = true
	second.notesSummary = attn.NotesSummary{Active: 1}
	tracker.observe(second, at.Add(time.Second))

	texts := make([]string, 0, len(tracker.events()))
	for _, event := range tracker.events() {
		texts = append(texts, event.Text)
	}
	joined := strings.Join(texts, " | ")
	for _, want := range []string{"runtime scan #43", "worker started", "notes 1 open"} {
		if !strings.Contains(joined, want) {
			t.Errorf("feed = %q, want %q", joined, want)
		}
	}

	// Every later read compares against the one before it, so a service that
	// keeps running is recorded once, not on every refresh.
	tracker.observe(second, at.Add(2*time.Second))
	if got := len(tracker.events()); got != len(texts) {
		t.Fatalf("an unchanged read added events: %d -> %d", len(texts), got)
	}

	// The cap is the limit, and the newest events are the ones kept.
	for i := 0; i < statusWatchFeedSize+3; i++ {
		next := watchFixture()
		next.bridge.RuntimeScans = int64(100 + i)
		tracker.observe(next, at.Add(time.Duration(i+3)*time.Second))
	}
	if got := len(tracker.events()); got != statusWatchFeedSize {
		t.Fatalf("feed holds %d events, want %d", got, statusWatchFeedSize)
	}
	last := tracker.events()[len(tracker.events())-1]
	if !strings.Contains(last.Text, "runtime scan #107") {
		t.Fatalf("newest event = %q, want the last scan", last.Text)
	}
}

// The feed prints the newest transitions first and says so when there are none.
func TestRenderWatchFrameShowsTheTransitionFeed(t *testing.T) {
	noColor(t)
	doc := watchFixture()
	at := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	events := []watchEvent{
		{At: at, Text: "api started"},
		{At: at.Add(time.Second), Text: "runtime scan #43"},
	}
	frame := renderWatchFrame(doc, events, 0, at.Add(2*time.Second), 100)
	newest := strings.Index(frame, "runtime scan #43")
	older := strings.Index(frame, "api started")
	if newest < 0 || older < 0 || newest > older {
		t.Fatalf("feed order is wrong (newest at %d, older at %d):\n%s", newest, older, frame)
	}
	if clock := at.Add(time.Second).Local().Format("15:04:05"); !strings.Contains(frame, clock) {
		t.Errorf("feed lost the event clock %q:\n%s", clock, frame)
	}
}

// The loop prints one static frame per refresh on a pipe, and stopping it is a
// clean exit rather than an error.
func TestRunStatusWatchRefreshesUntilCancelled(t *testing.T) {
	noColor(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	source := func(context.Context) (statusDocument, error) {
		calls++
		if calls == 3 {
			cancel()
		}
		return watchFixture(), nil
	}
	var out bytes.Buffer
	err := runStatusWatch(ctx, &out, source, statusWatchOptions{
		Interval: time.Millisecond, Width: 80, Now: func() time.Time { return time.Unix(0, 0) },
	})
	if err != nil {
		t.Fatalf("watch returned %v, want a clean exit", err)
	}
	if calls != 3 {
		t.Fatalf("source read %d times, want 3", calls)
	}
	if frames := strings.Count(out.String(), "WORKTREE"); frames < 2 {
		t.Fatalf("printed %d frames, want one per refresh:\n%s", frames, out.String())
	}
	if strings.Contains(out.String(), "\x1b[?1049h") {
		t.Fatal("a piped watch entered the alternate screen")
	}
}

// Watching must never move the mark an agent set: every refresh is the same
// read with mark=false, so seen-cli.json is neither created nor touched.
//
// The loop is driven directly and the source cancels the watch on its second
// read, so the case is deterministic: two real status reads, two frames, and no
// timer racing the assertion.
func TestStatusWatchDoesNotTouchTheSeenMark(t *testing.T) {
	dir := demoManifest(t)
	prev := noRuntimeServiceFlag
	noRuntimeServiceFlag = true
	t.Cleanup(func() { noRuntimeServiceFlag = prev })
	blindObservation(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reads := 0
	source := func(ctx context.Context) (statusDocument, error) {
		doc, err := buildStatusDocument(ctx, dir, false, nil)
		reads++
		if reads == 2 {
			cancel()
		}
		return doc, err
	}
	var out bytes.Buffer
	if err := runStatusWatch(ctx, &out, source, statusWatchOptions{Interval: statusWatchMinInterval}); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if reads != 2 {
		t.Fatalf("read the document %d times, want 2", reads)
	}
	if !strings.Contains(out.String(), "WORKTREE") {
		t.Fatalf("watch printed no frame:\n%s", out.String())
	}
	if _, err := os.Stat(paths.SeenCLI()); !os.IsNotExist(err) {
		t.Fatalf("seen-cli.json exists after a watch (stat err %v); watching moved the mark", err)
	}
}
