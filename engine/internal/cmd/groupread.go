package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runs"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/scanner"
	"github.com/sheathedsharp/option-berth/engine/internal/servicefacts"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
)

// scanPorts and scanProbe are the observation seams. Production uses the real
// collector chain and keeps the answering collector's name: an alternative like
// the Darwin lsof fallback is still a usable table for what it shows, but its
// absence is not evidence that a port is free. Tests that exercise a later stage
// replace them so they do not depend on the host's ability to read its own
// listener table.
//
// scanSources is the merged read `runtime_service.observe_sources` asks for when
// it names more than one collector; scanDirect picks between the two.
var (
	scanPorts = func() ([]ports.ListeningPort, string, error) {
		return ports.ScanContextSource(context.Background())
	}
	scanSources = func() ([]ports.ListeningPort, []string, error) {
		return ports.ScanContextSources(context.Background(), loadedConfig.RuntimeService.ResolvedObserveSources())
	}
	scanProbe = ports.ProbeListenerObservation
)

// scanDirect reads the listener table the way this machine's configuration says.
//
// One collector is the single-source read, which reports the alternative that
// answered (if any) instead of a list; that is the seam a test replaces, so a
// test's scanPorts keeps answering under the default configuration. Above one,
// the platform chain's rungs are merged and every contributor is published —
// never the primary collector alone, which is a different, wider claim.
func scanDirect() ([]ports.ListeningPort, string, []string, error) {
	if loadedConfig.RuntimeService.ResolvedObserveSources() <= 1 {
		rows, source, err := scanPorts()
		return rows, source, nil, err
	}
	rows, sources, err := scanSources()
	return rows, "", sources, err
}

// groupRows joins the worktree's live port evidence with its manifest index.
// Status uses the same source whether the runtime service is warm or the caller asks
// for a direct scan.
func groupRows(ctx context.Context) ([]ports.ListeningPort, []state.Group, error) {
	got, groups, _, err := groupRowsObserved(ctx)
	return got, groups, err
}

// groupRowsObserved is groupRows plus the self-probe verdict. A blind
// observation still yields the manifest and run view, with no ports; callers
// that cannot degrade use groupRows and get the same rows, while status can
// say why the port list is unknown.
func groupRowsObserved(ctx context.Context) ([]ports.ListeningPort, []state.Group, *rpc.ObservationStatus, error) {
	return groupRowsObservedWith(ctx, noRuntimeServiceFlag)
}

func groupRowsObservedWith(ctx context.Context, noRuntimeService bool) ([]ports.ListeningPort, []state.Group, *rpc.ObservationStatus, error) {
	var runtimeServiceErr error
	if !noRuntimeService {
		if c, err := dialRuntimeService(ctx); err == nil {
			defer c.Close()
			var snap state.Snapshot
			if err := c.Call(ctx, "state.snapshot", rpc.StateSnapshotParams{}, &snap); err == nil {
				probe := c.Hello().Observation
				if probe == nil || probe.State == string(ports.ObservationObservable) {
					// The snapshot may still be partial: the runtime service's collector
					// could read some rows and not others. Carry that verdict,
					// falling back to the probe's healthy one.
					obs := snap.Observation
					if obs == nil {
						obs = probe
					}
					return state.ToListeningAll(snap.Ports), snap.Groups, obs, nil
				}
				// A blind runtime service can still serve its last-good snapshot. Treat
				// those ports as unknown, not as current facts; try this process
				// and keep the runtime service's reason for the fallback note.
				runtimeServiceErr = &cliErr{Code: probe.Code, Msg: "runtime service cannot see listeners: " + probe.Detail, Hint: probe.Hint}
			} else {
				runtimeServiceErr = cliError(err)
			}
		}
	}
	got, groups, obs, err := scanGroupsObservedWith(ctx, noRuntimeService)
	if err != nil {
		if runtimeServiceErr == nil {
			return nil, nil, obs, err
		}
		// Both paths failed: keep the local code and hint, but do not lose the
		// runtime service's reason. "Runtime Service is blind" and "this CLI is blind" are two
		// facts a reader needs to choose the next step.
		dcode, dmsg, _ := describe(runtimeServiceErr)
		lcode, lmsg, lhint := describe(err)
		return nil, nil, obs, failHint(lcode,
			fmt.Sprintf("%s; runtime service also failed: %s: %s", lmsg, dcode, dmsg), lhint)
	}
	if runtimeServiceErr != nil {
		noteFallbackBecause(runtimeServiceErr)
	}
	return got, groups, obs, nil
}

// scanGroups runs a direct scan, resolves every port's manifest attribution,
// and builds the group collection. Invalid manifests are reported and skipped
// so a broken sibling file does not block status for the current worktree.
func scanGroups() ([]ports.ListeningPort, []state.Group, error) {
	got, groups, _, err := scanGroupsObserved(context.Background())
	return got, groups, err
}

// scanGroupsObserved is the direct path with an observation verdict. When the
// collector cannot produce a trustworthy table, the manifest and run registry
// still describe what is declared and what was started; the ports are unknown.
func scanGroupsObserved(ctx context.Context) ([]ports.ListeningPort, []state.Group, *rpc.ObservationStatus, error) {
	return scanGroupsObservedWith(ctx, noRuntimeServiceFlag)
}

