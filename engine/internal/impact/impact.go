// Package impact records verified local usage events in an append-only,
// lock-free NDJSON ledger and computes transparent, evidence-driven savings
// estimates with zero arbitrary retention or cardinality caps.
//
// Design principles:
//   - Open schema: actions, channels, and evidence keys are plain strings so
//     future commands, MCP tools, or plugins record facts without modifying
//     this package.
//   - Zero artificial cliffs: append-only O_APPEND writes (each line well
//     under PIPE_BUF) never drop events under lock timeouts, never truncate
//     history at 30 days, and never stop counting unique worktrees at 256.
//   - Evidence before flat constants: when real local evidence is observed
//     (bytes filtered by `logs --first-error` or delta `inspect`, number of
//     services orchestrated, downstream services collapsed by root-cause
//     diagnosis, alerts delivered), estimation scales with that measured
//     evidence rather than pretending a 1-service app and a 20-service stack
//     are identical.
package impact

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/config"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
)

const (
	// StatsSchema identifies the `oberth stats --json` document.
	StatsSchema = "oberth.impact.stats/v1"
	// DisabledEnv turns off local impact recording when truthy.
	DisabledEnv = "BERTH_NO_IMPACT"
)

// Conventional action names. The ledger accepts any non-empty string so new
// capabilities never hit a closed enum wall.
const (
	ActionInspect        = "inspect"
	ActionInspectDelta   = "inspect_delta"
	ActionLogsFirstError = "logs_first_error"
	ActionLogsTail       = "logs_tail"
	ActionUp             = "up"
	ActionRestart        = "restart"
	ActionDown           = "down"
	ActionWorktrees      = "worktrees"
	ActionHookPostTool   = "hook_post_tool"
	ActionHookStop       = "hook_stop"
)

// Conventional channel names.
const (
	ChannelMCP      = "mcp"
	ChannelHook     = "hook"
	ChannelCLIJSON  = "cli_json"
	ChannelCLIHuman = "cli_human"
)

// Evidence metric keys stored alongside an event when measured.
const (
	MetricBytesSaved    = "bytes_saved"
	MetricServices      = "services"
	MetricRootCauses    = "root_causes"
	MetricImpacted      = "impacted"
	MetricAlerts        = "alerts"
	MetricPortsReleased = "ports_released"
)

// Event is one verified local execution to append.
type Event struct {
	Action       string
	Channel      string
	WorktreeRoot string
	Evidence     map[string]int64
	At           time.Time
}

// recordLine is the compact single-line JSON format written to events.ndjson.
type recordLine struct {
	TS       string           `json:"ts"`
	Channel  string           `json:"ch"`
	Action   string           `json:"act"`
	Worktree string           `json:"wt,omitempty"`
	Evidence map[string]int64 `json:"m,omitempty"`
}

// Weight is the baseline savings for one event of an action kind before
// adding evidence-driven scaling (or the exact override when set in config).
type Weight struct {
	Label   string  `json:"label"`
	Tokens  int     `json:"tokens"`
	Steps   float64 `json:"steps"`
	Seconds float64 `json:"seconds"`
	Basis   string  `json:"basis"`
}

// BreakdownRow explains one action's measured count and estimated contribution.
type BreakdownRow struct {
	Action       string  `json:"action"`
	Label        string  `json:"label"`
	Count        int     `json:"count"`
	TotalTokens  int64   `json:"total_tokens"`
	TotalSteps   float64 `json:"total_steps"`
	TotalSeconds float64 `json:"total_seconds"`
	Basis        string  `json:"basis"`
}

