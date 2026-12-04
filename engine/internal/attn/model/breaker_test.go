package model

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestCircuitBreakerBackoffSingleProbeAndGenSafety(t *testing.T) {
	b := NewCircuitBreaker(time.Minute, 3)
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	timeoutErr := WithReason(ReasonTimeout, errors.New("524 timeout"))

	for i := 0; i < 2; i++ {
		slot, ok := b.Acquire(now)
		if !ok || slot.Probe {
			t.Fatalf("attempt %d: Acquire = (%+v, %v)", i, slot, ok)
		}
		tripped, _, _ := b.RecordOutcome(now, slot, timeoutErr)
		if tripped || b.Open(now) {
			t.Fatalf("breaker opened prematurely on failure %d", i+1)
		}
	}

	slot, ok := b.Acquire(now)
	if !ok {
		t.Fatal("third call rejected while closed")
	}
	tripped, streak, delay := b.RecordOutcome(now, slot, timeoutErr)
	if !tripped || streak != 1 || delay != time.Minute {
		t.Fatalf("trip = (%v, %d, %v), want (true, 1, 1m)", tripped, streak, delay)
	}
	if !b.Open(now) || b.LastReason() != ReasonTimeout {
		t.Fatalf("open=%v reason=%q", b.Open(now), b.LastReason())
	}

	if _, ok := b.Acquire(now.Add(30 * time.Second)); ok {
		t.Fatal("acquired permit during open cooldown")
	}

	// Half-open admits only one concurrent probe.
	probe1, ok := b.Acquire(now.Add(time.Minute))
	if !ok || !probe1.Probe {
		t.Fatalf("probe1 = (%+v, %v), want active probe", probe1, ok)
	}
	if _, ok := b.Acquire(now.Add(time.Minute)); ok {
		t.Fatal("concurrent second worker acquired half-open probe")
	}

	// Non-transport outcome (or cancellation release) drops probing without resetting backoff.
	b.RecordOutcome(now.Add(time.Minute), probe1, WithReason(ReasonBadResponse, errors.New("bad json")))
	probe2, ok := b.Acquire(now.Add(time.Minute + time.Second))
	if !ok || !probe2.Probe {
		t.Fatalf("probe2 = (%+v, %v), want new probe after non-transport release", probe2, ok)
	}
	// Failed probe triggers exponential backoff 2m -> 4m -> 8m (capped).
	for _, step := range []struct {
		wantStreak int
		wantDelay  time.Duration
	}{
		{2, 2 * time.Minute},
		{3, 4 * time.Minute},
		{4, 8 * time.Minute},
		{5, 8 * time.Minute},
	} {
		t1 := now.Add(time.Hour * time.Duration(step.wantStreak))
		if step.wantStreak > 2 {
			probe2, ok = b.Acquire(t1)
			if !ok || !probe2.Probe {
				t.Fatalf("streak %d: Acquire = (%+v, %v)", step.wantStreak, probe2, ok)
			}
		}
		tripped, gotStreak, gotDelay := b.RecordOutcome(t1, probe2, timeoutErr)
		if !tripped || gotStreak != step.wantStreak || gotDelay != step.wantDelay {
			t.Fatalf("streak %d: got (%v, %d, %v), want (true, %d, %v)", step.wantStreak, tripped, gotStreak, gotDelay, step.wantStreak, step.wantDelay)
		}
	}

	// Succeeding probe closes the breaker immediately; stale release cannot disturb a later probe.
	finalProbe, ok := b.Acquire(now.Add(10 * time.Hour))
	if !ok {
		t.Fatal("expected probe after capped cooldown")
	}
	b.RecordOutcome(now.Add(10*time.Hour), finalProbe, nil)
	if b.Open(now.Add(10 * time.Hour)) {
		t.Fatal("breaker remained open after successful probe")
	}
	// Re-trip and take a new probe; releasing finalProbe from earlier generation must not clear it.
	for i := 0; i < 3; i++ {
		s, _ := b.Acquire(now.Add(11 * time.Hour))
		b.RecordOutcome(now.Add(11*time.Hour), s, WithReason(ReasonProvider, errors.New("503")))
	}
	freshProbe, ok := b.Acquire(now.Add(11*time.Hour + time.Minute))
	if !ok {
		t.Fatal("expected probe after re-open")
	}
	b.Release(finalProbe)
	if !b.Open(now.Add(11*time.Hour + time.Minute)) {
		t.Fatal("stale slot Release cleared newer active probe")
	}
	b.Release(freshProbe)
	if b.Open(now.Add(11*time.Hour + time.Minute)) {
		t.Fatal("current slot Release did not clear active probe")
	}
	if IsTransportFailure(WithReason(ReasonNoKey, errors.New("missing key"))) {
		t.Fatal("missing key classified as transport failure")
	}
	if !IsTransportFailure(WithReason(reasonFromStatus(http.StatusGatewayTimeout), ErrUnavailable)) {
		t.Fatal("timeout not classified as transport failure")
	}
}
