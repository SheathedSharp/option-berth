package cmd

import (
	"context"
	"os"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runs"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/client"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

// offlineRunRecords rebuilds the run list a log read needs from local evidence
// when no runtime service answers: live runs from the mirror, finished runs
// from the read-only store, and the endings the host never observed. The
// mirror is the only copy of a live run that survives a stopped host, so this
// is what lets a log read stay on one generation without the host.
//
// A history read failure is returned with the records that were still
// available; a live run is enough for the default read, while `--run` can say
// why it cannot resolve a finished generation.
func offlineRunRecords(ctx context.Context, group string) ([]rpc.RunRecord, error) {
	return offlineRunRecordsWith(ctx, group, noRuntimeServiceFlag)
}

func offlineRunRecordsWith(ctx context.Context, group string, noRuntimeService bool) ([]rpc.RunRecord, error) {
	live, ended := offlineMirrorRecords(group, ports.ProcessStart)
	var durable []rpc.RunRecord
	var historyErr error
	rows, err := storedRunExitsWith(ctx, noRuntimeService)
	if err != nil {
		historyErr = err
	} else {
		for _, row := range rows {
			if group != "" && row.Group != group {
				continue
			}
			durable = append(durable, exitRunRecord(row))
		}
	}
	// A SQLite commit can survive a failed mirror replacement. Even when
	// that PID is occupied, the recorded generation already has an ending.
	return mergeExitRecords(durable, append(live, ended...)), historyErr
}

// offlineMirrorRecords partitions a single snapshot. A live numeric PID can
// still belong to a different generation than the recorded run.
func offlineMirrorRecords(group string, started func(int) (time.Time, bool)) (live, ended []rpc.RunRecord) {
	snapshot := runs.Snapshot()
	if snapshot == nil {
		return nil, nil
	}
	for _, entry := range snapshot.Active() {
		if group != "" && entry.GroupOf() != group {
			continue
		}
		record := liveRunRecord(entry)
		at, _ := time.Parse(time.RFC3339Nano, entry.StartedAt)
		if runs.PIDAlive(entry.PID) && !ports.PIDReused(entry.PID, at, started) {
			live = append(live, record)
			continue
		}
		code := state.ExitCodeUnknown
		record.Status = "exited"
		record.ExitCode = &code
		record.Reason = state.ExitEndedUnobserved
		ended = append(ended, record)
	}
	return live, ended
}

// currentRunForLogs resolves the generation a name refers to right now, from the
// one run-set resolver. Every log reader goes through it, so the default read
// and the ad-hoc-name fallback cannot disagree about which generation is "now".
// group "" means the checkout the command runs in; a target outside any project
// has no current run to resolve.
//
// It answers unconditionally on purpose: what makes a generation usable as a
// scope (a matching path, a recorded start) is the caller's rule, and the two
// callers have different rules.
func currentRunForLogs(ctx context.Context, c *client.Client, group, target string) (rpc.RunRecord, []rpc.RunRecord, bool) {
	if group == "" {
		wd, err := os.Getwd()
		if err != nil {
			return rpc.RunRecord{}, nil, false
		}
		return currentRunForLogsIn(ctx, c, wd, target)
	}
	records, err := worktreeRuns(ctx, c, group)
	if err != nil {
		return rpc.RunRecord{}, nil, false
	}
	rec, err := selectRunForLogs(records, group, target, "current")
	if err != nil {
		return rpc.RunRecord{}, nil, false
	}
	return rec, records, true
}

func currentRunForLogsIn(ctx context.Context, c *client.Client, dir, target string) (rpc.RunRecord, []rpc.RunRecord, bool) {
	group, _ := projectAt(dir)
	if group == "" {
		return rpc.RunRecord{}, nil, false
	}
	records, err := worktreeRuns(ctx, c, group)
	if err != nil {
		return rpc.RunRecord{}, nil, false
	}
	rec, err := selectRunForLogs(records, group, target, "current")
	if err != nil {
		return rpc.RunRecord{}, nil, false
	}
	return rec, records, true
}
