package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
)

func TestHookPreToolBlocksSiblingBlastRadiusAndAsksOnManifestEdit(t *testing.T) {
	t.Setenv("BERTH_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BERTH_NO_KERNEL", "1")

	siblingRoot := t.TempDir()
	activeRoot := t.TempDir()
	if err := berth.SaveRecord(&berth.BerthRecord{
		WorktreeID:     "wt_sibling",
		Root:           siblingRoot,
		Name:           "main",
		Slug:           "main",
		ComposeProject: "berth-wt_sibling",
		PortAllocations: map[string][]int{
			"web": {3000},
		},
		NativeRuns: []berth.NativeRunRecord{
			{Name: "web", PID: os.Getpid(), Ports: []int{3000}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Destructive command targeting sibling compose project is denied by PreToolUse.
	hookHostFlag = "claude"
	hookProjectFlag = activeRoot
	var out bytes.Buffer
	hookPreToolCmd.SetIn(strings.NewReader(`{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":"` + activeRoot + `","tool_input":{"command":"docker compose -p berth-wt_sibling down -v"}}`))
	hookPreToolCmd.SetOut(&out)
	if err := runHookPreTool(hookPreToolCmd, nil); err != nil {
		t.Fatalf("runHookPreTool failed: %v", err)
	}
	if !strings.Contains(out.String(), `"permissionDecision":"deny"`) || !strings.Contains(out.String(), "Option-Berth Shield") {
		t.Fatalf("expected blast-radius deny, got:\n%s", out.String())
	}

	// 2. Editing an existing oberth.yaml triggers unified-diff ask confirmation.
	manifest := filepath.Join(activeRoot, "oberth.yaml")
	if err := os.WriteFile(manifest, []byte("name: demo\nservices:\n  - name: web\n    cmd: npm run dev\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	hookPreToolCmd.SetIn(strings.NewReader(`{"hook_event_name":"PreToolUse","tool_name":"Write","cwd":"` + activeRoot + `","tool_input":{"file_path":"` + manifest + `","content":"name: demo\nservices:\n  - name: web\n    cmd: npm start\n"}}`))
	hookPreToolCmd.SetOut(&out)
	if err := runHookPreTool(hookPreToolCmd, nil); err != nil {
		t.Fatalf("runHookPreTool(manifest) failed: %v", err)
	}
	if !strings.Contains(out.String(), `"permissionDecision":"ask"`) || !strings.Contains(out.String(), "-    cmd: npm run dev") {
		t.Fatalf("expected manifest diff ask, got:\n%s", out.String())
	}
}

func TestHookPostToolAndStopStaySilentWhenNoActiveFailure(t *testing.T) {
	t.Setenv("BERTH_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BERTH_NO_KERNEL", "1")

	repo := t.TempDir()
	hookHostFlag = "claude"
	hookProjectFlag = repo

	var out bytes.Buffer
	hookPostToolCmd.SetIn(strings.NewReader(`{"hook_event_name":"PostToolUse","tool_name":"Bash","cwd":"` + repo + `"}`))
	hookPostToolCmd.SetOut(&out)
	if err := runHookPostTool(hookPostToolCmd, nil); err != nil {
		t.Fatalf("runHookPostTool failed: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected 0-byte silent post-tool on idle repo, got %q", out.String())
	}

	hookStopCmd.SetIn(strings.NewReader(`{"hook_event_name":"Stop","cwd":"` + repo + `"}`))
	hookStopCmd.SetOut(&out)
	if err := runHookStop(hookStopCmd, nil); err != nil {
		t.Fatalf("runHookStop failed: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected 0-byte silent stop on idle repo, got %q", out.String())
	}
}

func TestResolveWorktreeRootDefaultsToCwd(t *testing.T) {
	flagProject = ""
	got, err := resolveWorktreeRoot("")
	if err != nil || !filepath.IsAbs(got) {
		t.Fatalf("resolveWorktreeRoot failed: got=%q err=%v", got, err)
	}
}
