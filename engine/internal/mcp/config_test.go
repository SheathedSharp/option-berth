package mcp_test

import (
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
)

func TestRenderClientConfigTargets(t *testing.T) {
	for _, target := range []string{"generic", "claude", "cursor"} {
		out, err := mcp.RenderClientConfig(target, "/bin/oberth", "/wt", true)
		if err != nil || !strings.Contains(out, "read-only") {
			t.Fatalf("%s: %q err=%v", target, out, err)
		}
	}
	out, err := mcp.RenderClientConfig("codex", "/bin/oberth", "", false)
	if err != nil || !strings.Contains(out, "[mcp_servers.option_berth]") {
		t.Fatalf("codex: %q err=%v", out, err)
	}
}