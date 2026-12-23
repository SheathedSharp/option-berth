package cmd

import (
	"context"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
)

// tuiPrompter is the minimal surface driven by multi-step terminal flows,
// backed by *terminal.Session in production and by a scripted fake in tests.
type tuiPrompter interface {
	Select(page terminal.Page, choices []terminal.Choice, initial int) (int, error)
	Input(page terminal.Page, label, initial string) (string, error)
	Secret(page terminal.Page, label string, hasStored bool) (string, error)
	Status(page terminal.Page, statusLine string)
	Spin(ctx context.Context, page terminal.Page, label string, work func(context.Context))
	Finish(page terminal.Page, body []string)
	Clear()
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
