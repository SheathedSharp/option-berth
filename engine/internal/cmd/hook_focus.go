package cmd

import (
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
)

func notesObservedForRoot(root string) bool {
	store := attnengine.NoteStore{Home: paths.Dir()}
	doc, err := store.Load(root)
	return err == nil && strings.TrimSpace(doc.WorldRevision) != ""
}

// recordWorktreeFocus merges touched service names into the worktree's note
// document. It is best effort: a hook or MCP call never fails because the
// focus could not be recorded.
func recordWorktreeFocus(root string, services []string) {
	if strings.TrimSpace(root) == "" || len(services) == 0 {
		return
	}
	_ = attnengine.NoteStore{Home: paths.Dir()}.RecordFocus(root, services, time.Now())
}

func touchedFocusServices(root string, ev agenthooks.NormalizedEvent) []string {
	cfg := manifestConfig(root)
	if cfg == nil {
		return nil
	}
	cleanRoot := filepath.Clean(root)
	type match struct {
		name   string
		prefix string
	}
	var matches []match
	// A root-cwd service owns no directory prefix of its own: adding the
	// worktree root would make every such service tie on every file in the
	// checkout and poison focus. Root-cwd services match only through their
	// declared sources and prepare inputs; a resolved path that lands on the
	// worktree root (for example `../` from a subdirectory service) is skipped
	// for the same reason.
	addPrefix := func(name, path string) {
		path = filepath.Clean(path)
		if path == cleanRoot {
			return
		}
		matches = append(matches, match{name: name, prefix: path})
	}
	for _, svc := range cfg.Services {
		name := strings.TrimSpace(svc.Name)
		if name == "" {
			continue
		}
		cwd := strings.TrimSpace(svc.Cwd)
		if cwd == "" {
			cwd = "."
		}
		base := filepath.Clean(filepath.Join(cleanRoot, cwd))
		if base != cleanRoot {
			addPrefix(name, base)
		}
		declared := append(append([]string(nil), svc.Sources...), svc.PrepareInputs...)
		for _, rel := range declared {
			rel = strings.TrimSpace(rel)
			if rel == "" {
				continue
			}
			if !filepath.IsAbs(rel) {
				rel = filepath.Join(base, rel)
			}
			addPrefix(name, rel)
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return len(matches[i].prefix) > len(matches[j].prefix)
	})

	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, fp := range ev.FilePaths {
		abs := fp
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(cleanRoot, fp)
		}
		abs = filepath.Clean(abs)
		if abs != cleanRoot && !strings.HasPrefix(abs, cleanRoot+string(filepath.Separator)) {
			continue
		}
		// Add every service tied at the longest matching directory prefix so
		// sibling services sharing a directory or shared/ source both focus,
		// while a root `cwd: .` service does not swallow subdirectory edits.
		bestLen := -1
		for _, m := range matches {
			if abs != m.prefix && !strings.HasPrefix(abs, m.prefix+string(filepath.Separator)) {
				continue
			}
			if bestLen < 0 {
				bestLen = len(m.prefix)
			}
			if len(m.prefix) < bestLen {
				break
			}
			add(m.name)
		}
	}
	if len(out) > 0 {
		return out
	}
	if strings.TrimSpace(ev.Command) == "" {
		return nil
	}
	cmd := ev.Command
	for _, svc := range cfg.Services {
		name := strings.TrimSpace(svc.Name)
		if name != "" && tokenInCommand(cmd, name) {
			add(name)
		}
		cwd := strings.TrimSpace(svc.Cwd)
		if cwd != "" && cwd != "." && tokenInCommand(cmd, filepath.ToSlash(filepath.Clean(cwd))) {
			add(name)
		}
	}
	return out
}

func manifestConfig(root string) *groups.Config {
	for _, path := range groups.FilesIn(root) {
		cfg, err := groups.Load(path)
		if err == nil && cfg != nil {
			return cfg
		}
	}
	return nil
}

// tokenInCommand matches a declared service name or relative cwd path only at
// shell/path token boundaries (never as an arbitrary substring inside another
// identifier such as "api" inside "rapid").
func tokenInCommand(command, token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	for _, rawField := range strings.Fields(command) {
		for _, part := range splitShellPunctuation(rawField) {
			clean := strings.Trim(part, `"'`)
			clean = strings.TrimPrefix(filepath.ToSlash(clean), "./")
			if clean == "" {
				continue
			}
			if clean == token ||
				strings.HasPrefix(clean, token+"/") ||
				strings.HasSuffix(clean, "/"+token) ||
				strings.Contains(clean, "/"+token+"/") {
				return true
			}
		}
	}
	return false
}

func splitShellPunctuation(field string) []string {
	return strings.FieldsFunc(field, func(r rune) bool {
		switch r {
		case '=', ',', ';', '(', ')', '[', ']', '{', '}', '|', '&', '<', '>', '`':
			return true
		default:
			return false
		}
	})
}
