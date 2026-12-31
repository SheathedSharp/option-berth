package statebranch

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/ports"
)

// IsProcessAlive treats inaccessible processes as live for clone safety.
func IsProcessAlive(pid int) bool {
	if pid <= 1 || pid > math.MaxInt32 {
		return false
	}
	live, err := processExists(pid)
	return live || err != nil
}

func (rec *BranchRecord) recordProcess(ctx context.Context, pid int) error {
	if pid <= 1 || pid > math.MaxInt32 {
		return fmt.Errorf("invalid child PID %d", pid)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	born, ok := ports.ProcessStartFreshContext(ctx, pid)
	if !ok || born.IsZero() {
		return fmt.Errorf("cannot record start time for PID %d; inspect the child process before retrying", pid)
	}
	rec.PID, rec.ProcessStartedAt = pid, born.UTC()
	rec.State = StateRunning
	return nil
}

func (rec *BranchRecord) clearProcess() {
	rec.PID, rec.ProcessStartedAt = 0, time.Time{}
	if rec.State == StateRunning {
		rec.State = StateStopped
	}
}

// A dead PID needs no signal. A living PID must match the birth time recorded
// at launch. Never adopt a process by observing it during status or cleanup.
func (rec BranchRecord) processRunning(ctx context.Context) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if rec.PID == 0 && rec.State != StateRunning && rec.ProcessStartedAt.IsZero() {
		return false, nil
	}
	if rec.PID <= 1 || rec.PID > math.MaxInt32 {
		return false, fmt.Errorf("invalid recorded PID %d; inspect the branch process before retrying", rec.PID)
	}
	live, err := processExists(rec.PID)
	if err != nil {
		return false, fmt.Errorf("check PID %d: %w", rec.PID, err)
	}
	if !live {
		return false, nil
	}
	born, ok := ports.ProcessStartFreshContext(ctx, rec.PID)
	if !ok || rec.ProcessStartedAt.IsZero() || !born.Equal(rec.ProcessStartedAt) {
		return false, fmt.Errorf("cannot verify start time for PID %d; check the original branch process and stop it manually before retrying", rec.PID)
	}
	return true, nil
}

// stopProcess only signals the instance observed at launch. Recheck identity
// even when escalating after the grace period.
func (rec BranchRecord) stopProcess(ctx context.Context) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	live, err := rec.processRunning(ctx)
	if !live || err != nil {
		return false, err
	}
	proc, err := os.FindProcess(rec.PID)
	if err != nil {
		return false, err
	}
	defer proc.Release()
	for _, signal := range stopSignals {
		if live, err := rec.processRunning(ctx); !live || err != nil {
			return true, err
		}
		if err := proc.Signal(signal); errors.Is(err, os.ErrProcessDone) {
			return true, nil
		} else if err != nil {
			return true, fmt.Errorf("signal PID %d: %w", rec.PID, err)
		}
		if err := rec.waitForExit(ctx, 3*time.Second); !errors.Is(err, errStillRunning) || signal == os.Kill {
			return true, err
		}
	}
	return true, errStillRunning
}

var errStillRunning = errors.New("process did not exit")

func (rec BranchRecord) waitForExit(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if live, err := rec.processRunning(ctx); !live || err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("PID %d: %w; inspect the branch log before retrying", rec.PID, errStillRunning)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
}
