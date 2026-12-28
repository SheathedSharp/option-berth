package skill

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// canonicalSkillDir is the in-repo skill source the embedded bundle mirrors.
func canonicalSkillDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "skills", "option-berth")
	if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
		t.Fatalf("canonical skill dir %s: %v", dir, err)
	}
	return dir
}

func canonicalBundleFiles(t *testing.T) map[string][]byte {
	t.Helper()
	root := canonicalSkillDir(t)
	out := map[string][]byte{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if rel == "tests" || rel == ".claude-plugin" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "tests/") || strings.HasPrefix(rel, ".claude-plugin/") {
			return nil
		}
		if strings.HasPrefix(filepath.Base(rel), "README") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = data
		return nil
	})
	if err != nil {
		t.Fatalf("walk canonical skill: %v", err)
	}
	return out
}

func TestEmbeddedSkillMatchesCanonical(t *testing.T) {
	entries, err := bundleEntries()
	if err != nil {
		t.Fatalf("bundleEntries: %v", err)
	}
	bundle := map[string][]byte{}
	for _, entry := range entries {
		bundle[entry.rel] = entry.data
	}
	canonical := canonicalBundleFiles(t)
	for rel := range canonical {
		if _, ok := bundle[rel]; !ok {
			t.Errorf("bundle is missing canonical file %s", rel)
		}
	}
	for rel := range bundle {
		if _, ok := canonical[rel]; !ok {
			t.Errorf("bundle has file %s that the canonical skill does not", rel)
		}
	}
	for rel, want := range canonical {
		got, ok := bundle[rel]
		if !ok {
			continue
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: embedded copy is not byte-identical to skills/option-berth/%s", rel, rel)
		}
	}
	if len(canonical) != 3 {
		t.Errorf("canonical distributable file count = %d, want 3 (SKILL.md, agents/openai.yaml, references/berth-v5.md)", len(canonical))
	}
	if len(canonical["SKILL.md"]) > 1500 {
		t.Errorf("SKILL.md size = %d bytes, want <= 1500", len(canonical["SKILL.md"]))
	}
	if len(canonical["references/berth-v5.md"]) > 3000 {
		t.Errorf("references/berth-v5.md size = %d bytes, want <= 3000", len(canonical["references/berth-v5.md"]))
	}
}

func TestVersionMatchesCanonicalFrontmatter(t *testing.T) {
	version := Version()
	if version == "" {
		t.Fatal("Version() is empty")
	}
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(version) {
		t.Errorf("Version() = %q, want a semantic version", version)
	}
	want, err := ParseVersionFromFile(filepath.Join(canonicalSkillDir(t), "SKILL.md"))
	if err != nil {
		t.Fatalf("ParseVersionFromFile: %v", err)
	}
	if version != want {
		t.Errorf("Version() = %q, canonical SKILL.md declares %q", version, want)
	}
}

func TestDigestIsDeterministicHex(t *testing.T) {
	first := Digest()
	if len(first) != 64 {
		t.Fatalf("Digest() length = %d, want 64 hex chars", len(first))
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(first) {
		t.Errorf("Digest() = %q, want lowercase hex", first)
	}
	if again := Digest(); again != first {
		t.Errorf("Digest() changed between calls: %q vs %q", first, again)
	}
}

func TestParseVersionFromFileReadsOnlyNestedField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	content := "---\nname: option-berth\nversion: \"9.9.9\"\nmetadata:\n  version: \"0.7.1\"\n---\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ParseVersionFromFile(path)
	if err != nil {
		t.Fatalf("ParseVersionFromFile: %v", err)
	}
	if got != "0.7.1" {
		t.Errorf("version = %q, want nested 0.7.1", got)
	}
}

func TestParseVersionFromFileErrorsRatherThanGuessing(t *testing.T) {
	for name, content := range map[string]string{
		"no frontmatter":       "# option-berth\n",
		"unterminated":         "---\nname: option-berth\nmetadata:\n  version: \"0.7.1\"\n",
		"no metadata version":  "---\nname: option-berth\n---\n",
		"empty metadata value": "---\nmetadata:\n  version: \"\"\n---\n",
		"version is top-level": "---\nversion: \"0.7.1\"\n---\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "SKILL.md")
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := ParseVersionFromFile(path); err == nil {
				t.Fatal("want an error rather than a version")
			}
		})
	}
	if _, err := ParseVersionFromFile(filepath.Join(t.TempDir(), "SKILL.md")); err == nil {
		t.Fatal("want an error for a missing file")
	}
}

