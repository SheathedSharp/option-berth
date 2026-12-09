package mcp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
)

func TestMCPLifecycleInitializeAndPing(t *testing.T) {
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()

	srv := mcp.NewServer(mcp.Options{Backend: &mockBackend{}, Version: "test"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, serverIn, serverOut) }()

	msgCh := make(chan mcp.Message, 8)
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
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test"},
	})
	initResp := nextMsg()
	if initResp.Error != nil || string(initResp.ID) != "1" {
		t.Fatalf("init resp = %+v", initResp)
	}
	if !strings.Contains(string(initResp.Result), `"listChanged":false`) {
		t.Fatalf("want explicit listChanged:false in initialize capabilities, got %s", initResp.Result)
	}
	writeNotif(clientOut, "notifications/initialized", map[string]any{})
	writeReq(clientOut, 2, "ping", map[string]any{})
	pingResp := nextMsg()
	if pingResp.Error != nil || string(pingResp.ID) != "2" {
		t.Fatalf("ping resp = %+v", pingResp)
	}
	_ = clientOut.Close()
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPPreInitRefusal(t *testing.T) {
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	srv := mcp.NewServer(mcp.Options{Backend: &mockBackend{}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx, serverIn, serverOut) }()

	writeReq(clientOut, 1, "tools/list", map[string]any{})
	_ = clientOut.Close()

	dec := json.NewDecoder(bufio.NewReader(clientIn))
	var resp mcp.Message
	_ = dec.Decode(&resp)
	if resp.Error == nil || (resp.Error.Code != mcp.ErrNotInit && resp.Error.Code != mcp.ErrInvalid) {
		t.Fatalf("want pre-init error, got %+v", resp.Error)
	}
	cancel()
}

func TestMCPRootsListRoundTrip(t *testing.T) {
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	mb := &mockBackend{}
	srv := mcp.NewServer(mcp.Options{Backend: mb})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx, serverIn, serverOut) }()

	writeReq(clientOut, 1, "initialize", map[string]any{
		"protocolVersion": mcp.ProtocolVersionLatest,
		"capabilities":    map[string]any{"roots": map[string]any{"listChanged": true}},
		"clientInfo":      map[string]any{"name": "test"},
	})
	dec := json.NewDecoder(bufio.NewReader(clientIn))
	var initResp mcp.Message
	if err := dec.Decode(&initResp); err != nil {
		t.Fatal(err)
	}
	writeNotif(clientOut, "notifications/initialized", map[string]any{})

	deadline := time.After(3 * time.Second)
	for {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for roots/list from server")
		default:
		}
		var msg mcp.Message
		if err := dec.Decode(&msg); err != nil {
			t.Fatal(err)
		}
		if msg.Method == "roots/list" {
			writeResp(clientOut, msg.ID, map[string]any{
				"roots": []map[string]any{{"uri": "file:///wt/one", "name": "one"}},
			})
			time.Sleep(100 * time.Millisecond)
			mb.inspectSnap = mcp.InspectSnapshot{World: sampleWorld("/wt/one", "r1")}
			res, err := srv.InvokeTool(ctx, mcp.CallToolParams{
				Name: "oberth_inspect", Arguments: mustJSON(map[string]any{}),
			})
			if err != nil || res.IsError {
				t.Fatalf("inspect with single cached root: %v %+v", err, res)
			}
			_ = clientOut.Close()
			cancel()
			return
		}
	}
}

func TestMCPCancelledAbortTool(t *testing.T) {
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	mb := &mockBackend{upBlock: make(chan struct{})}
	srv := mcp.NewServer(mcp.Options{Backend: mb, PinnedWorktree: t.TempDir()})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		defer serverOut.Close()
		_ = srv.Serve(ctx, serverIn, serverOut)
	}()

	msgCh := make(chan mcp.Message, 8)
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

	writeReq(clientOut, 1, "initialize", map[string]any{
		"protocolVersion": mcp.ProtocolVersionLatest,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test"},
	})
	select {
	case <-msgCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initialize response")
	}
	writeNotif(clientOut, "notifications/initialized", map[string]any{})
	writeReq(clientOut, 2, "tools/call", map[string]any{
		"name":      "oberth_up",
		"arguments": map[string]any{},
	})

	waitStart := time.Now()
	for mb.upCalls.Load() == 0 {
		if time.Since(waitStart) > 2*time.Second {
			t.Fatal("timed out waiting for oberth_up to enter backend")
		}
		time.Sleep(5 * time.Millisecond)
	}
	writeNotif(clientOut, "notifications/cancelled", map[string]any{"requestId": json.RawMessage(`2`)})

	deadline := time.After(2 * time.Second)
	gotCancelResp := false
	for !gotCancelResp {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for cancelled tool response")
		case msg, ok := <-msgCh:
			if !ok {
				gotCancelResp = true
				break
			}
			if string(msg.ID) == "2" {
				gotCancelResp = true
			}
		}
	}
	_ = clientOut.Close()
	cancel()
	select {
	case <-serveDone:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not shut down after cancel")
	}
}

