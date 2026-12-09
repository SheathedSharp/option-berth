package cmd

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
	"github.com/sheathedsharp/option-berth/engine/internal/attn/runner"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"

	"github.com/spf13/cobra"
)

// hookSettingsView reports whether a committable hook file wires Oberth hooks.
type hookSettingsView struct {
	Path    string `json:"path,omitempty"`
	Present bool   `json:"settings_present"`
	Enabled bool   `json:"enabled"`
}

// noteDeliveryView counts note-based hook delivery for one worktree.
type noteDeliveryView struct {
	Delivered   int `json:"delivered"`
	Undelivered int `json:"undelivered"`
}

// attnLoopFacts is the project-scoped, read-only picture that tells a person
// whether Attention is only configured, or actually participating in this
// worktree. It never reads settings.local.json and never writes hook files.
type attnLoopFacts struct {
	inRepo        bool
	root          string
	hooks         hookSettingsView
	codexHooks    hookSettingsView
	agentHooks    []string
	delivery      noteDeliveryView
	artifact      attn.Glance
	observedAfter bool
}

func unifiedOberthHooksInFile(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return agenthooks.InspectClaudeStyleHooks(string(data)).Complete()
}

func inspectRepoHookFile(root string, agent agenthooks.AgentKind) hookSettingsView {
	path := agenthooks.HookPath(agent, root, agenthooks.ScopeRepo)
	view := hookSettingsView{Path: path}
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
		view.Present = true
		view.Enabled = unifiedOberthHooksInFile(path)
	}
	return view
}

func collectNoteDelivery(home, root string) noteDeliveryView {
	store := attnengine.NoteStore{Home: home}
	doc, err := store.Load(root)
	if err != nil {
		return noteDeliveryView{}
	}
	var view noteDeliveryView
	for _, note := range doc.Notes {
		if noteWasDelivered(note) {
			view.Delivered++
			continue
		}
		if note.Status == attnengine.NoteResolved {
			continue
		}
		view.Undelivered++
	}
	return view
}

func noteWasDelivered(note attnengine.Note) bool {
	if strings.TrimSpace(note.DeliveredAt) != "" {
		return true
	}
	return strings.TrimSpace(note.DeliveredRev) != ""
}

// hooksWired is true when either host's committable project hook file or an
// `oberth init-hooks` global/repo installation enables oberth hooks.
func (f attnLoopFacts) hooksWired() bool {
	return f.hooks.Enabled || f.codexHooks.Enabled || len(f.agentHooks) > 0
}

func collectAttnLoopFacts(project string, activity model.ActivityMetric) attnLoopFacts {
	var facts attnLoopFacts
	checkout, inRepo := groups.Locate(project)
	if !inRepo {
		return facts
	}
	facts.inRepo = true
	facts.root = checkout.Root
	facts.hooks = inspectRepoHookFile(facts.root, agenthooks.AgentClaude)
	facts.codexHooks = inspectRepoHookFile(facts.root, agenthooks.AgentCodex)
	if userHome, err := os.UserHomeDir(); err == nil {
		for _, p := range agenthooks.ProbeAgents(userHome, facts.root, "oberth") {
			if p.HookConfiguredGlobal || p.HookConfiguredRepo {
				facts.agentHooks = append(facts.agentHooks, p.Slug)
			}
		}
	}
	facts.delivery = collectNoteDelivery(paths.Dir(), facts.root)
	home := runner.TelemetryHome()
	if artifact, err := attn.GlanceAt(home, facts.root); err == nil {
		facts.artifact = artifact
		facts.observedAfter = artifact.ObservedAfter(activity.LastObservedAt)
	}
	return facts
}

func applyAttnLoopJSON(state map[string]any, facts attnLoopFacts) {
	if !facts.inRepo {
		return
	}
	state["hooks"] = facts.hooks
	state["codex_hooks"] = facts.codexHooks
	if len(facts.agentHooks) > 0 {
		state["agent_hooks"] = facts.agentHooks
	}
	state["delivery"] = facts.delivery
	artifact := map[string]any{"present": facts.artifact.Present}
	if facts.artifact.Present {
		if facts.artifact.GeneratedAt != "" {
			artifact["generated_at"] = facts.artifact.GeneratedAt
		}
		if facts.artifact.EventKind != "" {
			artifact["event_kind"] = facts.artifact.EventKind
		}
		artifact["observed_after"] = facts.observedAfter
	}
	state["artifact"] = artifact
}

func writeAttnLoopText(b *strings.Builder, facts attnLoopFacts) {
	if !facts.inRepo {
		return
	}
	switch {
	case facts.hooks.Enabled:
		b.WriteString("  hooks     project .claude/settings.json enables oberth hooks\n")
	case len(facts.agentHooks) > 0:
		b.WriteString("  hooks     oberth init-hooks enabled (" + strings.Join(facts.agentHooks, ", ") + ")\n")
	case facts.hooks.Present:
		b.WriteString("  hooks     project .claude/settings.json does not enable oberth hooks\n")
	default:
		b.WriteString("  hooks     this project has no committed .claude/settings.json enabling oberth hooks\n")
	}
	switch {
	case facts.codexHooks.Enabled:
		b.WriteString("  codex     project .codex/hooks.json enables oberth hooks\n")
	case facts.codexHooks.Present:
		b.WriteString("  codex     project .codex/hooks.json does not enable oberth hooks\n")
	}
	if facts.delivery.Delivered > 0 || facts.delivery.Undelivered > 0 {
		b.WriteString(fmt.Sprintf("  delivery  %d note(s) delivered; %d still undelivered\n",
			facts.delivery.Delivered, facts.delivery.Undelivered))
	}
	if facts.artifact.Present {
		line := "  artifact  published"
		if facts.artifact.EventKind != "" {
			line += " " + facts.artifact.EventKind
		}
		if facts.artifact.GeneratedAt != "" {
			line += " at " + facts.artifact.GeneratedAt
		}
		if facts.observedAfter {
			line += "; an observation followed"
		} else {
			line += "; no observation followed (not an automatic assessment)"
		}
		b.WriteString(line + "\n")
	}
}

