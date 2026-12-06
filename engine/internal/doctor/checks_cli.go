package doctor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
)

const maxWrapperInspect = 64 * 1024

// checkCLIOnPath answers "is the oberth I just ran the one PATH would find?".
// A second install earlier on PATH is the most confusing state a user can be
// in: every hint the CLI prints would name a binary they are not running.
func checkCLIOnPath(_ context.Context, env *Env) rpc.DoctorCheck {
	running, err := env.Executable()
	if err != nil {
		return warn("could not resolve the running binary", err.Error(), "")
	}
	found, err := env.LookPath(executableName(env.GOOS))
	if err != nil {
		return fail("oberth is not on PATH",
			fmt.Sprintf("running %s, but PATH has no oberth: %v", running, err),
			fmt.Sprintf("put %s on PATH — add `export PATH=\"%s:$PATH\"` to your shell's startup file, or run `mage install` in a checkout (it writes that line)",
				filepath.Dir(running), filepath.Dir(running)))
	}
	runningCanon := canonicalPath(running)
	foundCanon := canonicalPath(found)
	if sameExecutablePath(env.GOOS, runningCanon, foundCanon) {
		return ok("oberth resolves from PATH", foundCanon)
	}
	if invokedViaPathWrapper(env.GOOS, env.Argv0, found, foundCanon) {
		return ok("oberth resolves from PATH", found)
	}
	if isWrapperForExecutable(env.GOOS, found, running, runningCanon) {
		return ok("oberth resolves from PATH", found)
	}
	return warn("another oberth is first on PATH",
		fmt.Sprintf("PATH resolves oberth to %s; you are running %s", foundCanon, runningCanon),
		fmt.Sprintf("remove %s, or put %s earlier on PATH", foundCanon, filepath.Dir(runningCanon)))
}

// invokedViaPathWrapper reports whether the CLI was started through an
// absolute-path compiled PATH wrapper that matches what PATH resolves.
func invokedViaPathWrapper(goos, argv0, found, foundCanon string) bool {
	if argv0 == "" || !filepath.IsAbs(argv0) {
		return false
	}
	if !sameExecutablePath(goos, canonicalPath(argv0), foundCanon) {
		return false
	}
	info, err := os.Stat(found)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if goos != "windows" && info.Mode()&0o111 == 0 {
		return false
	}
	return true
}

// isWrapperForExecutable reports whether wrapperPath is a #! script that
// delegates to one of the running candidate binaries (not merely mentions one
// in a comment, and not a path-prefix collision such as …/oberth vs …/oberth2).
func isWrapperForExecutable(goos, wrapperPath string, runningCandidates ...string) bool {
	info, err := os.Stat(wrapperPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if info.Size() > maxWrapperInspect {
		return false
	}
	data, err := os.ReadFile(wrapperPath)
	if err != nil || len(data) < 2 || data[0] != '#' || data[1] != '!' {
		return false
	}
	text := string(data)
	firstNL := strings.IndexByte(text, '\n')
	if firstNL < 0 {
		return false
	}
	rest := text[firstNL+1:]
	for _, line := range strings.Split(rest, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if lineReferencesExecutable(goos, line, runningCandidates...) {
			return true
		}
	}
	return false
}

func lineReferencesExecutable(goos, line string, candidates ...string) bool {
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		// Scan each byte offset; paths are ASCII on supported platforms.
		for i := 0; i+len(candidate) <= len(line); i++ {
			segment := line[i : i+len(candidate)]
			if !sameExecutablePath(goos, segment, candidate) {
				continue
			}
			if !pathRefBoundaryBefore(line, i) || !pathRefBoundaryAfter(line, i+len(candidate)) {
				continue
			}
			return true
		}
	}
	return false
}

func pathRefBoundaryBefore(line string, start int) bool {
	if start == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(line[:start])
	return !isPathChar(r)
}

func pathRefBoundaryAfter(line string, end int) bool {
	if end >= len(line) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(line[end:])
	return !isPathChar(r)
}

func isPathChar(r rune) bool {
	return r == '/' || r == '\\' || unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.'
}

// executableName is what PATH must contain on this platform.
func executableName(goos string) string {
	if goos == "windows" {
		return "oberth.exe"
	}
	return "oberth"
}

// canonicalPath follows symlinks when it can. A path that cannot be resolved is
// still worth printing, so it comes back unchanged.
func canonicalPath(path string) string {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path
	}
	return target
}

// sameExecutablePath compares resolved paths with the platform's case rules.
func sameExecutablePath(goos, left, right string) bool {
	switch goos {
	case "windows", "darwin":
		return strings.EqualFold(left, right)
	}
	return left == right
}
