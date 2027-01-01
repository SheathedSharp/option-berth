package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

// CheckoutIdentity is local to this machine. Linked checkouts share a Git
// common directory but have independent roots and Git admin directories.
type CheckoutIdentity struct {
	Repository string
	Checkout   string
}

// IdentifyCheckout resolves a fresh identity for a local declaration binding.
// A branch name, a .git pointer or the path alone cannot establish ownership.
func IdentifyCheckout(ctx context.Context, dir string) (CheckoutIdentity, error) {
	for _, name := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE"} {
		if _, ok := os.LookupEnv(name); ok {
			return CheckoutIdentity{}, fmt.Errorf("unset %s before identifying a checkout", name)
		}
	}
	root := Root(dir)
	if root == "" {
		return CheckoutIdentity{}, ErrNotARepository
	}
	rootID, err := groups.DirectoryIdentity(root)
	if err != nil {
		return CheckoutIdentity{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Start Git in the requested directory. Root can climb past a missing
	// path and find a parent checkout that the caller never observed.
	out, err := gitOut(ctx, dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir", "--absolute-git-dir")
	if err != nil {
		return CheckoutIdentity{}, err
	}
	paths := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(paths) != 3 || groups.Canonical(paths[0]) != root || !filepath.IsAbs(paths[1]) || !filepath.IsAbs(paths[2]) {
		return CheckoutIdentity{}, fmt.Errorf("cannot verify Git directories for %s", root)
	}
	repoID, err := groups.DirectoryIdentity(paths[1])
	if err != nil {
		return CheckoutIdentity{}, err
	}
	adminID, err := groups.DirectoryIdentity(paths[2])
	if err != nil {
		return CheckoutIdentity{}, err
	}
	worktrees, err := ListWorktrees(ctx, root)
	if err != nil {
		return CheckoutIdentity{}, err
	}
	for _, wt := range worktrees {
		if !wt.Current {
			continue
		}
		current, err := groups.DirectoryIdentity(root)
		if err != nil {
			return CheckoutIdentity{}, err
		}
		if current != rootID {
			return CheckoutIdentity{}, fmt.Errorf("checkout changed while identifying %s; inspect it again", root)
		}
		return CheckoutIdentity{Repository: repoID, Checkout: rootID + "/" + adminID}, nil
	}
	return CheckoutIdentity{}, fmt.Errorf("Git does not list %s as a registered worktree", root)
}
