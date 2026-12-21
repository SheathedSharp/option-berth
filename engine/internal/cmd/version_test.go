package cmd

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/impact"
	"github.com/sheathedsharp/option-berth/engine/internal/versioncheck"
)

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func TestVersionJSONCarriesBuildIdentity(t *testing.T) {
	previous := versionJSONFlag
	versionJSONFlag = true
	t.Cleanup(func() { versionJSONFlag = previous })

	out := captureStdout(t, func() {
		if err := versionRun(testCommand(), nil); err != nil {
			t.Fatalf("versionRun: %v", err)
		}
	})

	var got versionDocument
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &got); err != nil {
		t.Fatalf("version JSON: %v\n%s", err, out)
	}
	if got.Version == "" || got.Platform == "" {
		t.Fatalf("version document = %+v, want version and platform", got)
	}
}

func TestRootShortVersionFlag(t *testing.T) {
	previous := versionFlag
	versionFlag = true
	t.Cleanup(func() { versionFlag = previous })

	out := captureStdout(t, func() {
		if err := rootCmd.RunE(rootCmd, nil); err != nil {
			t.Fatalf("root version: %v", err)
		}
	})
	got := strings.TrimSpace(out)
	if got == "" || strings.Contains(got, "commit") || strings.Contains(got, "built") {
		t.Fatalf("short version output = %q, want only the CLI version", got)
	}
}

// The first screen is where the brand shows up, so the mark has to be the real
// one. markRail and markToken are generated (mark_gen.go) from the client's
// geometry, and a regeneration that came out empty or misshapen would otherwise
// ship silently.
func TestWelcomeShowsTheBrandMarkBesideTheWordmark(t *testing.T) {
	restore := display.NoColor
	display.NoColor = true
	t.Cleanup(func() { display.NoColor = restore })

	// paintMarkRow reads a cell's shape from the same column in both layers, so
	// the generator has to keep them the same shape. If it ever stops, the
	// colour would land on the wrong cells rather than fail loudly.
	rail := strings.Split(strings.TrimSuffix(markRail, "\n"), "\n")
	token := strings.Split(strings.TrimSuffix(markToken, "\n"), "\n")
	if len(rail) != len(token) {
		t.Fatalf("mark layers have %d and %d rows, want the same", len(rail), len(token))
	}
	mark := make([]string, len(rail))
	for i := range rail {
		if r, tk := []rune(rail[i]), []rune(token[i]); len(r) != len(tk) {
			t.Fatalf("mark row %d is %d and %d cells wide, want the same", i, len(r), len(tk))
		}
		mark[i] = strings.TrimRight(paintMarkRow(rail[i], token[i]), " ")
	}
	if len(mark) < 2 || strings.TrimSpace(strings.Join(mark, "")) == "" {
		t.Fatalf("mark = %q, want a multi-row mark", mark)
	}

	var buf bytes.Buffer
	printWelcome(&buf, welcomeSnapshot{Version: versioncheck.State{Current: "v1.1.2"}})
	lines := strings.Split(buf.String(), "\n")
	if len(lines) < len(mark) {
		t.Fatalf("welcome has %d rows, want at least the %d mark rows", len(lines), len(mark))
	}
	width := 0
	for _, row := range mark {
		if w := display.DisplayWidth(row); w > width {
			width = w
		}
	}
	for i, row := range mark {
		if !strings.HasPrefix(lines[i], "  "+row) {
			t.Errorf("welcome row %d = %q, want mark row %q on the two-space margin",
				i, lines[i], row)
		}
	}
	// The wordmark and the tagline sit beside the mark, not under it: they
	// start in the column just past the mark's widest row.
	for i, want := range append([]string{wordmark}, taglineLines...) {
		prefix := "  " + display.PadDisplay(mark[i], width) + "   "
		if !strings.HasPrefix(lines[i], prefix) || !strings.HasSuffix(lines[i], want) {
			t.Errorf("welcome row %d = %q, want %q in the column after the mark",
				i, lines[i], want)
		}
	}
}

