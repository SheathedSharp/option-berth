//go:build linux

package versioncheck

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"
)

const notifyTimeout = 3 * time.Second

// NotifyOS sends a desktop notification via notify-send when a graphical
// session and notify-send binary are available; headless hosts silently no-op.
func NotifyOS(ctx context.Context, current, latest string) error {
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return nil
	}
	bin, err := exec.LookPath("notify-send")
	if err != nil {
		return nil
	}
	nctx, cancel := context.WithTimeout(ctx, notifyTimeout)
	defer cancel()
	title := fmt.Sprintf("option-berth update available (%s -> %s)", current, latest)
	body := "Run `oberth version --check` or reinstall to upgrade."
	return exec.CommandContext(nctx, bin, title, body).Run()
}
