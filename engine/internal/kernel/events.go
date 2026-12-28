package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/docker"
)

// Event is one real-time event pushed over SSE (`GET /v5/events`) for CLI
// `watch` and external multi-worktree workbenches (e.g. Orca).
type Event struct {
	Type       string `json:"type"` // "berth.applied" | "berth.sensed" | "container.event" | "kernel.ready"
	Timestamp  string `json:"timestamp"`
	WorktreeID string `json:"worktree_id,omitempty"`
	Slug       string `json:"slug,omitempty"`
	Node       string `json:"node,omitempty"`
	Action     string `json:"action,omitempty"`
	Health     string `json:"health,omitempty"`
	Message    string `json:"message,omitempty"`
	Payload    any    `json:"payload,omitempty"`
}

// EventHub fans out live kernel events to SSE subscribers without ever blocking
// producers on slow readers.
type EventHub struct {
	mu   sync.RWMutex
	subs map[chan Event]struct{}
}

func NewEventHub() *EventHub {
	return &EventHub{subs: map[chan Event]struct{}{}}
}

func (h *EventHub) Subscribe() chan Event {
	ch := make(chan Event, 32)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *EventHub) Unsubscribe(ch chan Event) {
	h.mu.Lock()
	if _, ok := h.subs[ch]; ok {
		delete(h.subs, ch)
		close(ch)
	}
	h.mu.Unlock()
}

func (h *EventHub) SubscriberCount() int {
	h.mu.RLock()
	n := len(h.subs)
	h.mu.RUnlock()
	return n
}

func (h *EventHub) Publish(ev Event) {
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	h.mu.RLock()
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
			// Drop oldest burst if subscriber stalled; never block kernel.
		}
	}
	h.mu.RUnlock()
}

// ServeSSE streams real-time kernel events as standard `text/event-stream`.
func (h *EventHub) ServeSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := h.Subscribe()
	defer h.Unsubscribe(ch)

	// Send initial handshake event immediately so clients know stream is live.
	hello := Event{
		Type:      "kernel.connected",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Message:   "subscribed to berth kernel event stream",
	}
	writeSSEEvent(w, flusher, hello)

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			writeSSEEvent(w, flusher, ev)
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, ev Event) {
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	evType := ev.Type
	if evType == "" {
		evType = "message"
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evType, string(data))
	flusher.Flush()
}

// watchDockerEvents subscribes to `docker events` (zero polling) and invokes
// onEvent for container lifecycle transitions, backing off cleanly if Docker is
// stopped or unavailable.
var dockerStreamEventsFn = docker.StreamEvents

func watchDockerEvents(ctx context.Context, onEvent func(docker.EngineEvent)) {
	backoff := 2 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := dockerStreamEventsFn(ctx, func(ev docker.EngineEvent) {
			backoff = 2 * time.Second
			onEvent(ev)
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil && backoff < 15*time.Second {
			backoff = backoff * 2
			if backoff > 15*time.Second {
				backoff = 15 * time.Second
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
	}
}
