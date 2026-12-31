package statebranch

import (
	"context"
	"fmt"
	"math"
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
