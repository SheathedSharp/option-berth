package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
)

const defaultMaxMessageBytes = 4 << 20

var errLineTooLong = errors.New("mcp: line exceeds max message size")

// Options configures the v5 3-primitive MCP stdio server.
type Options struct {
	Backend         Backend
	PinnedWorktree  string
	DefaultWorktree string
	ReadOnly        bool
	Version         string
	ErrOut          io.Writer
	MaxMessageBytes int
}

// Server is a compact bidirectional MCP stdio server exposing berth_sense,
// berth_apply, and berth_verify.
type Server struct {
	opts Options

	initialized atomic.Bool
	clientRoots atomic.Bool

	rootsMu sync.RWMutex
	roots   []string

	out      *jsonlWriter
	serveCtx context.Context

	inflightMu sync.Mutex
	inflight   map[string]context.CancelFunc
	wg         sync.WaitGroup

	pendingMu sync.Mutex
	pending   map[string]chan Message
	nextSrvID atomic.Uint64
}

// NewServer constructs an MCP stdio server.
func NewServer(opts Options) *Server {
	if opts.Backend == nil {
		opts.Backend = NewKernelBackend("")
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.ErrOut == nil {
		opts.ErrOut = io.Discard
	}
	if opts.MaxMessageBytes <= 0 {
		opts.MaxMessageBytes = defaultMaxMessageBytes
	}
	return &Server{
		opts:     opts,
		inflight: map[string]context.CancelFunc{},
		pending:  map[string]chan Message{},
	}
}

// Serve processes JSON-RPC 2.0 frames over stdio until EOF or context cancel.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	serveCtx, serveCancel := context.WithCancel(ctx)
	defer serveCancel()
	s.serveCtx = serveCtx
	s.out = newJSONLWriter(w)
	reader := bufio.NewReader(r)

	shutdown := func() {
		serveCancel()
		s.cancelAllInflight()
		s.wg.Wait()
	}

	for {
		select {
		case <-ctx.Done():
			shutdown()
			return ctx.Err()
		default:
		}
		line, err := readLineLimited(reader, s.opts.MaxMessageBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				shutdown()
				return nil
			}
			if errors.Is(err, errLineTooLong) {
				_ = s.writeError(nil, &JSONRPCError{Code: ErrInvalid, Message: "message exceeds max size"})
				continue
			}
			shutdown()
			return err
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var msg Message
		if err := json.Unmarshal(line, &msg); err != nil {
			_ = s.writeError(nil, &JSONRPCError{Code: ErrParse, Message: "Parse error"})
			continue
		}
		if len(msg.Method) > 0 && len(msg.ID) == 0 {
			s.handleNotification(serveCtx, msg)
			continue
		}
		if len(msg.Method) == 0 && len(msg.ID) > 0 {
			s.deliverPending(msg)
			continue
		}
		if len(msg.ID) == 0 {
			continue
		}
		if msg.Method == "initialize" {
			result, rpcErr := s.handleInitialize(msg.Params)
			if rpcErr != nil {
				_ = s.writeError(msg.ID, rpcErr)
			} else {
				_ = s.writeResult(msg.ID, result)
			}
			continue
		}
		if !s.initialized.Load() && msg.Method != "ping" {
			code := ErrNotInit
			if msg.Method == "" {
				code = ErrInvalid
			}
			_ = s.writeError(msg.ID, &JSONRPCError{Code: code, Message: "Server not initialized"})
			continue
		}
		idKey := string(msg.ID)
		reqCtx, cancel := context.WithCancel(serveCtx)
		s.inflightMu.Lock()
		s.inflight[idKey] = cancel
		s.inflightMu.Unlock()
		s.wg.Add(1)
		go func(m Message, reqCtx context.Context, idKey string) {
			defer s.wg.Done()
			defer func() {
				cancel()
				s.inflightMu.Lock()
				delete(s.inflight, idKey)
				s.inflightMu.Unlock()
			}()
			result, rpcErr := s.dispatch(reqCtx, m)
			if rpcErr != nil {
				_ = s.writeError(m.ID, rpcErr)
				return
			}
			_ = s.writeResult(m.ID, result)
		}(msg, reqCtx, idKey)
	}
}

