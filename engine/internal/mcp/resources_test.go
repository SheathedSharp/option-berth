package mcp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
)

func TestResourcesReadAndSubscribe(t *testing.T) {
	running, declared, alerts := 2, 3, 1
	mb := &mockBackend{
		worktrees: mcp.WorktreesSnapshot{Worktrees: []mcp.WorktreeEntry{
			{
				Root: "/tmp/wt", Identity: "wt_abc", Group: "demo@feat", Branch: "feat/demo",
				Exists: true, Status: "partial", RunningServices: &running, DeclaredServices: &declared,
				Ports: []int{3000, 5432}, Health: "degraded", OpenAlerts: &alerts,
			},
		}},
		inspectSnap: mcp.InspectSnapshot{World: sampleWorld("/tmp/wt", "rev")},
	}
	s := mcp.NewServer(mcp.Options{Backend: mb})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	res, err := mcp.ReadResourceForTest(s, ctx, "oberth://worktrees")
	if err != nil || len(res.Contents) != 1 {
		t.Fatalf("worktrees read: %v %+v", err, res)
	}
	var decoded mcp.WorktreesSnapshot
	if err := json.Unmarshal([]byte(res.Contents[0].Text), &decoded); err != nil {
		t.Fatalf("decode oberth://worktrees: %v", err)
	}
	if len(decoded.Worktrees) != 1 || decoded.Worktrees[0].Branch != "feat/demo" ||
		decoded.Worktrees[0].DeclaredServices == nil || *decoded.Worktrees[0].DeclaredServices != 3 ||
		len(decoded.Worktrees[0].Ports) != 2 || decoded.Worktrees[0].Health != "degraded" ||
		decoded.Worktrees[0].OpenAlerts == nil || *decoded.Worktrees[0].OpenAlerts != 1 {
		t.Fatalf("worktrees overview fields = %+v", decoded.Worktrees)
	}
	res, err = mcp.ReadResourceForTest(s, ctx, "oberth://worktree/wt_abc/world")
	if err != nil || len(res.Contents) != 1 {
		t.Fatalf("world read: %v %+v", err, res)
	}
	for _, bad := range []string{"oberth://worktree//world", "oberth://worktree/a/b/world", "oberth://unknown"} {
		if _, err := mcp.ReadResourceForTest(s, ctx, bad); err == nil {
			t.Fatalf("want read rejection for %q", bad)
		}
		if err := mcp.SubscribeResourceForTest(s, ctx, bad); err == nil {
			t.Fatalf("want subscribe rejection for %q", bad)
		}
	}

	if err := mcp.SubscribeResourceForTest(s, ctx, "oberth://worktrees"); err != nil {
		t.Fatal(err)
	}
	mb.emitChange(mcp.WorktreeChange{Identity: "wt_abc", Root: "/tmp/wt"})
	mcp.UnsubscribeResourceForTest(s, "oberth://worktrees")
}

func TestResourcesSubscribeOverStdioSurvivesHandlerExit(t *testing.T) {
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	mb := &mockBackend{
		subReady: make(chan struct{}, 4),
		worktrees: mcp.WorktreesSnapshot{Worktrees: []mcp.WorktreeEntry{
			{Root: "/tmp/wt", Identity: "wt_abc"},
		}},
		inspectSnap: mcp.InspectSnapshot{World: sampleWorld("/tmp/wt", "rev")},
	}
	srv := mcp.NewServer(mcp.Options{Backend: mb})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, serverIn, serverOut) }()

	msgCh := make(chan mcp.Message, 16)
	go func() {
		dec := json.NewDecoder(bufio.NewReader(clientIn))
		for {
			var msg mcp.Message
			if err := dec.Decode(&msg); err != nil {
				close(msgCh)
				return
			}
			msgCh <- msg
		}
	}()
	nextMsg := func() mcp.Message {
		t.Helper()
		select {
		case msg, ok := <-msgCh:
			if !ok {
				t.Fatal("server output closed unexpectedly")
			}
			return msg
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for server message")
			return mcp.Message{}
		}
	}

	writeReq(clientOut, 1, "initialize", map[string]any{
		"protocolVersion": mcp.ProtocolVersionLatest,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test"},
	})
	initResp := nextMsg()
	if initResp.Error != nil || string(initResp.ID) != "1" {
		t.Fatalf("init resp = %+v", initResp)
	}
	writeNotif(clientOut, "notifications/initialized", map[string]any{})

	// Subscribe to one specific worktree resource.
	writeReq(clientOut, 2, "resources/subscribe", map[string]any{"uri": "oberth://worktree/wt_abc/world"})
	subResp := nextMsg()
	if subResp.Error != nil || string(subResp.ID) != "2" {
		t.Fatalf("subscribe resp = %+v", subResp)
	}
	select {
	case <-mb.subReady:
	case <-time.After(2 * time.Second):
		t.Fatal("backend Subscribe did not start")
	}

	// Empty and non-matching identities must NOT trigger notifications; matching one MUST.
	mb.emitChange(mcp.WorktreeChange{Identity: "", Root: "/tmp/wt"})
	mb.emitChange(mcp.WorktreeChange{Identity: "wt_other", Root: "/tmp/other"})
	mb.emitChange(mcp.WorktreeChange{Identity: "wt_abc", Root: "/tmp/wt"})

	notif := nextMsg()
	if notif.Method != "notifications/resources/updated" {
		t.Fatalf("got method %q, want notifications/resources/updated", notif.Method)
	}
	var updated mcp.ResourceUpdatedParams
	if err := json.Unmarshal(notif.Params, &updated); err != nil {
		t.Fatal(err)
	}
	if updated.URI != "oberth://worktree/wt_abc/world" {
		t.Fatalf("updated URI = %q, want oberth://worktree/wt_abc/world", updated.URI)
	}

	// Unsubscribe and verify server stops cleanly without races.
	writeReq(clientOut, 3, "resources/unsubscribe", map[string]any{"uri": "oberth://worktree/wt_abc/world"})
	unsubResp := nextMsg()
	if unsubResp.Error != nil || string(unsubResp.ID) != "3" {
		t.Fatalf("unsubscribe resp = %+v", unsubResp)
	}
	_ = clientOut.Close()
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("Serve exit: %v", err)
	}
}