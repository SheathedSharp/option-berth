package cmd

// `oberth status --watch` is the live form of the same read: the services, the
// runtime service, and the agent's hook link on one screen, with a carrier
// pigeon drawing whichever of them is moving.
//
// Everything on the screen comes from the status document the command already
// builds, plus a small ring of transitions this watch session actually
// observed. There is no second source of state and no cache: a refresh is one
// status read with mark=false, so watching never moves the anchor an agent set
// for its next comparison.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/terminal"
	"github.com/spf13/cobra"
)

const (
	// statusWatchMinInterval is the fastest refresh the flag accepts. Each
	// refresh is a full status read (git, the listener table, the optional code
	// facts); going faster than this buys flicker, not facts.
	statusWatchMinInterval = 250 * time.Millisecond
	// statusWatchFrameInterval is the animation tick. It only redraws while the
	// bird is flying or alerting, so an idle screen costs one timer.
	statusWatchFrameInterval = 180 * time.Millisecond
	// statusWatchFeedSize is the bounded ring of transitions this session keeps.
	// Five is enough to explain "what just happened" without becoming a log.
	statusWatchFeedSize = 5
	// statusWatchFeedShown is how many of them the frame prints.
	statusWatchFeedShown = 4
	// statusWatchActivityWindow is how long an observed transition keeps the
	// bird flying: the flight is evidence of recent movement, not a mood.
	statusWatchActivityWindow = 4 * time.Second
	// statusWatchServiceCap and statusWatchCauseCap keep one frame inside a
	// normal terminal. The full lists are one `oberth status` away.
	statusWatchServiceCap = 10
	statusWatchCauseCap   = 3
	statusWatchFailureCap = 2
)

// The three screen-control sequences the interactive dashboard owns. They are
// entered and left as a pair, and the leave is deferred, so a crash mid-frame
// still hands the terminal back.
const (
	watchEnterScreen = "\033[?1049h\033[?25l"
	watchLeaveScreen = "\033[?25h\033[?1049l"
	watchHome        = "\033[H\033[2J"
)

// validateStatusWatchFlags is the flag contract. A watch frame is a human view,
// so it cannot be combined with a machine document; an interval only means
// something with --watch; and a refresh faster than the minimum is refused
// rather than silently clamped.
func validateStatusWatchFlags(cmd *cobra.Command) error {
	if statusWatchFlag {
		if statusJSONFlag {
			return usageError{errors.New(
				"--watch is a live human view and cannot be combined with --json; use `oberth status --json` for one machine-readable read")}
		}
		if statusIntervalFlag < statusWatchMinInterval {
			return usageError{fmt.Errorf("--interval must be at least %s", statusWatchMinInterval)}
		}
		return nil
	}
	if cmd.Flags().Changed("interval") {
		return usageError{errors.New("--interval is only used with --watch")}
	}
	return nil
}

// statusWatch is the production entry point: a signal-aware context, the real
// status read with mark=false, and whichever renderer this stdout supports.
func statusWatch(cmd *cobra.Command, dir string) error {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	source := func(ctx context.Context) (statusDocument, error) {
		doc, err := buildStatusDocument(ctx, dir, false, statusOnlyFlag)
		if err != nil {
			return statusDocument{}, err
		}
		if err := scopeStatusDocument(&doc, statusOnlyFlag); err != nil {
			return statusDocument{}, err
		}
		doc.bridge = collectStatusBridge(ctx, doc)
		return doc, nil
	}
	return runStatusWatch(ctx, os.Stdout, source, statusWatchOptions{
		Interval:    statusIntervalFlag,
		Interactive: isTerminalStdout() && terminal.Interactive(),
		Width:       0,
	})
}

// watchTerminalWidth is the drawable column count, with the documented fallback
// for a terminal that will not say (and for every Windows build).
func watchTerminalWidth() int {
	if width := terminal.Width(); width > 0 {
		return width
	}
	return 80
}

// watchSource is one read of the document the dashboard draws.
type watchSource func(context.Context) (statusDocument, error)

