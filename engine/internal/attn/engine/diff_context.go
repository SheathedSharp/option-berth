package attnengine

import (
	"bytes"
	"context"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn/model"
)

const (
	diffExtractTimeout = 400 * time.Millisecond
	diffMaxReadBytes   = 8192
	maxDiffSymbols     = 24
)

// diffIdentRe matches structured code/schema/config identifiers such as
// snake_case fields (`receipt_template`), SCREAMING_SNAKE env/error keys
// (`E_KEY_POLICY_DRIFT`), or camelCase identifiers (`currencyCode`), while
// ignoring short generic words.
var diffIdentRe = regexp.MustCompile(`\b(?:[A-Z][A-Z0-9_]{3,}|[a-z][a-z0-9]*(?:_[a-z0-9]+)+|[a-z][a-z0-9]*[A-Z][A-Za-z0-9]{2,})\b`)

var commonStopTokens = map[string]bool{
	"true": true, "false": true, "null": true, "none": true, "return": true,
	"import": true, "export": true, "const": true, "func": true, "struct": true,
	"class": true, "async": true, "await": true, "error": true, "string": true,
	"context": true, "Context": true, "testing": true,
}

// ExtractSemanticDiffTokens reads a bounded, read-only `git diff -U0` in root
// (optionally narrowed to touchedFiles) and returns redacted high-signal
// changed identifier tokens for the optional `attn` semantic decision model.
//
// This never runs on the hook hot path or when `attn` model triage is off.
// Failures or non-git directories silently return nil.
func ExtractSemanticDiffTokens(ctx context.Context, root string, touchedFiles []string) []string {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, diffExtractTimeout)
	defer cancel()

	args := []string{"-C", root, "diff", "--no-color", "-U0"}
	if len(touchedFiles) > 0 {
		args = append(args, "--")
		for _, f := range touchedFiles {
			f = strings.TrimSpace(f)
			if f != "" && !strings.HasPrefix(f, "-") {
				args = append(args, f)
			}
		}
	}
	cmd := exec.CommandContext(runCtx, "git", args...)
	var out bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &out, remaining: diffMaxReadBytes}
	if err := cmd.Run(); err != nil && out.Len() == 0 {
		return nil
	}
	return parseSemanticDiffTokens(out.String(), maxDiffSymbols)
}

func parseSemanticDiffTokens(diffText string, limit int) []string {
	if strings.TrimSpace(diffText) == "" {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, raw := range strings.Split(diffText, "\n") {
		if len(raw) < 2 {
			continue
		}
		if (raw[0] != '+' && raw[0] != '-') || strings.HasPrefix(raw, "+++") || strings.HasPrefix(raw, "---") {
			continue
		}
		line := model.RedactLine(raw[1:])
		for _, tok := range diffIdentRe.FindAllString(line, -1) {
			if len(tok) < 4 || len(tok) > 64 || commonStopTokens[tok] {
				continue
			}
			// Never leak secret-like assignment values or redacted placeholders.
			lower := strings.ToLower(tok)
			if strings.Contains(lower, "secret") || strings.Contains(lower, "password") || strings.Contains(lower, "token") && len(tok) > 28 {
				continue
			}
			if seen[tok] {
				continue
			}
			seen[tok] = true
			out = append(out, tok)
			if limit > 0 && len(out) >= limit {
				sort.Strings(out)
				return out
			}
		}
	}
	sort.Strings(out)
	return out
}

type limitedWriter struct {
	w         *bytes.Buffer
	remaining int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.remaining <= 0 {
		return len(p), nil
	}
	if len(p) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.w.Write(p)
	l.remaining -= n
	return len(p), err
}
