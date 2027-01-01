//go:build !darwin && !windows && !linux

package groups

import "fmt"

func DirectoryIdentity(path string) (string, error) {
	return "", fmt.Errorf("cannot verify checkout directory identity on this platform: %s", path)
}
