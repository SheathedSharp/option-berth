package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
)

type fakeBackend struct {
	state   berth.BerthState
	all     berth.SenseAllResult
	apply   berth.ActionReceipt
	verify  berth.VerifyReceipt
	lastReq berth.ApplyRequest
}

func (f *fakeBackend) Sense(context.Context, berth.SenseRequest) (berth.BerthState, error) {
	return f.state, nil
}
func (f *fakeBackend) SenseAll(context.Context, string) (berth.SenseAllResult, error) {
	return f.all, nil
}
func (f *fakeBackend) Apply(_ context.Context, req berth.ApplyRequest) (berth.ActionReceipt, error) {
	f.lastReq = req
	return f.apply, nil
}
func (f *fakeBackend) Verify(context.Context, berth.VerifyRequest) (berth.VerifyReceipt, error) {
	return f.verify, nil
}

func TestToolsListHasThreePrimitivesUnder1500Bytes(t *testing.T) {
	full := listToolsResult(false)
	if len(full.Tools) != 3 {
		t.Fatalf("expected exactly 3 v5 primitives, got %d", len(full.Tools))
	}
	wantNames := []string{"berth_sense", "berth_apply", "berth_verify"}
	for i, w := range wantNames {
		if full.Tools[i].Name != w {
			t.Fatalf("tool[%d] = %q, want %q", i, full.Tools[i].Name, w)
		}
	}
	raw, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) >= 1500 {
		t.Fatalf("tools/list JSON exceeds 1,500-byte v5 budget: %d bytes\n%s", len(raw), string(raw))
	}

	ro := listToolsResult(true)
	if len(ro.Tools) != 2 || ro.Tools[0].Name != "berth_sense" || ro.Tools[1].Name != "berth_verify" {
		t.Fatalf("unexpected read-only tools: %+v", ro.Tools)
	}
}

func TestServerStdioRoundtripSenseRevisionApplyVerifyAndReadOnly(t *testing.T) {
	fb := &fakeBackend{
		state: berth.BerthState{
			Schema:   berth.StateSchema,
			Revision: "rev-abc123",
			Health:   runtimecore.WorldHealthy,
			Worktree: berth.WorktreeMeta{ID: "wt_demo", Root: "/tmp/demo", Slug: "demo"},
		},
		all: berth.SenseAllResult{
			Schema: berth.StateSchema,
			Worktrees: []berth.WorktreeSummary{
				{ID: "wt_demo", Root: "/tmp/demo", Name: "demo", Slug: "demo", Exists: true},
			},
		},
		apply: berth.ActionReceipt{
			OK:         true,
			Action:     berth.ActionUp,
			WorktreeID: "wt_demo",
			Health:     runtimecore.WorldHealthy,
		},
		verify: berth.VerifyReceipt{
			OK:         true,
			WorktreeID: "wt_demo",
			Health:     "healthy",
			Summary:    "verified 1 probe(s); health=healthy; zero errors",
		},
	}

	srv := NewServer(Options{Backend: fb, PinnedWorktree: "/tmp/demo", Version: "5.0.0-test"})
	frames := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"berth_sense","arguments":{"since_revision":"rev-abc123"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"berth_apply","arguments":{"action":"up","only":["web"],"borrow_deps":true}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"berth_verify","arguments":{"check_git_clean":true}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"resources/read","params":{"uri":"berth://worktrees"}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(frames), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 6 {
		t.Fatalf("expected 6 JSON-RPC responses, got %d:\n%s", len(lines), out.String())
	}
	if !strings.Contains(out.String(), `"unchanged":true`) {
		t.Fatalf("expected since_revision unchanged fast-path, got:\n%s", out.String())
	}
	if fb.lastReq.Action != berth.ActionUp || !fb.lastReq.BorrowDeps || len(fb.lastReq.Only) != 1 || fb.lastReq.Only[0] != "web" {
		t.Fatalf("unexpected ApplyRequest forwarded to backend: %+v", fb.lastReq)
	}

	// Verify read-only blocks berth_apply cleanly.
	roSrv := NewServer(Options{Backend: fb, PinnedWorktree: "/tmp/demo", ReadOnly: true})
	roFrames := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"berth_apply","arguments":{"action":"down"}}}` + "\n"
	var roOut bytes.Buffer
	if err := roSrv.Serve(context.Background(), strings.NewReader(roFrames), &roOut); err != nil {
		t.Fatalf("ro Serve failed: %v", err)
	}
	if !strings.Contains(roOut.String(), `"read_only"`) {
		t.Fatalf("expected read_only error in read-only mode, got:\n%s", roOut.String())
	}
}

func TestMarshalToolSchemaAndRenderClientConfig(t *testing.T) {
	raw := MarshalToolSchema()
	if !strings.Contains(string(raw), `"berth_sense"`) || !strings.Contains(string(raw), `"berth_apply"`) || !strings.Contains(string(raw), `"berth_verify"`) {
		t.Fatalf("schema missing v5 primitives:\n%s", string(raw))
	}
	codex, err := RenderClientConfig("codex", "oberth", "/work/app", false)
	if err != nil || !strings.Contains(codex, "BERTH_KERNEL_SOCKET") {
		t.Fatalf("unexpected codex config: err=%v body=\n%s", err, codex)
	}
}
