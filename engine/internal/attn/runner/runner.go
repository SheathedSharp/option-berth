package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
)

// The runner lives in the optional agent-side command. Only the documented
// status read is executed here; all action choices remain with the agent/user.
type Status struct {
	Scope struct {
		Root string `json:"root"`
	} `json:"scope"`
	AttnPath     string `json:"attn_path"`
	AttnRevision string `json:"attn_revision"`
}

type HILDecision struct {
	NeedsHuman bool   `json:"needs_human"`
	Reason     string `json:"reason"`
	NextOption string `json:"next_option,omitempty"`
	Policy     string `json:"policy"`
}

type OptionView struct {
	ID                     string `json:"id"`
	ReadOnly               bool   `json:"read_only"`
	RequiresExplicitChoice bool   `json:"requires_explicit_choice"`
}

type HILRequest struct {
	Event      attn.Event      `json:"event"`
	Events     []attn.Event    `json:"events,omitempty"`
	Evidence   []attn.Evidence `json:"evidence"`
	Options    []OptionView    `json:"options"`
	FirstSeen  string          `json:"first_seen,omitempty"`
	LastSeen   string          `json:"last_seen,omitempty"`
	FreshUntil string          `json:"fresh_until,omitempty"`
}

type Output struct {
	Status        string           `json:"status"`
	Reason        string           `json:"reason,omitempty"`
	AttnPath      string           `json:"attn_path,omitempty"`
	TelemetryPath string           `json:"telemetry_path,omitempty"`
	WorktreeID    string           `json:"worktree_id,omitempty"`
	AttnRevision  string           `json:"attn_revision,omitempty"`
	EventID       string           `json:"event_id,omitempty"`
	ContextID     string           `json:"context_id,omitempty"`
	SessionID     string           `json:"session_id,omitempty"`
	FreshUntil    string           `json:"fresh_until,omitempty"`
	Assessment    *attn.Assessment `json:"assessment,omitempty"`
	ModelCalled   bool             `json:"model_called,omitempty"`
	Cached        bool             `json:"cached,omitempty"`
	Decision      *HILDecision     `json:"decision,omitempty"`
	Request       *HILRequest      `json:"request,omitempty"`
	// WorktreeRoot is used only for the local quality ledger and is deliberately
	// excluded from the agent-facing JSON output: an absolute path is not a
	// fact the agent needs, and leaking one would break the redaction the
	// adapter promises.
	WorktreeRoot string `json:"-"`
}

// SubscriptionStats are emitted once when a session stops. Keeping counters
// in the session summary preserves legacy readers; per-poll records account
// for calls and bounded observation freshness while a session is still open.
type SubscriptionStats struct {
	Polls        int
	EventsSeen   int
	ModelCalls   int
	CacheHits    int
	NoEventPolls int
	Unavailable  int
	seen         map[string]bool
}

// Conservative routing thresholds, not claims of calibrated probabilities.
// Even a confident model cannot authorize a side effect. A close Choice
// distribution also needs the user's context.
func DecideHIL(a *attn.Assessment) HILDecision {
	d := HILDecision{NeedsHuman: true, Reason: "assessment_unavailable", Policy: "oberth.hil/v1"}
	if a == nil {
		return d
	}
	d.NextOption = a.NextOption
	policy, ok := attn.OptionPolicyFor(a.NextOption)
	if !ok {
		d.Reason = "unknown_option"
		return d
	}
	if policy.RequiresExplicitChoice || !policy.ReadOnly {
		d.Reason = "explicit_choice_required"
		return d
	}
	if a.NeedsHuman == nil || a.Confidence == nil || a.TaskRelevant == nil {
		d.Reason = "incomplete_assessment"
		return d
	}
	if *a.NeedsHuman >= .70 {
		d.Reason = "human_probability_high"
		return d
	}
	if *a.NeedsHuman > .30 || *a.Confidence < .70 {
		d.Reason = "uncertain_assessment"
		return d
	}
	chosen, ok := a.Probabilities[a.NextOption]
	if !ok {
		d.Reason = "incomplete_assessment"
		return d
	}
	for id, probability := range a.Probabilities {
		// Allow a mathematically exact .20 margin despite binary float noise.
		if id != a.NextOption && chosen-probability < .20-1e-9 {
			d.Reason = "close_options"
			return d
		}
	}
	// Ignoring a relevant event is a separate user tradeoff; safe inspection
	// can proceed autonomously when the model is confident it needs no choice.
	if a.NextOption == "continue_without_action" && *a.TaskRelevant > .30 {
		d.Reason = "relevant_event_requires_choice"
		return d
	}
	d.NeedsHuman, d.Reason = false, "confident_read_only_step"
	return d
}

