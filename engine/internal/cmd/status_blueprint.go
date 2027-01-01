package cmd

import (
	"context"

	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

// Compare the exact ledger run to the checkout requested by the reader.
// A group name, a PID or the scanner's projected path alone cannot prove a match.
func annotateBlueprintRuns(ctx context.Context, dir string, offline bool, group *state.Group, runs []rpc.RunRecord) []runtimecore.BlueprintRun {
	projected := false
	if group.ConfigPath != nil {
		_, _, projected = runtimesvc.BlueprintVersions(*group.ConfigPath)
	}
	var origin string
	base := state.BlueprintComparison{Status: state.BlueprintUnknown}
	checked := false
	selection := func() state.BlueprintComparison {
		if !checked {
			checked = true
			if t, err := blueprintTarget(ctx, dir); err == nil {
				if current, err := readBlueprint(ctx, t, offline); err == nil && current.Generation > 0 {
					base.Revision, base.Generation = current.Revision, current.Generation
					origin = runtimesvc.BlueprintOrigin(t, current)
				}
			}
		}
		return base
	}

	rows := make(map[string]*state.Service)
	for i := range group.Services {
		svc := &group.Services[i]
		svc.Blueprint = nil
		if !svc.Running {
			continue
		}
		if projected {
			b := selection()
			svc.Blueprint = &b
		}
		if svc.RunID != nil && *svc.RunID != "" {
			rows[*svc.RunID] = svc
		}
	}

	var unmatched []runtimecore.BlueprintRun
	for _, run := range runs {
		if run.ID == "" || run.Group != group.Name || run.Status == "exited" {
			continue
		}
		r, g, ok := runtimesvc.BlueprintVersions(run.ConfigPath)
		if !ok {
			continue
		}
		b := selection()
		b.RunRevision, b.RunGeneration = r, g
		if origin != "" {
			b.Status = state.BlueprintDifferent
			if run.ConfigPath == origin {
				b.Status = state.BlueprintCurrent
			}
		}
		if svc := rows[run.ID]; svc != nil {
			if run.Name == svc.Name && (svc.PID == nil || *svc.PID == run.PID) {
				svc.Blueprint = &b
			}
			continue
		}
		unmatched = append(unmatched, runtimecore.BlueprintRun{Name: run.Name, RunID: run.ID, Blueprint: b})
	}
	for i := range group.Services {
		svc := &group.Services[i]
		if svc.Blueprint != nil && svc.CodeHint != nil {
			hint := "oberth blueprint show --json"
			svc.CodeHint = &hint
		}
	}
	return unmatched
}
