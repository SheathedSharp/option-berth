package impact

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/config"
)

func TestRecordIsUnboundedAndPrivacySafe(t *testing.T) {
	home := t.TempDir()
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

	// Prove there is NO 30-day cliff and NO 256-worktree cliff: record across
	// 45 distinct days and 300 distinct worktrees.
	for i := 0; i < 300; i++ {
		if err := Record(home, Event{
			Action:       ActionInspect,
			Channel:      ChannelMCP,
			WorktreeRoot: fmt.Sprintf("/Users/alice/secret-repo-%d", i),
			Evidence:     map[string]int64{MetricServices: 2},
			At:           base.AddDate(0, 0, i%45),
		}); err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
	}
	// Open schema: arbitrary future/plugin action works without code changes.
	if err := Record(home, Event{
		Action:       "branch_fork",
		Channel:      ChannelMCP,
		WorktreeRoot: "/Users/alice/custom-wt",
		At:           base.AddDate(0, 0, 50),
	}); err != nil {
		t.Fatalf("Record custom action: %v", err)
	}
	// Human CLI ops stay separate from agent assists.
	if err := Record(home, Event{
		Action:       ActionUp,
		Channel:      ChannelCLIHuman,
		WorktreeRoot: "/Users/alice/human-wt",
		At:           base.AddDate(0, 0, 50),
	}); err != nil {
		t.Fatalf("Record human op: %v", err)
	}

	raw, err := os.ReadFile(EventsPath(home))
	if err != nil {
		t.Fatalf("reading events.ndjson: %v", err)
	}
	if strings.Contains(string(raw), "secret-repo") || strings.Contains(string(raw), "alice") {
		t.Fatalf("events.ndjson leaked raw path")
	}

	s := Summarize(home, config.ImpactConfig{}, base.AddDate(0, 0, 50))
	if s.Measured.AgentAssists != 301 {
		t.Fatalf("AgentAssists = %d, want 301", s.Measured.AgentAssists)
	}
	if s.Measured.HumanOps != 1 {
		t.Fatalf("HumanOps = %d, want 1", s.Measured.HumanOps)
	}
	if s.Measured.WorktreesServed != 302 {
		t.Fatalf("WorktreesServed = %d, want 302 (no 256 cap)", s.Measured.WorktreesServed)
	}
	if s.Measured.ActiveDays != 46 {
		t.Fatalf("ActiveDays = %d, want 46 (no 30-day cap)", s.Measured.ActiveDays)
	}
	if s.Measured.ByAction["branch_fork"] != 1 {
		t.Fatalf("open extension action not counted: %+v", s.Measured.ByAction)
	}
}

func TestEvidenceDrivenScalingBeatsFlatConstants(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	smallHome := t.TempDir()
	_ = Record(smallHome, Event{
		Action:   ActionUp,
		Channel:  ChannelMCP,
		Evidence: map[string]int64{MetricServices: 1},
		At:       now,
	})
	bigHome := t.TempDir()
	_ = Record(bigHome, Event{
		Action:   ActionUp,
		Channel:  ChannelMCP,
		Evidence: map[string]int64{MetricServices: 20},
		At:       now,
	})

	small := Summarize(smallHome, config.ImpactConfig{}, now)
	big := Summarize(bigHome, config.ImpactConfig{}, now)
	if big.Estimated.TokensSaved <= small.Estimated.TokensSaved ||
		big.Estimated.StepsSaved <= small.Estimated.StepsSaved ||
		big.Estimated.SecondsSaved <= small.Estimated.SecondsSaved {
		t.Fatalf("20-service stack should scale above 1-service stack: small=%+v big=%+v", small.Estimated, big.Estimated)
	}

	// Real bytes filtered in logs --first-error drives token savings directly.
	logsHome := t.TempDir()
	_ = Record(logsHome, Event{
		Action:   ActionLogsFirstError,
		Channel:  ChannelMCP,
		Evidence: map[string]int64{MetricBytesSaved: 80000}, // ~20K tokens skipped
		At:       now,
	})
	logsSum := Summarize(logsHome, config.ImpactConfig{}, now)
	if logsSum.Estimated.TokensSaved < 20000 {
		t.Fatalf("bytes_saved=80000 yielded %d tokens, want >= 20000", logsSum.Estimated.TokensSaved)
	}
}

func TestCustomWeightsAndOptionalUSDRate(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	_ = Record(home, Event{Action: ActionLogsFirstError, Channel: ChannelMCP, At: now})

	plain := Summarize(home, config.ImpactConfig{}, now)
	if plain.Estimated.EstimatedUSD != nil {
		t.Fatalf("EstimatedUSD = %v, want nil when user did not configure rate", plain.Estimated.EstimatedUSD)
	}

	custom := Summarize(home, config.ImpactConfig{
		USDPerMillionTokens: 10.0,
		Weights: map[string]config.ImpactWeight{
			ActionLogsFirstError: {Tokens: 100000, Steps: 4, Seconds: 20},
		},
	}, now)
	if custom.Estimated.TokensSaved != 100000 || custom.Estimated.EstimatedUSD == nil || *custom.Estimated.EstimatedUSD != 1.0 {
		t.Fatalf("custom summary = %+v, want 100000 tokens and $1.00", custom.Estimated)
	}
}

func TestDisabledByEnvAndReset(t *testing.T) {
	home := t.TempDir()
	t.Setenv(DisabledEnv, "1")
	_ = Record(home, Event{Action: ActionInspect, Channel: ChannelMCP})
	if got := Summarize(home, config.ImpactConfig{}, time.Now()).Measured.AgentAssists; got != 0 {
		t.Fatalf("AgentAssists under opt-out = %d, want 0", got)
	}

	t.Setenv(DisabledEnv, "")
	_ = Record(home, Event{Action: ActionInspect, Channel: ChannelMCP})
	if got := Summarize(home, config.ImpactConfig{}, time.Now()).Measured.AgentAssists; got != 1 {
		t.Fatalf("AgentAssists = %d, want 1", got)
	}
	if err := Reset(home); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if got := Summarize(home, config.ImpactConfig{}, time.Now()).Measured.AgentAssists; got != 0 {
		t.Fatalf("AgentAssists after Reset = %d, want 0", got)
	}
}