func ReadStatus(ctx context.Context, binary, project string) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "status", "--json", "--no-mark")
	cmd.Dir = project
	data, err := cmd.Output()
	if err != nil {
		return Status{}, errors.New("runner: oberth status failed; read oberth status directly for details")
	}
	var status Status
	// Unmarshal rejects trailing JSON and non-JSON stdout.
	if err := json.Unmarshal(data, &status); err != nil {
		return status, errors.New("runner: invalid oberth status JSON")
	}
	if status.Scope.Root == "" {
		return status, errors.New("runner: status has no worktree scope")
	}
	return status, nil
}

func ArtifactFor(s Status) (attn.Artifact, error) {
	a, err := attn.ReadFresh(s.AttnPath, time.Time{})
	if err != nil {
		return a, model.ErrStale
	}
	if s.AttnRevision == "" || a.StateRevision != s.AttnRevision ||
		filepath.Clean(a.WorktreeRoot) != filepath.Clean(s.Scope.Root) ||
		a.EventID == "" || a.RecoveredAt != "" {
		return a, model.ErrStale
	}
	return a, nil
}

func Auto(ctx context.Context, binary, project string, client model.Client, task model.TaskContext,
	readStatus func(context.Context, string, string) (Status, error)) (Output, error) {
	return autoWithBreaker(ctx, binary, project, client, task, readStatus, nil, time.Now)
}

