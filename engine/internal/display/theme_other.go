//go:build !darwin && !linux

package display

import "os"

func stdoutIsTerminal() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func stdinIsTerminal() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func probeTerminalBackground() Theme { return ThemeUnknown }
func detectOSAppearance() Theme      { return ThemeUnknown }
