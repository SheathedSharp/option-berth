//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func resolveExecutable(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Clean(resolved)
}

func readProcExe(pid int) (string, bool) {
	link, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return "", false
	}
	if i := strings.Index(link, " (deleted)"); i >= 0 {
		link = link[:i]
	}
	return resolveExecutable(link), true
}

func isSpawnedByOberth(realOberth string) bool {
	target := resolveExecutable(realOberth)
	if target == "" {
		return false
	}
	pid := os.Getppid()
	for step := 0; step < 4; step++ {
		if pid <= 1 {
			break
		}
		if exe, ok := readProcExe(pid); ok && exe == target {
			return true
		}
		statBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			break
		}
		ppid, ok := parseProcStatPPid(string(statBytes))
		if !ok || ppid <= 1 || ppid == pid {
			break
		}
		pid = ppid
	}
	return false
}
