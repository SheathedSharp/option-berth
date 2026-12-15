// Package skill embeds the bundled option-berth coding-agent skill and manages
// its installation into per-agent skill directories.
package skill

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

//go:embed all:bundle
var bundleFS embed.FS

const (
	// Name is the skill's directory name and frontmatter name.
	Name = "option-berth"
	// ManagedMarker is the file that marks a skill directory as installed by
	// this package. Uninstall never removes a directory without it.
	ManagedMarker = ".oberth-skill-managed"

	bundleRoot    = "bundle"
	markerPattern = "version=%s\ndigest=%s\n"
)

type bundleEntry struct {
	rel  string
	data []byte
}

// bundleEntries returns every embedded file sorted by its slash-separated
// path relative to the bundle root.
func bundleEntries() ([]bundleEntry, error) {
	var entries []bundleEntry
	err := fs.WalkDir(bundleFS, bundleRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, bundleRoot+"/")
		data, err := bundleFS.ReadFile(path)
		if err != nil {
			return err
		}
		entries = append(entries, bundleEntry{rel: rel, data: data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
	return entries, nil
}

// Version parses metadata.version from the embedded SKILL.md. It returns an
// empty string if the embedded asset is unreadable or malformed, which the
// package tests guard against.
func Version() string {
	data, err := bundleFS.ReadFile(bundleRoot + "/SKILL.md")
	if err != nil {
		return ""
	}
	version, err := parseVersion(data, Name)
	if err != nil {
		return ""
	}
	return version
}

// Digest is a deterministic hex SHA-256 over the sorted relative path and bytes
// of every embedded skill file.
func Digest() string {
	entries, err := bundleEntries()
	if err != nil {
		return ""
	}
	h := sha256.New()
	for _, entry := range entries {
		h.Write([]byte(entry.rel))
		h.Write([]byte{0})
		h.Write(entry.data)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ParseVersionFromFile reads metadata.version out of a SKILL.md frontmatter
// block.
//
// It parses the lines it needs rather than pulling in a YAML dependency: the
// file is a small frontmatter block and a body, and a check that reports on
// agent-facing text should not be the reason the engine grows a parser. A file
// whose frontmatter it cannot follow reports that, instead of guessing.
func ParseVersionFromFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return parseVersion(data, filepath.Base(filepath.Dir(path)))
}

func parseVersion(data []byte, name string) (string, error) {
	lines := strings.Split(string(data), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return "", fmt.Errorf("%s: no frontmatter block", name)
	}
	// The block has to close before a version inside it counts: a truncated
	// file is not a declaration, and the body below the frontmatter is prose
	// that may name versions for its own reasons.
	end := -1
	for i, line := range lines[1:] {
		if strings.TrimSpace(line) == "---" {
			end = i + 1
			break
		}
	}
	if end < 0 {
		return "", fmt.Errorf("%s: frontmatter block is not closed", name)
	}
	for _, line := range lines[1:end] {
		// Only the indented `version:` under `metadata:` counts; a top-level
		// `version:` would be a different field.
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			continue
		}
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || strings.TrimSpace(key) != "version" {
			continue
		}
		if v := strings.Trim(strings.TrimSpace(value), `"'`); v != "" {
			return v, nil
		}
	}
	return "", fmt.Errorf("%s: frontmatter declares no metadata.version", name)
}

// Install writes the embedded skill into destDir.
//
// A live symlink at destDir is preserved and reported through skippedSymlink:
// a checkout-managed copy belongs to the person. A dangling symlink is replaced
// with a managed copy. A directory already matching every embedded file, the
// managed marker, and the reference file set is left untouched. dryRun reports
// whether a change would happen without touching disk.
func Install(destDir string, dryRun bool) (changed bool, skippedSymlink bool, err error) {
	entries, err := bundleEntries()
	if err != nil {
		return false, false, err
	}
	version := Version()
	digest := Digest()

	info, statErr := os.Lstat(destDir)
	existed := statErr == nil
	if statErr != nil && !os.IsNotExist(statErr) {
		return false, false, fmt.Errorf("stat %s: %w", destDir, statErr)
	}
	if existed && info.Mode()&os.ModeSymlink != 0 {
		if _, targetErr := os.Stat(destDir); targetErr == nil {
			return false, true, nil
		}
		// The link points at nothing; replace it with a managed install.
		if dryRun {
			return true, false, nil
		}
		if err := os.Remove(destDir); err != nil {
			return false, false, fmt.Errorf("remove dangling skill symlink %s: %w", destDir, err)
		}
		existed = false
	} else if existed && !info.IsDir() {
		return false, false, fmt.Errorf("%s exists and is not a directory", destDir)
	}

	if existed && upToDate(destDir, entries, version, digest) {
		return false, false, nil
	}
	if dryRun {
		return true, false, nil
	}
	if err := writeBundle(destDir, entries); err != nil {
		return false, false, err
	}
	if err := removeStaleReferences(destDir, entries); err != nil {
		return false, false, err
	}
	marker := []byte(fmt.Sprintf(markerPattern, version, digest))
	if err := writeFileAtomic(filepath.Join(destDir, ManagedMarker), marker, 0o644); err != nil {
		return false, false, err
	}
	return true, false, nil
}

// Uninstall removes a managed skill directory. It never follows a symlink and
// never deletes a directory that lacks the managed marker, so a checkout or
// user-managed copy stays intact.
func Uninstall(destDir string, dryRun bool) (changed bool, err error) {
	info, statErr := os.Lstat(destDir)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return false, nil
		}
		return false, fmt.Errorf("stat %s: %w", destDir, statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, nil
	}
	if _, markerErr := os.Lstat(filepath.Join(destDir, ManagedMarker)); markerErr != nil {
		if os.IsNotExist(markerErr) {
			return false, nil
		}
		return false, fmt.Errorf("stat %s: %w", filepath.Join(destDir, ManagedMarker), markerErr)
	}
	if dryRun {
		return true, nil
	}
	if err := os.RemoveAll(destDir); err != nil {
		return false, err
	}
	return true, nil
}

// Installed reports whether destDir holds a readable SKILL.md, including
// through a live symlink.
func Installed(destDir string) bool {
	if strings.TrimSpace(destDir) == "" {
		return false
	}
	_, err := os.ReadFile(filepath.Join(destDir, "SKILL.md"))
	return err == nil
}

func expectedMarker(version, digest string) string {
	return fmt.Sprintf(markerPattern, version, digest)
}

func upToDate(destDir string, entries []bundleEntry, version, digest string) bool {
	marker, err := os.ReadFile(filepath.Join(destDir, ManagedMarker))
	if err != nil || string(marker) != expectedMarker(version, digest) {
		return false
	}
	for _, entry := range entries {
		got, err := os.ReadFile(filepath.Join(destDir, filepath.FromSlash(entry.rel)))
		if err != nil || !bytes.Equal(got, entry.data) {
			return false
		}
	}
	return referencesClean(destDir, entries)
}

// referencesClean reports whether destDir/references holds no file outside the
// embedded reference set.
func referencesClean(destDir string, entries []bundleEntry) bool {
	expected := map[string]bool{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.rel, "references/") {
			expected[entry.rel] = true
		}
	}
	root := filepath.Join(destDir, "references")
	clean := true
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root && os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(destDir, path)
		if relErr != nil {
			return relErr
		}
		if !expected[filepath.ToSlash(rel)] {
			clean = false
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return false
	}
	return clean
}

