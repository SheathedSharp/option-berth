package cmd

// The interactive half of `oberth feedback report`: a person at a terminal
// walks through a framed, in-place TUI page (Issue -> Command -> Details)
// picking from the same fixed vocabulary the flags accept, with back
// navigation. It chooses inputs only — Build still validates every value, the
// daily limits still apply, and the exact report is still shown before
// anything leaves the machine.

import (
	"errors"
	"os"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/feedback"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
)

var feedbackWizardSteps = []string{"Issue", "Command", "Details"}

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

	ui.Clear()
	feedbackKindFlag = kind
	feedbackCommandFlag = command
	feedbackNoteFlag = note
	return nil
}
