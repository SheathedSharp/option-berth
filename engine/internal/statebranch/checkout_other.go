//go:build !darwin && !windows && !linux

package statebranch

import "fmt"

func directoryIdentity(path string) (string, error) {
	return "", fmt.Errorf("cannot verify checkout directory identity on this platform: %s", path)
}