func attnLoopNext(facts attnLoopFacts, consent model.Resolved, activity model.ActivityMetric) string {
	if !consent.Enabled || consent.Reason != "" {
		return model.ReasonHint(consent.Reason)
	}
	if facts.inRepo && !facts.hooksWired() {
		return "run `oberth init-hooks --agent detected --global`; this command does not write hook files"
	}
	if facts.delivery.Undelivered > 0 {
		return "hook findings were not delivered into the current agent turn; model calls alone do not mean Attention helped"
	}
	if facts.artifact.Present && !facts.observedAfter {
		return "a published anomaly has no following observation; this command does not start one"
	}
	if activity.State == "no_session" {
		return "attach a task-scoped `oberth attn assess --follow --project <worktree> --task <summary> --authorize <fixed-options>`; no background session was started"
	}
	return ""
}

func writeQualityLedgerText(b *strings.Builder, report model.QualityReport) {
	if report.UniqueCases > 0 {
		if report.LabeledCases == 0 {
			fmt.Fprintf(b, "  labels    0 of %d cases have a person's decision, so this ledger cannot say whether Attention helped\n", report.UniqueCases)
		} else {
			fmt.Fprintf(b, "  labels    %d of %d cases have a person's decision\n", report.LabeledCases, report.UniqueCases)
		}
	}
	if report.Actions.Attempts > 0 {
		fmt.Fprintf(b, "  actions   %d follow-through attempts, %d succeeded\n", report.Actions.Attempts, report.Actions.Succeeded)
	} else if report.UniqueCases > 0 {
		b.WriteString("  actions   0 recorded follow-through attempts\n")
	}
	if len(report.StatusCounts) == 0 {
		return
	}
	order := []string{"continue", "human_required", "clear", "assessed", "unavailable", "error", "stale", "subscribed", "stopped"}
	seen := make(map[string]bool, len(order))
	var parts []string
	for _, status := range order {
		if n := report.StatusCounts[status]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", status, n))
			seen[status] = true
		}
	}
	var rest []string
	for status := range report.StatusCounts {
		if !seen[status] && report.StatusCounts[status] > 0 && publicQualityStatus(status) {
			rest = append(rest, status)
		}
	}
	sort.Strings(rest)
	for _, status := range rest {
		parts = append(parts, fmt.Sprintf("%s %d", status, report.StatusCounts[status]))
	}
	if len(parts) > 0 {
		fmt.Fprintf(b, "  results   %s\n", strings.Join(parts, " · "))
	}
	if len(report.UnavailableReasons) > 0 {
		keys := make([]string, 0, len(report.UnavailableReasons))
		for reason := range report.UnavailableReasons {
			if report.UnavailableReasons[reason] > 0 {
				keys = append(keys, reason)
			}
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, reason := range keys {
			parts = append(parts, fmt.Sprintf("%s %d", reason, report.UnavailableReasons[reason]))
		}
		fmt.Fprintf(b, "  unavailable reasons   %s\n", strings.Join(parts, " · "))
	}
}

func publicQualityStatus(status string) bool {
	switch status {
	case "clear", "continue", "human_required", "unavailable", "error", "stale", "subscribed", "stopped", "assessed":
		return true
	default:
		return false
	}
}

func attnStatusShowsFullQuality(cmd *cobra.Command) bool {
	return attnQualityFlag || cmd.Flags().Changed("since") || cmd.Flags().Changed("quality-project")
}

func attnLoopPipeline(loop attnLoopFacts, consent model.Resolved, notes map[string]any) string {
	return strings.Join([]string{
		attnNotesStep(notes),
		attnTriageStep(consent),
		attnHooksStep(loop),
	}, display.Dim(" ──▶ "))
}

func attnNotesStep(notes map[string]any) string {
	label := display.Bold("Notes") + " "
	if notes == nil {
		return display.GlyphIdle() + " " + label + display.Dim("none")
	}
	active, _ := notes["active"].(int)
	resolved, _ := notes["resolved"].(int)
	if active > 0 {
		return display.GlyphWarn() + " " + label + display.Yellow(fmt.Sprintf("%d open", active))
	}
	return display.GlyphOK() + " " + label + display.Green(fmt.Sprintf("%d resolved", resolved))
}

func attnTriageStep(consent model.Resolved) string {
	label := display.Bold("Triage") + " "
	switch {
	case consent.Enabled && consent.Reason == "":
		return display.GlyphOK() + " " + label + display.Green("on")
	case consent.Enabled:
		return display.GlyphWarn() + " " + label + display.Yellow("unavailable")
	default:
		return display.GlyphIdle() + " " + label + display.Dim("off")
	}
}

func attnHooksStep(loop attnLoopFacts) string {
	label := display.Bold("Hooks") + " "
	switch {
	case !loop.inRepo:
		return display.GlyphIdle() + " " + label + display.Dim("no worktree")
	case !loop.hooksWired():
		return display.GlyphIdle() + " " + label + display.Dim("not wired")
	case loop.delivery.Undelivered > 0:
		return display.GlyphWarn() + " " + label +
			display.Yellow(fmt.Sprintf("%d not consumed", loop.delivery.Undelivered))
	case loop.delivery.Delivered > 0:
		return display.GlyphOK() + " " + label +
			display.Green(fmt.Sprintf("%d delivered", loop.delivery.Delivered))
	default:
		return display.GlyphOK() + " " + label + display.Green("wired")
	}
}
