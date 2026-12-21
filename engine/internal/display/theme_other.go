//go:build !darwin && !linux

package display

func detectOSAppearance() Theme { return ThemeUnknown }
