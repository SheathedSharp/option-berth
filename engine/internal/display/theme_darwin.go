//go:build darwin

package display

import (
	"context"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	ioctlReadTermios  = unix.TIOCGETA
	ioctlWriteTermios = unix.TIOCSETA
)

// detectOSAppearance reads macOS's system dark/light preference as a fallback
// hint for the brand accent when the terminal itself did not report a
// background color via COLORFGBG or OSC 11.
func detectOSAppearance() Theme {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "defaults", "read", "-g", "AppleInterfaceStyle").Output()
	if err != nil {
		// In macOS Light Mode the key is absent and `defaults read` exits 1.
		// If the command timed out or wasn't found, stay unknown.
		if ctx.Err() != nil {
			return ThemeUnknown
		}
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return ThemeLight
		}
		return ThemeUnknown
	}
	if strings.EqualFold(strings.TrimSpace(string(out)), "Dark") {
		return ThemeDark
	}
	return ThemeLight
}
