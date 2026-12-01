package display

import "strings"

// The carrier pigeon is this tool's drawing of its own communication link: the
// worktree on the left, the berth in the middle, the coding agent on the right.
// It is a small, deterministic sprite rather than an animation library, because
// what it has to say is a state — moving facts, a calm perch, or an alert — and
// a terminal that is piped to a file must be able to draw the same frame.
//
// Every sprite character is one cell wide under runeCells (ASCII plus `·`);
// nothing here is an emoji, so the track cannot tilt in a terminal that draws
// emoji double width.

// CarrierState is the pose of the bird. The three poses are the three things a
// reader needs to tell apart at a glance: work is moving, everything is quiet,
// something needs a person.
type CarrierState int

const (
	// CarrierFlying means facts are moving through the link right now.
	CarrierFlying CarrierState = iota
	// CarrierPerched means the link is up or down but nothing is moving.
	CarrierPerched
	// CarrierAlert means something is broken or holds a critical note.
	CarrierAlert
)

// String names the pose. It is the word a status line or a test compares.
func (s CarrierState) String() string {
	switch s {
	case CarrierFlying:
		return "flying"
	case CarrierPerched:
		return "perched"
	case CarrierAlert:
		return "alert"
	default:
		return "unknown"
	}
}

const (
	// carrierSpriteWidth is the width of every sprite row, so a frame never
	// shifts the bird sideways when only its wings changed.
	carrierSpriteWidth = 7
	// carrierSpriteHeight is how many rows one pose occupies. Three rows are
	// what gives the bird wings, a body and a tail instead of a single glyph.
	carrierSpriteHeight = 3
	// CarrierTrackLines is the height RenderCarrierTrack always returns: a
	// station header, the sprite, and the berth rail with its status label.
	CarrierTrackLines = carrierSpriteHeight + 2
)

// carrierSprite is one pose: exactly carrierSpriteHeight rows of
// carrierSpriteWidth cells.
type carrierSprite [carrierSpriteHeight]string

// The four flight frames: wings up, glide, wings down, glide. Two glide frames
// rather than one keep the wingbeat from reading as a two-frame flicker.
var carrierFlyingFrames = []carrierSprite{
	{` \   / `, ` (o> ) `, `  \_/  `},
	{`  ___  `, ` (o> ) `, ` /   \ `},
	{`  ___  `, ` (o> ) `, ` \   / `},
	{`  ___  `, ` (o> ) `, `  | |  `},
}

// The alert pose flares the wings and raises a red `!` beside the bird.
var carrierAlertFrames = []carrierSprite{
	{` !  _  `, ` \(o>_ `, ` /   \ `},
	{` !      `, ` \(o>_ `, `  \ /  `},
}

// The perched pose rests on the berth rail: the third row is the bird's feet on
// the rail the track draws below it.
var carrierPerchedFrame = carrierSprite{`  ___  `, ` (o> ) `, ` _/_\_ `}

// RenderCarrierTrack draws one frame of the communication track: a station
// header, the bird's three rows, and the rail it flies along or rests on.
//
// frame advances the wingbeat and, while flying, the bird's position along the
// track; it may be any integer and is reduced modulo the animation's own cycle.
// width is the number of terminal cells available, and every returned line is
// clipped to at most that many cells. A width of zero or less falls back to 80
// rather than drawing nothing: a caller without a terminal size still gets a
// frame.
//
// The labels are the stations and packet is the one fact being carried. Both are
// rendered as given; an empty label or packet simply leaves that slot out.
func RenderCarrierTrack(state CarrierState, frame, width int, leftLabel, midLabel, rightLabel, packet string) []string {
	if width <= 0 {
		width = 80
	}
	sprite, at := carrierPose(state, frame, width)
	lines := make([]string, 0, CarrierTrackLines)
	lines = append(lines, carrierStationRow(width, leftLabel, midLabel, rightLabel))
	for i, row := range sprite {
		// The pulse marks trail the bird on its middle row, so the wake is part
		// of the bird rather than a second object on the track.
		lines = append(lines, carrierLaneRow(width, at, row, state, state == CarrierFlying && i == 1))
	}
	lines = append(lines, carrierRailRow(width, at, state, packet))
	return lines
}

