package cmd

// `oberth status` is the one screen a person and an agent both start from, so
// it also has to answer two questions the service rows cannot: is this worktree
// actually wired to the thing that reads it, and what is oberth doing for this
// checkout right now?
//
// Both answers are derived from facts that already exist — the runtime
// service's own status, the project's hook wiring, and the local notes
// document. Nothing here invents a counter, and nothing here writes: the bridge
// is a read, and its one bounded risk is a dial to a runtime service that is
// already running (never an autostart).

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
)

// statusBridgeRuntimeTimeout bounds how long the bridge waits for an already
// running runtime service. The READ must not become slower than the answer is
// worth: a runtime service that cannot answer in this window is treated as
// absent, which is a fact the reader can act on (`runtime service status`).
const statusBridgeRuntimeTimeout = 400 * time.Millisecond

// statusBridge is this worktree's communication state: the runtime service on
// one side, the coding agent's hooks and local Attention notes on the other.
//
// It is unexported and lives only on statusDocument's unexported field, so it
// can never reach the `--json` documents. The bridge is for the human screen;
// an agent reads the same facts from their own commands.
type statusBridge struct {
	// Runtime half.
	RuntimeOnline      bool
	RuntimePID         int
	RuntimeUptime      string
	RuntimeSubscribers int
	RuntimeScans       int64
	RuntimeLastScanAt  string
	// Scanner is "scanning", "parked", "direct" (no runtime service, this
	// process scanned) or "offline" (the look was disabled).
	Scanner string

	// Coding-agent half: hook wiring and note delivery counts.
	HooksPresent   bool
	HooksEnabled   bool
	HookConsumed   int
	HookUnconsumed int

	// Notes half: open work, how severe, and what has been resolved.
	NotesActive   int
	NotesResolved int
	NotesCritical int
	NotesHigh     int
}

// BridgeState is the one word for the whole link. The order is a decision, not
// a formality: active observation beats "ready", and an offline runtime service
// is offline whatever the hook settings say.
func (b *statusBridge) BridgeState() string {
	if b == nil || !b.RuntimeOnline {
		return "offline"
	}
	if b.RuntimeSubscribers > 0 {
		return "active"
	}
	if b.HooksEnabled {
		return "ready"
	}
	return "unwired"
}

// collectStatusBridge reads the link. It never autostarts a runtime service and
// never writes a file; a failure at any step leaves the corresponding facts at
// their zero value, which the printed line says in words rather than guessing.
func collectStatusBridge(ctx context.Context, doc statusDocument) *statusBridge {
	bridge := &statusBridge{Scanner: "direct"}
	bridge.collectRuntimeFacts(ctx)
	bridge.NotesActive = doc.notesSummary.Active
	bridge.NotesCritical = doc.notesSummary.Critical
	bridge.NotesHigh = doc.notesSummary.High
	if root := strings.TrimSpace(doc.Scope.Root); root != "" {
		bridge.collectAgentFacts(root)
	}
	return bridge
}

// collectRuntimeFacts dials a runtime service that is already listening. A
// missing one is not an error here: it is the offline fact the screen reports.
func (b *statusBridge) collectRuntimeFacts(ctx context.Context) {
	if noRuntimeServiceFlag {
		// The look was disabled, not attempted: "offline" is the honest word.
		b.Scanner = "offline"
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dialCtx, cancel := context.WithTimeout(ctx, statusBridgeRuntimeTimeout)
	defer cancel()
	conn, err := connectRunning(dialCtx)
	if err != nil {
		return
	}
	defer conn.Close()
	b.RuntimeOnline = true
	var status rpc.RuntimeServiceStatusResult
	if err := conn.Call(dialCtx, "runtime.service.status", rpc.Empty{}, &status); err != nil {
		// It answered the handshake but not the status read: online is a fact,
		// its scanner demand and counters are unknown. "direct" would claim
		// this process scanned, which it did not.
		b.Scanner = "unknown"
		return
	}
	b.RuntimePID = status.PID
	b.RuntimeUptime = status.Uptime
	b.RuntimeSubscribers = status.Subscribers
	b.RuntimeScans = status.Scans
	b.RuntimeLastScanAt = status.LastScanAt
	b.Scanner = scannerDemandState(status.Subscribers)
}

func repoHookConfigured(root string, agent agenthooks.AgentKind) (present, enabled bool) {
	path := agenthooks.HookPath(agent, root, agenthooks.ScopeRepo)
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return false, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return true, false
	}
	return true, agenthooks.InspectClaudeStyleHooks(string(data)).Complete()
}