func TestMCPStdioResilienceBlankAndOversizeLines(t *testing.T) {
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	srv := mcp.NewServer(mcp.Options{Backend: &mockBackend{}, MaxMessageBytes: 1024})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, serverIn, serverOut) }()

	msgCh := make(chan mcp.Message, 8)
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

	_, _ = io.WriteString(clientOut, "\n   \n")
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
	// Send an oversize >MaxMessageBytes line, then a valid ping on the same stream.
	_, _ = io.WriteString(clientOut, `{"jsonrpc":"2.0","id":2,"method":"ping","params":{"pad":"`+strings.Repeat("x", 2048)+`"}}`+"\n")
	oversizeResp := nextMsg()
	if oversizeResp.Error == nil || oversizeResp.Error.Code != mcp.ErrInvalid {
		t.Fatalf("want ErrInvalid for oversize line, got %+v", oversizeResp)
	}
	writeReq(clientOut, 3, "ping", map[string]any{})
	pingResp := nextMsg()
	if pingResp.Error != nil || string(pingResp.ID) != "3" {
		t.Fatalf("subsequent ping failed after oversize line: resp=%+v", pingResp)
	}
	_ = clientOut.Close()
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPRootsNotRequestedBeforeInitialized(t *testing.T) {
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	srv := mcp.NewServer(mcp.Options{Backend: &mockBackend{}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, serverIn, serverOut) }()

	msgCh := make(chan mcp.Message, 8)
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

	writeReq(clientOut, 1, "initialize", map[string]any{
		"protocolVersion": mcp.ProtocolVersionLatest,
		"capabilities":    map[string]any{"roots": map[string]any{"listChanged": true}},
		"clientInfo":      map[string]any{"name": "test"},
	})
	initResp := <-msgCh
	if initResp.Error != nil || string(initResp.ID) != "1" {
		t.Fatalf("init resp = %+v", initResp)
	}
	// Server must NOT request roots/list before notifications/initialized.
	select {
	case early := <-msgCh:
		t.Fatalf("unexpected server message before notifications/initialized: %+v", early)
	case <-time.After(120 * time.Millisecond):
	}

	writeNotif(clientOut, "notifications/initialized", map[string]any{})
	select {
	case rootsReq := <-msgCh:
		if rootsReq.Method != "roots/list" {
			t.Fatalf("got method %q, want roots/list", rootsReq.Method)
		}
		writeResp(clientOut, rootsReq.ID, map[string]any{"roots": []map[string]any{}})
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for roots/list after notifications/initialized")
	}
	_ = clientOut.Close()
	cancel()
	<-errCh
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func writeReq(w io.Writer, id int, method string, params any) {
	b, _ := json.Marshal(params)
	idRaw, _ := json.Marshal(id)
	_ = json.NewEncoder(w).Encode(mcp.Message{JSONRPC: "2.0", ID: idRaw, Method: method, Params: b})
}

func writeNotif(w io.Writer, method string, params any) {
	b, _ := json.Marshal(params)
	_ = json.NewEncoder(w).Encode(mcp.Message{JSONRPC: "2.0", Method: method, Params: b})
}

func writeResp(w io.Writer, id json.RawMessage, result any) {
	b, _ := json.Marshal(result)
	_ = json.NewEncoder(w).Encode(mcp.Message{JSONRPC: "2.0", ID: id, Result: b})
}

func callToolOnWire(t *testing.T, w io.Writer, r io.Reader, name string, args map[string]any) (mcp.CallToolResult, error) {
	t.Helper()
	writeReq(w, 9, "tools/call", map[string]any{"name": name, "arguments": args})
	dec := json.NewDecoder(bufio.NewReader(r))
	for {
		var msg mcp.Message
		if err := dec.Decode(&msg); err != nil {
			return mcp.CallToolResult{}, err
		}
		if string(msg.ID) == "9" {
			var res mcp.CallToolResult
			if err := json.Unmarshal(msg.Result, &res); err != nil {
				return mcp.CallToolResult{}, err
			}
			return res, nil
		}
	}
}