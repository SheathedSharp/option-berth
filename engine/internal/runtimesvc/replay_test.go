package runtimesvc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/ports"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/scanner"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func TestReplayFromReturnsContiguousTransitions(t *testing.T) {
	s := &Server{}
	s.recordReplay(state.Snapshot{Seq: 1}, state.Snapshot{Seq: 2}, nil)
	s.recordReplay(state.Snapshot{Seq: 2}, state.Snapshot{Seq: 3}, []state.Event{{Kind: "port_up"}})

	base, replay, resumed := s.replayFrom(1, state.Snapshot{Seq: 3})
	if !resumed || base.Seq != 1 || len(replay) != 2 {
		t.Fatalf("replay = base %d, %d items, resumed %v; want seq 1 and two items", base.Seq, len(replay), resumed)
	}
	if replay[1].events[0].Kind != "port_up" {
		t.Fatalf("replayed events = %+v, want port_up", replay[1].events)
	}
}

func TestReplayFromFallsBackWhenCursorIsEvicted(t *testing.T) {
	s := &Server{}
	for seq := uint64(1); seq <= stateReplayCapacity+2; seq++ {
		s.recordReplay(state.Snapshot{Seq: seq - 1}, state.Snapshot{Seq: seq}, nil)
	}
	current := state.Snapshot{Seq: stateReplayCapacity + 2}
	base, replay, resumed := s.replayFrom(1, current)
	if resumed || base.Seq != current.Seq || len(replay) != 0 {
		t.Fatalf("evicted replay = base %d, %d items, resumed %v; want current snapshot only", base.Seq, len(replay), resumed)
	}
}