// statusWatchOptions is everything the loop needs that a test wants to control.
type statusWatchOptions struct {
	Interval      time.Duration
	Interactive   bool
	Width         int
	FrameInterval time.Duration
	Now           func() time.Time
}

// watchEvent is one transition this session observed, stamped when it was seen.
type watchEvent struct {
	At   time.Time
	Text string
}

// watchTracker keeps the bounded ring of transitions. It compares two real
// documents; nothing is added that the documents do not differ in.
type watchTracker struct {
	limit int
	last  statusDocument
	have  bool
	feed  []watchEvent
}

// observe records what changed between the previous read and this one. The
// first read is the baseline, not a change.
func (w *watchTracker) observe(doc statusDocument, at time.Time) {
	previous, had := w.last, w.have
	w.last, w.have = doc, true
	if !had {
		return
	}
	for _, text := range watchTransitions(previous, doc) {
		w.feed = append(w.feed, watchEvent{At: at, Text: text})
	}
	if w.limit > 0 && len(w.feed) > w.limit {
		w.feed = append([]watchEvent(nil), w.feed[len(w.feed)-w.limit:]...)
	}
}

func (w *watchTracker) events() []watchEvent { return w.feed }

// watchTransitions is the ordered list of facts that changed between two
// documents: the runtime service's scans, its presence, each service's running
// state, the open-note count, and the hook link. The order is stable so two
// identical sessions print the same feed.
func watchTransitions(previous, current statusDocument) []string {
	out := make([]string, 0, 4)
	online := func(doc statusDocument) bool { return doc.bridge != nil && doc.bridge.RuntimeOnline }
	scans := func(doc statusDocument) int64 {
		if doc.bridge == nil {
			return 0
		}
		return doc.bridge.RuntimeScans
	}
	switch {
	case online(current) && !online(previous):
		out = append(out, "runtime online")
	case !online(current) && online(previous):
		out = append(out, "runtime offline")
	case online(current) && scans(current) > scans(previous):
		out = append(out, fmt.Sprintf("runtime scan #%d", scans(current)))
	}

	wasRunning := make(map[string]bool, len(previous.Worktree.Services))
	for _, svc := range previous.Worktree.Services {
		wasRunning[svc.Name] = svc.Running
	}
	for _, svc := range current.Worktree.Services {
		was, known := wasRunning[svc.Name]
		if known && was == svc.Running {
			continue
		}
		if svc.Running {
			out = append(out, svc.Name+" started")
		} else if known {
			out = append(out, svc.Name+" stopped")
		}
	}

	if previous.notesSummary.Active != current.notesSummary.Active {
		out = append(out, fmt.Sprintf("notes %d open", current.notesSummary.Active))
	}
	if previous.bridge != nil && current.bridge != nil {
		if delta := current.bridge.HookConsumed - previous.bridge.HookConsumed; delta > 0 {
			out = append(out, fmt.Sprintf("%d hook finding delivered", delta))
		}
		wasObserving := previous.bridge.HookActive > 0
		isObserving := current.bridge.HookActive > 0
		if wasObserving != isObserving {
			if isObserving {
				out = append(out, "hook observing")
			} else {
				out = append(out, "hook detached")
			}
		}
	}
	return out
}

// recentActivityWithin reports whether this session saw a change inside the
// window. A future-stamped event counts: a clock that moved backwards must not
// hide a transition that really happened.
func recentActivityWithin(events []watchEvent, now time.Time, window time.Duration) bool {
	for i := len(events) - 1; i >= 0; i-- {
		if now.Sub(events[i].At) <= window {
			return true
		}
	}
	return false
}

// watchCarrierState picks the pose: an alert whenever something is broken,
// flight while the link or this session is moving, and a calm perch otherwise.
func watchCarrierState(doc statusDocument, events []watchEvent, now time.Time) display.CarrierState {
	if doc.notesSummary.Critical > 0 || len(currentFailures(doc)) > 0 ||
		(doc.Diagnosis != nil && len(doc.Diagnosis.RootCauses) > 0) {
		return display.CarrierAlert
	}
	if (doc.bridge != nil && doc.bridge.BridgeState() == "active") ||
		recentActivityWithin(events, now, statusWatchActivityWindow) {
		return display.CarrierFlying
	}
	return display.CarrierPerched
}

