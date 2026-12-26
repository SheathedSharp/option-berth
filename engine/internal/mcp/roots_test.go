package mcp_test

import (
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
)

func TestFileURIToPath(t *testing.T) {
	if p, ok := mcp.FileURIToPath("file:///tmp/a%20b"); !ok || p != "/tmp/a b" {
		t.Fatalf("path = %q ok=%v", p, ok)
	}
	if p, ok := mcp.FileURIToPath("file:///tmp/100%25"); !ok || p != "/tmp/100%" {
		t.Fatalf("percent path = %q ok=%v, want /tmp/100%%", p, ok)
	}
	if _, ok := mcp.FileURIToPath("file://"); ok {
		t.Fatal("expected reject empty file URI")
	}
	if _, ok := mcp.FileURIToPath("file://localhost"); ok {
		t.Fatal("expected reject host-only file URI")
	}
	if _, ok := mcp.FileURIToPath("http://evil"); ok {
		t.Fatal("expected reject non-file")
	}
	if _, ok := mcp.FileURIToPath("file://remote.host/tmp"); ok {
		t.Fatal("expected reject remote host")
	}
}

func TestResolveWorktreeFailClosed(t *testing.T) {
	if _, err := mcp.ResolveWorktree("", "", nil, ""); err == nil {
		t.Fatal("want fail-closed with no roots")
	}
	if _, err := mcp.ResolveWorktree("", "", []string{"/a", "/b"}, ""); err == nil {
		t.Fatal("want fail-closed with two roots")
	}
	got, err := mcp.ResolveWorktree("", "", []string{"/only/root"}, "")
	if err != nil || got != "/only/root" {
		t.Fatalf("got %q err=%v", got, err)
	}
}

func TestResolveWorktreeDefaultFromCWD(t *testing.T) {
	fallback := t.TempDir()
	got, err := mcp.ResolveWorktree("", "", nil, fallback)
	if err != nil || got != fallback {
		t.Fatalf("fallback: got %q err=%v", got, err)
	}
	if _, err := mcp.ResolveWorktree("", "", nil, ""); err == nil {
		t.Fatal("want fail-closed with empty default")
	}
}

func TestResolveWorktreeOverrides(t *testing.T) {
	explicit := t.TempDir()
	pinned := t.TempDir()
	got, err := mcp.ResolveWorktree(explicit, pinned, []string{"/other"}, "")
	if err != nil || got != explicit {
		t.Fatalf("explicit: got %q err=%v", got, err)
	}
	got, err = mcp.ResolveWorktree("", pinned, []string{"/other"}, "")
	if err != nil || got != pinned {
		t.Fatalf("pinned: got %q err=%v", got, err)
	}
}

func TestMatchKnownWorktreeByBasenameIdentityBranchAndAmbiguity(t *testing.T) {
	entries := []mcp.WorktreeEntry{
		{Root: "/tmp/work/ztnet", Identity: "wt_main111", Group: "ztnet", Branch: "main", Exists: true},
		{Root: "/tmp/work/ztnet-peer", Identity: "wt_peer222", Group: "ztnet@peer", Branch: "feat/peer", Exists: true},
	}
	for _, tc := range []struct {
		selector string
		want     string
	}{
		{"ztnet-peer", "/tmp/work/ztnet-peer"},
		{"wt_peer222", "/tmp/work/ztnet-peer"},
		{"ztnet@peer", "/tmp/work/ztnet-peer"},
		{"feat/peer", "/tmp/work/ztnet-peer"},
	} {
		got, ok, err := mcp.MatchKnownWorktree(tc.selector, entries)
		if err != nil || !ok || got != tc.want {
			t.Fatalf("MatchKnownWorktree(%q) = (%q, %v, %v), want (%q, true, nil)", tc.selector, got, ok, err, tc.want)
		}
	}

	if got, ok, err := mcp.MatchKnownWorktree("unknown", entries); err != nil || ok || got != "" {
		t.Fatalf("unknown selector = (%q, %v, %v), want empty/false/nil", got, ok, err)
	}

	ambiguous := []mcp.WorktreeEntry{
		{Root: "/tmp/a/app", Branch: "main", Exists: true},
		{Root: "/tmp/b/app", Branch: "main", Exists: true},
	}
	if _, _, err := mcp.MatchKnownWorktree("app", ambiguous); err == nil {
		t.Fatal("expected invalid_params error for ambiguous basename")
	}
}
