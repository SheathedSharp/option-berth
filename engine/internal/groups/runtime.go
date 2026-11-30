package groups

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/servicefacts"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

// serviceRowsWithFacts is the contract adapter. Attribution and lifecycle
// decisions belong to servicefacts; manifest metadata and path presentation
// remain here. No registry reads happen while these rows are assembled.
// The resolver spans the whole scan; its indexes are group-scoped, so this
// group's declarations cannot reach another group's listeners.
func serviceRowsWithFacts(cfg *Config, group string, resolver servicefacts.Resolver) []state.Service {
	logDir := paths.Logs()
	groupDir := logDir + string(filepath.Separator) + group + string(filepath.Separator)
	out := make([]state.Service, len(cfg.Services))
	for i, svc := range cfg.Services {
		row := ServiceRow(svc)
		result := resolver.Resolve(servicefacts.Declaration{
			Key: servicefacts.Key{Group: group, Service: svc.Name}, Port: svc.Port, PortAuto: svc.PortAuto,
		})
		path := groupDir + svc.Name + ".log"
		row.LogPath = &path
		row = ApplyServiceFacts(row, result, cfg.ServiceDir(svc))
		out[i] = row
	}
	return out
}

// ApplyServiceFacts is the one runtime projection for declaration rows. The
// caller supplies a pure captured result; no registry, filesystem or process
// observation happens here. An old generation's health/statistics never migrate.
func ApplyServiceFacts(row state.Service, result servicefacts.Result, expectedCwd string) state.Service {
	previous := row
	row.Running = false
	row.PortActual = nil
	row.PID = nil
	row.RunID = nil
	row.StartedAt = nil
	row.RuntimeCmd = nil
	row.RuntimeCwd = nil
	row.RuntimeSpecHash = nil
	row.ExecutablePath = nil
	row.LastExit = nil
	row.HealthStatus = nil
	row.Stats = nil
	row.ManifestRuntimeMismatch = false
	row.CodeHead = nil
	row.CodeChangedSinceStart = nil
	row.CodeChangedFiles = nil
	row.CodeHint = nil
	row.ExecutableModifiedAt = nil
	row.ExecutableChangedSinceStart = nil
	row.PortHolder = nil
	row.Running = result.Running
	// The row carries the current holder for every state. last_exit keeps its
	// narrower scope — a holder observed for the bind failure that ended that
	// run — so a later port that is held again is not presented as part of an
	// older ending.
	if result.PortHolder != nil {
		holder := *result.PortHolder
		row.PortHolder = &holder
	}
	if result.LastExit != nil {
		exit := *result.LastExit
		exit.PortHolder = nil
		if result.LastExit.Reason == "port_occupied" {
			exit.PortHolder = result.PortHolder
		}
		row.LastExit = &exit
	}
	if listener := result.Listener; listener != nil {
		port := listener.Port
		row.PortActual = &port
		if listener.PID > 0 {
			pid := listener.PID
			row.PID = &pid
		}
		if listener.Health != nil && listener.Health.Configured {
			health := *listener.Health
			row.HealthStatus = &health
		}
		// A listener's stats describe its process. A portless worker has
		// no listener; the run row below carries its stats instead.
		if listener.Stats != nil {
			stats := *listener.Stats
			row.Stats = &stats
		}
	}
	if run := result.Run; run != nil {
		row.RunID = optional(run.ID)
		row.StartedAt = optional(run.StartedAt)
		row.RuntimeCmd = optional(run.Cmd)
		row.RuntimeCwd = optional(run.Cwd)
		row.RuntimeSpecHash = optional(run.SpecHash)
		row.ExecutablePath = optional(run.Executable)
		if run.PID > 0 {
			pid := run.PID
			row.PID = &pid
		}
		// A runtime spec hash only counts as drift evidence when it was
		// written by this encoding: a run registered before an upgrade
		// carries the previous format, which differs by construction and
		// would flag every surviving service as stale. Length is the
		// discriminator.
		//
		// A comparable hash is the whole verdict. Text comparison is the
		// fallback for records that predate it, not an extra check: the
		// runtime command is expanded (`${worktree}`, `${port}`), so it
		// legitimately differs from the manifest's spelling and comparing
		// the two would call every correctly started Compose service stale.
		hashComparable := len(run.SpecHash) == SpecHashLen
		drift := hashComparable && row.ManifestHash != nil && run.SpecHash != *row.ManifestHash
		if !hashComparable {
			drift = (run.Cmd != "" && strings.TrimSpace(run.Cmd) != strings.TrimSpace(row.Cmd)) ||
				(run.Cwd != "" && filepath.Clean(run.Cwd) != filepath.Clean(expectedCwd))
		}
		row.ManifestRuntimeMismatch = drift
	}
	if row.Running && sameRuntimeGeneration(row, previous) {
		if row.HealthStatus == nil {
			row.HealthStatus = previous.HealthStatus
		}
		if row.Stats == nil {
			row.Stats = previous.Stats
		}
	}
	return row
}

// Older mirrors may lack a run ID. A positive PID plus equal known birth time
// can retain read-only enrichment; a numeric PID alone cannot. This does not
// mint an ID or change identity-bound control/readiness capability checks.
func sameRuntimeGeneration(a, b state.Service) bool {
	if a.RunID != nil || b.RunID != nil {
		return a.RunID != nil && b.RunID != nil && *a.RunID != "" && *a.RunID == *b.RunID
	}
	if a.PID == nil || b.PID == nil || *a.PID <= 0 || *a.PID != *b.PID || a.StartedAt == nil || b.StartedAt == nil {
		return false
	}
	birth, err := time.Parse(time.RFC3339Nano, *a.StartedAt)
	return err == nil && !birth.IsZero() && *a.StartedAt == *b.StartedAt
}