func writeBundle(destDir string, entries []bundleEntry) error {
	for _, entry := range entries {
		path := filepath.Join(destDir, filepath.FromSlash(entry.rel))
		if err := writeFileAtomic(path, entry.data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func removeStaleReferences(destDir string, entries []bundleEntry) error {
	expected := map[string]bool{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.rel, "references/") {
			expected[entry.rel] = true
		}
	}
	root := filepath.Join(destDir, "references")
	if _, err := os.Lstat(root); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		rel, relErr := filepath.Rel(destDir, path)
		if relErr != nil {
			return relErr
		}
		if expected[filepath.ToSlash(rel)] {
			return nil
		}
		if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
			return removeErr
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Deepest first, so a stale directory tree empties bottom-up.
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, dir := range dirs {
		rel, relErr := filepath.Rel(destDir, dir)
		if relErr != nil {
			return relErr
		}
		prefix := filepath.ToSlash(rel) + "/"
		needed := false
		for exp := range expected {
			if strings.HasPrefix(exp, prefix) {
				needed = true
				break
			}
		}
		if needed {
			continue
		}
		if removeErr := os.Remove(dir); removeErr != nil && !os.IsNotExist(removeErr) {
			return removeErr
		}
	}
	return nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create dirs: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".oberth-skill-*")
	if err != nil {
		return fmt.Errorf("temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}