// watchPacket is the one fact the bird is carrying: why it is in the air, or
// why it is not.
func watchPacket(doc statusDocument) string {
	if doc.Diagnosis != nil && len(doc.Diagnosis.RootCauses) > 0 {
		return "note: " + doc.Diagnosis.RootCauses[0].Service
	}
	if doc.notesSummary.Critical > 0 {
		return "note: critical"
	}
	if failures := currentFailures(doc); len(failures) > 0 {
		return "note: " + failures[0].Name
	}
	if doc.bridge == nil {
		return ""
	}
	if doc.bridge.HookActive > 0 {
		return "hook: observing"
	}
	if !doc.bridge.RuntimeOnline {
		return "offline"
	}
	if doc.bridge.Scanner == "parked" {
		return fmt.Sprintf("parked · scan #%d", doc.bridge.RuntimeScans)
	}
	if doc.bridge.BridgeState() == "unwired" {
		return "unwired"
	}
	return fmt.Sprintf("scan #%d", doc.bridge.RuntimeScans)
}

// renderWatchFrame is the whole screen as one string: a pure function of the
// document, this session's transitions, the animation frame, the clock and the
// width. Every line is clipped to the width, so a frame never wraps.
func renderWatchFrame(doc statusDocument, activity []watchEvent, frame int, now time.Time, width int) string {
	if width <= 0 {
		width = 80
	}
	lines := make([]string, 0, 32)
	lines = append(lines, watchTopBar(doc, now))
	lines = append(lines, display.RenderCarrierTrack(
		watchCarrierState(doc, activity, now), frame, width,
		"WORKTREE", "OBERTH", "AGENT", watchPacket(doc))...)
	lines = append(lines, watchHelpStrip(doc, width))
	lines = append(lines, watchServiceSection(doc, width)...)
	if machine, ok := machineLine(doc); ok {
		lines = append(lines, display.Dim("depends on")+"  "+machine)
	}
	lines = append(lines, watchProblemSection(doc, width)...)
	lines = append(lines, watchFeedSection(activity, width)...)
	for i := range lines {
		lines[i] = strings.TrimRight(display.ClipDisplay(lines[i], width), " ")
	}
	return strings.Join(lines, "\n") + "\n"
}

// watchTopBar is the identity line: what this is, which checkout, how healthy,
// and the two keys.
func watchTopBar(doc statusDocument, now time.Time) string {
	parts := []string{display.GlyphAccent() + " " + display.Accent("oberth"), display.Bold(doc.Worktree.Name)}
	if doc.Worktree.Branch != "" {
		parts = append(parts, display.Accent("["+doc.Worktree.Branch+"]"))
	}
	parts = append(parts,
		statusHealthBadge(doc),
		display.Dim(now.Local().Format("15:04:05")),
		display.Dim("q quit · r refresh"))
	return strings.Join(parts, "  ")
}

// watchHelpStrip is the communication metrics strip. Its counts are the same
// reduction the full status view prints, plus the hook session count, so the
// two screens cannot disagree. When the full line exceeds width (e.g. 80-col
// terminals), it switches to the compact form so delivery and triage counts
// stay visible instead of being clipped off the right edge.
func watchHelpStrip(doc statusDocument, width int) string {
	help := projectHelpSummary(doc)
	prefix := display.GlyphInfo() + " " + display.Dim("help") + "  "
	line := prefix + help.String()
	if doc.bridge != nil && doc.bridge.HookSessions > 0 {
		line += fmt.Sprintf(" · %d hook %s", doc.bridge.HookSessions,
			pluralWord(doc.bridge.HookSessions, "session"))
	}
	if width > 0 && display.DisplayWidth(line) > width {
		compact := prefix + help.Compact()
		if doc.bridge != nil && doc.bridge.HookSessions > 0 {
			compact += fmt.Sprintf(" · %d hook", doc.bridge.HookSessions)
		}
		return compact
	}
	return line
}

