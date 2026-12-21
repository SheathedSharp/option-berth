//go:build linux

package statebranch

import (
	"fmt"
	"os/exec"
)

// tryPlatformCoWClone requests strict reflink CoW via `cp -a --reflink=always`
// (Btrfs / XFS / bcachefs). Using `always` instead of `auto` guarantees we
// never misreport a regular copy as a reflink clone.
func tryPlatformCoWClone(src, dst string) (StorageStrategy, error) {
	cmd := exec.Command("cp", "-a", "--reflink=always", src, dst)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("linux reflink cp failed: %w (%s)", err, string(out))
	}
	return StrategyLinuxReflink, nil
}
