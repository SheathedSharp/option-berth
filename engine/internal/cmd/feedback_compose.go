package cmd

// The interactive half of `oberth feedback report`: a person at a terminal
// walks through a framed, in-place TUI page (Issue -> Command -> Details ->
// Review) picking from the same fixed vocabulary the flags accept, with back
// navigation, an in-card preview of the exact redacted report, and first-class
// delivery options both with `gh` and without `gh` (browser link or a
// copy-ready prompt for the person's coding agent).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/feedback"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
)

var feedbackWizardSteps = []string{"Issue", "Command", "Details", "Review"}

type feedbackReviewAction int

const (
	feedbackActionCancel feedbackReviewAction = iota
	feedbackActionSubmitGH
	feedbackActionOpenBrowser
	feedbackActionAgentPrompt
	feedbackActionBack
)

// feedbackComposeApplies is the whole gate for the composer: a person at a
// terminal, no JSON, no --yes (which means "send exactly what I passed"), and
// at least one of the two required fields missing. `--dry-run` still counts as
// composing, because nothing is sent either way.
func feedbackComposeApplies() bool {
	if feedbackReportJSON || feedbackYesFlag || !terminal.Interactive() {
		return false
	}
	return strings.TrimSpace(feedbackKindFlag) == "" || strings.TrimSpace(feedbackCommandFlag) == ""
}

// composeFeedback fills the two required fields and, when the person has not
// already stated one, the note. Values already given as flags are never asked
// again.
func composeFeedback() error {
	return composeFeedbackWith(terminal.NewSession(os.Stderr))
}

func composeFeedbackWith(ui tuiPrompter) error {
	return composeFeedbackSession(ui, true)
}

// composeFeedbackSession runs the Issue -> Command -> Details steps inside ui.
// clearOnDone controls whether ui.Clear() is called when done (false when the
// caller continues into Step 4 Review in the same TUI session).
func composeFeedbackSession(ui tuiPrompter, clearOnDone bool) error {
	askKind := strings.TrimSpace(feedbackKindFlag) == ""
	askCommand := strings.TrimSpace(feedbackCommandFlag) == ""
	askNote := strings.TrimSpace(feedbackNoteFlag) == ""

	kind := strings.TrimSpace(feedbackKindFlag)
	command := strings.TrimSpace(feedbackCommandFlag)
	note := strings.TrimSpace(feedbackNoteFlag)

	type fbStep int
	const (
		fbKind fbStep = iota
		fbCommand
		fbNote
	)

	var order []fbStep
	if askKind {
		order = append(order, fbKind)
	}
	if askCommand {
		order = append(order, fbCommand)
	}
	if askNote {
		order = append(order, fbNote)
	}

	pos := 0
	for pos < len(order) {
		allowBack := pos > 0
		var summary []terminal.Field
		if kind != "" && order[pos] != fbKind {
			summary = append(summary, terminal.Field{Label: "issue", Value: kind})
		}
		if command != "" && order[pos] == fbNote {
			summary = append(summary, terminal.Field{Label: "command", Value: command})
		}

		switch order[pos] {
		case fbKind:
			options := feedback.KindOptions()
			choices := make([]terminal.Choice, 0, len(options))
			initial := 0
			for i, option := range options {
				if string(option.Kind) == kind {
					initial = i
				}
				choices = append(choices, terminal.Choice{
					Value: string(option.Kind), Label: string(option.Kind), Detail: option.Short,
				})
			}
			page := terminal.Page{
				Title:      "Report an issue",
				Subtitle:   "oberth feedback",
				Steps:      feedbackWizardSteps,
				ActiveStep: 0,
				Summary:    summary,
				Prompt:     "What went wrong?",
				Help:       "Redacted report only — exact text is shown before anything leaves this machine.",
				AllowBack:  allowBack,
			}
			picked, err := ui.Select(page, choices, initial)
			if errors.Is(err, terminal.ErrBack) {
				pos--
				continue
			}
			if err != nil {
				ui.Clear()
				return err
			}
			kind = choices[picked].Value
			pos++

		case fbCommand:
			names := feedback.CommandNames()
			choices := make([]terminal.Choice, 0, len(names))
			initial := 0
			for i, name := range names {
				if name == command {
					initial = i
				}
				choices = append(choices, terminal.Choice{Value: name, Label: name})
			}
			page := terminal.Page{
				Title:      "Report an issue",
				Subtitle:   "oberth feedback",
				Steps:      feedbackWizardSteps,
				ActiveStep: 1,
				Summary:    summary,
				Prompt:     "Which oberth command?",
				AllowBack:  allowBack,
			}
			picked, err := ui.Select(page, choices, initial)
			if errors.Is(err, terminal.ErrBack) {
				pos--
				continue
			}
			if err != nil {
				ui.Clear()
				return err
			}
			command = choices[picked].Value
			pos++

		case fbNote:
			page := terminal.Page{
				Title:      "Report an issue",
				Subtitle:   "oberth feedback",
				Steps:      feedbackWizardSteps,
				ActiveStep: 2,
				Summary:    summary,
				Prompt:     "What did you see? (optional)",
				Help:       "Press Enter to skip, or add one short sentence shown before sending.",
				AllowBack:  allowBack,
			}
			entered, err := ui.Input(page, "Note", note)
			if errors.Is(err, terminal.ErrBack) {
				pos--
				continue
			}
			if err != nil {
				ui.Clear()
				return err
			}
			note = entered
			pos++
		}
	}

	if clearOnDone {
		ui.Clear()
	}
	feedbackKindFlag = kind
	feedbackCommandFlag = command
	feedbackNoteFlag = note
	return nil
}