// The mark is drawn in the brand's two colours — rails in ink/paper, capsule in
// terracotta. Painting it in one colour is what made the capsule read as a
// third blob beside the two rail caps, so which layer owns a cell is the point.
// Whichever colours the terminal ends up with, the glyphs must not move.
func TestMarkLayersPaintEveryCellExactlyOnce(t *testing.T) {
	rail := strings.Split(strings.TrimSuffix(markRail, "\n"), "\n")
	token := strings.Split(strings.TrimSuffix(markToken, "\n"), "\n")
	if len(rail) != len(token) {
		t.Fatalf("mark layers have %d and %d rows, want the same", len(rail), len(token))
	}
	var sawRail, sawToken bool
	for i := range rail {
		r, tk := []rune(rail[i]), []rune(token[i])
		if len(r) != len(tk) {
			t.Fatalf("mark row %d is %d and %d cells wide, want the same", i, len(r), len(tk))
		}
		merged := make([]rune, len(r))
		for j := range r {
			switch {
			case r[j] != ' ' && tk[j] != ' ':
				t.Fatalf("mark row %d cell %d is claimed by both layers", i, j)
			case r[j] != ' ':
				merged[j], sawRail = r[j], true
			case tk[j] != ' ':
				merged[j], sawToken = tk[j], true
			default:
				merged[j] = ' '
			}
		}
		if got := ansiEscape.ReplaceAllString(paintMarkRow(rail[i], token[i]), ""); got != string(merged) {
			t.Errorf("painted row %d = %q, want the mark %q", i, got, string(merged))
		}
	}
	if !sawRail || !sawToken {
		t.Fatalf("mark has rail=%v token=%v, want both shapes present", sawRail, sawToken)
	}
}

// The bare `oberth` screen is a human cockpit, not a manual or a list of
// agent-owned service commands: it shows live local status, verified agent
// assists & estimated savings, the human CLI commands, and what the coding
// agent drives automatically via MCP and hooks.
func TestPrintWelcomeShowsHumanCockpitAndAgentSplit(t *testing.T) {
	restore := display.NoColor
	display.NoColor = true
	t.Cleanup(func() { display.NoColor = restore })

	var buf bytes.Buffer
	printWelcome(&buf, welcomeSnapshot{
		Version:         versioncheck.State{Current: "v4.0.1", Latest: "v4.0.1"},
		RuntimeOnline:   true,
		RuntimePID:      4242,
		RuntimeUptime:   "2h15m",
		WiredAgents:     []string{"claude", "codex"},
		ActiveWorktrees: 2,
		ActiveServices:  5,
		Impact: impact.Summary{
			Enabled: true,
			Measured: impact.MeasuredStats{
				InstalledSince: "2026-12-10",
				AgentAssists:   24,
				ByChannel:      map[string]int{"mcp": 18, "hook": 6},
			},
			Estimated: impact.EstimatedStats{
				Model:        "evidence-driven",
				TokensSaved:  98000,
				StepsSaved:   42,
				SecondsSaved: 360,
			},
		},
	})
	out := buf.String()

	for _, want := range []string{
		"Status:",
		"running (pid 4242 · up 2h15m)",
		"claude, codex",
		"2 active · 5 services running",
		"24 agent assists since 2026-12-10",
		"~98.0K tokens",
		"~42 steps",
		"~6m saved",
		"For you (human CLI):",
		"oberth hooks", "oberth init", "oberth worktrees", "oberth status -w", "oberth stats", "oberth doctor",
		"Handled by your coding agent:",
		"oberth mcp", "oberth --help",
		"Local service runtime for coding agents",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("welcome is missing %q:\n%s", want, out)
		}
	}
	// The human signpost column lines up: every description starts at the same cell.
	lines := strings.Split(out, "\n")
	desc := -1
	for _, l := range lines {
		if !strings.HasPrefix(l, "    oberth ") {
			continue
		}
		// Find where two consecutive spaces separate command from description.
		idx := strings.Index(l[4:], "  ")
		if idx < 0 {
			continue
		}
		pos := 4 + idx
		for pos < len(l) && l[pos] == ' ' {
			pos++
		}
		if desc == -1 {
			desc = pos
		} else if desc != pos {
			t.Fatalf("description column drifted between rows:\n%s", out)
		}
	}
	// Bare `oberth` is not the grouped manual and does not clutter the front
	// screen with agent-driven verbs or optional model triage.
	for _, gone := range []string{"Observe:", "Operate:", "Usage:", "Flags:", "oberth attn", "oberth feedback report"} {
		if strings.Contains(out, gone) {
			t.Errorf("welcome should not carry %q:\n%s", gone, out)
		}
	}
}