// MeasuredStats holds hard verified local facts aggregated across the full
// ledger (no retention or worktree cardinality caps).
type MeasuredStats struct {
	FirstSeenAt      string           `json:"first_seen_at,omitempty"`
	LastSeenAt       string           `json:"last_seen_at,omitempty"`
	InstalledSince   string           `json:"installed_since,omitempty"`
	AgentAssists     int              `json:"agent_assists"`
	HumanOps         int              `json:"human_ops"`
	WorktreesServed  int              `json:"worktrees_served"`
	ActiveDays       int              `json:"active_days"`
	TodayAssists     int              `json:"today_assists"`
	Last7DaysAssists int              `json:"last_7_days_assists"`
	ByChannel        map[string]int   `json:"by_channel"`
	ByAction         map[string]int   `json:"by_action"`
	EvidenceTotals   map[string]int64 `json:"evidence_totals,omitempty"`
}

// EstimatedStats holds transparent modeled savings derived from measured
// events and evidence metrics.
type EstimatedStats struct {
	Model               string         `json:"model"`
	Disclaimer          string         `json:"disclaimer"`
	TokensSaved         int64          `json:"tokens_saved"`
	StepsSaved          float64        `json:"steps_saved"`
	SecondsSaved        float64        `json:"seconds_saved"`
	USDPerMillionTokens float64        `json:"usd_per_million_tokens,omitempty"`
	EstimatedUSD        *float64       `json:"estimated_usd,omitempty"`
	Breakdown           []BreakdownRow `json:"breakdown"`
}

// Summary is the complete report for `oberth stats` and bare `oberth`.
type Summary struct {
	Schema    string         `json:"schema"`
	Enabled   bool           `json:"enabled"`
	Measured  MeasuredStats  `json:"measured"`
	Estimated EstimatedStats `json:"estimated"`
}

var defaultWeights = map[string]Weight{
	ActionInspect: {
		Label: "Runtime inspect / brief status", Tokens: 1800, Steps: 1.0, Seconds: 5,
		Basis: "Structured snapshot + scales with observed service count",
	},
	ActionInspectDelta: {
		Label: "Delta / unchanged MCP inspect", Tokens: 2400, Steps: 1.0, Seconds: 4,
		Basis: "Measured bytes avoided (/4 tokens) + compact delta framing",
	},
	ActionLogsFirstError: {
		Label: "First-error log extraction", Tokens: 2500, Steps: 1.5, Seconds: 8,
		Basis: "Measured log bytes skipped (/4 tokens) + immediate failure pinpoint",
	},
	ActionLogsTail: {
		Label: "Scoped run log slice", Tokens: 1200, Steps: 0.5, Seconds: 4,
		Basis: "Direct generation-scoped log read without hunting files",
	},
	ActionUp: {
		Label: "Dependency-ordered start & wait", Tokens: 2500, Steps: 1.5, Seconds: 10,
		Basis: "DAG startup + readiness wait, scaled by services started",
	},
	ActionRestart: {
		Label: "Generation-safe service restart", Tokens: 2000, Steps: 1.0, Seconds: 8,
		Basis: "Targeted restart without disturbing sibling worktrees",
	},
	ActionDown: {
		Label: "Worktree-isolated teardown", Tokens: 1200, Steps: 1.0, Seconds: 5,
		Basis: "Cleanly stops worktree runs and releases claimed ports",
	},
	ActionWorktrees: {
		Label: "Multi-worktree overview", Tokens: 1600, Steps: 1.0, Seconds: 5,
		Basis: "Single cross-worktree read across active checkouts",
	},
	ActionHookPostTool: {
		Label: "Mid-turn hook alert pushed", Tokens: 5000, Steps: 2.0, Seconds: 15,
		Basis: "Surfaces unannounced crash or drift mid-turn before wasted turns",
	},
	ActionHookStop: {
		Label: "Stop-guard alert caught", Tokens: 5000, Steps: 2.0, Seconds: 15,
		Basis: "Prevents finishing a task while a relevant runtime fault is open",
	},
}

