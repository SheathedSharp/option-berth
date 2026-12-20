//go:build darwin

package statebranch

import (
	"fmt"
	"os/exec"
)

// tryPlatformCoWClone invokes macOS `cp -cR` which calls clonefile(2) on APFS
// volumes for instant zero-block copy-on-write directory trees. On non-APFS
// filesystems (e.g., HFS+ or cross-volume), `cp -c` fails and CloneTree falls
// back cleanly to regular copy while reporting StrategyRegularCopy honestly.
func tryPlatformCoWClone(src, dst string) (StorageStrategy, error) {
	cmd := exec.Command("/bin/cp", "-cR", src, dst)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("apfs cp -cR failed: %w (%s)", err, string(out))
	}
	return StrategyAPFSClonefile, nil
}
