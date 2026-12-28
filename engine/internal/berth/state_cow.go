package berth

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/statebranch"
)

// Injectable Docker volume helpers so unit tests exercise CoW volume seeding
// and cleanup deterministically without requiring a live Docker engine.
var (
	dockerVolumeExistsFn = defaultDockerVolumeExists
	dockerVolumeCopyFn   = defaultDockerVolumeCopy
	dockerVolumeRemoveFn = defaultDockerVolumeRemove
)

func init() {
	SetDefaultMaterializer(NewCoWMaterializer())
}

// CoWMaterializer implements berth.StateMaterializer by uniting:
//  1. Automatic Git-tracked SQLite CoW shielding (zero dirty git status),
//  2. Isolated Docker named volumes with optional parent-volume CoW/copy seeding,
//  3. Declared manifest `state:` units via statebranch.DefaultManager().
type CoWMaterializer struct{}

func NewCoWMaterializer() *CoWMaterializer { return &CoWMaterializer{} }

func (m *CoWMaterializer) Materialize(
	ctx context.Context,
	graph BerthGraph,
	modes map[string]NodeMode,
	parentRoot string,
) (StateMaterializeResult, error) {
	res := StateMaterializeResult{
		VolumeMap:       map[string]string{},
		ShieldRedirects: map[string]string{},
	}

	berthDir := paths.BerthDir(graph.WorktreeID)
	shieldRoot := filepath.Join(berthDir, "shield")

	// Resolve parent berth metadata if a linked worktree wants to branch volumes.
	var parentRec *BerthRecord
	if strings.TrimSpace(parentRoot) != "" {
		parentID := groups.WorktreeTokenFor(groups.Canonical(parentRoot))
		if pr, ok, _ := LoadRecord(parentID); ok && pr != nil {
			parentRec = pr
		}
	}

	// 1. Automatic Git-tracked SQLite Shield & Docker named volume isolation from graph.StateMounts.
	seenVol := map[string]bool{}
	seenShield := map[string]bool{}
	for _, sm := range graph.StateMounts {
		mode := ModeBranch
		if sm.Service != "" {
			if m, ok := modes[sm.Service]; ok {
				mode = m
			}
		}
		if mode == ModeBorrow || mode == ModeObserve {
			continue
		}
		if sm.TrackedByGit && strings.TrimSpace(sm.SourcePath) != "" {
			absSrc := sm.SourcePath
			if !filepath.IsAbs(absSrc) {
				absSrc = filepath.Join(graph.Root, filepath.FromSlash(absSrc))
			}
			if seenShield[absSrc] {
				continue
			}
			seenShield[absSrc] = true

			rel, rErr := filepath.Rel(graph.Root, absSrc)
			if rErr != nil || strings.HasPrefix(rel, "..") {
				rel = filepath.Base(absSrc)
			}
			dst := filepath.Join(shieldRoot, rel)
			strategy := string(statebranch.StrategyRegularCopy)
			if _, statErr := os.Stat(dst); statErr != nil {
				// Materialize fresh CoW clone of the tracked SQLite DB + companion WAL/SHM.
				rep, cErr := cloneTrackedSQLite(absSrc, dst)
				if cErr != nil {
					return res, fmt.Errorf("shield tracked sqlite %q: %w", rel, cErr)
				}
				strategy = string(rep.Strategy)
			} else {
				strategy = "preserved_shield"
			}
			res.ShieldRedirects[absSrc] = dst
			res.Units = append(res.Units, StateUnitStatus{
				Name:     "shield:" + filepath.ToSlash(rel),
				Driver:   "sqlite",
				Mode:     ModeBranch,
				Strategy: strategy,
				Path:     dst,
			})
			continue
		}

		volLogical := firstNonEmpty(sm.VolumeName, sm.Name)
		if (sm.Driver == "volume" || sm.VolumeName != "") && volLogical != "" {
			if seenVol[volLogical] {
				continue
			}
			seenVol[volLogical] = true
			isolatedVol := fmt.Sprintf("berth_%s_%s", sanitizeComposeIdent(graph.WorktreeID), sanitizeComposeIdent(volLogical))
			res.VolumeMap[volLogical] = isolatedVol

			strategy := "docker_volume_isolated"
			if mode == ModeBranch && !dockerVolumeExistsFn(ctx, isolatedVol) {
				if srcVol := findParentVolume(ctx, parentRoot, parentRec, volLogical); srcVol != "" {
					if err := dockerVolumeCopyFn(ctx, srcVol, isolatedVol); err != nil {
						res.Notes = append(res.Notes, fmt.Sprintf("volume %q seed from %q skipped (%v); starting fresh isolated volume", volLogical, srcVol, err))
					} else {
						strategy = "docker_volume_clone"
					}
				}
			}
			res.Units = append(res.Units, StateUnitStatus{
				Name:     volLogical,
				Driver:   "volume",
				Mode:     mode,
				Strategy: strategy,
				Volume:   isolatedVol,
			})
		}
	}

	// 2. Delegate declared manifest `state:` units to statebranch.DefaultManager().
	if graph.ManifestPath != "" {
		cfg, err := groups.Load(graph.ManifestPath)
		if err == nil && cfg != nil && len(cfg.State) > 0 {
			mgr := statebranch.DefaultManager()
			var forkOpts statebranch.ForkOptions
			if parentRec != nil {
				forkOpts.From = parentRec.WorktreeID
			}
			unit, fErr := mgr.ForkUnit(ctx, graph.Root, cfg, forkOpts)
			if fErr != nil && forkOpts.From != "" {
				// Parent may not have forked a state unit yet; fall back cleanly to master source.
				forkOpts.From = ""
				unit, fErr = mgr.ForkUnit(ctx, graph.Root, cfg, forkOpts)
			}
			if fErr != nil {
				return res, fmt.Errorf("fork manifest state units: %w", fErr)
			}
			names := make([]string, 0, len(unit.Branches))
			for name := range unit.Branches {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				br := unit.Branches[name]
				var cpNames []string
				for _, cp := range br.Checkpoints {
					cpNames = append(cpNames, cp.Name)
				}
				res.Units = append(res.Units, StateUnitStatus{
					Name:        br.Resource,
					Driver:      br.Driver,
					Mode:        NodeMode(br.Mode),
					Strategy:    string(br.StorageStrategy),
					Path:        firstNonEmpty(br.Bindings["path"], br.DataDir),
					Checkpoints: cpNames,
				})
			}
		}
	}

	if len(res.VolumeMap) == 0 {
		res.VolumeMap = nil
	}
	if len(res.ShieldRedirects) == 0 {
		res.ShieldRedirects = nil
	}
	return res, nil
}