// DisabledByEnv reports whether BERTH_NO_IMPACT disables recording.
func DisabledByEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(DisabledEnv))) {
	case "", "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// Enabled reports whether recording is enabled given config and environment.
func Enabled(cfg config.ImpactConfig) bool {
	return !DisabledByEnv() && cfg.ResolvedEnabled()
}

// EventsPath returns the NDJSON ledger path under home.
func EventsPath(home string) string {
	return filepath.Join(home, paths.ImpactDir, paths.ImpactEventsFile)
}

// Record appends one verified event line to BERTH_HOME/impact/events.ndjson
// using a single O_APPEND write (kernel-atomic for short lines, zero flock
// contention, zero silent timeout drops).
func Record(home string, ev Event) error {
	if strings.TrimSpace(home) == "" || DisabledByEnv() {
		return nil
	}
	action := strings.TrimSpace(ev.Action)
	if action == "" {
		return nil
	}
	channel := strings.TrimSpace(ev.Channel)
	if channel == "" {
		channel = ChannelCLIJSON
	}
	at := ev.At
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}

	var evidence map[string]int64
	for k, v := range ev.Evidence {
		if v > 0 && strings.TrimSpace(k) != "" {
			if evidence == nil {
				evidence = map[string]int64{}
			}
			evidence[strings.TrimSpace(k)] = v
		}
	}

	line := recordLine{
		TS:       at.Format(time.RFC3339),
		Channel:  channel,
		Action:   action,
		Evidence: evidence,
	}
	if root := strings.TrimSpace(ev.WorktreeRoot); root != "" {
		line.Worktree = worktreeHash(root)
	}
	encoded, err := json.Marshal(line)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')

	path := EventsPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(encoded)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

// Reset removes the local events ledger cleanly.
func Reset(home string) error {
	if strings.TrimSpace(home) == "" {
		return nil
	}
	if err := os.Remove(EventsPath(home)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Summarize streams the full local event ledger and produces exact measured
// totals alongside transparent, evidence-driven savings estimates.
func Summarize(home string, cfg config.ImpactConfig, now time.Time) Summary {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	todayKey := now.Format("2006-01-02")
	weekCutoff := now.AddDate(0, 0, -6).Format("2006-01-02")

	byChannel := map[string]int{}
	byAction := map[string]int{}
	evidenceTotals := map[string]int64{}
	worktrees := map[string]struct{}{}
	activeDays := map[string]struct{}{}

	type actionAccum struct {
		count   int
		tokens  int64
		steps   float64
		seconds float64
		basis   string
		label   string
	}
	accums := map[string]*actionAccum{}

	var (
		firstSeen  string
		lastSeen   string
		agentCount int
		humanCount int
		todayCount int
		weekCount  int
		totalTok   int64
		totalSteps float64
		totalSec   float64
	)

	if strings.TrimSpace(home) != "" {
		_ = streamEvents(EventsPath(home), func(rec recordLine) {
			if rec.Action == "" {
				return
			}
			if rec.TS != "" {
				if firstSeen == "" || rec.TS < firstSeen {
					firstSeen = rec.TS
				}
				if lastSeen == "" || rec.TS > lastSeen {
					lastSeen = rec.TS
				}
				if len(rec.TS) >= 10 {
					day := rec.TS[:10]
					activeDays[day] = struct{}{}
					if rec.Channel != ChannelCLIHuman {
						if day == todayKey {
							todayCount++
						}
						if day >= weekCutoff && day <= todayKey {
							weekCount++
						}
					}
				}
			}
			if rec.Worktree != "" {
				worktrees[rec.Worktree] = struct{}{}
			}
			if rec.Channel != "" {
				byChannel[rec.Channel]++
			}
			for k, v := range rec.Evidence {
				if v > 0 {
					evidenceTotals[k] += v
				}
			}

			if rec.Channel == ChannelCLIHuman {
				humanCount++
				return
			}

			agentCount++
			byAction[rec.Action]++

			tok, steps, sec, label, basis := estimateEvent(rec, cfg)
			totalTok += tok
			totalSteps += steps
			totalSec += sec

			a, ok := accums[rec.Action]
			if !ok {
				a = &actionAccum{label: label, basis: basis}
				accums[rec.Action] = a
			}
			a.count++
			a.tokens += tok
			a.steps += steps
			a.seconds += sec
		})
	}

	// Build sorted breakdown (highest token contribution first, then action name).
	rows := make([]BreakdownRow, 0, len(accums))
	for act, a := range accums {
		rows = append(rows, BreakdownRow{
			Action:       act,
			Label:        a.label,
			Count:        a.count,
			TotalTokens:  a.tokens,
			TotalSteps:   roundOneDecimal(a.steps),
			TotalSeconds: roundOneDecimal(a.seconds),
			Basis:        a.basis,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].TotalTokens != rows[j].TotalTokens {
			return rows[i].TotalTokens > rows[j].TotalTokens
		}
		return rows[i].Action < rows[j].Action
	})

	modelName := "evidence-driven"
	if len(cfg.Weights) > 0 {
		modelName = "evidence-driven+custom"
	}

	est := EstimatedStats{
		Model:        modelName,
		Disclaimer:   "Estimated from verified local events and measured evidence (bytes filtered, services orchestrated, root causes collapsed) — not billed API telemetry. Inspect with `oberth stats --explain` or override any action under `impact.weights` in config.yaml.",
		TokensSaved:  totalTok,
		StepsSaved:   roundOneDecimal(totalSteps),
		SecondsSaved: roundOneDecimal(totalSec),
		Breakdown:    rows,
	}
	if cfg.USDPerMillionTokens > 0 {
		est.USDPerMillionTokens = cfg.USDPerMillionTokens
		usd := math.Round((float64(totalTok)/1_000_000.0)*cfg.USDPerMillionTokens*100) / 100
		est.EstimatedUSD = &usd
	}

	return Summary{
		Schema:  StatsSchema,
		Enabled: Enabled(cfg),
		Measured: MeasuredStats{
			FirstSeenAt:      firstSeen,
			LastSeenAt:       lastSeen,
			InstalledSince:   detectInstalledSince(home, firstSeen),
			AgentAssists:     agentCount,
			HumanOps:         humanCount,
			WorktreesServed:  len(worktrees),
			ActiveDays:       len(activeDays),
			TodayAssists:     todayCount,
			Last7DaysAssists: weekCount,
			ByChannel:        byChannel,
			ByAction:         byAction,
			EvidenceTotals:   evidenceTotals,
		},
		Estimated: est,
	}
}

// DefaultWeights returns a copy of the built-in baseline weights for inspection
// in `oberth stats --explain`.
func DefaultWeights(cfg config.ImpactConfig) []WeightEntry {
	merged := make(map[string]Weight, len(defaultWeights)+len(cfg.Weights))
	for k, w := range defaultWeights {
		merged[k] = w
	}
	for k, ov := range cfg.Weights {
		w := merged[k]
		if w.Label == "" {
			w.Label = k
		}
		w.Tokens = ov.Tokens
		w.Steps = ov.Steps
		w.Seconds = ov.Seconds
		w.Basis = "Custom override in config.yaml"
		merged[k] = w
	}
	out := make([]WeightEntry, 0, len(merged))
	for k, w := range merged {
		out = append(out, WeightEntry{Action: k, Weight: w})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Action < out[j].Action })
	return out
}

// WeightEntry pairs an action key with its baseline Weight.
type WeightEntry struct {
	Action string `json:"action"`
	Weight
}

// estimateEvent computes estimated savings for one verified event, grounding
// the calculation in real observed evidence first and applying user overrides
// cleanly when configured.
func estimateEvent(rec recordLine, cfg config.ImpactConfig) (tokens int64, steps, seconds float64, label, basis string) {
	// 1. User-configured custom override for this exact action wins directly.
	if ov, ok := cfg.Weights[rec.Action]; ok {
		w := defaultWeights[rec.Action]
		lbl := w.Label
		if lbl == "" {
			lbl = rec.Action
		}
		return int64(ov.Tokens), ov.Steps, ov.Seconds, lbl, "Custom override from config.yaml"
	}

	// 2. Built-in baseline for known actions, or neutral floor for future/plugin actions.
	base, ok := defaultWeights[rec.Action]
	if !ok {
		base = Weight{
			Label:   rec.Action,
			Tokens:  1500,
			Steps:   1.0,
			Seconds: 5,
			Basis:   "Default baseline for extension action",
		}
	}
	tokens = int64(base.Tokens)
	steps = base.Steps
	seconds = base.Seconds

	// 3. Scale by real measured evidence recorded with this event.
	if ev := rec.Evidence; len(ev) > 0 {
		// Actual bytes filtered/avoided (~4 bytes per token).
		if b := ev[MetricBytesSaved]; b > 0 {
			evTokens := b / 4
			if evTokens > tokens {
				tokens = evTokens
			} else {
				tokens += evTokens / 2
			}
		}
		// Multi-service stacks cost proportionally more manual probing/orchestration.
		if svcs := ev[MetricServices]; svcs > 1 {
			extra := float64(svcs - 1)
			tokens += int64(extra * 250)
			steps += extra * 0.25
			seconds += extra * 1.5
		}
		// Causal root-cause collapse: each downstream impacted service saved from manual chase.
		if rc := ev[MetricRootCauses]; rc > 0 {
			tokens += rc * 3500
			steps += float64(rc) * 1.5
			seconds += float64(rc) * 12
		}
		if imp := ev[MetricImpacted]; imp > 0 {
			tokens += imp * 1200
			steps += float64(imp) * 0.5
			seconds += float64(imp) * 5
		}
		// Deduplicated alerts piggybacked inline.
		if al := ev[MetricAlerts]; al > 0 {
			tokens += al * 3500
			steps += float64(al) * 1.5
			seconds += float64(al) * 10
		}
	}
	return tokens, steps, seconds, base.Label, base.Basis
}

func streamEvents(path string, fn func(recordLine)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16<<10), 256<<10)
	for sc.Scan() {
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var rec recordLine
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			continue // skip any torn line rather than losing the whole ledger
		}
		fn(rec)
	}
	return sc.Err()
}

