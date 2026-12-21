//go:build !darwin && !linux

package versioncheck

import "context"

// NotifyOS is a no-op on platforms without a lightweight non-blocking notifier.
// Updates are still cached by the Runtime Service and shown instantaneously in
// bare `oberth` and CLI footers.
func NotifyOS(_ context.Context, _, _ string) error { return nil }
