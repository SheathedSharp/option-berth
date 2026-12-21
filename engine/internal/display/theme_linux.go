//go:build linux

package display

import (
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	ioctlReadTermios  = unix.TCGETS
	ioctlWriteTermios = unix.TCSETS
)

// detectOSAppearance checks lightweight desktop theme environment hints without
// spawning external tools.
func detectOSAppearance() Theme {
	gtk := strings.ToLower(strings.TrimSpace(os.Getenv("GTK_THEME")))
	if gtk != "" {
		if strings.Contains(gtk, "dark") {
			return ThemeDark
		}
		if strings.Contains(gtk, "light") {
			return ThemeLight
		}
	}
	return ThemeUnknown
}
