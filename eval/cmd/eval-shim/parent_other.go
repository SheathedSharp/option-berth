//go:build !linux

package main

func isSpawnedByOberth(realOberth string) bool {
	return false
}
