package runtimesvc

import (
	"context"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/versioncheck"
)

const (
	defaultUpdateInterval     = 6 * time.Hour
	defaultUpdateInitialDelay = 5 * time.Second
	updateCheckTimeout        = 4 * time.Second
)

// UpdateStatus returns the latest release-check observation maintained by the
// Runtime Service, or nil when background checks have not produced a result.
func (s *Server) UpdateStatus() *rpc.UpdateStatus {
	s.updateMu.RLock()
	st := s.updateState
	s.updateMu.RUnlock()
	if st.Latest == "" && st.CheckedAt.IsZero() {
		return nil
	}
	checkedAt := ""
	if !st.CheckedAt.IsZero() {
		checkedAt = st.CheckedAt.UTC().Format(time.RFC3339)
	}
	return &rpc.UpdateStatus{
		Latest:          st.Latest,
		CheckedAt:       checkedAt,
		UpdateAvailable: st.UpdateAvailable(),
	}
}

// watchUpdates runs inside the Runtime Service so users are notified of new
// releases proactively without having to invoke bare `oberth` manually.
func (s *Server) watchUpdates(ctx context.Context) {
	if !s.opts.UpdateCheckEnabled || !versioncheck.IsRelease(s.opts.Version) {
		return
	}
	interval := s.opts.UpdateCheckInterval
	if interval <= 0 {
		interval = defaultUpdateInterval
	}
	// Seed in-memory state from any fresh cache on disk immediately (0ms).
	if cached, ok := versioncheck.ReadCached(s.opts.Version, interval); ok {
		s.storeUpdateState(cached)
	}

	delay := s.opts.UpdateCheckInitialDelay
	if delay == 0 {
		delay = defaultUpdateInitialDelay
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	s.runUpdateCheckOnce(ctx, interval)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runUpdateCheckOnce(ctx, interval)
		}
	}
}

func (s *Server) runUpdateCheckOnce(ctx context.Context, interval time.Duration) {
	lookupFn := s.opts.UpdateCheckLookup
	if lookupFn == nil {
		lookupFn = versioncheck.LookupWithTTL
	}
	state, err := lookupFn(ctx, s.opts.Version, updateCheckTimeout, interval)
	if err != nil {
		s.logger.Debug("background update check unavailable", "error", err)
		if !state.CheckedAt.IsZero() {
			s.storeUpdateState(state)
		}
		return
	}
	s.storeUpdateState(state)
	if !state.UpdateAvailable() {
		return
	}
	s.maybeNotifyUpdate(ctx, state)
}

func (s *Server) maybeNotifyUpdate(ctx context.Context, state versioncheck.State) {
	mode := strings.ToLower(strings.TrimSpace(s.opts.UpdateCheckNotify))
	if mode == "" {
		mode = "auto"
	}
	if mode != "auto" && mode != "os" {
		return
	}
	if state.OSNotified == state.Latest {
		return
	}
	s.updateMu.Lock()
	if s.notifiedLatest == state.Latest {
		s.updateMu.Unlock()
		return
	}
	s.updateMu.Unlock()

	notifier := s.opts.UpdateCheckNotifier
	if notifier == nil {
		notifier = versioncheck.NotifyOS
	}
	if err := notifier(ctx, state.Current, state.Latest); err != nil {
		s.logger.Debug("os update notification skipped", "latest", state.Latest, "error", err)
		return
	}
	s.updateMu.Lock()
	s.notifiedLatest = state.Latest
	s.updateState.OSNotified = state.Latest
	s.updateMu.Unlock()
	if s.opts.UpdateCheckMarkNotified != nil {
		s.opts.UpdateCheckMarkNotified(state.Current, state.Latest)
	} else {
		versioncheck.MarkOSNotified(state.Current, state.Latest)
	}
	s.logger.Info("update available", "current", state.Current, "latest", state.Latest)
}

func (s *Server) storeUpdateState(st versioncheck.State) {
	s.updateMu.Lock()
	s.updateState = st
	if st.OSNotified != "" {
		s.notifiedLatest = st.OSNotified
	}
	s.updateMu.Unlock()
}