func (s *Server) handleInitialize(raw json.RawMessage) (InitializeResult, *JSONRPCError) {
	var p InitializeParams
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &p)
	}
	if p.Capabilities.Roots != nil {
		s.clientRoots.Store(true)
	}
	proto := ProtocolVersionLatest
	for _, supported := range SupportedProtocolVersions {
		if p.ProtocolVersion == supported {
			proto = supported
			break
		}
	}
	s.initialized.Store(true)
	return InitializeResult{
		ProtocolVersion: proto,
		Capabilities: ServerCapabilities{
			Tools:     &ToolsCapability{ListChanged: false},
			Resources: &ResourcesCapability{Subscribe: false, ListChanged: false},
		},
		ServerInfo:   Implementation{Name: "option-berth", Version: s.opts.Version},
		Instructions: "Use berth_sense to observe live topology/errors/port conflicts, berth_apply for isolated up/fork/restart/checkpoint/reset/down (never kill sibling containers or edit tracked files for port collisions), and berth_verify for single-shot HTTP/Git/sibling proof.",
	}, nil
}

func (s *Server) handleNotification(ctx context.Context, msg Message) {
	switch msg.Method {
	case "notifications/initialized":
		if s.clientRoots.Load() {
			go s.refreshRoots(ctx)
		}
	case "notifications/roots/list_changed":
		if s.clientRoots.Load() {
			go s.refreshRoots(ctx)
		}
	case "notifications/cancelled":
		var p CancelledParams
		if json.Unmarshal(msg.Params, &p) == nil && len(p.RequestID) > 0 {
			s.inflightMu.Lock()
			if cancel, ok := s.inflight[string(p.RequestID)]; ok {
				cancel()
			}
			s.inflightMu.Unlock()
		}
	}
}

func (s *Server) dispatch(ctx context.Context, msg Message) (any, *JSONRPCError) {
	switch msg.Method {
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return listToolsResult(s.opts.ReadOnly), nil
	case "tools/call":
		var params CallToolParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return nil, &JSONRPCError{Code: ErrParams, Message: "Invalid params"}
		}
		return s.handleToolCall(ctx, params), nil
	case "resources/list":
		return map[string]any{"resources": mcpResources()}, nil
	case "resources/templates/list":
		return map[string]any{"resourceTemplates": mcpResourceTemplates()}, nil
	case "resources/read":
		var p ReadResourceParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return nil, &JSONRPCError{Code: ErrParams, Message: "Invalid params"}
		}
		res, err := s.handleResourceRead(ctx, p.URI)
		if err != nil {
			env := ClassifyError(err)
			return nil, &JSONRPCError{Code: ErrParams, Message: env.Message, Data: env}
		}
		return res, nil
	default:
		return nil, &JSONRPCError{Code: ErrNotFound, Message: "Method not found"}
	}
}

func (s *Server) handleToolCall(ctx context.Context, params CallToolParams) CallToolResult {
	switch params.Name {
	case "berth_sense":
		return s.callSense(ctx, params.Arguments)
	case "berth_apply":
		if s.opts.ReadOnly {
			return toolErrorResult(&CodedError{Code: "read_only", Message: "berth_apply is disabled in --read-only mode"})
		}
		return s.callApply(ctx, params.Arguments)
	case "berth_verify":
		return s.callVerify(ctx, params.Arguments)
	default:
		return toolErrorResult(&CodedError{
			Code:    "unknown_tool",
			Message: "unknown tool: " + params.Name,
			Hint:    "use berth_sense, berth_apply, or berth_verify",
		})
	}
}