// watchServiceSection is the aligned service table, capped: the last row says
// how many are not shown so nothing is silently missing.
func watchServiceSection(doc statusDocument, width int) []string {
	services := doc.Worktree.Services
	lines := make([]string, 0, len(services)+2)
	lines = append(lines, display.SectionTitle("services",
		fmt.Sprintf("%d/%d running", projectHelpSummary(doc).Running, len(services)), width))
	if len(services) == 0 {
		switch {
		case doc.manifestMissing:
			return append(lines, "  "+display.Dim("no manifest — `oberth init` writes one from what is listening right now"))
		default:
			return append(lines, "  "+display.Dim("none declared"))
		}
	}
	nameWidth := 0
	for _, svc := range services {
		if drawn := display.DisplayWidth(svc.Name); drawn > nameWidth {
			nameWidth = drawn
		}
	}
	shown := services
	if len(shown) > statusWatchServiceCap {
		shown = shown[:statusWatchServiceCap]
	}
	for _, svc := range shown {
		row, _ := serviceRowText(doc, svc, nameWidth)
		lines = append(lines, "  "+row)
	}
	if hidden := len(services) - len(shown); hidden > 0 {
		lines = append(lines, "  "+display.Dim(fmt.Sprintf("+%d more — `oberth status`", hidden)))
	}
	return lines
}

// watchProblemSection is what needs a person, in the order it should be read:
// root causes, current failures, then open notes. Each list is capped; the
// counts that are not shown stay in the help strip.
func watchProblemSection(doc statusDocument, width int) []string {
	lines := make([]string, 0, 8)
	if doc.Diagnosis != nil {
		for i, root := range doc.Diagnosis.RootCauses {
			if i >= statusWatchCauseCap {
				break
			}
			lines = append(lines, display.GlyphErr()+" "+display.Red(root.Service)+" · "+
				string(root.Kind)+" · "+root.Summary)
			if root.Command != "" {
				lines = append(lines, "  "+display.Dim("next: "+root.Command))
			}
		}
	}
	for i, run := range currentFailures(doc) {
		if i >= statusWatchFailureCap {
			break
		}
		code := "-"
		if run.ExitCode != nil {
			code = fmt.Sprint(*run.ExitCode)
		}
		lines = append(lines, display.GlyphErr()+" "+run.Name+" exit "+code+" · "+
			display.Dim(firstNonEmptyString(lastNonEmpty(run.LastLines), run.Reason)))
	}
	if doc.notesSummary.Active > 0 {
		lines = append(lines, display.GlyphWarn()+" "+notesSummaryText(doc.notesSummary))
	}
	return lines
}

// watchFeedSection is this session's own history: the last few transitions it
// observed, newest first, or one dim line while nothing moves.
func watchFeedSection(activity []watchEvent, width int) []string {
	lines := []string{display.SectionTitle("recent", "", width)}
	if len(activity) == 0 {
		return append(lines, "  "+display.Dim("watching for changes..."))
	}
	for i := len(activity) - 1; i >= 0; i-- {
		event := activity[i]
		lines = append(lines, "  "+display.Dim(event.At.Local().Format("15:04:05"))+"  "+event.Text)
		if len(lines) >= statusWatchFeedShown+1 {
			break
		}
	}
	return lines
}

// watchSession is the loop's small piece of mutable state: the newest document,
// the transition ring, and the animation frame.
type watchSession struct {
	doc     statusDocument
	tracker *watchTracker
	frame   int
	width   int
	now     func() time.Time
}

func (s *watchSession) advance() { s.frame++ }

func (s *watchSession) render() string {
	return renderWatchFrame(s.doc, s.tracker.events(), s.frame, s.now(), s.width)
}

func (s *watchSession) carrierState() display.CarrierState {
	return watchCarrierState(s.doc, s.tracker.events(), s.now())
}

