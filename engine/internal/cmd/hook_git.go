package cmd

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

// gitCommonDir names the shared git directory two checkouts of one repository
// use. It follows a `.git` directory, or a linked worktree's `gitdir:` pointer
// and its `commondir` file, without invoking git.
func gitCommonDir(checkout string) (string, bool) {
	checkout = groups.Canonical(checkout)
	gitEntry := filepath.Join(checkout, ".git")
	info, err := os.Lstat(gitEntry)
	if err != nil {
		return "", false
	}
	gitDir := gitEntry
	if info.Mode().IsRegular() {
		admin := hookGitdirTarget(checkout, gitEntry)
		if admin == "" {
			return "", false
		}
		gitDir = admin
	}
	if data, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		rel := strings.TrimSpace(string(data))
		if rel != "" {
			if filepath.IsAbs(rel) {
				gitDir = filepath.Clean(rel)
			} else {
				gitDir = filepath.Clean(filepath.Join(gitDir, rel))
			}
		}
	}
	resolved, err := filepath.EvalSymlinks(gitDir)
	if err != nil {
		resolved = filepath.Clean(gitDir)
	} else {
		resolved = filepath.Clean(resolved)
	}
	return resolved, true
}

func hookGitdirTarget(root, gitFile string) string {
	data, err := os.ReadFile(gitFile)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		target, found := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
		if !found {
			continue
		}
		target = strings.TrimSpace(target)
		if target == "" {
			return ""
		}
		if filepath.IsAbs(target) {
			return filepath.Clean(target)
		}
		return filepath.Clean(filepath.Join(root, target))
	}
	return ""
}

// sameGitRepository reports whether two checkouts share one git common directory.
func sameGitRepository(a, b string) bool {
	ca, okA := gitCommonDir(a)
	cb, okB := gitCommonDir(b)
	return okA && okB && ca == cb
}