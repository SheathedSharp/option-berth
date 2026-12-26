package mcp

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// MatchKnownWorktree resolves a non-absolute worktree selector (such as a
// checkout basename, branch name, group name, or wt_* identity) against the
// known worktrees list. It returns ("", false, nil) when nothing matches, and
// fails closed with invalid_params when multiple checkouts match the selector.
func MatchKnownWorktree(selector string, entries []WorktreeEntry) (string, bool, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" || len(entries) == 0 {
		return "", false, nil
	}
	var existingMatches []WorktreeEntry
	var anyMatches []WorktreeEntry
	for _, entry := range entries {
		root := strings.TrimSpace(entry.Root)
		if root == "" {
			continue
		}
		if entry.Identity == selector ||
			entry.Group == selector ||
			filepath.Base(root) == selector ||
			(entry.Branch != "" && entry.Branch == selector) {
			anyMatches = append(anyMatches, entry)
			if entry.Exists {
				existingMatches = append(existingMatches, entry)
			}
		}
	}
	matches := existingMatches
	if len(matches) == 0 {
		matches = anyMatches
	}
	if len(matches) == 0 {
		return "", false, nil
	}
	if len(matches) == 1 {
		return matches[0].Root, true, nil
	}
	roots := make([]string, 0, len(matches))
	for _, m := range matches {
		roots = append(roots, m.Root)
	}
	return "", false, &CodedError{
		Code:    "invalid_params",
		Message: fmt.Sprintf("worktree %q is ambiguous (%s)", selector, strings.Join(roots, ", ")),
		Hint:    "pass the full absolute worktree path",
	}
}

// FileURIToPath parses file:// URIs (localhost, empty host, percent-encoding).
func FileURIToPath(uri string) (string, bool) {
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return "", false
	}
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" {
		return "", false
	}
	if h := u.Host; h != "" && h != "localhost" {
		return "", false
	}
	p := u.Path
	if p == "" {
		return "", false
	}
	// Windows file URIs may carry a leading slash before the drive letter.
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.Clean(p), true
}

// ResolveWorktree picks the checkout root using the fail-closed priority chain:
// explicit parameter, pinned default, exactly one MCP root, then optional defaultWorktree
// when there are zero MCP roots.
func ResolveWorktree(explicit, pinned string, roots []string, defaultWorktree string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		abs, err := filepath.Abs(filepath.Clean(explicit))
		if err != nil {
			return "", &CodedError{Code: "invalid_params", Message: "worktree path is invalid", Hint: "pass an absolute worktree path"}
		}
		return abs, nil
	}
	if strings.TrimSpace(pinned) != "" {
		abs, err := filepath.Abs(filepath.Clean(pinned))
		if err != nil {
			return "", &CodedError{Code: "invalid_params", Message: "pinned worktree path is invalid", Hint: "fix oberth mcp --worktree"}
		}
		return abs, nil
	}
	valid := make([]string, 0, len(roots))
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		abs, err := filepath.Abs(filepath.Clean(r))
		if err != nil {
			continue
		}
		valid = append(valid, abs)
	}
	if len(valid) == 1 {
		return valid[0], nil
	}
	if len(valid) == 0 && strings.TrimSpace(defaultWorktree) != "" {
		abs, err := filepath.Abs(filepath.Clean(defaultWorktree))
		if err != nil {
			return "", &CodedError{Code: "invalid_params", Message: "default worktree path is invalid", Hint: "run oberth mcp from a directory that contains oberth.yaml"}
		}
		return abs, nil
	}
	msg := "worktree is ambiguous or missing"
	hint := "pass absolute 'worktree' path, or call oberth_inspect(scope='worktrees') to list known checkouts"
	if len(valid) > 1 {
		msg = "multiple MCP roots; worktree is ambiguous"
	}
	return "", &CodedError{Code: "invalid_params", Message: msg, Hint: hint}
}

// RootsFromMCP converts client roots to local paths.
func RootsFromMCP(roots []Root) []string {
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		if p, ok := FileURIToPath(r.URI); ok {
			out = append(out, p)
		}
	}
	return out
}
