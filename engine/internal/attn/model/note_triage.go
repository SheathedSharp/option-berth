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
		Instructions: "Does state.target materially affect the task relative to state.focused_services and state.service_deps?",
		Criteria: map[string]string{
			"true":  "state.target.service or its impacted downstream services overlap state.focused_services (or focused_services is empty and state.target blocks core application flows).",
			"false": "state.target is an isolated leaf/optional service or unrelated branch outside state.focused_services and its dependency chain, so the current task can proceed without it.",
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
