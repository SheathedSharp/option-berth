package scanner

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/ports"
)

func TestBackgroundWatchKeepsScanningWithoutSubscribers(t *testing.T) {
	var watch atomic.Bool
	watch.Store(true)
	l := New(Options{
		Scan: func(Include) ([]ports.ListeningPort, error) { return nil, nil },
	})
	l.SetDemand(func() (int, Include) { return 0, Include{} })
	l.SetBackgroundWatch(watch.Load)
	include, scanNow, finished := l.waitForDemand(context.Background())
	if finished || !scanNow || include.Stats || include.Health {
		t.Fatalf("wait = %+v scanNow=%v finished=%v", include, scanNow, finished)
	}
	watch.Store(false)
	l.mu.Lock()
	l.fullScanNeeded = true
	l.mu.Unlock()
	include, scanNow, finished = l.waitForDemand(context.Background())
	if finished || !scanNow {
		t.Fatalf("full scan needed should scan: %+v scanNow=%v", include, scanNow)
	}
}

func TestRuntimeChangedInvalidatesReadinessCacheWithoutClearingLastScanAt(t *testing.T) {
	now := time.Now()
	var calls atomic.Int32
	l := New(Options{
		Now: func() time.Time { return now },
		Scan: func(Include) ([]ports.ListeningPort, error) {
			if calls.Add(1) == 1 {
				return []ports.ListeningPort{{Port: 8080, PID: 42}}, nil
			}
			return nil, nil
		},
	})
	l.scanAndPublish(Include{})
	if l.Status().LastScanAt.IsZero() {
		t.Fatal("initial scan did not stamp LastScanAt")
	}

	// Simulate a managed run exiting within MinScanInterval of the last scan.
	l.RuntimeChanged()
	if l.Status().LastScanAt.IsZero() {
		t.Fatal("RuntimeChanged cleared LastScanAt")
	}
	snap, err := l.SnapshotForReadiness()
	if err != nil {
		t.Fatalf("SnapshotForReadiness: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("collector calls = %d, want 2 (fresh OS rescan after RuntimeChanged)", calls.Load())
	}
	if len(snap.Ports) != 0 {
		t.Fatalf("stale pre-exit port survived RuntimeChanged: %+v", snap.Ports)
	}
}

func TestFullScanNeededRunsOnceAndParksAfterResolution(t *testing.T) {
	var watch atomic.Bool
	var scans atomic.Int32
	scanned := make(chan struct{}, 4)
	l := New(Options{
		Demand:          func() (int, Include) { return 0, Include{} },
		BackgroundWatch: watch.Load,
		Scan: func(Include) ([]ports.ListeningPort, error) {
			scans.Add(1)
			select {
			case scanned <- struct{}{}:
			default:
			}
			return nil, nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// Request one follow-up full scan (as refreshRuntime does on run exit).
	l.mu.Lock()
	l.fullScanNeeded = true
	l.refreshRequested++
	l.mu.Unlock()
	l.Wake()

	select {
	case <-scanned:
	case <-time.After(time.Second):
		t.Fatal("follow-up full scan never ran")
	}
	// After committing the scan, fullScanNeeded clears and the loop parks.
	time.Sleep(50 * time.Millisecond)
	if got := scans.Load(); got != 1 {
		t.Fatalf("scans = %d, want 1 then parked", got)
	}
}
