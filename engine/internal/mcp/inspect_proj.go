package mcp

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

type inspectSession struct {
	mu sync.Mutex
	// worktree -> last revision + per-service fingerprint
	last map[string]inspectBaseline
}

type inspectBaseline struct {
	Revision string
	Services map[string]string
}

func newInspectSession() *inspectSession {
	return &inspectSession{last: map[string]inspectBaseline{}}
}

func serviceNeedsFull(s runtimecore.ServiceRuntime) bool {
	if s.Blueprint != nil || !s.Ready || s.State != runtimecore.ServiceReady {
		return true
	}
	if len(s.Drifts) > 0 {
		return true
	}
	switch s.State {
	case runtimecore.ServiceStarting, runtimecore.ServicePortConflict, runtimecore.ServiceDegraded,
		runtimecore.ServiceCrashed, runtimecore.ServiceCrashLoop, runtimecore.ServiceBlockedByDep:
		return true
	default:
		return false
	}
}

func fingerprintService(s runtimecore.ServiceRuntime) string {
	port := 0
	if s.PortActual != nil {
		port = *s.PortActual
	}
	drift := ""
	if len(s.Drifts) > 0 {
		drift = string(s.Drifts[0].Kind)
	}
	parts := []string{string(s.State), boolString(s.Ready), itoa(port), drift}
	if s.Blueprint != nil {
		parts = append(parts, s.RunID, fmt.Sprint(*s.Blueprint))
	}
	return strings.Join(parts, "|")
}

func boolString(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [16]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

type projectedService struct {
	Name       string                            `json:"name"`
	State      runtimecore.ServiceLifecycleState `json:"state,omitempty"`
	Ready      bool                              `json:"ready,omitempty"`
	Running    bool                              `json:"running,omitempty"`
	RunID      string                            `json:"run_id,omitempty"`
	PID        int                               `json:"pid,omitempty"`
	PortActual *int                              `json:"port_actual,omitempty"`
	URL        string                            `json:"url,omitempty"`
	PortHolder any                               `json:"port_holder,omitempty"`
	Drifts     []runtimecore.Drift               `json:"drifts,omitempty"`
	Blueprint  *state.BlueprintComparison        `json:"blueprint,omitempty"`
	FirstError string                            `json:"first_error,omitempty"`
	LastExit   any                               `json:"last_exit,omitempty"`
	BlockedBy  []string                          `json:"blocked_by,omitempty"`
}

type healthyService struct {
	Name       string `json:"name"`
	PortActual *int   `json:"port_actual,omitempty"`
	URL        string `json:"url,omitempty"`
}

func projectServiceFull(s runtimecore.ServiceRuntime) projectedService {
	out := projectedService{
		Name: s.Name, State: s.State, Ready: s.Ready, Running: s.Running,
		Blueprint: s.Blueprint,
		RunID:     s.RunID, PID: s.PID, PortActual: s.PortActual, PortHolder: s.PortHolder,
		Drifts: s.Drifts, FirstError: s.FirstError, LastExit: s.LastExit, BlockedBy: s.BlockedBy,
	}
	if s.PortActual != nil && *s.PortActual > 0 {
		out.URL = groups.URL(*s.PortActual)
	}
	return out
}

func projectHealthy(s runtimecore.ServiceRuntime) healthyService {
	out := healthyService{Name: s.Name, PortActual: s.PortActual}
	if s.PortActual != nil && *s.PortActual > 0 {
		out.URL = groups.URL(*s.PortActual)
	}
	return out
}

func worldSummary(world runtimecore.World) map[string]int {
	total := len(world.Services)
	out := map[string]int{"total": total}
	for _, s := range world.Services {
		if s.Ready {
			out["ready"]++
		}
		if s.Running {
			out["running"]++
		}
		if s.State == runtimecore.ServiceCrashed || s.State == runtimecore.ServiceCrashLoop {
			out["failed"]++
		}
		if len(s.Drifts) > 0 {
			out["drifted"]++
		}
		if s.State == runtimecore.ServiceStarting {
			out["starting"]++
		}
	}
	return out
}

func inspectScopeKey(worktree string, services []string) string {
	if len(services) == 0 {
		return worktree
	}
	cp := append([]string(nil), services...)
	sort.Strings(cp)
	return worktree + "\x00" + strings.Join(cp, ",")
}

func inspectFingerprints(world runtimecore.World) map[string]string {
	fp := map[string]string{}
	for _, s := range world.Services {
		fp[s.Name] = fingerprintService(s)
	}
	for _, run := range world.BlueprintRuns {
		fp[run.Name] += "|" + run.RunID + "|" + fmt.Sprint(run.Blueprint)
	}
	return fp
}

func (sess *inspectSession) remember(scopeKey, revision string, world runtimecore.World) {
	fp := inspectFingerprints(world)
	sess.mu.Lock()
	sess.last[scopeKey] = inspectBaseline{Revision: revision, Services: fp}
	sess.mu.Unlock()
}

func (sess *inspectSession) baseline(scopeKey string) (string, map[string]string) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	b, ok := sess.last[scopeKey]
	if !ok {
		return "", nil
	}
	return b.Revision, b.Services
}

func changedServices(prev map[string]string, world runtimecore.World) []string {
	if prev == nil {
		return nil
	}
	var names []string
	current := inspectFingerprints(world)
	for name, cur := range current {
		if prev[name] != cur {
			names = append(names, name)
		}
	}
	for name := range prev {
		if _, ok := current[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}