func (s *Server) callSense(ctx context.Context, raw json.RawMessage) CallToolResult {
	var args struct {
		Worktree      string `json:"worktree"`
		All           bool   `json:"all"`
		SinceRevision string `json:"since_revision"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return toolErrorResult(&CodedError{Code: "invalid_params", Message: "invalid berth_sense arguments: " + err.Error()})
		}
	}
	if args.All {
		baseDir := strings.TrimSpace(args.Worktree)
		if baseDir == "" {
			baseDir, _ = s.resolveWorktree(ctx, "")
		}
		res, err := s.opts.Backend.SenseAll(ctx, baseDir)
		if err != nil {
			return toolErrorResult(err)
		}
		return toolOKResult(res)
	}
	root, err := s.resolveWorktree(ctx, args.Worktree)
	if err != nil {
		return toolErrorResult(err)
	}
	st, err := s.opts.Backend.Sense(ctx, berth.SenseRequest{
		WorktreeRoot:  root,
		SinceRevision: strings.TrimSpace(args.SinceRevision),
	})
	if err != nil {
		return toolErrorResult(err)
	}
	if args.SinceRevision != "" && st.Revision == strings.TrimSpace(args.SinceRevision) {
		return toolOKResult(map[string]any{
			"unchanged": true,
			"revision":  st.Revision,
			"health":    st.Health,
		})
	}
	return toolOKResult(st)
}

func (s *Server) callApply(ctx context.Context, raw json.RawMessage) CallToolResult {
	var args struct {
		Action     string   `json:"action"`
		Worktree   string   `json:"worktree"`
		Only       []string `json:"only"`
		BorrowDeps bool     `json:"borrow_deps"`
		Parent     string   `json:"parent"`
		Ephemeral  bool     `json:"ephemeral"`
		Checkpoint string   `json:"checkpoint"`
		Build      bool     `json:"build"`
		Force      bool     `json:"force"`
		Wait       *bool    `json:"wait"`
		Name       string   `json:"name"`
		Cmd        string   `json:"cmd"`
		Port       int      `json:"port"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return toolErrorResult(&CodedError{Code: "invalid_params", Message: "invalid berth_apply arguments: " + err.Error()})
	}
	root, err := s.resolveWorktree(ctx, args.Worktree)
	if err != nil {
		return toolErrorResult(err)
	}
	wait := true
	if args.Wait != nil {
		wait = *args.Wait
	}
	parent := strings.TrimSpace(args.Parent)
	if parent != "" && !filepath.IsAbs(parent) {
		if resolved, rErr := s.resolveWorktree(ctx, parent); rErr == nil {
			parent = resolved
		}
	}
	receipt, err := s.opts.Backend.Apply(ctx, berth.ApplyRequest{
		WorktreeRoot:   root,
		Action:         berth.ApplyAction(strings.ToLower(strings.TrimSpace(args.Action))),
		Only:           args.Only,
		BorrowDeps:     args.BorrowDeps,
		ParentWorktree: parent,
		Ephemeral:      args.Ephemeral,
		CheckpointName: args.Checkpoint,
		Build:          args.Build,
		Force:          args.Force,
		Wait:           wait,
		AdHocName:      args.Name,
		AdHocCmd:       args.Cmd,
		AdHocPort:      args.Port,
	})
	if err != nil {
		if receipt.Error == "" {
			receipt.Error = err.Error()
		}
		return CallToolResult{
			Content:           []ContentBlock{{Type: "text", Text: compactString(receipt)}},
			StructuredContent: receipt,
			IsError:           true,
		}
	}
	return toolOKResult(receipt)
}

