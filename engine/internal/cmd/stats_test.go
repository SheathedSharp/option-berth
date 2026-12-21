package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/config"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/impact"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
)

func TestStatsCommandRendersMeasuredAndEstimatedOutput(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BERTH_HOME", home)
	prevColor := display.NoColor
	display.NoColor = true
	prevCfg := loadedConfig
	loadedConfig = &config.Config{}
	t.Cleanup(func() {
		display.NoColor = prevColor
		loadedConfig = prevCfg
	})

	recordMCPToolUsage(mcp.ToolUsage{
		Tool:            "oberth_inspect",
		Scope:           "worktree",
		WorktreeRoot:    "/tmp/wt-a",
		Delta:           true,
		ServicesCount:   6,
		RootCauses:      1,
		ImpactedCount:   3,
		AlertsDelivered: 1,
		BytesSaved:      1920,
	})
	recordMCPToolUsage(mcp.ToolUsage{
		Tool:         "oberth_logs",
		WorktreeRoot: "/tmp/wt-a",
		LogsMode:     "first_error",
	})

	summary := impact.Summarize(home, loadedConfig.Impact, time.Now())

	var buf bytes.Buffer
	printStats(&buf, summary, true)
	out := buf.String()
	for _, want := range []string{
		"option-berth impact",
		"Measured (local facts)",
		"agent assists",
		"2  (2 mcp)",
		"1 root cause collapsed",
		"Estimated savings",
		"model: evidence-driven",
		"Baseline weights & evidence scaling",
		"logs_first_error",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stats output missing %q:\n%s", want, out)
		}
	}

	raw, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	if !strings.Contains(string(raw), `"schema":"oberth.impact.stats/v1"`) {
		t.Fatalf("unexpected stats JSON schema: %s", raw)
	}
}
