package cmd

import (
	"context"

	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
)

type fakeTUIStep struct {
	kind   string // "select", "input", "secret"
	choice string // value to match in Select (or "" to pick index)
	index  int
	text   string
	err    error
}

type fakeTUIPrompter struct {
	steps    []fakeTUIStep
	pos      int
	pages    []terminal.Page
	statuses int
	spins    int
	finished int
	cleared  int
}

func (f *fakeTUIPrompter) next(kind string) fakeTUIStep {
	if f.pos >= len(f.steps) {
		return fakeTUIStep{kind: kind, err: terminal.ErrCancelled}
	}
	step := f.steps[f.pos]
	f.pos++
	return step
}

func (f *fakeTUIPrompter) Select(page terminal.Page, choices []terminal.Choice, initial int) (int, error) {
	f.pages = append(f.pages, page)
	step := f.next("select")
	if step.err != nil {
		return 0, step.err
	}
	if step.choice != "" {
		for i, c := range choices {
			if c.Value == step.choice {
				return i, nil
			}
		}
	}
	return step.index, nil
}

func (f *fakeTUIPrompter) Input(page terminal.Page, label, initial string) (string, error) {
	f.pages = append(f.pages, page)
	step := f.next("input")
	if step.err != nil {
		return "", step.err
	}
	return step.text, nil
}

func (f *fakeTUIPrompter) Secret(page terminal.Page, label string, hasStored bool) (string, error) {
	f.pages = append(f.pages, page)
	step := f.next("secret")
	if step.err != nil {
		return "", step.err
	}
	return step.text, nil
}

func (f *fakeTUIPrompter) Status(page terminal.Page, _ string) {
	f.pages = append(f.pages, page)
	f.statuses++
}

func (f *fakeTUIPrompter) Spin(ctx context.Context, page terminal.Page, _ string, work func(context.Context)) {
	f.pages = append(f.pages, page)
	f.spins++
	work(ctx)
}

func (f *fakeTUIPrompter) Finish(page terminal.Page, _ []string) {
	f.pages = append(f.pages, page)
	f.finished++
}

func (f *fakeTUIPrompter) Clear() { f.cleared++ }