func (s *Server) callVerify(ctx context.Context, raw json.RawMessage) CallToolResult {
	var args struct {
		Worktree      string   `json:"worktree"`
		URLs          []string `json:"urls"`
		HTTPPath      string   `json:"http_path"`
		CheckGitClean bool     `json:"check_git_clean"`
		CheckSiblings bool     `json:"check_siblings"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return toolErrorResult(&CodedError{Code: "invalid_params", Message: "invalid berth_verify arguments: " + err.Error()})
		}
	}
	root, err := s.resolveWorktree(ctx, args.Worktree)
	if err != nil {
		return toolErrorResult(err)
	}
	receipt, err := s.opts.Backend.Verify(ctx, berth.VerifyRequest{
		WorktreeRoot:  root,
		URLs:          args.URLs,
		HTTPPath:      args.HTTPPath,
		CheckGitClean: args.CheckGitClean,
		CheckSiblings: args.CheckSiblings,
	})
	if err != nil {
		return toolErrorResult(err)
	}
	return toolOKResult(receipt)
}

func (s *Server) resolveWorktree(ctx context.Context, explicit string) (string, error) {
	explicit = strings.TrimSpace(explicit)
	if explicit != "" && !filepath.IsAbs(explicit) {
		base := s.opts.PinnedWorktree
		if base == "" {
			base = s.opts.DefaultWorktree
		}
		if all, err := s.opts.Backend.SenseAll(ctx, base); err == nil {
			if matched, ok, mErr := MatchKnownWorktree(explicit, all.Worktrees); mErr != nil {
				return "", mErr
			} else if ok {
				return matched, nil
			}
		}
	}
	s.rootsMu.RLock()
	roots := append([]string(nil), s.roots...)
	s.rootsMu.RUnlock()
	return ResolveWorktree(explicit, s.opts.PinnedWorktree, roots, s.opts.DefaultWorktree)
}

func (s *Server) refreshRoots(ctx context.Context) {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	idNum := s.nextSrvID.Add(1)
	idRaw, _ := json.Marshal(idNum)
	idKey := string(idRaw)
	ch := make(chan Message, 1)
	s.pendingMu.Lock()
	s.pending[idKey] = ch
	s.pendingMu.Unlock()
	defer func() {
		s.pendingMu.Lock()
		delete(s.pending, idKey)
		s.pendingMu.Unlock()
	}()
	_ = s.out.write(Message{JSONRPC: "2.0", ID: idRaw, Method: "roots/list"})
	select {
	case <-reqCtx.Done():
	case resp := <-ch:
		if resp.Error == nil && len(resp.Result) > 0 {
			var res ListRootsResult
			if json.Unmarshal(resp.Result, &res) == nil {
				s.rootsMu.Lock()
				s.roots = RootsFromMCP(res.Roots)
				s.rootsMu.Unlock()
			}
		}
	}
}

func (s *Server) deliverPending(msg Message) {
	s.pendingMu.Lock()
	ch, ok := s.pending[string(msg.ID)]
	s.pendingMu.Unlock()
	if ok {
		select {
		case ch <- msg:
		default:
		}
	}
}

func (s *Server) cancelAllInflight() {
	s.inflightMu.Lock()
	for _, cancel := range s.inflight {
		cancel()
	}
	s.inflightMu.Unlock()
}

func (s *Server) writeResult(id json.RawMessage, result any) error {
	raw, err := compactMarshal(result)
	if err != nil {
		return s.writeError(id, &JSONRPCError{Code: ErrInternal, Message: err.Error()})
	}
	return s.out.write(Message{JSONRPC: "2.0", ID: id, Result: raw})
}

func (s *Server) writeError(id json.RawMessage, rpcErr *JSONRPCError) error {
	return s.out.write(Message{JSONRPC: "2.0", ID: id, Error: rpcErr})
}

func toolOKResult(payload any) CallToolResult {
	return CallToolResult{
		Content:           []ContentBlock{{Type: "text", Text: compactString(payload)}},
		StructuredContent: payload,
	}
}

func toolErrorResult(err error) CallToolResult {
	env := ClassifyError(err)
	return CallToolResult{
		Content:           []ContentBlock{{Type: "text", Text: compactString(env)}},
		StructuredContent: env,
		IsError:           true,
	}
}

func readLineLimited(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		part, isPrefix, err := r.ReadLine()
		if err != nil {
			if len(buf) > 0 && errors.Is(err, io.EOF) {
				return buf, nil
			}
			return nil, err
		}
		if len(buf)+len(part) > max {
			for isPrefix {
				_, isPrefix, err = r.ReadLine()
				if err != nil {
					break
				}
			}
			return nil, errLineTooLong
		}
		buf = append(buf, part...)
		if !isPrefix {
			return buf, nil
		}
	}
}