func noteWasDelivered(note attnengine.Note) bool {
	return strings.TrimSpace(note.DeliveredAt) != "" || strings.TrimSpace(note.DeliveredRev) != ""
}

// collectAgentFacts reads hook wiring and local note delivery/resolution counts.
// Each reader treats its own failures as "no facts", so one missing file does
// not hide the others.
func (b *statusBridge) collectAgentFacts(root string) {
	checkout, inRepo := groups.Locate(root)
	if !inRepo {
		return
	}
	claudePresent, claudeEnabled := repoHookConfigured(checkout.Root, agenthooks.AgentClaude)
	codexPresent, codexEnabled := repoHookConfigured(checkout.Root, agenthooks.AgentCodex)
	anyAgentHooks := false
	if userHome, err := os.UserHomeDir(); err == nil {
		for _, p := range agenthooks.ProbeAgents(userHome, checkout.Root, "oberth") {
			if p.HookConfiguredGlobal || p.HookConfiguredRepo {
				anyAgentHooks = true
				break
			}
		}
	}
	b.HooksPresent = claudePresent || codexPresent || anyAgentHooks
	b.HooksEnabled = claudeEnabled || codexEnabled || anyAgentHooks

	store := attnengine.NoteStore{Home: paths.Dir()}
	doc, err := store.Load(checkout.Root)
	if err != nil {
		return
	}
	for _, note := range doc.Notes {
		if note.Status == attnengine.NoteResolved {
			b.NotesResolved++
		}
		if noteWasDelivered(note) {
			b.HookConsumed++
			continue
		}
		if note.Status != attnengine.NoteResolved {
			b.HookUnconsumed++
		}
	}
}

// linkLine is the one line that draws the chain:
//
//	Worktree ──●──▶ Runtime (scanning, 12 scans) ──●──▶ Agent (wired, 3 delivered)
//
// The glyph on each arrow is the state of that hop, and the words in the
// parentheses are the facts behind it. When a hop is down or unwired, the line
// carries the exact command that would fix it instead of an adjective.
func (b *statusBridge) linkLine() string {
	if b == nil {
		return display.Dim("not read")
	}
	runtimeState := display.GlyphErr()
	runtimeText := "Runtime (offline)"
	if b.RuntimeOnline {
		runtimeState = scannerGlyph(b.Scanner)
		runtimeText = fmt.Sprintf("Runtime (%s, %d %s)", b.Scanner, b.RuntimeScans, pluralWord(int(b.RuntimeScans), "scan"))
	}
	agentState, agentText := b.agentEnd()
	line := fmt.Sprintf("%s ──%s──▶ %s ──%s──▶ %s",
		"Worktree", runtimeState, runtimeText, agentState, agentText)
	if hint := b.nextHint(); hint != "" {
		line += " · " + hint
	}
	return line
}

// agentEnd is the right-hand end of the link: whether the agent's hooks are
// wired at all, and whether they have actually carried a finding.
func (b *statusBridge) agentEnd() (string, string) {
	state := "not wired"
	if b.HooksEnabled {
		state = "wired"
	}
	text := fmt.Sprintf("Agent (%s, %d delivered)", state, b.HookConsumed)
	switch {
	case b.HooksEnabled && b.HookConsumed > 0:
		return display.GlyphOK(), text
	case b.HooksEnabled:
		return display.GlyphWarn(), text
	default:
		return display.GlyphIdle(), text
	}
}

// nextHint names the one command that would close a broken hop, and stays empty
// while the link is doing its job.
func (b *statusBridge) nextHint() string {
	switch b.BridgeState() {
	case "offline":
		return "`oberth runtime service run -d` starts the runtime service"
	case "unwired":
		return "`oberth hooks install --agent detected --global` wires the agent"
	default:
		return ""
	}
}

