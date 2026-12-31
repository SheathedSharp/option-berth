package statebranch

import (
	"context"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

const observeTimeout = 2 * time.Second

// HasUnit reports whether a persisted state branch unit exists on disk for
// worktreeRoot. Used as a cheap fast-path check so stateless worktrees incur
// zero manifest reload or provider status overhead during world reductions.
func (m *Manager) HasUnit(worktreeRoot string) bool {
	if m == nil || strings.TrimSpace(worktreeRoot) == "" {
		return false
	}
	wtID, _ := worktreeIdentity(worktreeRoot, "")
	if wtID == "" {
		return false
	}
	_, err := os.Stat(m.UnitDir(wtID))
	return err == nil
}

// ObserveGroupFacts captures read-only state branch health facts for a single
// state.Group so callers can feed them into runtimecore.ReduceWorld while
// keeping runtimecore completely free of filesystem or OS side effects.
//
// Returns nil immediately when the worktree declares no state references and
// has no persisted state branch unit on disk.
func ObserveGroupFacts(ctx context.Context, mgr *Manager, group state.Group) []state.StateBranchFact {
	if group.RootDir == nil || strings.TrimSpace(*group.RootDir) == "" {
		return nil
	}
	root := strings.TrimSpace(*group.RootDir)
	if mgr == nil {
		mgr = DefaultManager()
	}
	hasRefs := groupHasStateRefs(group)
	hasUnit := mgr.HasUnit(root)
	if !hasRefs && !hasUnit {
		return nil
	}

	var cfg *groups.Config
	if group.ConfigPath != nil && strings.TrimSpace(*group.ConfigPath) != "" {
		if loaded, err := groups.Load(strings.TrimSpace(*group.ConfigPath)); err == nil {
			cfg = loaded
		}
	}
	if hasRefs && (cfg == nil || len(cfg.State) == 0) {
		return unknownStateRefs(group, "cannot verify state declarations in the manifest")
	}
	if !hasUnit && (cfg == nil || len(cfg.State) == 0) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	obsCtx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()

	unit, err := mgr.StatusUnit(obsCtx, root, cfg)
	if err != nil {
		return unknownStateRefs(group, "cannot verify state branch metadata or checkout identity")
	}
	if len(unit.Branches) == 0 {
		return nil
	}
	out := make([]state.StateBranchFact, 0, len(unit.Branches))
	for _, br := range unit.Branches {
		out = append(out, state.StateBranchFact{
			Name:         br.Resource,
			Driver:       br.Driver,
			Mode:         string(br.Mode),
			Compute:      string(br.Compute),
			State:        string(br.State),
			Port:         br.Port,
			PID:          br.PID,
			BudgetStatus: string(br.BudgetStatus),
			Detail:       br.Detail,
			Hint:         br.Hint,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func groupHasStateRefs(group state.Group) bool {
	for _, svc := range group.Services {
		if len(svc.StateRefs) > 0 {
			return true
		}
	}
	return false
}

// A failed observation cannot prove recovery. Only expose known references
// and a fixed reason. Parser and filesystem errors may contain private data.
func unknownStateRefs(group state.Group, detail string) []state.StateBranchFact {
	seen := make(map[string]bool)
	var facts []state.StateBranchFact
	for _, svc := range group.Services {
		for _, name := range svc.StateRefs {
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			facts = append(facts, state.StateBranchFact{Name: name, Driver: "unknown", State: "unknown", Detail: detail})
		}
	}
	sort.Slice(facts, func(i, j int) bool { return facts[i].Name < facts[j].Name })
	return facts
}