// runStatusWatch owns the refresh and animation loops. It returns nil when the
// context ends: quitting the dashboard is not a failure.
func runStatusWatch(ctx context.Context, out io.Writer, source watchSource, opts statusWatchOptions) error {
	if opts.Interval <= 0 {
		opts.Interval = time.Second
	}
	if opts.FrameInterval <= 0 {
		opts.FrameInterval = statusWatchFrameInterval
	}
	dynamicWidth := opts.Width <= 0
	if dynamicWidth {
		opts.Width = watchTerminalWidth()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}

	session := &watchSession{tracker: &watchTracker{limit: statusWatchFeedSize}, width: opts.Width, now: now}
	refresh := func() error {
		doc, err := source(ctx)
		if err != nil {
			return err
		}
		session.tracker.observe(doc, now())
		session.doc = doc
		return nil
	}
	if err := refresh(); err != nil {
		if watchStopped(ctx, err) {
			return nil
		}
		return err
	}
	if opts.Interactive {
		return watchInteractive(ctx, out, session, opts, dynamicWidth, refresh)
	}
	return watchStatic(ctx, out, session, opts.Interval, refresh)
}

// watchStopped says whether a failed refresh is how this dashboard ends. A
// read interrupted by the signal that is stopping the watch is a clean exit;
// any other error is a real one and is returned.
func watchStopped(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled)
}

// watchStatic is the non-terminal form: one plain frame per interval, no
// alternate screen and no raw mode, until the context ends. A pipe gets facts,
// not cursor control.
func watchStatic(ctx context.Context, out io.Writer, session *watchSession, interval time.Duration, refresh func() error) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if _, err := io.WriteString(out, session.render()); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := refresh(); err != nil {
				if watchStopped(ctx, err) {
					return nil
				}
				return err
			}
			session.advance()
		}
	}
}

// watchInteractive is the terminal form. The alternate screen and the hidden
// cursor are entered here and restored by the deferred leave, so every exit —
// q, Esc, Ctrl-C, a signal, an error — hands the terminal back.
func watchInteractive(ctx context.Context, out io.Writer, session *watchSession, opts statusWatchOptions, dynamicWidth bool, refresh func() error) error {
	if _, err := io.WriteString(out, watchEnterScreen); err != nil {
		return err
	}
	defer func() { _, _ = io.WriteString(out, watchLeaveScreen) }()

	keys, closeKeys := watchKeyStream()
	defer closeKeys()

	draw := func() {
		if dynamicWidth {
			session.width = watchTerminalWidth()
		}
		_, _ = io.WriteString(out, watchHome+session.render())
	}
	draw()

	refreshTick := time.NewTicker(opts.Interval)
	defer refreshTick.Stop()
	frameTick := time.NewTicker(opts.FrameInterval)
	defer frameTick.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-refreshTick.C:
			if err := refresh(); err != nil {
				if watchStopped(ctx, err) {
					return nil
				}
				return err
			}
			session.advance()
			draw()
		case <-frameTick.C:
			// The tick only repaints while the bird is moving. A perched frame
			// holds the same facts, so redrawing it would spend a terminal on
			// nothing.
			if state := session.carrierState(); state == display.CarrierFlying || state == display.CarrierAlert {
				session.advance()
				draw()
			}
		case key, ok := <-keys:
			if !ok {
				keys = nil // a dead key reader must not spin the loop
				continue
			}
			switch key {
			case 'q', 'Q', 0x1b, 0x03: // q, Esc, Ctrl-C
				return nil
			case 'r', 'R':
				if err := refresh(); err != nil {
					if watchStopped(ctx, err) {
						return nil
					}
					return err
				}
				session.advance()
				draw()
			}
		}
	}
}

// watchKeyStream reads single keypresses in raw mode. It returns a nil channel
// on a platform without raw mode, which the loop treats as "no keys" rather
// than an error: the dashboard still refreshes and still exits on a signal.
func watchKeyStream() (<-chan byte, func()) {
	restore, err := terminal.Raw()
	if err != nil {
		return nil, func() {}
	}
	keys := make(chan byte, 8)
	stop := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(keys)
		buffer := make([]byte, 1)
		for {
			n, err := os.Stdin.Read(buffer)
			if n > 0 {
				select {
				case keys <- buffer[0]:
				case <-stop:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return keys, func() {
		once.Do(func() {
			close(stop)
			restore()
		})
	}
}