// scannerGlyph is the scanner's glyph: a scanning runtime service is working,
// a parked one is idle by design.
func scannerGlyph(scanner string) string {
	if scanner == "scanning" {
		return display.GlyphOK()
	}
	return display.GlyphIdle()
}

// projectHelp is what oberth is doing for this worktree, as counts. Every field
// is read from the status document or from the bridge that already reads the
// real files — there is no separate tally here.
type projectHelp struct {
	Running       int
	Declared      int
	AutoPorts     int
	AdHocRuns     int
	Drifts        int
	Failures      int
	RootCauses    int
	NotesOpen     int
	NotesResolved int
	Delivered     int
}

// projectHelpSummary reduces the document to the counts the help line prints.
// It is a pure function of its argument, so the line and the JSON can never
// disagree about what the worktree contains.
func projectHelpSummary(doc statusDocument) projectHelp {
	help := projectHelp{
		Declared:      len(doc.Worktree.Services),
		NotesOpen:     doc.notesSummary.Active,
		NotesResolved: 0,
	}
	for _, svc := range doc.Worktree.Services {
		if svc.Running {
			help.Running++
		}
		if svc.PortAuto {
			help.AutoPorts++
		}
		if (svc.CodeChangedSinceStart != nil && *svc.CodeChangedSinceStart) ||
			(svc.ExecutableChangedSinceStart != nil && *svc.ExecutableChangedSinceStart) {
			help.Drifts++
		}
	}
	adHoc, _ := listenerAttribution(doc)
	help.AdHocRuns = len(adHoc)
	help.Failures = len(currentFailures(doc))
	if doc.Diagnosis != nil {
		help.RootCauses = len(doc.Diagnosis.RootCauses)
	}
	if doc.bridge != nil {
		help.NotesResolved = doc.bridge.NotesResolved
		help.Delivered = doc.bridge.HookConsumed
	}
	return help
}

// String is the help line. The counts that answer "is anything wrong" are
// always printed, including the zeros — a missing "0 failures" would read as
// "not checked". The optional ones (auto ports, ad-hoc runs, drifts) appear
// only when they exist, because their absence is the ordinary case.
func (h projectHelp) String() string {
	parts := []string{
		fmt.Sprintf("%d/%d services running", h.Running, h.Declared),
		fmt.Sprintf("%d %s", h.Failures, pluralWord(h.Failures, "failure")),
		fmt.Sprintf("%d %s", h.RootCauses, pluralWord(h.RootCauses, "root cause")),
	}
	if h.AutoPorts > 0 {
		parts = append(parts, fmt.Sprintf("%d auto %s", h.AutoPorts, pluralWord(h.AutoPorts, "port")))
	}
	if h.AdHocRuns > 0 {
		parts = append(parts, fmt.Sprintf("%d ad-hoc %s", h.AdHocRuns, pluralWord(h.AdHocRuns, "run")))
	}
	if h.Drifts > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", h.Drifts, pluralWord(h.Drifts, "drift")))
	}
	parts = append(parts,
		fmt.Sprintf("notes %d open / %d resolved", h.NotesOpen, h.NotesResolved),
		fmt.Sprintf("%d delivered", h.Delivered))
	return strings.Join(parts, " · ")
}

// Compact is the 80-column form of the help strip: it drops verbose labels so
// delivery counters stay visible instead of being clipped off the right edge of
// a narrow watch terminal.
func (h projectHelp) Compact() string {
	parts := []string{
		fmt.Sprintf("%d/%d running", h.Running, h.Declared),
		fmt.Sprintf("%d fail", h.Failures),
	}
	if h.RootCauses > 0 {
		parts = append(parts, fmt.Sprintf("%d root", h.RootCauses))
	}
	if h.Drifts > 0 {
		parts = append(parts, fmt.Sprintf("%d drift", h.Drifts))
	}
	parts = append(parts,
		fmt.Sprintf("notes %d/%d", h.NotesOpen, h.NotesResolved),
		fmt.Sprintf("%d delivered", h.Delivered))
	return strings.Join(parts, " · ")
}