func TestPrintWelcomeCompactModeOmitsCommandSignpost(t *testing.T) {
	restore := display.NoColor
	display.NoColor = true
	t.Cleanup(func() { display.NoColor = restore })

	var buf bytes.Buffer
	printWelcome(&buf, welcomeSnapshot{
		Version: versioncheck.State{Current: "v4.0.1", Latest: "v4.0.1"},
		Compact: true,
	})
	out := buf.String()
	if !strings.Contains(out, "Status:") {
		t.Fatalf("compact welcome missing Status:\n%s", out)
	}
	if strings.Contains(out, "For you (human CLI):") {
		t.Fatalf("compact welcome should omit command signpost:\n%s", out)
	}
}

func TestPrintWelcomeZeroImpactMatchesAgentWiring(t *testing.T) {
	restore := display.NoColor
	display.NoColor = true
	t.Cleanup(func() { display.NoColor = restore })

	var wired bytes.Buffer
	printWelcome(&wired, welcomeSnapshot{
		Version:     versioncheck.State{Current: "v4.1.0"},
		WiredAgents: []string{"claude", "codex"},
	})
	if strings.Contains(wired.String(), "connect an agent with `oberth hooks`") {
		t.Fatalf("wired welcome should not tell user to connect an agent:\n%s", wired.String())
	}
	if !strings.Contains(wired.String(), "starts counting once an agent runs oberth") {
		t.Fatalf("wired welcome missing zero-assist copy:\n%s", wired.String())
	}

	var unwired bytes.Buffer
	printWelcome(&unwired, welcomeSnapshot{
		Version: versioncheck.State{Current: "v4.1.0"},
	})
	if !strings.Contains(unwired.String(), "connect an agent with `oberth hooks`") {
		t.Fatalf("unwired welcome missing hooks hint:\n%s", unwired.String())
	}
}

// The signpost says which build is running, and — only when a check actually
// succeeded — whether that build is behind the published release. An unknown
// answer must not read as "latest", and an older release must put the upgrade
// path at the bottom where the reader looks after the commands.
func TestWelcomeVersionLineAndUpgradeHint(t *testing.T) {
	restore := display.NoColor
	display.NoColor = true
	t.Cleanup(func() { display.NoColor = restore })

	for _, test := range []struct {
		name   string
		state  versioncheck.State
		want   []string
		absent []string
	}{
		{
			name:   "same build is the latest",
			state:  versioncheck.State{Current: "v1.1.2", Latest: "v1.1.2"},
			want:   []string{"v1.1.2 (latest)"},
			absent: []string{"latest version", "Upgrade to"},
		},
		{
			name:  "newer release carries the upgrade path",
			state: versioncheck.State{Current: "v1.1.2", Latest: "v1.2.0"},
			want: []string{
				"v1.1.2 (latest version v1.2.0)",
				"Upgrade to v1.2.0:",
				"oberth runtime service restart",
			},
			absent: []string{"(latest)"},
		},
		{
			// An unknown answer is not "latest", and it is not silence either:
			// the reader who came here for the version is told that the check
			// failed and which command answers it.
			name: "a failed check says the check is unavailable",
			state: versioncheck.State{
				Current: "v1.1.2", Error: "context deadline exceeded", Failure: versioncheck.FailureTimeout,
			},
			want:   []string{"v1.1.2", "(update check unavailable — oberth version --check)"},
			absent: []string{"(latest", "Upgrade to"},
		},
		{
			name:   "a build ahead of the feed is not told to downgrade",
			state:  versioncheck.State{Current: "v1.2.0", Latest: "v1.1.2"},
			want:   []string{"v1.2.0"},
			absent: []string{"(latest", "Upgrade to", "unavailable"},
		},
		{
			// No check ran at all — no terminal, opted out, or a development
			// build. There is nothing to report, so nothing is said.
			name:   "development build is not compared",
			state:  versioncheck.State{Current: "dev"},
			want:   []string{"dev"},
			absent: []string{"(latest", "Upgrade to", "unavailable"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var buf bytes.Buffer
			printWelcome(&buf, welcomeSnapshot{Version: test.state})
			out := buf.String()
			for _, want := range test.want {
				if !strings.Contains(out, want) {
					t.Errorf("welcome is missing %q:\n%s", want, out)
				}
			}
			for _, absent := range test.absent {
				if strings.Contains(out, absent) {
					t.Errorf("welcome should not carry %q:\n%s", absent, out)
				}
			}
		})
	}
}

