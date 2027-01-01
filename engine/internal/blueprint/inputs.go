package blueprint

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

// Secrets preflights the selected dependency closure using the caller's
// environment alone. Values remain outside the config and are never expanded.
func Secrets(services []groups.Service, env map[string]string) (map[string]map[string]string, error) {
	out := make(map[string]map[string]string)
	var missing []string
	for _, svc := range services {
		for key, ref := range svc.Env {
			match := secretPattern.FindStringSubmatch(ref)
			if match == nil {
				continue
			}
			value := env[match[1]]
			if value == "" || strings.ContainsRune(value, 0) {
				missing = append(missing, match[1])
				continue
			}
			if out[svc.Name] == nil {
				out[svc.Name] = make(map[string]string)
			}
			out[svc.Name][key] = value
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, fmt.Errorf("set missing blueprint environment variables before starting: %s", strings.Join(slices.Compact(missing), ", "))
	}
	return out, nil
}

// CheckScripts checks all selected commands before prepare or spawn. Script
// contents still execute as trusted project code, exactly like a local manifest.
func CheckScripts(root string, services []groups.Service) error {
	root = groups.Canonical(root)
	for _, svc := range services {
		cwd := filepath.Join(root, svc.Cwd)
		resolvedCwd, err := filepath.EvalSymlinks(cwd)
		if err != nil || !groups.Under(resolvedCwd, root) {
			return fmt.Errorf("service %s: provide a working directory inside the checkout", svc.Name)
		}
		for _, cmd := range []string{svc.Cmd, svc.Prepare, groups.ParseHealth(svc.Health).Command} {
			if cmd == "" {
				continue
			}
			script, _, _ := strings.Cut(cmd, " ")
			resolved, err := filepath.EvalSymlinks(filepath.Join(cwd, script))
			if err == nil {
				rel, relErr := filepath.Rel(root, resolved)
				info, statErr := os.Stat(resolved)
				if relErr == nil && filepath.IsLocal(rel) && statErr == nil && info.Mode().IsRegular() {
					continue
				}
			}
			return fmt.Errorf("service %s: provide a regular script inside the checkout for each command", svc.Name)
		}
	}
	return nil
}