func assertInstalledBundle(t *testing.T, destDir string) {
	t.Helper()
	entries, err := bundleEntries()
	if err != nil {
		t.Fatalf("bundleEntries: %v", err)
	}
	for _, entry := range entries {
		got, err := os.ReadFile(filepath.Join(destDir, filepath.FromSlash(entry.rel)))
		if err != nil {
			t.Fatalf("installed file %s: %v", entry.rel, err)
		}
		if !bytes.Equal(got, entry.data) {
			t.Errorf("installed %s differs from embedded bytes", entry.rel)
		}
	}
	marker, err := os.ReadFile(filepath.Join(destDir, ManagedMarker))
	if err != nil {
		t.Fatalf("managed marker: %v", err)
	}
	want := "version=" + Version() + "\ndigest=" + Digest() + "\n"
	if string(marker) != want {
		t.Errorf("marker = %q, want %q", marker, want)
	}
}

func TestInstallFreshAndIdempotent(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "skills", Name)
	changed, skipped, err := Install(dest, false)
	if err != nil || !changed || skipped {
		t.Fatalf("first install = (%v, %v, %v), want (true, false, nil)", changed, skipped, err)
	}
	assertInstalledBundle(t, dest)

	changed, skipped, err = Install(dest, false)
	if err != nil || changed || skipped {
		t.Fatalf("second install = (%v, %v, %v), want (false, false, nil)", changed, skipped, err)
	}
	changed, skipped, err = Install(dest, true)
	if err != nil || changed || skipped {
		t.Fatalf("dry-run after install = (%v, %v, %v), want (false, false, nil)", changed, skipped, err)
	}
}

func TestInstallDryRunReportsChangeWithoutWriting(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "skills", Name)
	changed, skipped, err := Install(dest, true)
	if err != nil || !changed || skipped {
		t.Fatalf("dry-run = (%v, %v, %v), want (true, false, nil)", changed, skipped, err)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("dry-run created %s (err=%v)", dest, err)
	}
}

func TestInstallUpgradeReplacesContentAndCleansStaleReferences(t *testing.T) {
	dest := filepath.Join(t.TempDir(), Name)
	if _, _, err := Install(dest, false); err != nil {
		t.Fatalf("seed install: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dest, "SKILL.md"), []byte("stale copy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dest, "references", "stale.md")
	if err := os.WriteFile(stale, []byte("stale reference\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	staleDir := filepath.Join(dest, "references", "old")
	if err := os.MkdirAll(staleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "gone.md"), []byte("gone\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, skipped, err := Install(dest, false)
	if err != nil || !changed || skipped {
		t.Fatalf("upgrade install = (%v, %v, %v), want (true, false, nil)", changed, skipped, err)
	}
	assertInstalledBundle(t, dest)
	for _, gone := range []string{stale, staleDir} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("stale path %s remains (err=%v)", gone, err)
		}
	}
}

func TestInstallRepairsMissingMarkerAndStaleReference(t *testing.T) {
	t.Run("missing marker", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), Name)
		if _, _, err := Install(dest, false); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dest, ManagedMarker)); err != nil {
			t.Fatal(err)
		}
		changed, skipped, err := Install(dest, false)
		if err != nil || !changed || skipped {
			t.Fatalf("install without marker = (%v, %v, %v), want (true, false, nil)", changed, skipped, err)
		}
		assertInstalledBundle(t, dest)
	})
	t.Run("stale reference with matching marker", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), Name)
		if _, _, err := Install(dest, false); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dest, "references", "stale.md"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		changed, skipped, err := Install(dest, false)
		if err != nil || !changed || skipped {
			t.Fatalf("install with stale reference = (%v, %v, %v), want (true, false, nil)", changed, skipped, err)
		}
		if _, err := os.Stat(filepath.Join(dest, "references", "stale.md")); !os.IsNotExist(err) {
			t.Errorf("stale reference remains (err=%v)", err)
		}
	})
}

func TestInstallPreservesLiveSymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "checkout")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	original := "---\nname: option-berth\nmetadata:\n  version: \"9.9.9\"\n---\n"
	if err := os.WriteFile(filepath.Join(target, "SKILL.md"), []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, "skills", Name)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dest); err != nil {
		t.Fatal(err)
	}
	for _, dryRun := range []bool{true, false} {
		changed, skipped, err := Install(dest, dryRun)
		if err != nil || changed || !skipped {
			t.Fatalf("install over live symlink (dry=%v) = (%v, %v, %v), want (false, true, nil)", dryRun, changed, skipped, err)
		}
	}
	info, err := os.Lstat(dest)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("dest is no longer a symlink: info=%v err=%v", info, err)
	}
	got, err := os.ReadFile(filepath.Join(target, "SKILL.md"))
	if err != nil || string(got) != original {
		t.Fatalf("symlink target was modified: %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(target, ManagedMarker)); !os.IsNotExist(err) {
		t.Errorf("symlink target received a managed marker (err=%v)", err)
	}
}

func TestInstallReplacesDanglingSymlink(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, "skills", Name)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "moved-away"), dest); err != nil {
		t.Fatal(err)
	}
	changed, skipped, err := Install(dest, true)
	if err != nil || !changed || skipped {
		t.Fatalf("dry-run over dangling symlink = (%v, %v, %v), want (true, false, nil)", changed, skipped, err)
	}
	if info, err := os.Lstat(dest); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("dry-run changed the dangling symlink: info=%v err=%v", info, err)
	}
	changed, skipped, err = Install(dest, false)
	if err != nil || !changed || skipped {
		t.Fatalf("install over dangling symlink = (%v, %v, %v), want (true, false, nil)", changed, skipped, err)
	}
	info, err := os.Lstat(dest)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("dangling symlink was not replaced with a directory: info=%v err=%v", info, err)
	}
	assertInstalledBundle(t, dest)
}

func TestInstallRejectsNonDirectory(t *testing.T) {
	dest := filepath.Join(t.TempDir(), Name)
	if err := os.WriteFile(dest, []byte("not a directory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Install(dest, false); err == nil {
		t.Fatal("want an error when destDir is a regular file")
	}
}

func TestUninstallRemovesOnlyManagedDirectories(t *testing.T) {
	t.Run("managed install", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), Name)
		if _, _, err := Install(dest, false); err != nil {
			t.Fatal(err)
		}
		changed, err := Uninstall(dest, true)
		if err != nil || !changed {
			t.Fatalf("dry-run uninstall = (%v, %v), want (true, nil)", changed, err)
		}
		if _, err := os.Stat(dest); err != nil {
			t.Fatalf("dry-run uninstall removed the directory: %v", err)
		}
		changed, err = Uninstall(dest, false)
		if err != nil || !changed {
			t.Fatalf("uninstall = (%v, %v), want (true, nil)", changed, err)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Fatalf("managed skill remains after uninstall (err=%v)", err)
		}
		changed, err = Uninstall(dest, false)
		if err != nil || changed {
			t.Fatalf("second uninstall = (%v, %v), want (false, nil)", changed, err)
		}
	})
	t.Run("unmanaged directory", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), Name)
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dest, "SKILL.md"), []byte("user copy\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		changed, err := Uninstall(dest, false)
		if err != nil || changed {
			t.Fatalf("unmanaged uninstall = (%v, %v), want (false, nil)", changed, err)
		}
		if _, err := os.Stat(filepath.Join(dest, "SKILL.md")); err != nil {
			t.Fatalf("unmanaged directory was touched: %v", err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "checkout")
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(target, "SKILL.md"), []byte("checkout\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(root, "skills", Name)
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, dest); err != nil {
			t.Fatal(err)
		}
		changed, err := Uninstall(dest, false)
		if err != nil || changed {
			t.Fatalf("symlink uninstall = (%v, %v), want (false, nil)", changed, err)
		}
		if info, err := os.Lstat(dest); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink was removed or replaced: info=%v err=%v", info, err)
		}
		if _, err := os.Stat(filepath.Join(target, "SKILL.md")); err != nil {
			t.Fatalf("symlink target was touched: %v", err)
		}
	})
}

func TestInstalled(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "live")
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, "SKILL.md"), []byte("# skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !Installed(live) {
		t.Error("Installed(live dir) = false, want true")
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(live, link); err != nil {
		t.Fatal(err)
	}
	if !Installed(link) {
		t.Error("Installed(live symlink) = false, want true")
	}
	dangling := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "gone"), dangling); err != nil {
		t.Fatal(err)
	}
	if Installed(dangling) {
		t.Error("Installed(dangling symlink) = true, want false")
	}
	if Installed(filepath.Join(root, "missing")) {
		t.Error("Installed(missing) = true, want false")
	}
	if Installed("") {
		t.Error("Installed(\"\") = true, want false")
	}
}