// TestSubscribeDuringPublishWorldsPreservesCursorReplay pins the linearization
// point between scanner commits and the subscription stream. While publish is
// running publishWorlds for seq N+1 (after loop.Cached() has already moved to
// N+1, before recordReplay runs under subsMu), a concurrent subscribe must open
// against the stream head N so cursor replay stays contiguous and live fan-out
// delivers N+1 exactly once.
func TestSubscribeDuringPublishWorldsPreservesCursorReplay(t *testing.T) {
	dir := t.TempDir()
	body := "name: example\nservices:\n  - name: api\n    port: 8000\n"
	if err := os.WriteFile(filepath.Join(dir, ".oberth.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	root := dir
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		root = resolved
	}
	root = filepath.Clean(root)

	var (
		mu   sync.Mutex
		rows = []ports.ListeningPort{{Port: 8000, PID: 1, Process: "python3", Cwd: dir}}
	)
	loop := scanner.New(scanner.Options{
		RuntimeServiceVersion: "test",
		Scan: func(scanner.Include) ([]ports.ListeningPort, error) {
			mu.Lock()
			defer mu.Unlock()
			return append([]ports.ListeningPort(nil), rows...), nil
		},
	})
	s := New(Options{Socket: "/test/replay-linearize.sock", Version: "test", Scanner: loop})

	inPublishWorlds := make(chan struct{})
	releasePublishWorlds := make(chan struct{})
	var pauseOnce sync.Once
	s.RegisterWorldObserver(func(w runtimecore.World) {
		if w.Seq == 3 {
			pauseOnce.Do(func() {
				close(inPublishWorlds)
				<-releasePublishWorlds
			})
		}
	})

	if _, err := loop.Snapshot(scanner.Include{}); err != nil {
		t.Fatalf("seq 1 scan: %v", err)
	}
	mu.Lock()
	rows = []ports.ListeningPort{{Port: 8000, PID: 2, Process: "python3", Cwd: dir}}
	mu.Unlock()
	loop.Invalidate()
	if _, err := loop.Snapshot(scanner.Include{}); err != nil {
		t.Fatalf("seq 2 scan: %v", err)
	}

	// Trigger seq 3 (service stopped) and pause inside publishWorlds while
	// loop.Cached() is already at seq 3 and s.replay is still at seq 2.
	mu.Lock()
	rows = nil
	mu.Unlock()
	loop.Invalidate()
	scanErr := make(chan error, 1)
	go func() {
		_, err := loop.Snapshot(scanner.Include{})
		scanErr <- err
	}()
	<-inPublishWorlds

	if got := loop.Cached().Seq; got != 3 {
		close(releasePublishWorlds)
		t.Fatalf("loop.Cached().Seq = %d, want 3 while publishWorlds is paused", got)
	}

	c := newConn(11, s, nil)
	s.registerConn(c)
	scope := state.Scope{Worktrees: []string{root}}
	if err := s.subscribe(c, json.RawMessage("1"), scanner.Include{}, true, scope, 1); err != nil {
		close(releasePublishWorlds)
		t.Fatalf("subscribe with cursor during publishWorlds: %v", err)
	}

	close(releasePublishWorlds)
	if err := <-scanErr; err != nil {
		t.Fatalf("seq 3 scan: %v", err)
	}

	frames := drain(c)
	if len(frames) < 2 {
		t.Fatalf("expected opening reply plus replayed/live updates, got %d frames", len(frames))
	}

	var opening struct {
		Result state.StreamSnapshot `json:"result"`
	}
	if err := json.Unmarshal(frames[0], &opening); err != nil {
		t.Fatalf("decode opening reply: %v", err)
	}
	if opening.Result.Seq != 1 {
		t.Fatalf("opening seq = %d, want historical cursor 1", opening.Result.Seq)
	}

	var seqs []uint64
	for _, raw := range frames[1:] {
		var notif struct {
			Method string             `json:"method"`
			Params state.StateChanged `json:"params"`
		}
		if err := json.Unmarshal(raw, &notif); err != nil {
			t.Fatalf("decode notification: %v", err)
		}
		if notif.Method == rpc.MethodStateChanged {
			seqs = append(seqs, notif.Params.Seq)
		}
	}
	if len(seqs) != 2 || seqs[0] != 2 || seqs[1] != 3 {
		t.Fatalf("state.changed seqs = %v, want [2 3] without gaps or duplicates", seqs)
	}
}

// TestFirstSubscribeDuringInitialPublishDoesNotDuplicateTransition checks the
// initial 0 -> 1 transition while publishWorlds is in flight: a new subscriber
// opens on seq 0 and receives seq 1 once from live fan-out instead of opening
// on seq 1 and receiving 0 -> 1 a second time.
func TestFirstSubscribeDuringInitialPublishDoesNotDuplicateTransition(t *testing.T) {
	dir := t.TempDir()
	body := "name: example\nservices:\n  - name: api\n    port: 8000\n"
	if err := os.WriteFile(filepath.Join(dir, ".oberth.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	loop := scanner.New(scanner.Options{
		RuntimeServiceVersion: "test",
		Scan: func(scanner.Include) ([]ports.ListeningPort, error) {
			return []ports.ListeningPort{{Port: 8000, PID: 1, Process: "python3", Cwd: dir}}, nil
		},
	})
	s := New(Options{Socket: "/test/initial-linearize.sock", Version: "test", Scanner: loop})

	inPublishWorlds := make(chan struct{})
	releasePublishWorlds := make(chan struct{})
	var pauseOnce sync.Once
	s.RegisterWorldObserver(func(w runtimecore.World) {
		if w.Seq == 1 {
			pauseOnce.Do(func() {
				close(inPublishWorlds)
				<-releasePublishWorlds
			})
		}
	})

	scanErr := make(chan error, 1)
	go func() {
		_, err := loop.Snapshot(scanner.Include{})
		scanErr <- err
	}()
	<-inPublishWorlds

	if got := loop.Cached().Seq; got != 1 {
		close(releasePublishWorlds)
		t.Fatalf("loop.Cached().Seq = %d, want 1 while initial publishWorlds is paused", got)
	}

	c := newConn(12, s, nil)
	s.registerConn(c)
	if err := s.subscribe(c, json.RawMessage("1"), scanner.Include{}, false, state.Scope{}, 0); err != nil {
		close(releasePublishWorlds)
		t.Fatalf("initial subscribe during publishWorlds: %v", err)
	}

	close(releasePublishWorlds)
	if err := <-scanErr; err != nil {
		t.Fatalf("seq 1 scan: %v", err)
	}

	frames := drain(c)
	if len(frames) != 2 {
		t.Fatalf("expected opening seq 0 plus one live delta seq 1, got %d frames", len(frames))
	}
	var opening struct {
		Result state.Snapshot `json:"result"`
	}
	if err := json.Unmarshal(frames[0], &opening); err != nil {
		t.Fatalf("decode opening reply: %v", err)
	}
	if opening.Result.Seq != 0 {
		t.Fatalf("opening seq = %d, want 0 before seq 1 enters stream", opening.Result.Seq)
	}
	var delta struct {
		Method string      `json:"method"`
		Params state.Delta `json:"params"`
	}
	if err := json.Unmarshal(frames[1], &delta); err != nil {
		t.Fatalf("decode delta: %v", err)
	}
	if delta.Method != rpc.MethodStateDelta || delta.Params.Seq != 1 {
		t.Fatalf("delta = %s seq=%d, want %s seq=1", delta.Method, delta.Params.Seq, rpc.MethodStateDelta)
	}
}
