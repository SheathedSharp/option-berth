package statebranch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A rewind keeps the original inode until the entire unit has committed.
// Both renames are on the same filesystem. Never copy over a live directory.
type rewindPath struct {
	live, next, old string
}

func rewindPaths(rec BranchRecord, dir string) ([]rewindPath, error) {
	data, config := "data", "config.override"
	switch rec.Driver {
	case "postgres":
		data, config = "pgdata", "oberth.override.conf"
	case "redis":
		config = "redis.override.conf"
	case "fs":
	default:
		return nil, fmt.Errorf("unsupported local rewind driver %q", rec.Driver)
	}
	names := []string{data}
	if rec.DataDir != filepath.Join(rec.BranchDir, data) {
		return nil, fmt.Errorf("unexpected data directory for %q", rec.Resource)
	}
	if rec.ConfigPath != "" || rec.Driver != "fs" {
		if rec.ConfigPath != filepath.Join(rec.BranchDir, config) {
			return nil, fmt.Errorf("unexpected config path for %q", rec.Resource)
		}
		names = append(names, config)
	}
	var paths []rewindPath
	for _, name := range names {
		paths = append(paths, rewindPath{
			live: filepath.Join(rec.BranchDir, name),
			next: filepath.Join(dir, "new-"+name),
			old:  filepath.Join(dir, "old-"+name),
		})
	}
	return paths, nil
}

func (p rewindPath) install() error {
	if err := os.Rename(p.live, p.old); err != nil {
		return err
	}
	return os.Rename(p.next, p.live)
}

// A rename only moves one of the two copies. A missing or third copy
// cannot be explained by a crash, so neither original nor backup is safe
// to discard. Check all resources before attempting the first restore.
func (p rewindPath) checkCopies(directory bool) error {
	count := 0
	for _, path := range []string{p.live, p.next, p.old} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if directory && !info.IsDir() || !directory && !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected rewind file type at %s", path)
		}
		count++
	}
	if count != 2 {
		return fmt.Errorf("expected two copies at %s, found %d; inspect rewind files before retrying", p.live, count)
	}
	return nil
}

// After checkCopies, no backup means that installation never began or
// restoration already completed. A second rollback must leave live alone.
func (p rewindPath) restore() error {
	if _, err := os.Lstat(p.old); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := os.Lstat(p.live); err == nil {
		if err := os.Rename(p.live, p.next); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(p.old, p.live)
}

func prepareRewind(ctx context.Context, req RewindRequest, paths []rewindPath) (BranchRecord, error) {
	rec := req.Record
	data := paths[0].next
	if err := ctx.Err(); err != nil {
		return rec, err
	}
	if req.TargetPath != "" {
		rep, err := CloneTree(req.TargetPath, data)
		if err != nil {
			return rec, err
		}
		rec.StorageStrategy = rep.Strategy
	} else {
		if err := os.Mkdir(data, 0o700); err != nil {
			return rec, err
		}
		if rec.Driver == "postgres" && !strings.EqualFold(req.Resource.Options["skip_process_start"], "true") {
			if rec.Mode != ModeEphemeral {
				return rec, errors.New("missing PostgreSQL base snapshot")
			}
			if err := NewPostgresDriver().initEmptyPGData(ctx, req.Resource.Options, data); err != nil {
				return rec, err
			}
		}
	}
	rec.ConfigDelta = cloneStringMap(req.TargetConfigDelta)
	if len(paths) == 1 {
		return rec, nil
	}
	cfg := paths[1]
	info, err := os.Lstat(cfg.live)
	if err != nil {
		return rec, err
	}
	if !info.Mode().IsRegular() {
		return rec, fmt.Errorf("expected regular config file at %s", cfg.live)
	}
	base := resolveManifestPath(req.Resource.Source.ConfigFile, req.ManifestDir)
	switch rec.Driver {
	case "postgres":
		if err := os.Chmod(data, 0o700); err != nil {
			return rec, err
		}
		err = renderPGConfig(base, cfg.next, cfg.live, data, rec.Port, rec.ConfigDelta)
	case "redis":
		err = NewRedisDriver().writeOverrideConfig(base, cfg.next, rec.DataDir, rec.Port, rec.ConfigDelta)
	case "fs":
		format := configFormatFromOptions(req.Resource.Options, ConfigFormatKV)
		_, err = RenderConfigOverlay(format, base, cfg.next, rec.ConfigDelta)
	}
	return rec, err
}
