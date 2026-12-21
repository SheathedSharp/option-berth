//go:build darwin

package versioncheck

import (
	"context"
	"fmt"
	"os/exec"
	"time"
)

const notifyTimeout = 3 * time.Second

// NotifyOS displays a single native macOS notification when the background
// Runtime Service discovers a newer release. Arguments are passed via argv so
// version strings never interpolate into AppleScript source.
func NotifyOS(ctx context.Context, current, latest string) error {
	nctx, cancel := context.WithTimeout(ctx, notifyTimeout)
	defer cancel()
	const script = `on run argv
display notification (item 1 of argv) with title (item 2 of argv) subtitle (item 3 of argv)
end run`
	body := "Run `oberth version --check` or reinstall to upgrade."
	title := "option-berth"
	subtitle := fmt.Sprintf("Update available: %s -> %s", current, latest)
	return exec.CommandContext(nctx, "osascript", "-e", script, "--", body, title, subtitle).Run()
}
