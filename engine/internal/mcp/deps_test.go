package mcp_test

import (
	"os/exec"
	"strings"
	"testing"
)

func TestMCPDependencyClosure(t *testing.T) {
	t.Helper()
	modBytes, err := exec.Command("go", "list", "-m").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -m: %v\n%s", err, modBytes)
	}
	prefix := strings.TrimSpace(string(modBytes)) + "/"
	forbidden := []string{
		"internal/attn/model",
		"internal/attn/engine",
		"internal/cmd",
	}
	for _, target := range []string{
		"github.com/sheathedsharp/option-berth/engine/internal/mcp",
		"github.com/sheathedsharp/option-berth/engine/internal/attn",
	} {
		out, err := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", target).CombinedOutput()
		if err != nil {
			t.Fatalf("go list %s: %v\n%s", target, err, out)
		}
		for _, line := range strings.Fields(string(out)) {
			path := strings.TrimPrefix(line, prefix)
			for _, bad := range forbidden {
				if path == bad || strings.HasPrefix(path, bad+"/") {
					t.Fatalf("%s depends on forbidden package %s", target, path)
				}
			}
		}
	}
}