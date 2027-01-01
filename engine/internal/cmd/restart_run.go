package cmd

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/spawn"
	"github.com/spf13/cobra"
)

// restartAdHocRun restarts one run by identity. It is the first-class form of
// "stop it and run that command again": the recorded argv is the command, so
// the engine never re-parses a display string or guesses where the quotes were.
// A run started before argv was recorded still gets the recorded start line.
func restartAdHocRun(cmd *cobra.Command, args []string) error {
	if len(restartOnly) > 0 {
		return usageError{fmt.Errorf("--run and --only select different subjects; use one")}
	}
	project := ""
	if len(args) == 1 {
		project = strings.TrimSpace(args[0])
	}
	wd := ""
	if project == "" {
		var err error
		wd, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("resolving the working directory: %w", err)
		}
	}
	res, err := execRestartRun(cmd.Context(), restartRunExecOpts{
		WorktreeDir:      wd,
		Project:          project,
		Run:              restartRunFlag,
		Force:            restartForce,
		AllowOutsideHome: restartAllowOutsideHome,
		CaptureSnapshot:  !restartJSON,
	})
	doc := res.Document
	if !restartJSON && doc.Stopped != nil {
		if reportErr := reportKill(os.Stdout, doc.Stopped.Results, res.Snapshot, false, false); reportErr != nil {
			return reportErr
		}
		fmt.Println()
	}
	if err != nil {
		if restartJSON && doc.RestartedOf != "" {
			if printErr := printJSON(doc); printErr != nil {
				return printErr
			}
		}
		return err
	}
	if restartJSON {
		return printJSON(doc)
	}
	printStarted(spawn.Resolution{Group: res.Group, Name: res.Service}, doc.PID, doc.LogPath)
	if doc.LogPath != "" {
		fmt.Println(display.Dim("logs " + doc.LogPath))
	}
	return nil
}

// runRestartDocument is `restart --run --json`. The stop receipt is kept even
// when the replacement could not start; Error is present only then, and the
// standard stderr error still carries the code.
type runRestartDocument struct {
	RestartedOf string            `json:"restarted_of"`
	Stopped     *rpc.KillEnvelope `json:"stopped,omitempty"`
	RunID       string            `json:"run_id,omitempty"`
	PID         int               `json:"pid,omitempty"`
	LogPath     string            `json:"log_path,omitempty"`
	Error       string            `json:"error,omitempty"`
}

// Keep exact-run stops available even when replay would be lossy.
func selectReplayRun(records []rpc.RunRecord, group, selector string) (rpc.RunRecord, error) {
	rec, err := selectNamedRun(records, group, selector)
	if err != nil {
		return rpc.RunRecord{}, err
	}
	if hint := blueprintReplayHint(rec); hint != "" {
		return rpc.RunRecord{}, failHint("invalid_params", "restart --run cannot replay a blueprint run", hint)
	}
	return rec, nil
}

// selectNamedRun picks one run from the group. An exact run id wins; a name is
// accepted only when it is unambiguous among the live runs, because a stale
// exited generation of the same name is not the process the caller is looking
// at.
func selectNamedRun(records []rpc.RunRecord, group, selector string) (rpc.RunRecord, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return rpc.RunRecord{}, usageError{fmt.Errorf("--run needs a run id or name")}
	}
	var byID []rpc.RunRecord
	var liveByName []rpc.RunRecord
	var allByName []rpc.RunRecord
	for _, rec := range records {
		if group != "" && rec.Group != group {
			continue
		}
		if rec.ID == selector {
			byID = append(byID, rec)
		}
		if rec.Name == selector {
			allByName = append(allByName, rec)
			if rec.Status != "exited" {
				liveByName = append(liveByName, rec)
			}
		}
	}
	if len(byID) > 0 {
		return newestRunRecord(byID), nil
	}
	if len(liveByName) > 1 {
		ids := make([]string, len(liveByName))
		for i, rec := range liveByName {
			ids[i] = rec.ID
		}
		sort.Strings(ids)
		return rpc.RunRecord{}, failHint("ambiguous",
			fmt.Sprintf("more than one live run is named %q in %s", selector, group),
			"use a run id: "+strings.Join(ids, ", "))
	}
	if len(liveByName) == 1 {
		return liveByName[0], nil
	}
	if len(allByName) > 0 {
		return newestRunRecord(allByName), nil
	}
	return rpc.RunRecord{}, failHint("not_found",
		fmt.Sprintf("no run %q in %s", selector, group),
		"run `oberth status --json --brief` to list the live and recent runs")
}

// newestRunRecord prefers a live generation, then the newest start. It is used
// only where the caller already accepted a name as the subject.
func newestRunRecord(records []rpc.RunRecord) rpc.RunRecord {
	sorted := append([]rpc.RunRecord(nil), records...)
	sort.SliceStable(sorted, func(i, j int) bool {
		leftLive := sorted[i].Status != "exited"
		rightLive := sorted[j].Status != "exited"
		if leftLive != rightLive {
			return leftLive
		}
		return runStartedAt(sorted[i]).After(runStartedAt(sorted[j]))
	})
	return sorted[0]
}