func (m *CoWMaterializer) Checkpoint(
	ctx context.Context,
	graph BerthGraph,
	rec *BerthRecord,
	name string,
) (CheckpointRecord, error) {
	cp := CheckpointRecord{
		Name:      name,
		CreatedAt: time.Now().UTC(),
	}
	berthDir := paths.BerthDir(graph.WorktreeID)
	shieldRoot := filepath.Join(berthDir, "shield")
	if info, err := os.Stat(shieldRoot); err == nil && info.IsDir() {
		cpShieldDir := filepath.Join(berthDir, "checkpoints", sanitizeComposeIdent(name), "shield")
		if _, err := statebranch.CloneTree(shieldRoot, cpShieldDir); err != nil {
			return CheckpointRecord{}, fmt.Errorf("checkpoint shielded db %q: %w", name, err)
		}
		cp.ShieldDir = cpShieldDir
	}
	if graph.ManifestPath != "" {
		if cfg, err := groups.Load(graph.ManifestPath); err == nil && cfg != nil && len(cfg.State) > 0 {
			mgr := statebranch.DefaultManager()
			if _, label, cErr := mgr.CheckpointUnit(ctx, graph.Root, cfg, name); cErr == nil {
				cp.StateUnit = label
			} else {
				return CheckpointRecord{}, cErr
			}
		}
	}
	return cp, nil
}

func (m *CoWMaterializer) Reset(
	ctx context.Context,
	graph BerthGraph,
	rec *BerthRecord,
	name string,
) ([]StateUnitStatus, error) {
	berthDir := paths.BerthDir(graph.WorktreeID)
	shieldRoot := filepath.Join(berthDir, "shield")
	targetName := strings.TrimSpace(name)

	// Rewind shielded SQLite files: either from named checkpoint, latest checkpoint, or "base" tracked source.
	if targetName == "base" {
		if rec != nil {
			for absOrig, shieldDst := range rec.ShieldRedirects {
				if _, err := cloneTrackedSQLite(absOrig, shieldDst); err != nil {
					return nil, fmt.Errorf("reset shielded db %s to base: %w", absOrig, err)
				}
			}
		}
	} else if rec != nil {
		cp, found := findBerthCheckpoint(rec.Checkpoints, targetName)
		if found && cp.ShieldDir != "" {
			if _, err := statebranch.CloneTree(cp.ShieldDir, shieldRoot); err != nil {
				return nil, fmt.Errorf("restore shielded checkpoint %q: %w", cp.Name, err)
			}
		} else if targetName != "" && cp.StateUnit == "" && graph.ManifestPath == "" {
			return nil, fmt.Errorf("checkpoint %q not found for berth %s", targetName, graph.WorktreeID)
		}
	}

	// Rewind declared manifest state units if present.
	if graph.ManifestPath != "" {
		if cfg, err := groups.Load(graph.ManifestPath); err == nil && cfg != nil && len(cfg.State) > 0 {
			mgr := statebranch.DefaultManager()
			unit, rErr := mgr.RewindUnit(ctx, graph.Root, cfg, targetName)
			if rErr != nil {
				return nil, rErr
			}
			var updated []StateUnitStatus
			if rec != nil {
				for _, u := range rec.StateUnits {
					if strings.HasPrefix(u.Name, "shield:") || u.Driver == "volume" {
						updated = append(updated, u)
					}
				}
			}
			for _, br := range unit.Branches {
				var cpNames []string
				for _, cp := range br.Checkpoints {
					cpNames = append(cpNames, cp.Name)
				}
				updated = append(updated, StateUnitStatus{
					Name:        br.Resource,
					Driver:      br.Driver,
					Mode:        NodeMode(br.Mode),
					Strategy:    string(br.StorageStrategy),
					Path:        firstNonEmpty(br.Bindings["path"], br.DataDir),
					Checkpoints: cpNames,
				})
			}
			return updated, nil
		}
	}
	if rec != nil {
		return rec.StateUnits, nil
	}
	return nil, nil
}

