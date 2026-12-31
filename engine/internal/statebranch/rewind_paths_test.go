package statebranch

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRewindRestoresEachRenameBoundary(t *testing.T) {
	for _, step := range []string{"prepared", "moved", "installed", "uninstalled"} {
		t.Run(step, func(t *testing.T) {
			root := t.TempDir()
			p := rewindPath{filepath.Join(root, "live"), filepath.Join(root, "next"), filepath.Join(root, "old")}
			for path, contents := range map[string]string{p.live: "original", p.next: "snapshot"} {
				if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if step == "moved" {
				if err := os.Rename(p.live, p.old); err != nil {
					t.Fatal(err)
				}
			}
			if step == "installed" || step == "uninstalled" {
				if err := p.install(); err != nil {
					t.Fatal(err)
				}
				if step == "uninstalled" {
					if err := os.Rename(p.live, p.next); err != nil {
						t.Fatal(err)
					}
				}
			}
			for i := 0; i < 2; i++ {
				if err := p.restore(); err != nil {
					t.Fatal(err)
				}
				if b, err := os.ReadFile(p.live); err != nil || string(b) != "original" {
					t.Fatalf("live=%q err=%v", b, err)
				}
			}
		})
	}
}