// promptFeedbackConsentTUI asks an interactive terminal user whether to enable
// redacted improvement reports instead of failing and forcing a second command.
func promptFeedbackConsentTUI(ui tuiPrompter) (bool, error) {
	page := terminal.Page{
		Title:    "Report an issue",
		Subtitle: "oberth feedback",
		Notice: &terminal.Notice{
			Kind:   terminal.NoticeInfo,
			Title:  "Improvement reports are currently off",
			Detail: "Reports include only version, platform, command, error code, and timing bucket — never paths, logs, manifests, or secrets.",
		},
		Prompt: "Enable redacted reports and continue?",
	}
	choices := []terminal.Choice{
		{Value: "enable", Label: "Enable & continue", Detail: "turn on improvement reports and compose now"},
		{Value: "cancel", Label: "Keep off", Detail: "exit without changing anything"},
	}
	picked, err := ui.Select(page, choices, 0)
	if err != nil {
		ui.Clear()
		return false, err
	}
	if choices[picked].Value != "enable" {
		ui.Clear()
		return false, nil
	}
	return true, nil
}

// reviewFeedbackReportWith renders Step 4 (Review) inside the framed TUI with
// the exact redacted title and summary so the person confirms inside the same
// screen instead of dropping out to a plain [y/N] prompt.
func reviewFeedbackReportWith(
	ui tuiPrompter,
	report feedback.Report,
	account feedback.GHAccount,
	allowBack bool,
) (feedbackReviewAction, error) {
	summary := []terminal.Field{
		{Label: "title", Value: report.Title()},
		{Label: "target", Value: feedback.DefaultRepo},
	}
	if report.Note != "" {
		summary = append(summary, terminal.Field{Label: "note", Value: report.Note})
	}
	if report.ErrorCode != "" {
		summary = append(summary, terminal.Field{Label: "error", Value: report.ErrorCode})
	}

	var notice *terminal.Notice
	var choices []terminal.Choice
	if account.AttemptsGH() {
		who := "your gh account"
		if account.Account != "" {
			who = "gh @" + account.Account
		}
		notice = &terminal.Notice{
			Kind:   terminal.NoticeOK,
			Title:  "Ready to file via " + who,
			Detail: "Redacted only: no paths, logs, manifest content, or environment variables.",
		}
		choices = []terminal.Choice{
			{Value: "gh", Label: "Submit via gh", Detail: "file this redacted issue now"},
			{Value: "cancel", Label: "Cancel", Detail: "send nothing"},
		}
	} else {
		notice = &terminal.Notice{
			Kind:   terminal.NoticeInfo,
			Title:  "No GitHub CLI (gh) — pick how to file",
			Detail: "Open a prefilled GitHub issue in your browser, or grab a copy-ready prompt for your coding agent.",
		}
		choices = []terminal.Choice{
			{Value: "open", Label: "Open in browser", Detail: "open the prefilled GitHub issue page"},
			{Value: "agent", Label: "Coding agent prompt", Detail: "print & copy a ready prompt for Claude/Codex/Cursor"},
			{Value: "cancel", Label: "Cancel", Detail: "send nothing"},
		}
	}

	page := terminal.Page{
		Title:      "Report an issue",
		Subtitle:   "oberth feedback",
		Steps:      feedbackWizardSteps,
		ActiveStep: 3,
		Summary:    summary,
		Notice:     notice,
		Prompt:     "Confirm redacted report",
		AllowBack:  allowBack,
	}
	picked, err := ui.Select(page, choices, 0)
	if errors.Is(err, terminal.ErrBack) {
		return feedbackActionBack, nil
	}
	if err != nil {
		ui.Clear()
		return feedbackActionCancel, err
	}
	switch choices[picked].Value {
	case "gh":
		return feedbackActionSubmitGH, nil
	case "open":
		return feedbackActionOpenBrowser, nil
	case "agent":
		return feedbackActionAgentPrompt, nil
	default:
		ui.Clear()
		return feedbackActionCancel, nil
	}
}

// feedbackCodingAgentPrompt formats a concise, ready-to-paste prompt so a user
// without `gh` can hand the redacted report straight to their coding agent.
func feedbackCodingAgentPrompt(url string, report feedback.Report) string {
	return fmt.Sprintf(
		"Help me file this redacted option-berth bug report to %s (title: %q). Prefilled GitHub issue URL: %s",
		feedback.DefaultRepo,
		report.Title(),
		url,
	)
}

// copyToClipboard makes a bounded best-effort attempt to copy text to the OS
// clipboard when an interactive user asks for the coding-agent prompt.
func copyToClipboard(text string) bool {
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name = "pbcopy"
	case "linux":
		if _, err := exec.LookPath("wl-copy"); err == nil {
			name = "wl-copy"
		} else if _, err := exec.LookPath("xclip"); err == nil {
			name = "xclip"
			args = []string{"-selection", "clipboard"}
		} else if _, err := exec.LookPath("xsel"); err == nil {
			name = "xsel"
			args = []string{"--clipboard", "--input"}
		}
	}
	if name == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	c.Stdin = strings.NewReader(text)
	return c.Run() == nil
}
