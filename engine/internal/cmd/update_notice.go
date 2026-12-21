package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/buildinfo"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/versioncheck"
	"github.com/spf13/cobra"
)

// noticeProbe is the release check a command starts before it does its work
// and reads when it has finished. Running it alongside the command means a
// short command pays at most the leftover of the footer grace, and a command
// that takes longer than the grace pays nothing.
type noticeProbe struct {
	result chan versioncheck.State
	start  time.Time
}

var updateProbe *noticeProbe

// startUpdateProbe launches the terminal footer's release check for a command
// that will write human output to a terminal. It reuses the cached answer, so
// the network is touched only when the cache is stale, and it never runs for
// JSON, --help, the welcome screen or an explicit `version --check` — each of
// those either has its own answer or must stay a clean machine document.
func startUpdateProbe(cmd *cobra.Command) {
	if updateProbe != nil || !noticeEligible(cmd) {
		return
	}
	if loadedConfig != nil {
		if !loadedConfig.UpdateCheck.ResolvedEnabled() {
			return
		}
		notify := loadedConfig.UpdateCheck.ResolvedNotify()
		if notify == "off" || notify == "os" {
			return
		}
	}
	current := buildinfo.VersionValue()
	if !versioncheck.IsRelease(current) || !versioncheck.EnabledFile(os.Stderr) {
		return
	}
	cacheTTL := versioncheck.SuccessTTL
	if loadedConfig != nil {
		if interval := loadedConfig.UpdateCheck.ResolvedInterval(); interval > cacheTTL {
			cacheTTL = interval
		}
	}
	probe := &noticeProbe{result: make(chan versioncheck.State, 1), start: time.Now()}
	updateProbe = probe
	// Fast path (0ms): reuse the answer Runtime Service already refreshed in
	// the background without spawning a goroutine or touching the network.
	if cached, ok := versioncheck.ReadCached(current, cacheTTL); ok {
		probe.result <- cached
		return
	}
	go func() {
		// Fallback when Runtime Service has not populated a fresh cache yet.
		state, _ := versioncheck.Lookup(context.Background(), current, false, versioncheck.WelcomeTimeout)
		probe.result <- state
	}()
}

// noticeEligible says whether this invocation may end with an update footer.
// The welcome screen prints the fuller upgrade block itself, and an explicit
// `version --check` has already answered the question.
func noticeEligible(cmd *cobra.Command) bool {
	if versionFlag || jsonMode || cmd.Name() == "mcp" {
		return false
	}
	for c := cmd; c != nil; c = c.Parent() {
		if c.Hidden || c.Name() == "hook" {
			return false
		}
	}
	if cmd == rootCmd || (cmd == versionCmd && versionCheckFlag) {
		return false
	}
	if help, err := cmd.Flags().GetBool("help"); err == nil && help {
		return false
	}
	return true
}

// printUpdateNotice reads the probe the command started, within the footer
// grace, and prints the footer when a newer release is known. A slow or
// unreachable feed stays silent: the command's own result has already been
// written, and a notice is never worth holding the terminal for.
func printUpdateNotice() {
	probe := updateProbe
	updateProbe = nil
	if probe == nil {
		return
	}
	state, ok := awaitUpdateNotice(probe)
	if !ok {
		return
	}
	notice := updateNotice(state)
	if notice == "" {
		return
	}
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, notice)
	versioncheck.MarkNotified(state.Current, state.Latest)
}

// awaitUpdateNotice reads the probe's result, waiting only for what is left of
// the footer grace. An answer that is not ready by then is dropped, not
// cancelled: the probe has its own deadline, and the answer is still worth
// having for the next command.
func awaitUpdateNotice(probe *noticeProbe) (versioncheck.State, bool) {
	select {
	case state := <-probe.result:
		return state, true
	default:
		remaining := versioncheck.FooterGrace - time.Since(probe.start)
		if remaining <= 0 {
			return versioncheck.State{}, false
		}
		select {
		case state := <-probe.result:
			return state, true
		case <-time.After(remaining):
			return versioncheck.State{}, false
		}
	}
}

// updateNotice is the two lines a terminal command ends with when this build
// is behind: what is newer, and the exact commands that make the running
// installation newer. It stays quiet for an unknown answer — "not checked"
// never becomes "update available", and a failed check is not the footer's news
// to break: the welcome screen is where the version was asked for, and that is
// where the failure is named — and for a release already announced.
func updateNotice(state versioncheck.State) string {
	if !state.UpdateAvailable() || state.Notified == state.Latest {
		return ""
	}
	return fmt.Sprintf("%s %s → %s\n%s %s, then %s",
		display.Yellow("A new release of oberth is available:"),
		display.Dim(state.Current), display.Bold(state.Latest),
		display.Dim("To upgrade, run:"), display.Bold(currentUpgradeCommand()),
		display.Bold("oberth runtime service restart"))
}

// isHomebrewBinary reports whether exePath looks like a Homebrew installation,
// so upgrade instructions recommend `brew upgrade` instead of overwriting a
// Homebrew-managed binary with install.sh.
func isHomebrewBinary(exePath string) bool {
	if strings.TrimSpace(exePath) == "" {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(exePath))
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		resolvedSlash := filepath.ToSlash(filepath.Clean(resolved))
		if strings.Contains(resolvedSlash, "/Cellar/option-berth/") ||
			strings.Contains(resolvedSlash, "/homebrew/") {
			return true
		}
	}
	return strings.Contains(clean, "/Cellar/option-berth/") ||
		strings.Contains(clean, "/opt/homebrew/") ||
		strings.Contains(clean, "/home/linuxbrew/")
}

func upgradeCommandForBinary(goos, exePath string) string {
	if goos != "windows" && isHomebrewBinary(exePath) {
		return "brew upgrade option-berth"
	}
	return upgradeCommand(goos)
}

func currentUpgradeCommand() string {
	exe, _ := os.Executable()
	return upgradeCommandForBinary(runtime.GOOS, exe)
}
