package model

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

// TargetFinding is one note-shaped finding sent for per-note triage.
type TargetFinding struct {
	Service        string
	Kind           runtimecore.DriftKind
	Severity       runtimecore.Severity
	Safety         string
	Impacted       []string
	PortHolderKind string
	FirstError     string
	Loop           *runtimecore.LoopSignal
}

type worldTarget struct {
	Service    string           `json:"service,omitempty"`
	Kind       string           `json:"kind,omitempty"`
	Severity   string           `json:"severity,omitempty"`
	Safety     string           `json:"safety,omitempty"`
	Impacted   []string         `json:"impacted,omitempty"`
	PortHolder *worldPortHolder `json:"port_holder,omitempty"`
	FirstError string           `json:"first_error,omitempty"`
	Loop       *worldLoop       `json:"loop,omitempty"`
}

func targetFromFinding(target TargetFinding, includeErrorLine bool) *worldTarget {
	if target.Service == "" && target.Kind == "" && target.Loop == nil {
		return nil
	}
	out := &worldTarget{
		Service:  target.Service,
		Kind:     string(target.Kind),
		Severity: string(target.Severity),
		Safety:   target.Safety,
		Impacted: append([]string(nil), target.Impacted...),
	}
	if target.PortHolderKind != "" {
		out.PortHolder = &worldPortHolder{Kind: target.PortHolderKind}
	}
	if includeErrorLine && target.FirstError != "" {
		out.FirstError = RedactLine(target.FirstError)
	}
	if target.Loop != nil {
		out.Loop = &worldLoop{
			Service: target.Loop.Service,
			Kind:    string(target.Loop.Kind),
			Count:   target.Loop.Count,
		}
	}
	return out
}

// NoteTriageOptions returns the fixed option vocabulary for one targeted note.
func NoteTriageOptions(target TargetFinding, world runtimecore.World) []string {
	switch target.Safety {
	case runtimecore.SafetyHumanDecision:
		offered := []string{"ask_user_for_context", "continue_without_action"}
		sort.Strings(offered)
		return offered
	case runtimecore.SafetyLocalRestart:
		offered := []string{"continue_without_action", "inspect_logs", "restart_service"}
		sort.Strings(offered)
		return offered
	}
	if target.Kind == runtimecore.DriftRepeatedCrash ||
		(target.Loop != nil && target.Loop.Kind == runtimecore.LoopCrashLoop) {
		offered := []string{"ask_user_for_context", "continue_without_action", "inspect_logs"}
		sort.Strings(offered)
		return offered
	}
	offered := []string{"continue_without_action", "inspect_logs"}
	sort.Strings(offered)
	return offered
}

func evaluateNotePayload(world runtimecore.World, includeErrorLine bool, task TaskContext, target TargetFinding) worldPayload {
	payload := evaluateWorldPayload(world, includeErrorLine, task.Task)
	if len(task.Services) > 0 {
		seen := make(map[string]bool, len(world.Services))
		for _, name := range world.Services {
			seen[name.Name] = true
		}
		for _, name := range task.Services {
			if seen[name] {
				payload.FocusedServices = append(payload.FocusedServices, name)
			}
		}
		sort.Strings(payload.FocusedServices)
	}
	if len(task.TouchedFiles) > 0 {
		payload.TouchedFiles = sanitizeRelativePaths(task.TouchedFiles, 12)
	}
	if len(task.ChangedSymbols) > 0 {
		payload.ChangedSymbols = sanitizeSymbolTokens(task.ChangedSymbols, 24)
	}
	if payload.ServiceDeps == nil {
		payload.ServiceDeps = map[string][]string{}
	}
	for _, svc := range world.Services {
		if len(svc.DependsOn) == 0 {
			continue
		}
		payload.ServiceDeps[svc.Name] = append([]string(nil), svc.DependsOn...)
	}
	if len(payload.ServiceDeps) == 0 {
		payload.ServiceDeps = nil
	}
	payload.Target = targetFromFinding(target, includeErrorLine)
	return payload
}