func autoWithBreaker(ctx context.Context, binary, project string, client model.Client, task model.TaskContext,
	readStatus func(context.Context, string, string) (Status, error), breaker *model.CircuitBreaker, now func() time.Time) (Output, error) {
	s, err := readStatus(ctx, binary, project)
	if err != nil {
		return Output{}, err
	}
	if s.AttnPath == "" {
		return Output{Status: "clear", WorktreeID: model.WorktreeID(s.Scope.Root), WorktreeRoot: s.Scope.Root}, nil
	}
	a, err := ArtifactFor(s)
	if err != nil {
		return StaleOutput(s), nil
	}
	a, selected := attn.Select(a, task.Services, task.RunIDs)
	if !selected {
		return Output{Status: "clear", WorktreeID: model.WorktreeID(s.Scope.Root), WorktreeRoot: s.Scope.Root}, nil
	}
	// Candidate options published by the fact layer are not permission. The
	// agent must supply an explicit allow-list for this task.
	if len(task.AuthorizedOptions) == 0 {
		return Output{}, errors.New("runner: explicit authorized_options are required")
	}
	// Long-running agents can declare a broad fixed allow-list. Only its
	// intersection with this event's deterministic candidates reaches model or
	// the HIL request; candidate publication itself never grants permission.
	authorized, err := model.FilterAuthorizedOptions(a.Options, task.AuthorizedOptions)
	if err != nil {
		return Output{}, fmt.Errorf("runner: %w", err)
	}
	task.AuthorizedOptions = authorized
	result, cached := model.CachedResult(a, task)
	var callErr error
	modelCalled := false
	if !cached {
		if breaker != nil {
			stamp := time.Now()
			if now != nil {
				stamp = now()
			}
			slot, ok := breaker.Acquire(stamp)
			if !ok {
				callErr = model.WithReason(breaker.LastReason(), model.ErrUnavailable)
			} else {
				defer breaker.Release(slot)
				result, callErr = client.EvaluateObserved(ctx, a, task, func() { modelCalled = true })
				doneAt := time.Now()
				if now != nil {
					doneAt = now()
				}
				breaker.RecordOutcome(doneAt, slot, callErr)
			}
		} else {
			result, callErr = client.EvaluateObserved(ctx, a, task, func() { modelCalled = true })
		}
	}
	if callErr != nil && !errors.Is(callErr, model.ErrUnavailable) && !errors.Is(callErr, model.ErrStale) {
		return attemptOutput(s, modelCalled, cached), callErr
	}
	// A remote call can take seconds. Refresh facts before publishing the HIL
	// output, even on fallback or cache reuse; do not present an old request.
	fresh, err := readStatus(ctx, binary, project)
	if err != nil {
		return attemptOutput(s, modelCalled, cached), err
	}
	if fresh.AttnPath == "" {
		return Output{Status: "clear", WorktreeID: model.WorktreeID(fresh.Scope.Root), WorktreeRoot: fresh.Scope.Root, ModelCalled: modelCalled, Cached: cached}, nil
	}
	latest, err := ArtifactFor(fresh)
	if err != nil || fresh.AttnPath != s.AttnPath || latest.EventID != a.EventID || latest.StateRevision != a.StateRevision {
		return withAttempt(StaleOutput(fresh), modelCalled, cached), nil
	}
	if errors.Is(callErr, model.ErrStale) {
		return withAttempt(StaleOutput(fresh), modelCalled, cached), nil
	}
	if callErr == nil && !cached {
		if err := model.Persist(s.AttnPath, a, result); err != nil {
			if errors.Is(err, model.ErrStale) {
				return withAttempt(StaleOutput(fresh), modelCalled, cached), nil
			}
			return attemptOutput(s, modelCalled, cached), err
		}
	}
	out := Output{AttnPath: s.AttnPath, AttnRevision: a.StateRevision, EventID: a.EventID, FreshUntil: latest.FreshUntil, Cached: cached, WorktreeID: model.WorktreeID(fresh.Scope.Root), WorktreeRoot: fresh.Scope.Root}
	out.ModelCalled = modelCalled
	if callErr == nil {
		out.Assessment = &result.Assessment
		out.ContextID = result.Assessment.ContextID
	}
	d := DecideHIL(out.Assessment)
	out.Decision = &d
	if callErr != nil {
		out.Status = "unavailable"
		out.Reason = model.ReasonFor(callErr)
	} else if d.NeedsHuman {
		out.Status = "human_required"
	} else {
		out.Status = "continue"
	}
	request := &HILRequest{
		Event: a.Event, Events: a.Events, Evidence: a.Evidence,
		FirstSeen: a.FirstSeen, LastSeen: a.LastSeen, FreshUntil: a.FreshUntil,
	}
	for _, option := range a.Options {
		for _, allowed := range task.AuthorizedOptions {
			if allowed != option.ID {
				continue
			}
			policy, ok := attn.OptionPolicyFor(option.ID)
			if !ok {
				return Output{}, errors.New("runner: unknown fixed option")
			}
			request.Options = append(request.Options, OptionView{ID: option.ID, ReadOnly: policy.ReadOnly, RequiresExplicitChoice: policy.RequiresExplicitChoice})
		}
	}
	out.Request = request
	return out, nil
}

func StaleOutput(status Status) Output {
	d := HILDecision{NeedsHuman: true, Reason: "state_changed_refresh_required", Policy: "oberth.hil/v1"}
	return Output{Status: "stale", WorktreeID: model.WorktreeID(status.Scope.Root), Decision: &d, WorktreeRoot: status.Scope.Root}
}

// Subscribe keeps the optional adapter outside the runtime service while giving an
// agent a durable event stream for the lifetime of its current task. It emits
// only when the status/event/assessment state changes; repeated polls of the
// same revision are deliberately silent.
func Subscribe(ctx context.Context, binary, project string, interval time.Duration, client model.Client,
	task model.TaskContext, readStatus func(context.Context, string, string) (Status, error),
	emit func(any) error) error {
	return SubscribeWithObserver(ctx, binary, project, interval, client, task, readStatus, "", nil, emit)
}

// SubscribeWithObserver keeps the same protocol while allowing the command
// entrypoint to append local quality observations. The observer cannot modify
// the result or execute an option.
func SubscribeWithObserver(ctx context.Context, binary, project string, interval time.Duration, client model.Client,
	task model.TaskContext, readStatus func(context.Context, string, string) (Status, error),
	sessionID string, observe func(Output, time.Duration), emit func(any) error) error {
	_, err := SubscribeWithStats(ctx, binary, project, interval, client, task, readStatus, sessionID, observe, emit)
	return err
}

