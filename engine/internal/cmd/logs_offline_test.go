package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/runs"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
)

// A stopped host must not turn a service log back into one undifferentiated
// file. The run offsets are on disk, so the same generation split the host
// would compute is available offline.
func TestOfflineRunRangeReadsOnlyTheCurrentGeneration(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	// BERTH_DB overrides BERTH_HOME for the database; without it this test
	// would write into the shared test home and see another test's exits.
	t.Setenv("BERTH_DB", filepath.Join(home, "option-berth.db"))
	logPath := filepath.Join(t.TempDir(), "api.log")
	oldText := "old generation failed\n"
	newText := "new generation failed\n"
	if err := os.WriteFile(logPath, []byte(oldText+newText), 0o600); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	db, err := store.Open(store.Path())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, row := range []store.RunExitRow{
		{ID: "old", PID: 1, Group: "demo", Name: "api", LogPath: logPath,
			LogOffset: 0, Code: 1, Reason: "crashed",
			StartedAt: base, ExitedAt: base.Add(time.Minute)},
		{ID: "new", PID: 2, Group: "demo", Name: "api", LogPath: logPath,
			LogOffset: int64(len(oldText)), Code: 1, Reason: "crashed",
			StartedAt: base.Add(2 * time.Minute), ExitedAt: base.Add(3 * time.Minute)},
	} {
		if err := db.AppendRunExit(row); err != nil {
			t.Fatalf("AppendRunExit(%s): %v", row.ID, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	records, historyErr := offlineRunRecords(context.Background(), "demo")
	if historyErr != nil {
		t.Fatalf("offline history: %v", historyErr)
	}
	current, err := selectRunForLogs(records, "demo", "api", "current")
	if err != nil {
		t.Fatalf("current: %v", err)
	}
	if current.ID != "new" {
		t.Fatalf("current = %q, want the newest generation", current.ID)
	}
	doc, err := readFileLogsFrom(logPath, runLogRange(current, records), 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(doc.Lines, "|"); got != strings.TrimSpace(newText) {
		t.Fatalf("current lines = %q, want only this generation", got)
	}

	older, err := selectRunForLogs(records, "demo", "api", "old")
	if err != nil {
		t.Fatal(err)
	}
	doc, err = readFileLogsFrom(logPath, runLogRange(older, records), 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(doc.Lines, "|"); got != strings.TrimSpace(oldText) {
		t.Fatalf("old lines = %q, want only that generation", got)
	}
}

func TestOfflineLedgerPrefersDurableExitOverStaleMirror(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	t.Setenv("BERTH_DB", filepath.Join(home, "history.db"))
	start := time.Now().UTC().Add(-time.Minute)
	entry := runs.Entry{ID: "finished", PID: os.Getpid(), Group: "demo", Name: "api", StartedAt: start.Format(time.RFC3339Nano)}
	if err := runs.Add(entry); err != nil {
		t.Fatal(err)
	}
	if err := runs.Add(runs.Entry{ID: "gone", Group: "another", Name: "worker", PID: 999999999}); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendRunExit(store.RunExitRow{ID: entry.ID, PID: entry.PID, Group: "demo", Name: "api",
		StartedAt: start, ExitedAt: start.Add(time.Second), Code: 7, Reason: "crashed"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"demo", ""} {
		records, err := offlineRunRecordsWith(context.Background(), scope, true)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]string{}
		for _, rec := range records {
			found[rec.ID] = rec.Status
			if rec.ID == entry.ID && (rec.Status != "exited" || rec.Reason != "crashed" || rec.ExitCode == nil || *rec.ExitCode != 7) {
				t.Errorf("lost durable exit in scope %q: %+v", scope, rec)
			}
		}
		if found["finished"] != "exited" || (scope == "" && found["gone"] != "exited") || (scope != "" && len(records) != 1) {
			t.Errorf("scope %q: %+v", scope, found)
		}
	}
	if len(runs.Snapshot().Active()) != 2 {
		t.Fatal("offline read mutated the mirror")
	}
}

func TestOfflineMirrorRecognizesReusedPID(t *testing.T) {
	t.Setenv("BERTH_HOME", t.TempDir())
	recorded := time.Now().UTC()
	if err := runs.Add(runs.Entry{ID: "old", Group: "demo", Name: "api", PID: os.Getpid(), StartedAt: recorded.Format(time.RFC3339Nano)}); err != nil {
		t.Fatal(err)
	}
	live, ended := offlineMirrorRecords("demo", func(int) (time.Time, bool) { return recorded.Add(time.Hour), true })
	if len(live) != 0 || len(ended) != 1 || ended[0].ID != "old" || ended[0].Status != "exited" {
		t.Fatalf("reused PID: live=%+v ended=%+v", live, ended)
	}
	live, ended = offlineMirrorRecords("demo", func(int) (time.Time, bool) { return recorded.Add(time.Second), true })
	if len(live) != 1 || len(ended) != 0 {
		t.Fatalf("within tolerance: live=%+v ended=%+v", live, ended)
	}
}