func worldQuestionsForTarget(options []string, target *worldTarget) map[string]apiQuestion {
	questions := worldQuestions(options)
	if target == nil {
		return questions
	}
	questions["task_relevant"] = apiQuestion{
		Type:         "noul",
		Instructions: "Does state.target materially affect the current task, considering BOTH explicit service_deps AND implicit semantic coupling (state.task, state.touched_files, state.changed_symbols, state.target.first_error)?",
		Criteria: map[string]string{
			"true":  "state.target blocks the task: either it overlaps state.focused_services / its dependency chain with a blocking failure, OR it is a leaf/worker outside service_deps whose service name or first_error semantically matches state.task, state.touched_files, or state.changed_symbols (for example an async event/queue/DB consumer broken by a schema or config edit).",
			"false": "state.target does not affect the current task: either it is an unrelated background/optional leaf with no semantic link to state.task, state.touched_files, or state.changed_symbols, OR it is a non-blocking optional warning inside service_deps that does not interfere with the current task.",
		},
	}
	questions["needs_human"] = apiQuestion{
		Type:         "noul",
		Instructions: "Must the agent ask the person before acting on state.target?",
		Criteria: map[string]string{
			"true":  "The target involves a foreign port holder, a human_decision safety class, or a tradeoff the agent must not choose alone.",
			"false": "Authorized inspection is enough for now.",
		},
	}
	questions["urgency"] = apiQuestion{
		Type:         "score",
		Instructions: "How soon does state.target stop the task from proceeding usefully?",
		Criteria: []scoreCriterion{
			{Score: 0, Description: "not soon"},
			{Score: 1, Description: "immediately"},
		},
	}
	return questions
}

// EvaluateNote triages one note against the world and task context.
func (c Client) EvaluateNote(ctx context.Context, world runtimecore.World, target TargetFinding, task TaskContext) (WorldTriageResult, error) {
	client, err := c.normalized()
	if err != nil {
		return WorldTriageResult{}, err
	}
	if strings.TrimSpace(world.Worktree.Root) == "" {
		return WorldTriageResult{}, errors.New("attention: world has no worktree root")
	}
	if strings.TrimSpace(world.Revision) == "" {
		return WorldTriageResult{}, errors.New("attention: world has no revision")
	}
	options, err := noteAuthorizedOptions(target, world, task)
	if err != nil {
		return WorldTriageResult{}, err
	}
	summary := strings.TrimSpace(task.Task)
	if summary == "" {
		summary = "Triage the targeted runtime finding and name the next useful step."
	}
	task.Task = summary
	payload := evaluateNotePayload(world, client.IncludeErrorLine, task, target)
	questions := worldQuestionsForTarget(options, payload.Target)
	body, err := encodeStructuredRequest(client.Protocol, client.Model, payload, questions,
		worldDecisionRequest{State: payload, Model: client.Model, Questions: questions})
	if err != nil {
		return WorldTriageResult{}, err
	}
	responseBody, err := client.exchange(ctx, body, nil)
	if err != nil {
		return WorldTriageResult{}, err
	}
	result, err := decisionResult(client.Protocol, responseBody, options, client.Model)
	if err != nil {
		return WorldTriageResult{}, err
	}
	triage := WorldTriageResult{
		TaskRelevant: result.TaskRelevant,
		NextOption:   result.Assessment.NextOption,
		Summary:      result.Assessment.Summary,
		Model:        result.Model,
		Confidence:   result.Assessment.Confidence,
		Urgency:      result.Assessment.Urgency,
	}
	if result.Assessment.NeedsHuman != nil {
		triage.NeedsHuman = *result.Assessment.NeedsHuman
	}
	if strings.TrimSpace(triage.Model) == "" {
		triage.Model = client.Model
	}
	return triage, nil
}

func noteAuthorizedOptions(target TargetFinding, world runtimecore.World, task TaskContext) ([]string, error) {
	offered := NoteTriageOptions(target, world)
	if len(task.AuthorizedOptions) == 0 {
		return offered, nil
	}
	options := make([]attn.Option, 0, len(offered))
	for _, id := range offered {
		options = append(options, attn.Option{ID: id})
	}
	return FilterAuthorizedOptions(options, task.AuthorizedOptions)
}

func sanitizeRelativePaths(paths []string, limit int) []string {
	seen := make(map[string]bool, len(paths))
	var out []string
	for _, raw := range paths {
		p := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
		if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~") || strings.Contains(p, ":") || strings.HasPrefix(p, "..") {
			continue
		}
		if len(p) > 120 {
			p = p[:120]
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	sort.Strings(out)
	return out
}

func sanitizeSymbolTokens(tokens []string, limit int) []string {
	seen := make(map[string]bool, len(tokens))
	var out []string
	for _, raw := range tokens {
		tok := strings.TrimSpace(RedactLine(raw))
		if tok == "" || strings.ContainsAny(tok, " \t\r\n") || strings.Contains(tok, "<redacted>") || strings.Contains(tok, "<path>") {
			continue
		}
		if len(tok) > 64 {
			tok = tok[:64]
		}
		if seen[tok] {
			continue
		}
		seen[tok] = true
		out = append(out, tok)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	sort.Strings(out)
	return out
}
