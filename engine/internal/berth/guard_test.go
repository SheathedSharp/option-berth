package berth

import (
	"strings"
	"testing"
)

func TestCheckBlastRadiusBlocksSiblingDestructionAndAllowsSafeCommands(t *testing.T) {
	targets := []ProtectedTarget{
		{
			WorktreeID:     "wt_main",
			Root:           "/repo/main",
			Slug:           "main",
			ComposeProject: "berth-wt_main",
			Containers:     []string{"berth-wt_main-api-1", "berth-wt_main-db-1"},
			PIDs:           []int{42424},
			Ports:          []int{3000, 5432},
		},
	}

	blockedCases := []struct {
		name  string
		cmd   string
		scope string
	}{
		{"docker rm sibling container", "docker rm -f berth-wt_main-api-1", "sibling_container"},
		{"docker stop sibling container", "docker stop berth-wt_main-db-1", "sibling_container"},
		{"docker compose down sibling project", "docker compose -p berth-wt_main down -v", "sibling_project"},
		{"global docker wipe", "docker rm -f $(docker ps -aq)", "global_docker_wipe"},
		{"docker system prune", "docker system prune -af", "global_docker_wipe"},
		{"kill sibling pid", "kill -9 42424", "sibling_pid"},
		{"lsof xargs kill sibling port", "lsof -ti :3000 | xargs kill -9", "sibling_pid"},
		{"kill subshell lsof sibling port", "kill -9 $(lsof -ti :3000)", "sibling_pid"},
		{"fuser kill sibling port", "fuser -k 5432/tcp", "sibling_pid"},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			hit := CheckBlastRadius(tc.cmd, targets)
			if hit == nil {
				t.Fatalf("expected blast-radius block for %q, got nil", tc.cmd)
			}
			if hit.Scope != tc.scope {
				t.Fatalf("expected scope %q, got %+v", tc.scope, hit)
			}
			if !strings.Contains(hit.SuggestedAction, "berth_apply") {
				t.Fatalf("expected actionable berth_apply suggestion, got %q", hit.SuggestedAction)
			}
		})
	}

	allowedCases := []string{
		"go test ./...",
		"docker ps -a",
		"docker logs berth-wt_main-api-1",
		"docker rm -f my-own-temp-container",
		"docker compose -p berth-wt_other down",
		"kill -9 99991",
		"lsof -ti :8888 | xargs kill -9",
	}
	for _, cmd := range allowedCases {
		if hit := CheckBlastRadius(cmd, targets); hit != nil {
			t.Fatalf("expected safe command %q allowed, got hit %+v", cmd, hit)
		}
	}
}