func TestVersionDocumentCarriesLatestOnlyWhenChecked(t *testing.T) {
	if plain := versionDocumentFor(nil); plain.Latest != nil {
		t.Fatalf("plain version document has latest = %+v, want nil", plain.Latest)
	}

	checked := versionDocumentFor(&versioncheck.State{
		Current:   "v1.1.2",
		Latest:    "v1.2.0",
		CheckedAt: time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC),
	})
	data, err := json.Marshal(checked)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Latest struct {
			Version         string `json:"version"`
			CheckedAt       string `json:"checked_at"`
			UpdateAvailable bool   `json:"update_available"`
		} `json:"latest"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("version JSON: %v\n%s", err, data)
	}
	if got.Latest.Version != "v1.2.0" || got.Latest.CheckedAt != "2026-10-29T08:00:00Z" {
		t.Errorf("latest = %+v, want the checked release and its UTC time", got.Latest)
	}
	if !got.Latest.UpdateAvailable {
		t.Errorf("update_available = false, want true for v1.1.2 against v1.2.0")
	}
}

func TestLatestLineDistinguishesStates(t *testing.T) {
	restore := display.NoColor
	display.NoColor = true
	t.Cleanup(func() { display.NoColor = restore })

	for _, test := range []struct {
		name  string
		state versioncheck.State
		want  string
	}{
		{"same", versioncheck.State{Current: "v1.1.2", Latest: "v1.1.2"}, "latest v1.1.2 (up to date)"},
		{"behind", versioncheck.State{Current: "v1.1.2", Latest: "v1.2.0"}, "latest v1.2.0 (update available)"},
		{"ahead", versioncheck.State{Current: "v1.2.0", Latest: "v1.1.2"}, "latest v1.1.2 (this build is newer)"},
		{"unknown", versioncheck.State{Current: "dev", Latest: "v1.2.0"}, "latest v1.2.0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := latestLine(test.state); got != test.want {
				t.Fatalf("latestLine = %q, want %q", got, test.want)
			}
		})
	}
}

// A failed explicit check is reported, never turned into an answer, and the
// code says which failure it was: our own budget running out is a timeout,
// everything else is the generic internal failure.
func TestCheckFailureCodeFollowsTheRecordedKind(t *testing.T) {
	for _, test := range []struct {
		name  string
		state versioncheck.State
		want  string
	}{
		{"our own deadline", versioncheck.State{Error: "context deadline exceeded", Failure: versioncheck.FailureTimeout}, "timeout"},
		{"unreachable feed", versioncheck.State{Error: "dial tcp: connection refused", Failure: versioncheck.FailureUnreachable}, "internal"},
		{"unusable answer", versioncheck.State{Error: "release API returned 500", Failure: versioncheck.FailureProtocol}, "internal"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := checkFailureCode(test.state); got != test.want {
				t.Fatalf("checkFailureCode(%+v) = %q, want %q", test.state, got, test.want)
			}
		})
	}
}

func TestUpgradeCommandMatchesPlatform(t *testing.T) {
	for _, test := range []struct {
		goos string
		want string
	}{
		{"darwin", "install.sh"},
		{"linux", "install.sh"},
		{"windows", "install.ps1"},
	} {
		if got := upgradeCommand(test.goos); !strings.Contains(got, test.want) {
			t.Errorf("upgradeCommand(%q) = %q, want %q", test.goos, got, test.want)
		}
	}
	if got := upgradeCommandForBinary("darwin", "/opt/homebrew/Cellar/option-berth/4.0.1/bin/oberth"); got != "brew upgrade option-berth" {
		t.Errorf("homebrew darwin upgrade = %q, want brew upgrade option-berth", got)
	}
	if got := upgradeCommandForBinary("darwin", "/Users/alice/.local/bin/oberth"); !strings.Contains(got, "install.sh") {
		t.Errorf("local darwin upgrade = %q, want install.sh", got)
	}
}