func scanGroupsObservedWith(ctx context.Context, noRuntimeService bool) ([]ports.ListeningPort, []state.Group, *rpc.ObservationStatus, error) {
	history, historyErr := directRunHistoryWith(ctx, noRuntimeService)
	if historyErr != nil {
		return nil, nil, nil, storageReadError(historyErr)
	}
	results, source, sources, scanErr := scanDirect()
	var obs *rpc.ObservationStatus
	if scanErr != nil {
		if partial, ok := ports.PartialRows(scanErr); ok {
			// The collector read a table; some rows were unreadable. Publish
			// the readable ones, but say the rest are unknown.
			results = partial
			hint := ""
			var oe *ports.ObservationError
			if errors.As(scanErr, &oe) {
				hint = oe.Hint
			}
			obs = &rpc.ObservationStatus{
				State:     state.ObservationPartial,
				Code:      ports.CodeObservationIncomplete,
				Source:    source,
				Sources:   sources,
				Detail:    scanErr.Error(),
				Hint:      hint,
				CheckedAt: time.Now().UTC().Format(time.RFC3339),
			}
		} else {
			var oe *ports.ObservationError
			if !errors.As(scanErr, &oe) {
				return nil, nil, nil, scanErr
			}
			probe := scanProbe(ctx)
			obs = observationFromProbe(probe, oe, sources)
			// The probe saw its own listener, so the collector works; an empty
			// first pass may have been transient. One retry settles it without
			// publishing the probe's own socket.
			if oe.Code == ports.CodeObservationEmpty && probe.State == ports.ObservationObservable {
				if retry, retrySource, retrySources, retryErr := scanDirect(); retryErr == nil {
					results, source, sources = retry, retrySource, retrySources
				}
			}
		}
	}
	narrow := source != "" || len(sources) > 0
	if obs == nil && narrow {
		// The table was read cleanly, but by a collector that cannot see every
		// owner, or by several of them at once. Publish that coverage instead of
		// a healthy-looking empty.
		detail := ports.NarrowSourceDetail(source)
		if len(sources) > 0 {
			detail = ports.MergedSourcesDetail(sources)
		}
		obs = &rpc.ObservationStatus{
			State:     state.ObservationObservable,
			Source:    source,
			Sources:   sources,
			Detail:    detail,
			CheckedAt: time.Now().UTC().Format(time.RFC3339),
		}
	} else if obs != nil {
		if source != "" {
			obs.Source = source
		}
		obs.Sources = sources
	}
	docker.EnrichPorts(results)
	ports.Enrich(results)

	resolved, index := groups.Attribute(results)
	reportInvalidConfigs(index)
	groupRows := groups.GroupsWith(resolved, index, history, narrow)
	groups.StampServicePortRuns(resolved, groupRows)
	scanner.FillServiceStatsContext(ctx, groupRows, nil)
	groups.FinalizeResources(groupRows)
	scanner.ProbeConfigured(resolved, groupRows, ports.ProbeHealth, scanner.ConfiguredHealthBudget)
	// Copy the probed verdict back to the scanner rows while retaining direct
	// scan-only evidence (parent command and Compose working directory). The
	// direct path must expose the same health fact as the runtime service snapshot;
	// returning the pre-probe rows would silently drop it from status' ports.
	for i := range resolved {
		if i >= len(results) {
			continue
		}
		if run := resolved[i].Run; run != nil {
			results[i].RunID = run.ID
			results[i].RunGroup = run.Group
			results[i].Tag = run.Name
			results[i].RunRootPID = run.RootPID
		}
		if resolved[i].Health == nil {
			continue
		}
		h := resolved[i].Health
		results[i].HealthStatus = h.Status
		if h.Reason != "" {
			results[i].HealthStatus = h.Reason
		}
		results[i].HealthCode = h.Code
		results[i].HealthLatency = time.Duration(h.LatencyMs) * time.Millisecond
		results[i].HealthObservedAt = h.ObservedAt
	}
	return results, groupRows, obs, nil
}

// observationFromProbe turns a failed scan plus the probe verdict into the fact
// a status reader needs. Empty output takes the probe's reason; a format or row
// problem keeps its own code but is still reported as blind to a trustworthy
// table.
//
// sources is what the failed round contributed, which is nothing — a collector
// that read no table cannot be named as one this report rests on. It is passed
// in rather than assumed so the caller's scan shape stays the one source of
// truth about what was read.
func observationFromProbe(probe ports.ProbeResult, scanErr *ports.ObservationError, sources []string) *rpc.ObservationStatus {
	state, code := probe.State, scanErr.Code
	detail, hint := scanErr.Error(), scanErr.Hint
	switch {
	case scanErr.Code == ports.CodeObservationEmpty:
		code = probe.Code
		// probe.Detail already carries the collector failure; appending it
		// again reads like two separate problems.
		detail = probe.Detail
		if detail == "" {
			detail = scanErr.Error()
		}
		hint = probe.Hint
	case probe.State == ports.ObservationBindDenied:
		state = ports.ObservationBindDenied
		code = probe.Code
		detail = fmt.Sprintf("%s (%s)", probe.Detail, scanErr.Error())
		hint = probe.Hint
	default:
		state = ports.ObservationBlind
		detail = fmt.Sprintf("%s (probe: %s)", scanErr.Error(), probe.Detail)
	}
	return &rpc.ObservationStatus{
		State:     string(state),
		Code:      code,
		Source:    probe.Source,
		Sources:   sources,
		Detail:    detail,
		Hint:      hint,
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
	}
}

