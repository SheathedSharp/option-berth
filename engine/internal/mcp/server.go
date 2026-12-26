package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/attn"
)

const defaultMaxMessageBytes = 4 << 20

// ToolUsage describes one completed MCP tool call for optional local usage
// accounting. Nothing here carries logs, commands, or raw secrets.
type ToolUsage struct {
	Tool            string
	Scope           string
	WorktreeRoot    string
	Delta           bool
	LogsMode        string
	ServicesCount   int
	RootCauses      int
	ImpactedCount   int
	AlertsDelivered int
	BytesSaved      int64
}

// Options configures the MCP stdio server.
type Options struct {
	Backend         Backend
	PinnedWorktree  string
	DefaultWorktree string
	ReadOnly        bool
	Version         string
	ErrOut          io.Writer
	MaxMessageBytes int
	AlertPolicy     *attn.DeliveryPolicy
	OnToolCall      func(ToolUsage)
}

// Server is a bidirectional MCP stdio server.
type Server struct {
	opts    Options
	alerts  *alertSession
	inspect *inspectSession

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

	resources *resourceHub
}

// NewServer builds a server from options.
func NewServer(opts Options) *Server {
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.ErrOut == nil {
		opts.ErrOut = io.Discard
	}
	if opts.MaxMessageBytes <= 0 {
		opts.MaxMessageBytes = defaultMaxMessageBytes
	}
	s := &Server{
		opts:     opts,
		alerts:   newAlertSession(),
		inspect:  newInspectSession(),
		inflight: map[string]context.CancelFunc{},
		pending:  map[string]chan Message{},
	}
	s.resources = newResourceHub(s)
	return s
}

// Serve runs until EOF, ctx cancellation, or a fatal read error.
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
		s.resources.shutdown()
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
				_ = s.writeResponse(nil, &JSONRPCError{Code: ErrInvalid, Message: "message exceeds max size"})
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
			_ = s.writeResponse(nil, &JSONRPCError{Code: ErrParse, Message: "Parse error"})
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
		idKey := string(msg.ID)
		if msg.Method == "initialize" {
			result, rpcErr := s.handleInitialize(msg.Params)
			s.wg.Add(1)
			go func(id json.RawMessage, result any, rpcErr *JSONRPCError) {
				defer s.wg.Done()
				if rpcErr != nil {
					_ = s.writeResponse(id, rpcErr)
					return
				}
				_ = s.writeResult(id, result)
			}(msg.ID, result, rpcErr)
			continue
		}
		if !s.initialized.Load() && msg.Method != "ping" {
			code := ErrNotInit
			if msg.Method == "" {
				code = ErrInvalid
			}
			_ = s.writeResponse(msg.ID, &JSONRPCError{Code: code, Message: "Server not initialized"})
			continue
		}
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
				_ = s.writeResponse(m.ID, rpcErr)
				return
			}
			_ = s.writeResult(m.ID, result)
		}(msg, reqCtx, idKey)
	}
}

func (s *Server) dispatch(ctx context.Context, msg Message) (any, *JSONRPCError) {
	switch msg.Method {
	case "initialize":
		return s.handleInitialize(msg.Params)
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return s.handleToolsList(), nil
	case "tools/call":
		var params CallToolParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return nil, &JSONRPCError{Code: ErrParams, Message: "Invalid params"}
		}
		res, err := s.handleToolsCall(ctx, params)
		if err != nil {
			return nil, &JSONRPCError{Code: ErrInternal, Message: err.Error()}
		}
		return res, nil
	case "resources/list":
		return s.resources.handleList(), nil
	case "resources/templates/list":
		return s.resources.handleTemplatesList(), nil
	case "resources/read":
		var p ReadResourceParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return nil, &JSONRPCError{Code: ErrParams, Message: "Invalid params"}
		}
		res, err := s.resources.handleRead(ctx, p.URI)
		if err != nil {
			env := ClassifyError(err)
			return nil, &JSONRPCError{Code: ErrParams, Message: env.Message, Data: env}
		}
		return res, nil
	case "resources/subscribe":
		var p ReadResourceParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return nil, &JSONRPCError{Code: ErrParams, Message: "Invalid params"}
		}
		subBase := s.serveCtx
		if subBase == nil {
			subBase = context.Background()
		}
		if err := s.resources.subscribe(subBase, p.URI); err != nil {
			return nil, &JSONRPCError{Code: ErrParams, Message: err.Error()}
		}
		return map[string]any{}, nil
	case "resources/unsubscribe":
		var p ReadResourceParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return nil, &JSONRPCError{Code: ErrParams, Message: "Invalid params"}
		}
		s.resources.unsubscribe(p.URI)
		return map[string]any{}, nil
	default:
		return nil, &JSONRPCError{Code: ErrNotFound, Message: "Method not found"}
	}
}

func (s *Server) handleInitialize(raw json.RawMessage) (any, *JSONRPCError) {
	var params InitializeParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, &JSONRPCError{Code: ErrParams, Message: "Invalid params"}
	}
	ver := negotiateProtocol(params.ProtocolVersion)
	s.initialized.Store(true)
	if params.Capabilities.Roots != nil {
		s.clientRoots.Store(true)
	}
	return InitializeResult{
		ProtocolVersion: ver,
		Capabilities: ServerCapabilities{
			Tools:     &ToolsCapability{ListChanged: false},
			Resources: &ResourcesCapability{Subscribe: true, ListChanged: false},
			Logging:   &struct{}{},
		},
		ServerInfo:   Implementation{Name: "option-berth", Version: s.opts.Version},
		Instructions: serverInstructions(),
	}, nil
}

