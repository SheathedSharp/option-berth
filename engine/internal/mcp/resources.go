package mcp

import (
	"context"
	"errors"
	"strings"
	"sync"
)

const (
	uriWorktrees     = "oberth://worktrees"
	uriWorktreeWorld = "oberth://worktree/"
)

type resourceHub struct {
	srv *Server

	subsMu sync.Mutex
	subs   map[string]int

	subMu     sync.Mutex
	subCancel context.CancelFunc
	subDone   chan struct{}
}

func newResourceHub(s *Server) *resourceHub {
	return &resourceHub{srv: s, subs: map[string]int{}}
}

func mcpResources() []Resource {
	return []Resource{{
		URI: uriWorktrees, Name: "worktrees", Description: "Known oberth worktrees", MIMEType: "application/json",
	}}
}

func mcpResourceTemplates() []ResourceTemplate {
	return []ResourceTemplate{{
		URITemplate: uriWorktreeWorld + "{identity}/world",
		Name:        "worktree world",
		Description: "Runtime world JSON for one worktree identity",
		MIMEType:    "application/json",
	}}
}

func (h *resourceHub) handleList() map[string]any {
	return map[string]any{
		"resources": mcpResources(),
	}
}

func (h *resourceHub) handleTemplatesList() map[string]any {
	return map[string]any{
		"resourceTemplates": mcpResourceTemplates(),
	}
}

func parseWorktreeWorldURI(uri string) (string, bool) {
	if !strings.HasPrefix(uri, uriWorktreeWorld) || !strings.HasSuffix(uri, "/world") {
		return "", false
	}
	identity := strings.TrimSuffix(strings.TrimPrefix(uri, uriWorktreeWorld), "/world")
	if identity == "" || strings.Contains(identity, "/") {
		return "", false
	}
	return identity, true
}

func (h *resourceHub) handleRead(ctx context.Context, uri string) (ReadResourceResult, error) {
	if h.srv.opts.Backend == nil {
		return ReadResourceResult{}, &CodedError{Code: "internal", Message: "backend not configured"}
	}
	switch {
	case uri == uriWorktrees:
		snap, err := h.srv.opts.Backend.Worktrees(ctx, WorktreesRequest{})
		if err != nil {
			return ReadResourceResult{}, err
		}
		return ReadResourceResult{Contents: []ResourceContent{{
			URI: uri, MIMEType: "application/json", Text: compactString(snap),
		}}}, nil
	default:
		identity, ok := parseWorktreeWorldURI(uri)
		if !ok {
			return ReadResourceResult{}, &CodedError{Code: "invalid_params", Message: "unsupported resource URI"}
		}
		trees, err := h.srv.opts.Backend.Worktrees(ctx, WorktreesRequest{})
		if err != nil {
			return ReadResourceResult{}, err
		}
		var root string
		for _, w := range trees.Worktrees {
			if w.Identity == identity {
				root = w.Root
				break
			}
		}
		if root == "" {
			return ReadResourceResult{}, &CodedError{Code: "not_found", Message: "worktree identity not found"}
		}
		snap, err := h.srv.opts.Backend.Inspect(ctx, InspectRequest{WorktreeRoot: root})
		if err != nil {
			return ReadResourceResult{}, err
		}
		return ReadResourceResult{Contents: []ResourceContent{{
			URI: uri, MIMEType: "application/json", Text: compactString(snap.World),
		}}}, nil
	}
}

func (h *resourceHub) subscribe(baseCtx context.Context, uri string) error {
	if err := validateResourceURI(uri); err != nil {
		return err
	}
	h.subsMu.Lock()
	h.subs[uri]++
	hasSubs := len(h.subs) > 0
	h.subsMu.Unlock()
	if hasSubs {
		h.ensureSubscribed(baseCtx)
	}
	return nil
}

func (h *resourceHub) unsubscribe(uri string) {
	h.subsMu.Lock()
	if h.subs[uri] > 0 {
		h.subs[uri]--
		if h.subs[uri] == 0 {
			delete(h.subs, uri)
		}
	}
	empty := len(h.subs) == 0
	h.subsMu.Unlock()
	if empty {
		h.stopSubscribe()
	}
}

func validateResourceURI(uri string) error {
	if uri == uriWorktrees {
		return nil
	}
	if _, ok := parseWorktreeWorldURI(uri); ok {
		return nil
	}
	return errors.New("unsupported resource URI")
}

func (h *resourceHub) ensureSubscribed(baseCtx context.Context) {
	if h.srv.opts.Backend == nil {
		return
	}
	h.subMu.Lock()
	if h.subCancel != nil {
		h.subMu.Unlock()
		return
	}
	subCtx, cancel := context.WithCancel(baseCtx)
	done := make(chan struct{})
	h.subCancel = cancel
	h.subDone = done
	h.subMu.Unlock()

	go func() {
		defer close(done)
		defer func() {
			h.subMu.Lock()
			if h.subDone == done {
				h.subCancel = nil
				h.subDone = nil
			}
			h.subMu.Unlock()
		}()
		_ = h.srv.opts.Backend.Subscribe(subCtx, func(chg WorktreeChange) {
			h.subsMu.Lock()
			uris := make([]string, 0, len(h.subs))
			for uri := range h.subs {
				if uri == uriWorktrees {
					uris = append(uris, uri)
					continue
				}
				if chg.Identity != "" && uri == uriWorktreeWorld+chg.Identity+"/world" {
					uris = append(uris, uri)
				}
			}
			h.subsMu.Unlock()
			for _, uri := range uris {
				h.srv.notify("notifications/resources/updated", ResourceUpdatedParams{URI: uri})
			}
		})
	}()
}

func (h *resourceHub) stopSubscribe() {
	h.subMu.Lock()
	cancel := h.subCancel
	done := h.subDone
	h.subCancel = nil
	h.subDone = nil
	h.subMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (h *resourceHub) shutdown() {
	h.subsMu.Lock()
	h.subs = map[string]int{}
	h.subsMu.Unlock()
	h.stopSubscribe()
}
