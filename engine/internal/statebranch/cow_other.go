//go:build !darwin && !linux

package statebranch

import "errors"

func tryPlatformCoWClone(src, dst string) (StorageStrategy, error) {
	return "", errors.New("filesystem CoW clone not supported on this platform")
}
