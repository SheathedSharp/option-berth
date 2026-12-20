package runtimesvc

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/versioncheck"
)

func TestBackgroundUpdateWatcherNotifiesOncePerRelease(t *testing.T) {
	var lookups atomic.Int32
	var notifies atomic.Int32
	var marked atomic.Int32

	srv := New(Options{
		Version:                 "v4.0.1",
		UpdateCheckEnabled:      true,
		UpdateCheckInterval:     30 * time.Millisecond,
		UpdateCheckInitialDelay: -1, // run immediately
		UpdateCheckNotify:       "auto",
		UpdateCheckLookup: func(_ context.Context, current string, _, _ time.Duration) (versioncheck.State, error) {
			lookups.Add(1)
			return versioncheck.State{
				Current:   current,
				Latest:    "v4.1.0",
				CheckedAt: time.Now().UTC(),
			}, nil
		},
		UpdateCheckNotifier: func(_ context.Context, current, latest string) error {
			notifies.Add(1)
			return nil
		},
		UpdateCheckMarkNotified: func(_, _ string) {
			marked.Add(1)
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		srv.watchUpdates(ctx)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for lookups.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	if lookups.Load() < 2 {
		t.Fatalf("lookups = %d, want at least 2 periodic checks", lookups.Load())
	}
	if notifies.Load() != 1 || marked.Load() != 1 {
		t.Fatalf("notifies=%d marked=%d, want exactly 1 notification per release", notifies.Load(), marked.Load())
	}
	st := srv.UpdateStatus()
	if st == nil || !st.UpdateAvailable || st.Latest != "v4.1.0" {
		t.Fatalf("UpdateStatus = %+v, want v4.1.0 available", st)
	}
}

func TestBackgroundUpdateWatcherRespectsNotifyModeAndNonReleaseBuild(t *testing.T) {
	var notifies atomic.Int32
	srv := New(Options{
		Version:                 "v4.0.1",
		UpdateCheckEnabled:      true,
		UpdateCheckInterval:     time.Hour,
		UpdateCheckInitialDelay: -1,
		UpdateCheckNotify:       "terminal",
		UpdateCheckLookup: func(_ context.Context, current string, _, _ time.Duration) (versioncheck.State, error) {
			return versioncheck.State{Current: current, Latest: "v4.1.0", CheckedAt: time.Now().UTC()}, nil
		},
		UpdateCheckNotifier: func(_ context.Context, _, _ string) error {
			notifies.Add(1)
			return nil
		},
	})
	srv.runUpdateCheckOnce(context.Background(), time.Hour)
	if notifies.Load() != 0 {
		t.Fatalf("notifies = %d under notify=terminal, want 0", notifies.Load())
	}
	if st := srv.UpdateStatus(); st == nil || !st.UpdateAvailable {
		t.Fatalf("UpdateStatus = %+v, want cached update status even without OS notification", st)
	}

	// Non-release builds never run background release checks.
	dev := New(Options{
		Version:            "dev",
		UpdateCheckEnabled: true,
		UpdateCheckLookup: func(_ context.Context, _ string, _, _ time.Duration) (versioncheck.State, error) {
			t.Fatal("dev build must not invoke update lookup")
			return versioncheck.State{}, nil
		},
	})
	dev.watchUpdates(context.Background())
}