func serverInstructions() string {
	return "Call oberth_inspect once before changing runtime state (reports services, external_containers, port_conflicts, compose_hazards, and git worktrees). " +
		"On Compose repos without oberth.yaml, operate directly with isolated `docker compose -p` after inspecting—do not author oberth.yaml to wrap Compose, and never kill external/sibling holders. " +
		"For managed oberth.yaml projects: inspect → logs on failures → up/restart → inspect."
}

func negotiateProtocol(client string) string {
	for _, v := range SupportedProtocolVersions {
		if v == client {
			return v
		}
	}
	return ProtocolVersionLatest
}

func (s *Server) handleNotification(ctx context.Context, msg Message) {
	switch msg.Method {
	case "notifications/initialized":
		if s.clientRoots.Load() {
			s.startRefreshRoots(ctx)
		}
	case "notifications/roots/list_changed":
		s.startRefreshRoots(ctx)
	case "notifications/cancelled":
		var p CancelledParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return
		}
		idKey := string(p.RequestID)
		s.inflightMu.Lock()
		if cancel, ok := s.inflight[idKey]; ok {
			cancel()
		}
		s.inflightMu.Unlock()
	}
}

func (s *Server) cachedRoots() []string {
	s.rootsMu.RLock()
	defer s.rootsMu.RUnlock()
	out := make([]string, len(s.roots))
	copy(out, s.roots)
	return out
}

func (s *Server) setRoots(paths []string) {
	s.rootsMu.Lock()
	s.roots = append(s.roots[:0], paths...)
	s.rootsMu.Unlock()
}

func (s *Server) startRefreshRoots(ctx context.Context) {
	if !s.clientRoots.Load() || s.out == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.refreshRoots(ctx)
	}()
}

func (s *Server) refreshRoots(ctx context.Context) {
	if !s.clientRoots.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	id := s.allocServerID()
	ch := make(chan Message, 1)
	s.pendingMu.Lock()
	s.pending[id] = ch
	s.pendingMu.Unlock()
	defer func() {
		s.pendingMu.Lock()
		delete(s.pending, id)
		s.pendingMu.Unlock()
	}()
	req := Message{JSONRPC: "2.0", ID: json.RawMessage(id), Method: "roots/list"}
	if err := s.out.write(req); err != nil {
		return
	}
	select {
	case resp := <-ch:
		if resp.Error != nil || len(resp.Result) == 0 {
			return
		}
		var result ListRootsResult
		if err := json.Unmarshal(resp.Result, &result); err != nil {
			return
		}
		s.setRoots(RootsFromMCP(result.Roots))
	case <-ctx.Done():
	}
}

func (s *Server) allocServerID() string {
	n := s.nextSrvID.Add(1)
	return `"oberth-srv-` + itoa64(n) + `"`
}

func itoa64(n uint64) string {
	if n == 0 {
		return "0"
	}
	var buf [32]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func (s *Server) deliverPending(msg Message) bool {
	if len(msg.ID) == 0 {
		return false
	}
	idKey := string(msg.ID)
	s.pendingMu.Lock()
	ch, ok := s.pending[idKey]
	s.pendingMu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- msg:
	default:
	}
	return true
}

func (s *Server) writeResult(id json.RawMessage, result any) error {
	b, err := json.Marshal(result)
	if err != nil {
		return s.writeResponse(id, &JSONRPCError{Code: ErrInternal, Message: "marshal result"})
	}
	return s.out.write(Message{JSONRPC: "2.0", ID: id, Result: b})
}

func (s *Server) writeResponse(id json.RawMessage, rpcErr *JSONRPCError) error {
	if id == nil {
		return s.out.write(Message{JSONRPC: "2.0", Error: rpcErr})
	}
	return s.out.write(Message{JSONRPC: "2.0", ID: id, Error: rpcErr})
}

func (s *Server) notify(method string, params any) {
	if s.out == nil {
		return
	}
	b, err := json.Marshal(params)
	if err != nil {
		return
	}
	_ = s.out.write(Message{JSONRPC: "2.0", Method: method, Params: b})
}

func (s *Server) notifyProgress(token any, p StartProgress) {
	s.notify("notifications/progress", ProgressParams{
		ProgressToken: token, Progress: p.Progress, Total: p.Total, Message: p.Message,
	})
}

func (s *Server) cancelAllInflight() {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	for _, cancel := range s.inflight {
		cancel()
	}
}

var errLineTooLong = errors.New("line too long")

func readLineLimited(r *bufio.Reader, max int) ([]byte, error) {
	var buf bytes.Buffer
	for {
		b, err := r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) && buf.Len() > 0 {
				return buf.Bytes(), nil
			}
			return nil, err
		}
		if b == '\n' {
			return buf.Bytes(), nil
		}
		if buf.Len() >= max {
			for b != '\n' {
				b, err = r.ReadByte()
				if err != nil {
					return nil, errLineTooLong
				}
			}
			return nil, errLineTooLong
		}
		buf.WriteByte(b)
	}
}
