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