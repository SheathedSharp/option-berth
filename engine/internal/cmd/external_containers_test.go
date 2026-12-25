package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
)

func TestObserveWorktreeComposeFactsSurfacesLocalAndSiblingContainers(t *testing.T) {
	base := groups.Canonical(t.TempDir())
	mainDir := filepath.Join(base, "repo")
	peerDir := filepath.Join(base, "repo-peer")
	unrelatedDir := filepath.Join(base, "other-repo")
	if err := os.MkdirAll(filepath.Join(mainDir, ".git", "worktrees", "peer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".git", "worktrees", "peer", "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(peerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(peerDir, ".git"), []byte("gitdir: "+filepath.Join(mainDir, ".git", "worktrees", "peer")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unrelatedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	compose := "services:\n  web:\n    image: nginx\n    container_name: app_web\n    ports: [\"8080:80\"]\n"
	if err := os.WriteFile(filepath.Join(mainDir, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(peerDir, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}

	prev := listDockerContainers
	listDockerContainers = func(_ context.Context) ([]docker.ObservedContainer, error) {
		return []docker.ObservedContainer{
			{
				Name:              "app_web",
				Image:             "nginx",
				Ports:             []int{8080},
				ComposeService:    "web",
				ComposeProject:    "oe-repo-123",
				ComposeWorkingDir: mainDir,
			},
			{
				Name:              "peer_api",
				Image:             "node:20",
				Ports:             []int{9090},
				ComposeService:    "api",
				ComposeProject:    "oe-peer-456",
				ComposeWorkingDir: peerDir,
			},
			{
				Name:              "unrelated_db",
				Image:             "postgres:16",
				Ports:             []int{5432},
				ComposeService:    "db",
				ComposeProject:    "other",
				ComposeWorkingDir: unrelatedDir,
			},
		}, nil
	}
	t.Cleanup(func() { listDockerContainers = prev })

	// Inspecting from peerDir sees peer_api as worktree, app_web as sibling_worktree,
	// and never leaks unrelated_db.
	containers, hazards := observeWorktreeComposeFacts(context.Background(), peerDir, nil)
	if len(containers) != 2 {
		t.Fatalf("containers = %+v, want 2 (sibling + worktree)", containers)
	}
	scopes := map[string]string{}
	for _, c := range containers {
		scopes[c.Name] = c.Scope
	}
	if scopes["app_web"] != "sibling_worktree" || scopes["peer_api"] != "worktree" {
		t.Fatalf("unexpected container scopes: %+v", scopes)
	}
	if len(hazards) != 2 {
		t.Fatalf("hazards = %+v, want hardcoded_container_name + linked_worktree_fixed_port", hazards)
	}

	guidance := composeObservationGuidance(true, []mcp.DeclaredCandidate{{Name: "web"}}, containers, hazards)
	for _, want := range []string{"External Docker Compose container(s)", "Sibling worktree", "Compose collision hazard(s)"} {
		if !strings.Contains(guidance, want) {
			t.Fatalf("guidance missing %q: %s", want, guidance)
		}
	}

	// Claimed worktree ports are filtered out so managed services are not duplicated.
	claimed := map[int]struct{}{9090: {}}
	filtered, _ := observeWorktreeComposeFacts(context.Background(), peerDir, claimed)
	if len(filtered) != 1 || filtered[0].Name != "app_web" {
		t.Fatalf("expected claimed worktree container filtered out, got %+v", filtered)
	}
}