func (m *CoWMaterializer) Cleanup(ctx context.Context, rec *BerthRecord, removeVolumes bool) error {
	if rec == nil || !removeVolumes {
		return nil
	}
	berthDir := paths.BerthDir(rec.WorktreeID)
	_ = os.RemoveAll(filepath.Join(berthDir, "shield"))
	_ = os.RemoveAll(filepath.Join(berthDir, "checkpoints"))

	for _, volName := range rec.IsolatedVolumes {
		if strings.TrimSpace(volName) != "" {
			_ = dockerVolumeRemoveFn(ctx, volName)
		}
	}
	if manifest := findOptionalManifest(rec.Root); manifest != "" {
		if cfg, err := groups.Load(manifest); err == nil && cfg != nil && len(cfg.State) > 0 {
			_, _ = statebranch.DefaultManager().DestroyUnit(ctx, rec.Root, cfg)
		}
	}
	return nil
}

func cloneTrackedSQLite(absSrc, dst string) (statebranch.CloneReport, error) {
	rep, err := statebranch.CloneFile(absSrc, dst)
	if err != nil {
		return statebranch.CloneReport{}, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if info, sErr := os.Stat(absSrc + suffix); sErr == nil && !info.IsDir() {
			if cRep, cErr := statebranch.CloneFile(absSrc+suffix, dst+suffix); cErr == nil {
				rep.Files += cRep.Files
				rep.Bytes += cRep.Bytes
			}
		}
	}
	return rep, nil
}

func findParentVolume(ctx context.Context, parentRoot string, parentRec *BerthRecord, logicalVol string) string {
	var candidates []string
	if parentRec != nil {
		if iso, ok := parentRec.IsolatedVolumes[logicalVol]; ok && iso != "" {
			candidates = append(candidates, iso)
		}
		if parentRec.ComposeProject != "" {
			candidates = append(candidates, parentRec.ComposeProject+"_"+logicalVol)
		}
	}
	if strings.TrimSpace(parentRoot) != "" {
		baseProj := sanitizeComposeIdent(filepath.Base(parentRoot))
		candidates = append(candidates, baseProj+"_"+logicalVol)
	}
	candidates = append(candidates, logicalVol)
	for _, cand := range candidates {
		if cand != "" && dockerVolumeExistsFn(ctx, cand) {
			return cand
		}
	}
	return ""
}

func findBerthCheckpoint(list []CheckpointRecord, name string) (CheckpointRecord, bool) {
	if len(list) == 0 {
		return CheckpointRecord{}, false
	}
	if name == "" {
		return list[len(list)-1], true
	}
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].Name == name {
			return list[i], true
		}
	}
	return CheckpointRecord{}, false
}

var validDockerVolumeRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func defaultDockerVolumeExists(ctx context.Context, name string) bool {
	if !validDockerVolumeRe.MatchString(name) {
		return false
	}
	cCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cCtx, "docker", "volume", "inspect", "--", name)
	return cmd.Run() == nil
}

func defaultDockerVolumeCopy(ctx context.Context, srcVol, dstVol string) error {
	if !validDockerVolumeRe.MatchString(srcVol) || !validDockerVolumeRe.MatchString(dstVol) {
		return fmt.Errorf("invalid docker volume name (%q -> %q)", srcVol, dstVol)
	}
	cCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(cCtx, "docker", "volume", "create", "--", dstVol).CombinedOutput(); err != nil {
		return fmt.Errorf("create volume %s: %w (%s)", dstVol, err, strings.TrimSpace(string(out)))
	}
	cmd := exec.CommandContext(cCtx,
		"docker", "run", "--rm",
		"-v", srcVol+":/from:ro",
		"-v", dstVol+":/to",
		"alpine:3.20",
		"sh", "-c", "cp -a /from/. /to/",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("copy volume %s -> %s: %w (%s)", srcVol, dstVol, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func defaultDockerVolumeRemove(ctx context.Context, name string) error {
	if !validDockerVolumeRe.MatchString(name) {
		return fmt.Errorf("invalid docker volume name %q", name)
	}
	cCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return exec.CommandContext(cCtx, "docker", "volume", "rm", "-f", "--", name).Run()
}
