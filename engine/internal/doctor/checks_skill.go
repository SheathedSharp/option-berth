package doctor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/skill"
)

// skillInstall is one copy of the option-berth skill found under HOME:
// where it is, how it got there, and the version its SKILL.md declares.
type skillInstall struct {
	// Provider is the tool whose skill directory this is.
	Provider string
	// Path is the entry as installed: a symlink, a directory, or a plugin's
	// copy. It is reported verbatim, because which of those it is *is* the
	// finding.
	Path string
	// Link is true when the entry is a symlink into a checkout rather than a
	// copy. A link follows its checkout; a copy only moves when the plugin
	// market or the user moves it.
	Link bool
	// Version is what SKILL.md declares, or "" when it could not be read.
	Version string
	// Err says why Version is empty.
	Err string
}

// skillLocations are the per-provider user skill directories where
// `oberth init-hooks` installs the bundled skill. They are read-only checks:
// the doctor compares what is installed against the version embedded in this
// binary and points at `oberth init-hooks` for repair.
var skillLocations = []struct {
	provider string
	parts    []string
}{
	{"claude", []string{".claude", "skills", "option-berth"}},
	{"codex", []string{".codex", "skills", "option-berth"}},
	{"cursor", []string{".cursor", "skills", "option-berth"}},
	{"grok", []string{".grok", "skills", "option-berth"}},
	{"pi", []string{".pi", "agent", "skills", "option-berth"}},
	{"omp", []string{".omp", "agent", "skills", "option-berth"}},
	{"agy", []string{".agents", "skills", "option-berth"}},
	{"opencode", []string{".config", "opencode", "skills", "option-berth"}},
}

const skillInitFix = "run `oberth init-hooks` to install the bundled option-berth skill for detected agents"

// checkSkillVersion compares the skill copies installed under HOME with the
// skill version embedded in this binary. It is offline and read-only: it
// reports a missing install, a stale copy, disagreeing copies, or a link that
// no longer resolves, and points at `oberth init-hooks` for repair.
func checkSkillVersion(_ context.Context, env *Env) rpc.DoctorCheck {
	installs := findSkillInstalls(env.Home)
	bundled := skill.Version()
	if len(installs) == 0 {
		return skipWithFix("the agent skill is not installed here",
			fmt.Sprintf("the bundled option-berth skill version %s is not installed under HOME", bundled),
			skillInitFix)
	}

	var parts []string
	for _, in := range installs {
		parts = append(parts, describeSkillInstall(in))
	}
	detail := strings.Join(parts, "; ")

	if dangling := danglingSkillInstalls(env.Home); len(dangling) > 0 {
		return warn("a skill link points at a checkout that is gone", detail,
			fmt.Sprintf("run `oberth init-hooks` to replace the dangling link(s): %s",
				strings.Join(dangling, ", ")))
	}
	if providers, versions := disagreeingSkillVersions(installs); len(providers) > 1 {
		return warn(fmt.Sprintf("%d installed copies of the skill disagree on its version", len(providers)),
			detail,
			fmt.Sprintf("run `oberth init-hooks` to update them: %s declare %s; keep one version",
				strings.Join(providers, " and "), strings.Join(versions, " vs ")))
	}
	if bundled != "" && len(outdatedSkillInstalls(installs, bundled)) > 0 {
		return warn(fmt.Sprintf("installed skill version differs from bundled version %s", bundled),
			detail,
			"run `oberth init-hooks` to update the bundled skill")
	}
	return ok("the installed skill copies agree", detail)
}

// findSkillInstalls reads every provider's skill entry under home. A provider
// with nothing at its documented path contributes no row.
func findSkillInstalls(home string) []skillInstall {
	if home == "" {
		return nil
	}
	var out []skillInstall
	for _, loc := range skillLocations {
		path := filepath.Join(append([]string{home}, loc.parts...)...)
		info, err := os.Lstat(path)
		if err != nil {
			continue
		}
		in := skillInstall{Provider: loc.provider, Path: path, Link: info.Mode()&os.ModeSymlink != 0}
		version, err := skillVersion(filepath.Join(path, "SKILL.md"))
		if err != nil {
			in.Err = err.Error()
		} else {
			in.Version = version
		}
		out = append(out, in)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}

// danglingSkillInstalls names the links whose target no longer exists. os.Lstat
// above succeeds for a broken link, so this is the only way to tell a link that
// follows a checkout from one that follows a deleted one.
func danglingSkillInstalls(home string) []string {
	if home == "" {
		return nil
	}
	var out []string
	for _, loc := range skillLocations {
		path := filepath.Join(append([]string{home}, loc.parts...)...)
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		if _, err := os.Stat(path); err != nil {
			target, _ := os.Readlink(path)
			out = append(out, fmt.Sprintf("%s -> %s", path, target))
		}
	}
	return out
}

// skillVersion delegates to the shared parser next to the embedded skill.
func skillVersion(path string) (string, error) {
	return skill.ParseVersionFromFile(path)
}

// outdatedSkillInstalls returns the readable copies whose version differs from
// the bundled one. Unreadable copies are a separate finding and are skipped
// here instead of being called outdated.
func outdatedSkillInstalls(installs []skillInstall, bundled string) []skillInstall {
	var out []skillInstall
	for _, in := range installs {
		if in.Version != "" && in.Version != bundled {
			out = append(out, in)
		}
	}
	return out
}

// disagreeingSkillVersions returns the providers and versions when the
// installed copies do not all declare the same one. Copies whose version could
// not be read are left out: an unreadable file is a different finding, and
// calling it a disagreement would be a guess.
func disagreeingSkillVersions(installs []skillInstall) (providers, versions []string) {
	seen := map[string]bool{}
	for _, in := range installs {
		if in.Version == "" || seen[in.Version] {
			continue
		}
		seen[in.Version] = true
		providers = append(providers, in.Provider)
		versions = append(versions, in.Version)
	}
	if len(providers) < 2 {
		return nil, nil
	}
	return providers, versions
}

// describeSkillInstall is one install as the detail column shows it.
func describeSkillInstall(in skillInstall) string {
	kind := "copy"
	if in.Link {
		kind = "link"
	}
	version := in.Version
	if version == "" {
		version = "unreadable"
		if in.Err != "" {
			version = "unreadable: " + in.Err
		}
	}
	return fmt.Sprintf("%s: %s %s, version %s", in.Provider, kind, in.Path, version)
}