func worktreeHash(root string) string {
	clean := filepath.Clean(strings.TrimSpace(root))
	sum := sha256.Sum256([]byte(clean))
	return hex.EncodeToString(sum[:6])
}

func detectInstalledSince(home, firstSeen string) string {
	var earliest time.Time
	consider := func(t time.Time) {
		if t.IsZero() {
			return
		}
		t = t.UTC()
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	if firstSeen != "" {
		if t, err := time.Parse(time.RFC3339, firstSeen); err == nil {
			consider(t)
		}
	}
	if strings.TrimSpace(home) != "" {
		for _, name := range []string{paths.OnboardingFile, paths.DBFile, paths.ConfigFile} {
			if st, err := os.Stat(filepath.Join(home, name)); err == nil {
				consider(st.ModTime())
			}
		}
	}
	if earliest.IsZero() {
		return ""
	}
	return earliest.Format("2006-01-02")
}

func roundOneDecimal(v float64) float64 {
	return math.Round(v*10) / 10
}

// FormatTokens renders an integer token count compactly (e.g. 612.4K, 1.8M).
func FormatTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000.0)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1_000.0)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// FormatBytes renders a byte count compactly (e.g. 48.2KB, 3.4MB).
func FormatBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1fMB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fKB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%dB", n)
	}
}

// FormatSteps renders a step count compactly (e.g. 42 or 12.5).
func FormatSteps(steps float64) string {
	if steps >= 10 || math.Abs(steps-math.Round(steps)) < 0.05 {
		return fmt.Sprintf("%.0f", math.Round(steps))
	}
	return fmt.Sprintf("%.1f", steps)
}

// FormatDuration renders seconds compactly (e.g. 45s, 18m, 2h 15m).
func FormatDuration(sec float64) string {
	total := int64(math.Round(sec))
	if total < 60 {
		return fmt.Sprintf("%ds", total)
	}
	mins := total / 60
	if mins < 60 {
		return fmt.Sprintf("%dm", mins)
	}
	hours := mins / 60
	remMins := mins % 60
	if remMins == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh %dm", hours, remMins)
}