// carrierPose is the sprite and the column it starts at. A flying bird crosses
// the track; a perched or alert bird sits at the berth in the middle, where the
// rail marker under it lands on the same column.
func carrierPose(state CarrierState, frame, width int) (carrierSprite, int) {
	switch state {
	case CarrierAlert:
		return carrierAlertFrames[positiveMod(frame, len(carrierAlertFrames))], carrierCenter(width)
	case CarrierPerched:
		return carrierPerchedFrame, carrierCenter(width)
	default:
		span := width - carrierSpriteWidth - 1
		if span < 1 {
			return carrierFlyingFrames[positiveMod(frame, len(carrierFlyingFrames))], 0
		}
		// Two cells per frame: a crossing takes seconds, not minutes, and the
		// wingbeat still changes on every frame.
		return carrierFlyingFrames[positiveMod(frame, len(carrierFlyingFrames))], 1 + positiveMod(frame*2, span)
	}
}

func carrierCenter(width int) int {
	if at := (width - carrierSpriteWidth) / 2; at > 0 {
		return at
	}
	return 0
}

// carrierLaneRow places one sprite row at column at, with optional pulse marks
// trailing behind it. The bird carries a state tint when colour is enabled;
// under NoColor the helper returns the exact plain runes with zero escapes.
func carrierLaneRow(width, at int, row string, state CarrierState, pulses bool) string {
	cells := make([]rune, width)
	for i := range cells {
		cells[i] = ' '
	}
	if pulses {
		for n, mark := range []rune{'·', '─', '·'} {
			column := at - 2*(n+1)
			if column < 0 {
				break
			}
			cells[column] = mark
		}
	}
	for i, r := range row {
		if at+i < 0 || at+i >= width {
			break
		}
		cells[at+i] = r
	}
	line := strings.TrimRight(string(cells), " ")
	if line == "" {
		return ""
	}
	switch state {
	case CarrierFlying:
		return Accent(line)
	case CarrierAlert:
		return Red(line)
	default:
		return line
	}
}

// carrierRailRow is the berth rail: a hairline with the bird's marker centered
// directly beneath the bird's body, and the packet label right-aligned when
// there is room for both.
func carrierRailRow(width, at int, state CarrierState, packet string) string {
	packet = strings.TrimSpace(packet)
	suffix := ""
	railWidth := width
	if packet != "" {
		suffix = "  " + packet
		railWidth = width - DisplayWidth(suffix) - 1
	}
	// A packet that would leave a stub of a rail is dropped instead of printed
	// over it; the label is repeated on the metrics line below the track.
	if railWidth < 8 {
		suffix = ""
		railWidth = width
	}
	if railWidth < 1 {
		railWidth = 1
	}
	markerAt := at + carrierSpriteWidth/2
	if markerAt < 0 {
		markerAt = 0
	}
	if markerAt >= railWidth {
		markerAt = railWidth - 1
	}
	cells := []rune(strings.Repeat("─", railWidth))
	return Dim(string(cells[:markerAt])) + carrierMarker(state) + Dim(string(cells[markerAt+1:])) + suffix
}

func carrierMarker(state CarrierState) string {
	switch state {
	case CarrierAlert:
		return GlyphErr()
	case CarrierPerched:
		return GlyphAccent()
	default:
		return GlyphOK()
	}
}

// carrierStationRow places the three stations: left at the margin, right at the
// edge, and the berth in the middle only when it does not touch either.
func carrierStationRow(width int, left, mid, right string) string {
	left, mid, right = strings.TrimSpace(left), strings.TrimSpace(mid), strings.TrimSpace(right)
	lw, mw, rw := DisplayWidth(left), DisplayWidth(mid), DisplayWidth(right)
	if mid != "" && left != "" && right != "" {
		at := (width - mw) / 2
		if at >= lw+2 && at+mw+2 <= width-rw {
			return Bold(left) + strings.Repeat(" ", at-lw) + Dim(mid) +
				strings.Repeat(" ", width-rw-at-mw) + Bold(right)
		}
	}
	if left != "" && right != "" && lw+rw+3 <= width {
		return Bold(left) + strings.Repeat(" ", width-lw-rw) + Bold(right)
	}
	switch {
	case left != "" && right != "":
		return ClipDisplay(left+"  "+right, width)
	case left != "":
		return ClipDisplay(Bold(left), width)
	case right != "":
		return ClipDisplay(Bold(right), width)
	default:
		return ClipDisplay(mid, width)
	}
}

// positiveMod is the modulo a frame counter needs: a caller may hand in any
// integer, including a negative one, and the animation still has a frame.
func positiveMod(value, mod int) int {
	if mod <= 0 {
		return 0
	}
	value %= mod
	if value < 0 {
		value += mod
	}
	return value
}
