package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

func runHookCmdWithInput(t *testing.T, home, root, sub, host, stdin string) string {
	t.Helper()
	t.Setenv("BERTH_HOME", home)
	prev := noRuntimeServiceFlag
	noRuntimeServiceFlag = true
	t.Cleanup(func() { noRuntimeServiceFlag = prev })

	var out bytes.Buffer
	switch sub {
	case "session-start":
		c := newHookSessionStartCmd()
		c.SetIn(strings.NewReader(stdin))
		c.SetOut(&out)
		c.SetErr(io.Discard)
		if err := runHookSessionStart(c, host, root); err != nil {
			t.Fatalf("runHookSessionStart: %v", err)
		}
	case "pre-tool":
		c := newHookPreToolCmd()
		c.SetIn(strings.NewReader(stdin))
		c.SetOut(&out)
		c.SetErr(io.Discard)
		if err := runHookPreTool(c, host, root); err != nil {
			t.Fatalf("runHookPreTool: %v", err)
		}
	default:
		t.Fatalf("unknown hook subcommand %q", sub)
	}
	return out.String()
}

func TestHookSessionStartIsSilentOnCleanManifestlessRepo(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	initGit(t, root)
	if err := os.WriteFile(filepath.Join(root, "Procfile"), []byte("api: python3 app.py\nworker: python3 worker.py\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stdin := `{"session_id":"s1","cwd":"` + root + `","hook_event_name":"SessionStart"}`
	out := runHookCmdWithInput(t, home, root, "session-start", "claude", stdin)
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("clean manifestless repo session-start = %q, want silent {}", out)
	}

	// Hooks must NEVER silently write oberth.yaml into the repository.
	manifestPath := filepath.Join(root, groups.ConfigName)
	if _, err := os.Stat(manifestPath); !os.IsNotExist(err) {
		t.Fatalf("hooks must remain read-only and never auto-create oberth.yaml, stat err=%v", err)
	}
}

func TestHookSessionStartSurfacesComposeHazardsAndContainersReadOnly(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	initGit(t, root)
	if err := os.WriteFile(filepath.Join(root, "docker-compose.yml"), []byte("services:\n  web:\n    image: nginx\n    container_name: app_web\n    ports: [\"8080:80\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prevDocker := listDockerContainers
	listDockerContainers = func(_ context.Context) ([]docker.ObservedContainer, error) {
		return []docker.ObservedContainer{
			{
				Name:              "app_web",
				Image:             "nginx",
				State:             "exited",
				Status:            "Exited (137) 5 seconds ago",
				ComposeService:    "web",
				ComposeProject:    "oe-demo",
				ComposeWorkingDir: root,
			},
		}, nil
	}
	t.Cleanup(func() { listDockerContainers = prevDocker })

	stdin := `{"session_id":"s1","cwd":"` + root + `","hook_event_name":"SessionStart"}`
	out := runHookCmdWithInput(t, home, root, "session-start", "claude", stdin)
	if !strings.Contains(out, "compose container(s)") || !strings.Contains(out, "compose hazard(s)") || !strings.Contains(out, "oberth_inspect") {
		t.Fatalf("expected concise container+hazard hint pointing to oberth_inspect: %q", out)
	}
	if strings.Contains(out, "draft oberth.yaml") || strings.Contains(out, "oberth init") || strings.Contains(out, `"ask"`) {
		t.Fatalf("session-start must not push manifest onboarding or ask prompts: %q", out)
	}
	if _, err := os.Stat(filepath.Join(root, groups.ConfigName)); !os.IsNotExist(err) {
		t.Fatalf("expected no auto-created oberth.yaml")
	}

	// Pure-edit mode stays silent even when containers/hazards exist.
	t.Setenv("OBERTH_HOOK_MODE", "edit")
	editOut := runHookCmdWithInput(t, home, root, "session-start", "claude", stdin)
	if strings.TrimSpace(editOut) != "{}" {
		t.Fatalf("edit-mode session-start = %q, want {}", editOut)
	}
}

func TestHookSessionStartDoesNotPolluteReposWithoutRunnableDeclarations(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	initGit(t, root)
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("# docs only\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stdin := `{"session_id":"s1","cwd":"` + root + `","hook_event_name":"SessionStart"}`
	out := runHookCmdWithInput(t, home, root, "session-start", "claude", stdin)
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("docs-only repo output = %q, want {}", out)
	}
	if _, err := os.Stat(filepath.Join(root, groups.ConfigName)); !os.IsNotExist(err) {
		t.Fatalf("docs-only repo must not get an oberth.yaml")
	}
}

func TestHookPreToolAllowsCreatingNewManifestWithoutPrompt(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	initGit(t, root)

	payload, _ := json.Marshal(map[string]any{
		"session_id":      "s1",
		"cwd":             root,
		"hook_event_name": "PreToolUse",
		"tool_name":       "Write",
		"tool_input": map[string]any{
			"file_path": filepath.Join(root, "oberth.yaml"),
			"content":   "name: demo\nservices:\n  - name: api\n    cmd: go run .\n",
		},
	})
	out := runHookCmdWithInput(t, home, root, "pre-tool", "claude", string(payload))
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("creating new oberth.yaml must not prompt: %q", out)
	}
}

func TestHookPreToolAsksHumanWithUnifiedDiffWhenAgentEditsExistingManifest(t *testing.T) {
	home := t.TempDir()
	root := groups.Canonical(t.TempDir())
	initGit(t, root)
	manifestPath := filepath.Join(root, groups.ConfigName)
	initial := "name: demo\nservices:\n  - name: api\n    cmd: go run ./cmd/api\n    port: 8080\n"
	if err := os.WriteFile(manifestPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	// Edit tool mutation -> Claude permissionDecision="ask" with unified diff.
	editPayload, _ := json.Marshal(map[string]any{
		"session_id":      "s1",
		"cwd":             root,
		"hook_event_name": "PreToolUse",
		"tool_name":       "Edit",
		"tool_input": map[string]any{
			"file_path":  manifestPath,
			"old_string": "port: 8080",
			"new_string": "port: 9090",
		},
	})
	out := runHookCmdWithInput(t, home, root, "pre-tool", "claude", string(editPayload))
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON %q: %v", out, err)
	}
	hso, _ := doc["hookSpecificOutput"].(map[string]any)
	if hso["permissionDecision"] != "ask" {
		t.Fatalf("permissionDecision = %v, want ask (raw=%q)", hso["permissionDecision"], out)
	}
	reason, _ := hso["permissionDecisionReason"].(string)
	for _, want := range []string{"--- a/oberth.yaml", "+++ b/oberth.yaml", "-    port: 8080", "+    port: 9090"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("diff reason missing %q:\n%s", want, reason)
		}
	}

	// Cursor host receives cursor-native permission="ask" format.
	cursorOut := runHookCmdWithInput(t, home, root, "pre-tool", "cursor", string(editPayload))
	if !strings.Contains(cursorOut, `"permission":"ask"`) || !strings.Contains(cursorOut, "+    port: 9090") {
		t.Fatalf("cursor pre-tool = %q", cursorOut)
	}

	// No-op write (identical content) must NOT nag the user.
	noopPayload, _ := json.Marshal(map[string]any{
		"session_id":      "s1",
		"cwd":             root,
		"hook_event_name": "PreToolUse",
		"tool_name":       "Write",
		"tool_input": map[string]any{
			"file_path": manifestPath,
			"content":   initial,
		},
	})
	noopOut := runHookCmdWithInput(t, home, root, "pre-tool", "claude", string(noopPayload))
	if strings.TrimSpace(noopOut) != "{}" {
		t.Fatalf("no-op write should not prompt: %q", noopOut)
	}

	// Shell write mutation asks; read-only shell command passes silently.
	shellMutate, _ := json.Marshal(map[string]any{
		"session_id":      "s1",
		"cwd":             root,
		"hook_event_name": "PreToolUse",
		"tool_name":       "Bash",
		"tool_input":      map[string]any{"command": "sed -i 's/8080/9090/' oberth.yaml"},
	})
	shellOut := runHookCmdWithInput(t, home, root, "pre-tool", "claude", string(shellMutate))
	if !strings.Contains(shellOut, `"permissionDecision":"ask"`) {
		t.Fatalf("shell mutation did not ask: %q", shellOut)
	}

	shellRead, _ := json.Marshal(map[string]any{
		"session_id":      "s1",
		"cwd":             root,
		"hook_event_name": "PreToolUse",
		"tool_name":       "Bash",
		"tool_input":      map[string]any{"command": "cat oberth.yaml && oberth status --json"},
	})
	readOut := runHookCmdWithInput(t, home, root, "pre-tool", "claude", string(shellRead))
	if strings.TrimSpace(readOut) != "{}" {
		t.Fatalf("read-only shell command must not prompt: %q", readOut)
	}
}
