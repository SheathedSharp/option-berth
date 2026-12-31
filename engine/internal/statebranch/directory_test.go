package statebranch

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDirectoryIdentityDistinguishesReplacement(t *testing.T) {
	root := filepath.Join(t.TempDir(), "checkout")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	first, err := directoryIdentity(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "edit"), []byte("edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if after, err := directoryIdentity(root); err != nil || first != after || first == "" {
		t.Fatalf("ordinary edit: %q -> %q: %v", first, after, err)
	}
	if err := os.Rename(root, root+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if after, err := directoryIdentity(root); err != nil || first == after {
		t.Fatalf("recreated checkout: %q -> %q: %v", first, after, err)
	}
}