// directRunRegistry is the no-runtime-service view of option-berth's own live runs.
// ports.Enrich has already stamped run attribution onto listening rows from
// the same runs.json file; this adapter adds the other half the group builder
// needs: a worker with no port is still running when its recorded PID is alive.
type directRunRegistry struct {
	reg   *runs.Registry
	exits []store.RunExitRow
}

func (r directRunRegistry) Run(p state.Port) (state.Run, bool) {
	return groups.PortRuns{}.Run(p)
}

var _ servicefacts.Provider = directRunRegistry{}

// ServiceFacts projects the already-loaded, pruned registry and durable exit
// history once. Both direct and runtime service publication use the same pure reducer.
func (r directRunRegistry) ServiceFacts() servicefacts.Snapshot {
	capacity := len(r.exits)
	if r.reg != nil {
		capacity += len(r.reg.Runs)
	}
	collector := servicefacts.NewCollector(capacity)
	if r.reg != nil {
		for _, entry := range r.reg.Runs {
			collector.AddRun(servicefacts.RunRecord{
				Key: servicefacts.Key{Group: entry.GroupOf(), Service: entry.NameOf()},
				Run: state.ServiceRun{
					ID: entry.ID, PID: entry.PID, StartedAt: entry.StartedAt,
					Cmd: entry.Cmd, Cwd: entry.Cwd, SpecHash: entry.SpecHash,
				},
				PortHint: entry.PortHint,
			})
		}
	}
	for _, exit := range r.exits {
		// An ending no host observed has no time. Leave `at` empty rather than
		// publishing the zero time as if it were a measured moment.
		at := ""
		if !exit.ExitedAt.IsZero() {
			at = exit.ExitedAt.UTC().Format(time.RFC3339)
		}
		collector.AddExit(servicefacts.ExitRecord{
			Key: servicefacts.Key{Group: exit.Group, Service: exit.Name},
			Exit: state.ServiceExit{
				Code: exit.Code, Reason: exit.Reason,
				At: at, RunID: exit.ID,
				PortHint: exit.PortHint,
			},
		})
	}
	return collector.Snapshot()
}

func directRunHistory(ctx context.Context) (directRunRegistry, error) {
	return directRunHistoryWith(ctx, noRuntimeServiceFlag)
}

func directRunHistoryWith(ctx context.Context, noRuntimeService bool) (directRunRegistry, error) {
	exits, err := storedRunExitsWith(ctx, noRuntimeService)
	if err != nil {
		return directRunRegistry{}, err
	}
	exits = append(exits, unobservedExitRows()...)
	// servicefacts consumes exits newest first and keeps the first row per
	// service. The derived ending has no exit time (no host observed it), so
	// order it by the run's start; otherwise an older durable crash would be
	// the first row and would remain the service's last outcome.
	sort.SliceStable(exits, func(i, j int) bool {
		return runExitTime(exits[i]).After(runExitTime(exits[j]))
	})
	return directRunRegistry{reg: runs.Load(), exits: exits}, nil
}

func runExitTime(row store.RunExitRow) time.Time {
	if !row.ExitedAt.IsZero() {
		return row.ExitedAt
	}
	return row.StartedAt
}

// unobservedExitRows projects the mirror's dead runs into the durable shape the
// service-fact reducer consumes. The runtime service writes the same fact on
// its next start; until then this read path must not let a dead generation's
// older exit stand as the service's last outcome.
func unobservedExitRows() []store.RunExitRow {
	snapshot := runs.Snapshot()
	if snapshot == nil {
		return nil
	}
	out := make([]store.RunExitRow, 0)
	for _, entry := range snapshot.Active() {
		if runs.PIDAlive(entry.PID) {
			continue
		}
		started, _ := time.Parse(time.RFC3339Nano, entry.StartedAt)
		out = append(out, store.RunExitRow{
			ID: entry.ID, PID: entry.PID, Group: entry.GroupOf(), Name: entry.NameOf(),
			Cmd: entry.Cmd, Cwd: entry.Cwd, PortHint: entry.PortHint,
			StartedAt: started, LogPath: entry.LogPath, LogOffset: entry.LogOffset,
			Code: state.ExitCodeUnknown, Reason: state.ExitEndedUnobserved,
			LastLines: []string{},
		})
	}
	return out
}

func reportInvalidConfigs(index *groups.Index) {
	for _, bad := range index.Invalid() {
		fmt.Fprintf(os.Stderr, "warning: ignoring %s\n", bad.Err)
	}
}
