package cmd

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
)

// listDockerContainers is injectable in tests so external container observation
// can be verified without requiring a live Docker Engine.
var listDockerContainers = docker.ListContainers

const externalContainerProbeTimeout = 2 * time.Second

// observeWorktreeComposeFacts observes external Docker Compose containers
// belonging to root or its sibling worktrees in the same repository, alongside
// static Compose collision hazards in root. It is best-effort and read-only:
// non-Compose repos skip shelling out to Docker, and an unavailable Docker
// Engine simply yields nil external containers.
func observeWorktreeComposeFacts(
	ctx context.Context,
	root string,
	claimedPorts map[int]struct{},
) ([]mcp.ExternalContainer, []groups.ComposeHazard) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, nil
	}
	hazards := groups.InspectComposeHazards(root)

	co, inRepo := groups.Locate(root)
	checkDocker := groups.HasComposeFile(root) || (inRepo && co.Main != "" && groups.HasComposeFile(co.Main))
	if !checkDocker {
		return nil, hazards
	}
	probeCtx, cancel := context.WithTimeout(ctx, externalContainerProbeTimeout)
	defer cancel()
	listed, err := listDockerContainers(probeCtx)
	if err != nil || len(listed) == 0 {
		return nil, hazards
	}
	return matchWorktreeExternalContainers(root, co, inRepo, listed, claimedPorts), hazards
}

func matchWorktreeExternalContainers(
	root string,
	co groups.Checkout,
	inRepo bool,
	listed []docker.ObservedContainer,
	claimedPorts map[int]struct{},
) []mcp.ExternalContainer {
	cleanRoot := canonicalPath(root)
	cleanMain := ""
	if inRepo && strings.TrimSpace(co.Main) != "" {
		cleanMain = canonicalPath(co.Main)
	}

	var out []mcp.ExternalContainer
	for _, c := range listed {
		workDir := strings.TrimSpace(c.ComposeWorkingDir)
		if workDir == "" {
			continue
		}
		cleanWD := canonicalPath(workDir)
		scope := ""
		if groups.Under(cleanWD, cleanRoot) {
			scope = "worktree"
		} else if cleanMain != "" {
			if otherCo, ok := groups.Locate(cleanWD); ok && canonicalPath(otherCo.Main) == cleanMain {
				scope = "sibling_worktree"
			} else if groups.Under(cleanWD, cleanMain) {
				scope = "sibling_worktree"
			}
		}
		if scope == "" {
			continue
		}
		if scope == "worktree" && containerFullyClaimed(c.Ports, claimedPorts) {
			continue
		}
		ports := append([]int(nil), c.Ports...)
		sort.Ints(ports)
		out = append(out, mcp.ExternalContainer{
			Name:           c.Name,
			Image:          c.Image,
			Ports:          ports,
			ComposeService: c.ComposeService,
			ComposeProject: c.ComposeProject,
			Scope:          scope,
			WorkingDir:     workDir,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Scope != out[j].Scope {
			return out[i].Scope < out[j].Scope
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func containerFullyClaimed(containerPorts []int, claimedPorts map[int]struct{}) bool {
	if len(containerPorts) == 0 || len(claimedPorts) == 0 {
		return false
	}
	for _, p := range containerPorts {
		if _, ok := claimedPorts[p]; !ok {
			return false
		}
	}
	return true
}

// composeObservationGuidance returns truthful operational guidance whenever
// external Compose containers or static Compose hazards are present, so an
// agent does not treat running Compose stacks as idle or collide with sibling
// containers / hardcoded container names.
func composeObservationGuidance(
	manifestMissing bool,
	candidates []mcp.DeclaredCandidate,
	containers []mcp.ExternalContainer,
	hazards []groups.ComposeHazard,
) string {
	var parts []string
	var localNames, siblingNames []string
	for _, c := range containers {
		label := c.Name
		if c.ComposeService != "" && c.ComposeService != c.Name {
			label = fmt.Sprintf("%s (%s)", c.Name, c.ComposeService)
		}
		if c.Scope == "worktree" {
			localNames = append(localNames, label)
		} else {
			siblingNames = append(siblingNames, label)
		}
	}
	if len(localNames) > 0 {
		parts = append(parts, fmt.Sprintf(
			"External Docker Compose container(s) are already running for this worktree (%s); inspect or reuse their existing compose project instead of blindly running `oberth up` or `docker rm -f`.",
			strings.Join(localNames, ", "),
		))
	}
	if len(siblingNames) > 0 {
		parts = append(parts, fmt.Sprintf(
			"Sibling worktree has running Docker Compose container(s) (%s); never stop or remove them.",
			strings.Join(siblingNames, ", "),
		))
	}
	if len(hazards) > 0 {
		parts = append(parts, "Compose collision hazard(s) detected (see compose_hazards): isolate with a separate compose file/project or override instead of running plain `docker compose up` or editing tracked compose files.")
	}
	if manifestMissing {
		if len(candidates) > 0 {
			parts = append(parts, "No oberth.yaml yet (see declared_candidates). Draft oberth.yaml yourself for managed orchestration, run `oberth init`, or start a one-off background service with `oberth start -d --name <service> -- <cmd>`.")
		} else if len(parts) == 0 {
			parts = append(parts, "No oberth.yaml in this worktree. Start ad-hoc background services with `oberth start -d --name <service> -- <cmd>`, or create an oberth.yaml for multi-service orchestration.")
		}
	}
	return strings.Join(parts, " ")
}
