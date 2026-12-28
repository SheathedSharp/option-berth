package mcp

import (
	"context"
	"net/url"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
)

func mcpResources() []Resource {
	return []Resource{
		{
			URI:         "berth://worktrees",
			Name:        "Worktrees",
			Description: "All Git worktrees and active berths with ports, health, and URLs.",
			MIMEType:    "application/json",
		},
		{
			URI:         "berth://berth/state",
			Name:        "Active Berth State",
			Description: "Canonical BerthState for the default/pinned worktree.",
			MIMEType:    "application/json",
		},
	}
}

func mcpResourceTemplates() []ResourceTemplate {
	return []ResourceTemplate{
		{
			URITemplate: "berth://berth/state?worktree={path}",
			Name:        "Worktree Berth State",
			Description: "Canonical BerthState for an explicit worktree path.",
			MIMEType:    "application/json",
		},
	}
}

func (s *Server) handleResourceRead(ctx context.Context, uri string) (ReadResourceResult, error) {
	u, err := url.Parse(strings.TrimSpace(uri))
	if err != nil || u.Scheme != "berth" {
		return ReadResourceResult{}, &CodedError{Code: "invalid_params", Message: "unsupported resource URI: " + uri}
	}
	switch u.Host + u.Path {
	case "worktrees":
		baseDir := s.opts.PinnedWorktree
		if baseDir == "" {
			baseDir = s.opts.DefaultWorktree
		}
		res, err := s.opts.Backend.SenseAll(ctx, baseDir)
		if err != nil {
			return ReadResourceResult{}, err
		}
		return ReadResourceResult{
			Contents: []ResourceContent{{
				URI:      uri,
				MIMEType: "application/json",
				Text:     compactString(res),
			}},
		}, nil
	case "berth/state":
		explicit := u.Query().Get("worktree")
		root, err := s.resolveWorktree(ctx, explicit)
		if err != nil {
			return ReadResourceResult{}, err
		}
		st, err := s.opts.Backend.Sense(ctx, berth.SenseRequest{WorktreeRoot: root})
		if err != nil {
			return ReadResourceResult{}, err
		}
		return ReadResourceResult{
			Contents: []ResourceContent{{
				URI:      uri,
				MIMEType: "application/json",
				Text:     compactString(st),
			}},
		}, nil
	default:
		return ReadResourceResult{}, &CodedError{Code: "not_found", Message: "unknown resource URI: " + uri}
	}
}
