package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/doctor"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func TestCLIDisplayHintTranslatesOutsideHomeFlag(t *testing.T) {
	got := cliDisplayHint("pass allow_outside_home: true to start commands outside your home directory")
	if got != "oberth up --allow-outside-home" {
		t.Fatalf("cliDisplayHint = %q, want CLI flag", got)
	}
	if keep := cliDisplayHint("oberth logs api --once"); keep != "oberth logs api --once" {
		t.Fatalf("cliDisplayHint changed unrelated hint: %q", keep)
	}
}

func TestMissingConfigErrorUsesActiveCommandVerb(t *testing.T) {
	prev := activeCommandPath
	t.Cleanup(func() { activeCommandPath = prev })

	activeCommandPath = "oberth down"
	err := missingConfigError(groups.NewIndex(), t.TempDir())
	_, _, hint := describe(err)
	if !strings.Contains(hint, "`oberth down <project>`") {
		t.Fatalf("hint = %q, want `oberth down <project>`", hint)
	}
}

func TestUpLiveProgressRedrawsAndClearsInPlace(t *testing.T) {
	var buf bytes.Buffer
	live := newUpLiveProgress(&buf)
	live.SetHeader("waiting for services to be ready…")
	live.Update(rpc.GroupsStartChunk{Service: "api", Phase: "spawning", ElapsedMS: 120})
	live.Update(rpc.GroupsStartChunk{Service: "web", Phase: "waiting_dependency", WaitingOn: []string{"api"}})
	live.Clear()

	out := buf.String()
	for _, want := range []string{"waiting for services to be ready…", "api", "spawning", "web", "waiting on api", "\033["} {
		if !strings.Contains(out, want) {
			t.Errorf("live progress output missing %q:\n%q", want, out)
		}
	}
	if live.drawn != 0 {
		t.Fatalf("drawn = %d after Clear, want 0", live.drawn)
	}
}

func TestStatusHeadUsesCompactSummaryForObservableNarrowLsof(t *testing.T) {
	noColor(t)
	doc := statusDocument{
		Worktree: state.Group{Name: "demo", Branch: "main"},
		Observation: &rpc.ObservationStatus{
			State:  string(ports.ObservationObservable),
			Source: "lsof",
			Detail: "the listener table was read with lsof, which cannot see sockets owned by other users and reports a dual-stack wildcard socket under one address family only; a port missing from it is unknown, not free",
		},
	}
	out := captureStdout(t, func() { printStatusHead(doc) })
	if !strings.Contains(out, "limited · current-user listeners only (lsof)") {
		t.Fatalf("expected compact narrow lsof summary, got:\n%s", out)
	}
	if strings.Contains(out, "dual-stack wildcard") {
		t.Fatalf("expected long lsof essay to stay off human status header, got:\n%s", out)
	}
}

func TestRenderDoctorDropsLongFixOntoIndentedLine(t *testing.T) {
	restore := display.NoColor
	display.NoColor = true
	t.Cleanup(func() { display.NoColor = restore })

	report := rpc.RuntimeServiceDoctorResult{
		OK: true,
		Checks: []rpc.DoctorCheck{
			{
				ID:      "agent_integration",
				Status:  doctor.StatusWarn,
				Summary: "this worktree has oberth.yaml but its agent instructions do not mention oberth",
				Fix:     "paste the section from docs/integrations.md into AGENTS.md or CLAUDE.md, so an agent starts with status/up/down instead of nohup and manual kills",
			},
		},
	}
	var out bytes.Buffer
	renderDoctor(&out, report)
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected fix hint on its own indented line, got:\n%s", out.String())
	}
	if strings.Contains(lines[0], "→") {
		t.Fatalf("long fix should not stay inline on line 0:\n%s", out.String())
	}
	if !strings.HasPrefix(lines[1], "        → ") {
		t.Fatalf("line 1 = %q, want indented fix line", lines[1])
	}
}
