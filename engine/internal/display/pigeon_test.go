package display

import (
	"strings"
	"testing"
)

// noColorDisplay pins plain text for one test and restores the process setting.
func noColorDisplay(t *testing.T) {
	t.Helper()
	restore := NoColor
	NoColor = true
	t.Cleanup(func() { NoColor = restore })
}

// The track is a fixed-height block: a caller stacks other lines under it, so a
// state that returned four or six lines would move everything below it.
func TestRenderCarrierTrackAlwaysReturnsTheSameHeight(t *testing.T) {
	for _, state := range []CarrierState{CarrierFlying, CarrierPerched, CarrierAlert} {
		for frame := -3; frame < 9; frame++ {
			for _, width := range []int{120, 80, 60, 40, 24, 12, 7, 1, 0, -5} {
				lines := RenderCarrierTrack(state, frame, width,
					"WORKTREE", "OBERTH", "AGENT", "scan #7")
				if len(lines) != CarrierTrackLines {
					t.Fatalf("%s frame %d width %d: %d lines, want %d",
						state, frame, width, len(lines), CarrierTrackLines)
				}
				budget := width
				if budget <= 0 {
					budget = 80
				}
				for i, line := range lines {
					if got := DisplayWidth(line); got > budget {
						t.Fatalf("%s frame %d width %d: line %d is %d cells, want <= %d:\n%s",
							state, frame, width, i, got, budget, strings.Join(lines, "\n"))
					}
				}
			}
		}
	}
}

// The wings have to move, or the "flying" pose is a static picture of a bird.
func TestCarrierFlyingFramesMoveTheWingsAndTheBird(t *testing.T) {
	noColorDisplay(t)
	frames := make([]string, 0, len(carrierFlyingFrames))
	for frame := range carrierFlyingFrames {
		frames = append(frames, strings.Join(
			RenderCarrierTrack(CarrierFlying, frame, 80, "WORKTREE", "OBERTH", "AGENT", ""), "\n"))
	}
	for i := 1; i < len(frames); i++ {
		if frames[i] == frames[i-1] {
			t.Fatalf("flying frames %d and %d are identical:\n%s", i-1, i, frames[i])
		}
	}
	if frames[0] == frames[len(frames)-2] {
		t.Fatalf("a later frame repeated the first frame's flight position")
	}
}

// A perched bird is resting: the same data must draw the same picture on every
// animation tick, so an idle dashboard can stop redrawing it.
func TestCarrierPerchedIgnoresTheAnimationFrame(t *testing.T) {
	noColorDisplay(t)
	first := strings.Join(RenderCarrierTrack(CarrierPerched, 0, 80, "WORKTREE", "OBERTH", "AGENT", "parked"), "\n")
	for frame := 1; frame < 8; frame++ {
		got := strings.Join(RenderCarrierTrack(CarrierPerched, frame, 80, "WORKTREE", "OBERTH", "AGENT", "parked"), "\n")
		if got != first {
			t.Fatalf("perched frame %d moved:\n%s\nwant:\n%s", frame, got, first)
		}
	}
}

// The alert pose is the one a reader must never miss, and it is a different
// shape from the flight, not merely a different colour.
func TestCarrierAlertFlaresAndCarriesTheMarker(t *testing.T) {
	noColorDisplay(t)
	plain := strings.Join(RenderCarrierTrack(CarrierAlert, 0, 80, "", "", "", ""), "\n")
	if !strings.Contains(plain, "!") {
		t.Fatalf("alert pose has no marker:\n%s", plain)
	}
	if plain == strings.Join(RenderCarrierTrack(CarrierPerched, 0, 80, "", "", "", ""), "\n") {
		t.Fatalf("alert pose is the perched pose:\n%s", plain)
	}
}

// The station names are the three actors the track describes; a reader has to
// see which end is which without a legend.
func TestCarrierTrackNamesItsStations(t *testing.T) {
	noColorDisplay(t)
	lines := RenderCarrierTrack(CarrierFlying, 0, 80, "WORKTREE", "OBERTH", "AGENT", "scan #7")
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"WORKTREE", "OBERTH", "AGENT", "scan #7"} {
		if !strings.Contains(joined, want) {
			t.Errorf("track is missing %q:\n%s", want, joined)
		}
	}
}

// NoColor is the whole point of drawing with a palette: a piped frame carries
// no escape sequences at all.
func TestCarrierTrackHasNoEscapesUnderNoColor(t *testing.T) {
	noColorDisplay(t)
	for _, state := range []CarrierState{CarrierFlying, CarrierPerched, CarrierAlert} {
		joined := strings.Join(RenderCarrierTrack(state, 2, 80, "WORKTREE", "OBERTH", "AGENT", "scan #7"), "\n")
		if strings.Contains(joined, "\x1b") {
			t.Fatalf("%s carries an escape sequence under NoColor:\n%q", state, joined)
		}
	}
}

// The frame is deterministic: the same facts and the same frame index must draw
// the same picture, or a diff of two frames would report phantom changes.
func TestRenderCarrierTrackIsDeterministic(t *testing.T) {
	first := strings.Join(RenderCarrierTrack(CarrierFlying, 5, 80, "WORKTREE", "OBERTH", "AGENT", "scan #7"), "\n")
	second := strings.Join(RenderCarrierTrack(CarrierFlying, 5, 80, "WORKTREE", "OBERTH", "AGENT", "scan #7"), "\n")
	if first != second {
		t.Fatalf("the same frame drew twice differently:\n%s\n---\n%s", first, second)
	}
}

// A narrow terminal must degrade to the two ends of the link rather than
// overflow or print half a station name.
func TestCarrierTrackDegradesOnANarrowTerminal(t *testing.T) {
	noColorDisplay(t)
	lines := RenderCarrierTrack(CarrierPerched, 0, 24, "WORKTREE", "OBERTH", "AGENT", "parked")
	head := lines[0]
	if !strings.Contains(head, "WORKTREE") || !strings.Contains(head, "AGENT") {
		t.Fatalf("station header = %q, want both ends of the link", head)
	}
	if got := DisplayWidth(head); got > 24 {
		t.Fatalf("station header is %d cells, want <= 24", got)
	}
}

// The rail marker is a different shape per state, so NO_COLOR keeps the state
// legible.
func TestCarrierRailMarkerFollowsTheState(t *testing.T) {
	noColorDisplay(t)
	markers := map[CarrierState]string{
		CarrierFlying:  "●",
		CarrierPerched: "◈",
		CarrierAlert:   "✗",
	}
	for state, want := range markers {
		rail := RenderCarrierTrack(state, 0, 80, "", "", "", "")[CarrierTrackLines-1]
		if !strings.Contains(rail, want) {
			t.Errorf("%s rail = %q, want marker %q", state, rail, want)
		}
	}
	// The perched berth marker sits directly under the center of the sprite,
	// not at its left edge.
	lines := RenderCarrierTrack(CarrierPerched, 0, 80, "", "", "", "")
	railRunes := []rune(lines[CarrierTrackLines-1])
	wantCol := carrierCenter(80) + carrierSpriteWidth/2
	if railRunes[wantCol] != '◈' {
		t.Fatalf("perched marker not centered under sprite at col %d:\n%s", wantCol, strings.Join(lines, "\n"))
	}
}