func SubscribeWithStats(ctx context.Context, binary, project string, interval time.Duration, client model.Client,
	task model.TaskContext, readStatus func(context.Context, string, string) (Status, error),
	sessionID string, observe func(Output, time.Duration), emit func(any) error, triggers ...Trigger) (SubscriptionStats, error) {
	breaker := model.NewCircuitBreaker(model.DefaultBreakerCooldown, model.DefaultBreakerThreshold)
	return subscribeWithBreaker(ctx, binary, project, interval, client, task, readStatus, sessionID, observe, emit, breaker, time.Now, triggers...)
}

func subscribeWithBreaker(ctx context.Context, binary, project string, interval time.Duration, client model.Client,
	task model.TaskContext, readStatus func(context.Context, string, string) (Status, error),
	sessionID string, observe func(Output, time.Duration), emit func(any) error,
	breaker *model.CircuitBreaker, now func() time.Time, triggers ...Trigger) (SubscriptionStats, error) {
	stats := SubscriptionStats{seen: make(map[string]bool)}
	if interval <= 0 {
		return stats, errors.New("runner: subscription interval must be positive")
	}
	subscribed := map[string]any{"status": "subscribed", "interval_ms": interval.Milliseconds()}
	if sessionID != "" {
		subscribed["session_id"] = sessionID
	}
	if err := emit(subscribed); err != nil {
		return stats, err
	}
	lastKey := ""
	var trigger Trigger
	if len(triggers) > 0 {
		trigger = triggers[0]
	}
	var pending error
	for {
		if err := ctx.Err(); err != nil {
			_ = emit(SubscriptionStopped(sessionID))
			return stats, nil
		}
		stats.Polls++
		started := time.Now()
		var result Output
		err := pending
		if err == nil {
			result, err = autoWithBreaker(ctx, binary, project, client, task, readStatus, breaker, now)
		}
		latency := time.Since(started)
		if err != nil {
			result.Status, result.Reason = "error", SubscriptionReason(err)
			if errors.Is(err, ErrConsentRevoked) {
				result.Status, result.Reason = "unavailable", model.ReasonDisabled
			}
			if errors.Is(err, ErrConfigurationChanged) {
				result.Status, result.Reason = "unavailable", "configuration_changed"
			}
		}
		result.SessionID = sessionID
		if result.Status == "clear" && result.EventID == "" {
			stats.NoEventPolls++
		}
		if result.EventID != "" {
			caseKey := result.EventID + "\x00" + result.AttnRevision
			if !stats.seen[caseKey] {
				stats.seen[caseKey] = true
				stats.EventsSeen++
			}
		}
		if result.Cached {
			stats.CacheHits++
		}
		if result.ModelCalled {
			stats.ModelCalls++
		}
		if result.Status == "unavailable" {
			stats.Unavailable++
		}
		if observe != nil {
			observe(result, latency)
		}
		key := SubscriptionKey(result)
		if key != lastKey {
			if err := emit(result); err != nil {
				return stats, err
			}
			lastKey = key
		}
		if errors.Is(err, ErrConsentRevoked) || errors.Is(err, ErrConfigurationChanged) {
			return stats, nil
		}
		pending = trigger.wait(ctx, interval)
	}
}

func SubscriptionStopped(sessionID string) map[string]string {
	result := map[string]string{"status": "stopped", "reason": "subscription_cancelled"}
	if sessionID != "" {
		result["session_id"] = sessionID
	}
	return result
}

func SubscriptionKey(result Output) string {
	assessment, _ := json.Marshal(result.Assessment)
	return fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s", result.Status, result.EventID,
		result.AttnRevision, result.DecisionReason(), string(assessment))
}

func (result Output) DecisionReason() string {
	if result.Decision == nil {
		return result.Reason
	}
	return result.Decision.Reason
}

func SubscriptionReason(err error) string {
	if errors.Is(err, model.ErrStale) {
		return "state_changed_refresh_required"
	}
	if errors.Is(err, model.ErrUnavailable) {
		return "model_unavailable"
	}
	return "runner_cycle_failed"
}

// NewSessionID names one subscription for the local ledger. It is derived from
// the project root and the start time so two parallel sessions in the same
// worktree stay distinguishable after the fact.
func NewSessionID(project string) string {
	root, _ := filepath.Abs(project)
	seed := fmt.Sprintf("%s\x00%d", filepath.Clean(root), time.Now().UnixNano())
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])[:20]
}
