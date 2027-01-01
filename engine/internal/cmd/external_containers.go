package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/display"
	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimecore"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

// listDockerContainers and fetchDockerContainerLogs are injectable in tests so
// external container observation and log reading can be verified without
// requiring a live Docker Engine.
var (
	listDockerContainers     = docker.ListContainers
	fetchDockerContainerLogs = docker.ContainerLogs
)

const (
	externalContainerProbeTimeout = 2 * time.Second
	externalContainerLogsTimeout  = 4 * time.Second
)

func isContainerRunning(containerState string) bool {
	s := strings.ToLower(strings.TrimSpace(containerState))
	return s == "" || s == "running"
}

// observeWorktreeComposeFacts observes external Docker Compose containers
// (both running and exited/restarting) belonging to root or its sibling
// worktrees in the same repository, alongside static Compose collision hazards
// in root. It is best-effort and read-only: non-Compose repos skip shelling out
// to Docker, and an unavailable Docker Engine yields nil external containers.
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
		// Only hide running worktree containers whose published ports are
		// already owned by managed oberth services; non-running/exited
		// containers are always surfaced so crashes are never hidden.
		if scope == "worktree" && isContainerRunning(c.State) && containerFullyClaimed(c.Ports, claimedPorts) {
			continue
		}
		ports := append([]int(nil), c.Ports...)
		sort.Ints(ports)
		stateLabel := strings.TrimSpace(c.State)
		if stateLabel == "" {
			stateLabel = "running"
		}
		out = append(out, mcp.ExternalContainer{
			Name:           c.Name,
			Image:          c.Image,
			State:          stateLabel,
			Status:         strings.TrimSpace(c.Status),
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
		if isContainerRunning(out[i].State) != isContainerRunning(out[j].State) {
			return !isContainerRunning(out[i].State)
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

// detectDeclaredPortConflicts cross-checks every published host port declared
// in the repository's Compose file against the full host listener table and
// observed external containers. It surfaces external host squatters, sibling
// worktree collisions, and foreign containers holding declared ports without
// requiring an oberth.yaml manifest.
func detectDeclaredPortConflicts(
	root string,
	groupName string,
	allPorts []state.Port,
	extContainers []mcp.ExternalContainer,
	claimedPorts map[int]struct{},
) []mcp.PortConflict {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil
	}
	specs := groups.ComposePublishedPorts(root)
	if len(specs) == 0 {
		return nil
	}

	cleanRoot := canonicalPath(root)
	resolvedRoot := root
	if r, err := filepath.EvalSymlinks(root); err == nil {
		resolvedRoot = r
	}
	co, inRepo := groups.Locate(root)
	cleanMain := ""
	if inRepo && strings.TrimSpace(co.Main) != "" {
		cleanMain = canonicalPath(co.Main)
	}

	localRunningPorts := map[int]bool{}
	siblingByPort := map[int]mcp.ExternalContainer{}
	for _, c := range extContainers {
		if !isContainerRunning(c.State) {
			continue
		}
		for _, p := range c.Ports {
			switch c.Scope {
			case "worktree":
				localRunningPorts[p] = true
			case "sibling_worktree":
				if _, exists := siblingByPort[p]; !exists {
					siblingByPort[p] = c
				}
			}
		}
	}

	listenerByPort := map[int]state.Port{}
	for _, p := range allPorts {
		if p.Port <= 0 {
			continue
		}
		prev, exists := listenerByPort[p.Port]
		if !exists || (prev.PID == 0 && p.PID > 0) || (prev.Docker == nil && p.Docker != nil) {
			listenerByPort[p.Port] = p
		}
	}

	var conflicts []mcp.PortConflict
	seen := map[string]struct{}{}
	for _, spec := range specs {
		if spec.Port <= 0 {
			continue
		}
		if _, claimed := claimedPorts[spec.Port]; claimed {
			continue
		}
		if localRunningPorts[spec.Port] {
			continue
		}
		key := fmt.Sprintf("%s:%d", spec.Service, spec.Port)
		if _, dup := seen[key]; dup {
			continue
		}

		if sib, ok := siblingByPort[spec.Port]; ok {
			pc := mcp.PortConflict{
				Port:            spec.Port,
				Service:         spec.Service,
				Source:          spec.Source,
				HolderScope:     "sibling_worktree",
				HolderWorktree:  sib.WorkingDir,
				HolderContainer: sib.Name,
			}
			if row, hasRow := listenerByPort[spec.Port]; hasRow {
				pc.HolderPID = row.PID
				pc.HolderCmd = listenerSummary(row)
			}
			seen[key] = struct{}{}
			conflicts = append(conflicts, pc)
			continue
		}

		row, listening := listenerByPort[spec.Port]
		if !listening {
			continue
		}
		if row.Docker != nil && strings.TrimSpace(row.Docker.Container) != "" {
			wd := ""
			if row.ProjectRoot != nil {
				wd = strings.TrimSpace(*row.ProjectRoot)
			}
			if wd == "" {
				wd = strings.TrimSpace(row.Cwd)
			}
			if wd != "" && groups.Under(canonicalPath(wd), cleanRoot) {
				// Held by this worktree's own running container.
				continue
			}
			scope := "external_container"
			if wd != "" && cleanMain != "" {
				cleanWD := canonicalPath(wd)
				if otherCo, ok := groups.Locate(cleanWD); (ok && canonicalPath(otherCo.Main) == cleanMain) || groups.Under(cleanWD, cleanMain) {
					scope = "sibling_worktree"
				}
			}
			seen[key] = struct{}{}
			conflicts = append(conflicts, mcp.PortConflict{
				Port:            spec.Port,
				Service:         spec.Service,
				Source:          spec.Source,
				HolderPID:       row.PID,
				HolderCmd:       firstNonEmptyStr(row.Docker.Image, listenerSummary(row)),
				HolderScope:     scope,
				HolderWorktree:  wd,
				HolderContainer: row.Docker.Container,
			})
			continue
		}

		scope := "external_host"
		holderWT := ""
		if portBelongsToWorktree(row, groupName, root, resolvedRoot) {
			scope = "this_worktree"
			holderWT = root
		} else if sibRoot := portSiblingWorktreeRoot(row, cleanMain, cleanRoot); sibRoot != "" {
			scope = "sibling_worktree"
			holderWT = sibRoot
		}
		seen[key] = struct{}{}
		conflicts = append(conflicts, mcp.PortConflict{
			Port:           spec.Port,
			Service:        spec.Service,
			Source:         spec.Source,
			HolderPID:      row.PID,
			HolderCmd:      listenerSummary(row),
			HolderScope:    scope,
			HolderWorktree: holderWT,
		})
	}
	sort.Slice(conflicts, func(i, j int) bool {
		if conflicts[i].Port != conflicts[j].Port {
			return conflicts[i].Port < conflicts[j].Port
		}
		return conflicts[i].Service < conflicts[j].Service
	})
	return conflicts
}

func portSiblingWorktreeRoot(p state.Port, cleanMain, cleanRoot string) string {
	if cleanMain == "" {
		return ""
	}
	candidates := []string{}
	if p.ProjectRoot != nil && strings.TrimSpace(*p.ProjectRoot) != "" {
		candidates = append(candidates, strings.TrimSpace(*p.ProjectRoot))
	}
	if strings.TrimSpace(p.Cwd) != "" {
		candidates = append(candidates, strings.TrimSpace(p.Cwd))
	}
	for _, raw := range candidates {
		clean := canonicalPath(raw)
		if groups.Under(clean, cleanRoot) {
			continue
		}
		if co, ok := groups.Locate(clean); ok && canonicalPath(co.Main) == cleanMain {
			return co.Root
		}
		if groups.Under(clean, cleanMain) {
			return cleanMain
		}
	}
	return ""
}

func listenerSummary(p state.Port) string {
	return firstNonEmptyStr(p.Command, p.Process, p.DisplayName)
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// applyExternalDiagnosis folds observed external Docker Compose container
// states and declared port conflicts into the reduced runtime world so
// manifestless or hybrid repositories never report `health: "idle"` /
// `healthy: true` while containers are exited or declared ports are squatted.
func applyExternalDiagnosis(
	world *runtimecore.World,
	containers []mcp.ExternalContainer,
	conflicts []mcp.PortConflict,
) {
	if world == nil || (len(containers) == 0 && len(conflicts) == 0) {
		return
	}
	var localRunning int
	var localFailed []mcp.ExternalContainer
	for _, c := range containers {
		if c.Scope != "worktree" {
			continue
		}
		if isContainerRunning(c.State) {
			localRunning++
		} else {
			localFailed = append(localFailed, c)
		}
	}

	if world.Health != runtimecore.WorldBlind {
		if len(localFailed) == 0 && len(conflicts) == 0 {
			// Running Compose containers in a manifestless repo are live, not idle.
			if len(world.Services) == 0 && world.Health == runtimecore.WorldIdle && localRunning > 0 {
				world.Health = runtimecore.WorldHealthy
				world.Diagnosis.Healthy = true
				world.Diagnosis.Summary = ""
			}
		} else {
			severe := false
			nextPriority := len(world.Diagnosis.NextActions) + 1
			for _, pc := range conflicts {
				sev := runtimecore.SeverityWarning
				if pc.HolderScope == "external_host" || pc.HolderScope == "external_container" {
					sev = runtimecore.SeverityHigh
					severe = true
				}
				holderDesc := pc.HolderScope
				if pc.HolderContainer != "" {
					holderDesc = fmt.Sprintf("%s container %s", pc.HolderScope, pc.HolderContainer)
				} else if pc.HolderPID > 0 {
					holderDesc = fmt.Sprintf("%s PID %d", pc.HolderScope, pc.HolderPID)
					if pc.HolderCmd != "" {
						holderDesc += fmt.Sprintf(" (%s)", pc.HolderCmd)
					}
				}
				svcName := firstNonEmptyStr(pc.Service, fmt.Sprintf("port-%d", pc.Port))
				world.Diagnosis.RootCauses = append(world.Diagnosis.RootCauses, runtimecore.RootCause{
					ID:       fmt.Sprintf("port_conflict:%s:%d", svcName, pc.Port),
					Service:  svcName,
					Kind:     runtimecore.DriftPortOccupied,
					Severity: sev,
					Summary:  fmt.Sprintf("declared port %d (%s) is occupied by %s", pc.Port, pc.Source, holderDesc),
					Evidence: []string{fmt.Sprintf("port=%d holder_scope=%s", pc.Port, pc.HolderScope)},
				})
			}
			for _, c := range localFailed {
				sev := runtimecore.SeverityCritical
				st := strings.ToLower(strings.TrimSpace(c.State))
				if st == "restarting" || st == "paused" || st == "created" {
					sev = runtimecore.SeverityHigh
				}
				severe = true
				svcName := firstNonEmptyStr(c.ComposeService, c.Name)
				detail := c.State
				if c.Status != "" {
					detail = c.Status
				}
				logCmd := "docker logs --tail 80 " + c.Name
				world.Diagnosis.RootCauses = append(world.Diagnosis.RootCauses, runtimecore.RootCause{
					ID:       "external_container:" + c.Name,
					Service:  svcName,
					Kind:     runtimecore.DriftServiceCrashed,
					Severity: sev,
					Summary:  fmt.Sprintf("external container %s is %s", c.Name, detail),
					Evidence: []string{fmt.Sprintf("container=%s state=%s project=%s", c.Name, c.State, c.ComposeProject)},
					Command:  logCmd,
				})
				world.Diagnosis.NextActions = append(world.Diagnosis.NextActions, runtimecore.NextAction{
					Priority: nextPriority,
					Safety:   runtimecore.SafetyReadOnly,
					Service:  svcName,
					Summary:  fmt.Sprintf("Inspect logs for %s container %s", c.State, c.Name),
					Command:  logCmd,
				})
				nextPriority++
			}
			if len(conflicts) > 0 {
				world.Diagnosis.NextActions = append(world.Diagnosis.NextActions, runtimecore.NextAction{
					Priority: nextPriority,
					Safety:   runtimecore.SafetyHumanDecision,
					Summary:  "Do not kill external/sibling port holders or edit tracked compose files; start with an isolated compose project (-p) and untracked port override.",
					Command:  "docker compose -p <isolated-project> -f <compose-file> -f <untracked-override.yml> up -d",
				})
			}
			world.Diagnosis.Healthy = false
			if severe {
				world.Health = runtimecore.WorldBroken
			} else if world.Health == runtimecore.WorldHealthy || world.Health == runtimecore.WorldIdle {
				world.Health = runtimecore.WorldDegraded
			}
			if world.Diagnosis.Summary == "" || world.Diagnosis.Summary == "no declared services are running" {
				parts := make([]string, 0, 2)
				if len(conflicts) > 0 {
					parts = append(parts, fmt.Sprintf("%d declared port conflict(s)", len(conflicts)))
				}
				if len(localFailed) > 0 {
					parts = append(parts, fmt.Sprintf("%d non-running container(s)", len(localFailed)))
				}
				world.Diagnosis.Summary = strings.Join(parts, " and ") + " detected"
			}
		}
	}

	// Fold external container/conflict facts into Revision so since_revision
	// delta inspection detects external container crashes, recoveries, and
	// port-conflict transitions.
	h := sha256.New()
	_, _ = h.Write([]byte(world.Revision))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(world.Health))
	_, _ = h.Write([]byte{0})
	if b, err := json.Marshal(containers); err == nil {
		_, _ = h.Write(b)
	}
	_, _ = h.Write([]byte{0})
	if b, err := json.Marshal(conflicts); err == nil {
		_, _ = h.Write(b)
	}
	world.Revision = hex.EncodeToString(h.Sum(nil))[:16]
}

// composeObservationGuidance returns concise, reality-first operational
// guidance whenever external Compose containers, port conflicts, or static
// Compose hazards exist. It never nudges Compose repositories to author a
// redundant oberth.yaml.
func composeObservationGuidance(
	manifestMissing bool,
	hasCompose bool,
	candidates []mcp.DeclaredCandidate,
	containers []mcp.ExternalContainer,
	conflicts []mcp.PortConflict,
	hazards []groups.ComposeHazard,
) string {
	var parts []string
	var localRunning, localStopped, siblingNames []string
	for _, c := range containers {
		label := c.Name
		if c.ComposeService != "" && c.ComposeService != c.Name {
			label = fmt.Sprintf("%s (%s)", c.Name, c.ComposeService)
		}
		if c.Scope == "worktree" {
			if isContainerRunning(c.State) {
				localRunning = append(localRunning, label)
			} else {
				status := firstNonEmptyStr(c.Status, c.State)
				localStopped = append(localStopped, fmt.Sprintf("%s [%s]", label, status))
			}
		} else if isContainerRunning(c.State) {
			siblingNames = append(siblingNames, label)
		}
	}
	if len(localRunning) > 0 {
		parts = append(parts, fmt.Sprintf(
			"External Docker Compose container(s) are already running for this worktree (%s); inspect or reuse their existing compose project instead of blindly recreating or removing them.",
			strings.Join(localRunning, ", "),
		))
	}
	if len(localStopped) > 0 {
		parts = append(parts, fmt.Sprintf(
			"Non-running Docker Compose container(s) detected in this worktree (%s); inspect via `docker logs <name>` before restarting.",
			strings.Join(localStopped, ", "),
		))
	}
	if len(siblingNames) > 0 {
		parts = append(parts, fmt.Sprintf(
			"Sibling worktree has running Docker Compose container(s) (%s); never stop or remove them.",
			strings.Join(siblingNames, ", "),
		))
	}
	if len(conflicts) > 0 {
		parts = append(parts, "Declared port conflict(s) detected (see port_conflicts): never kill external/sibling holders or modify tracked compose files; recover with an isolated compose project (-p) and untracked override on an alternate port.")
	}
	if len(hazards) > 0 {
		parts = append(parts, "Compose collision hazard(s) detected (see compose_hazards): isolate with a separate compose project (-p) and untracked override instead of running plain `docker compose up` or editing tracked compose files.")
	}
	if hasCompose || len(containers) > 0 || len(hazards) > 0 || len(conflicts) > 0 {
		if manifestMissing && len(parts) == 0 {
			parts = append(parts, "Docker Compose project detected (no oberth.yaml needed); operate via isolated `docker compose -p <project>` commands directly.")
		}
		return strings.Join(parts, " ")
	}
	if manifestMissing {
		parts = append(parts, "Check `oberth blueprint show --json` for a bound revision before creating a manifest. Use `oberth up --blueprint --wait` for that revision.")
		if len(candidates) > 0 {
			parts = append(parts, "No oberth.yaml (see declared_candidates). Use `oberth start -d --name <service> -- <cmd>` for detached native servers, or `oberth init` if you want a manifest.")
		} else {
			parts = append(parts, "No oberth.yaml in this worktree. Start ad-hoc background services with `oberth start -d --name <service> -- <cmd>`, or create an oberth.yaml for multi-service orchestration.")
		}
	}
	return strings.Join(parts, " ")
}

// readExternalContainerLogs reads bounded read-only `docker logs` for a
// Compose container belonging to dir when no managed oberth run matches
// service. Sibling worktree containers are never returned.
func readExternalContainerLogs(ctx context.Context, dir, service string, opts logsExecOpts) (logsDocument, bool, error) {
	service = strings.TrimSpace(service)
	if service == "" {
		return logsDocument{}, false, nil
	}
	if opts.Run != "" && opts.Run != "current" {
		return logsDocument{}, false, nil
	}
	containers, _ := observeWorktreeComposeFacts(ctx, dir, nil)
	if len(containers) == 0 {
		return logsDocument{}, false, nil
	}
	var match *mcp.ExternalContainer
	for i := range containers {
		c := &containers[i]
		if c.Scope != "worktree" {
			continue
		}
		if c.Name == service {
			match = c
			break
		}
		if c.ComposeService == service && match == nil {
			// observeWorktreeComposeFacts already sorts non-running worktree
			// containers before running ones, so the first match prioritizes
			// exited/crashed containers when diagnosing failures.
			match = c
		}
	}
	if match == nil {
		return logsDocument{}, false, nil
	}

	tailLines := opts.Lines
	if tailLines <= 0 {
		tailLines = 50
	}
	fetchLines := tailLines
	if opts.FirstError && fetchLines < 400 {
		fetchLines = 400
	}
	logCtx, cancel := context.WithTimeout(ctx, externalContainerLogsTimeout)
	defer cancel()
	rawBytes, err := fetchDockerContainerLogs(logCtx, match.Name, fetchLines)
	if err != nil {
		return logsDocument{}, true, failHint("io_error",
			fmt.Sprintf("reading docker logs for container %q: %v", match.Name, err),
			fmt.Sprintf("run `docker logs --tail %d %s` directly to inspect output", tailLines, match.Name))
	}

	rawText := strings.ReplaceAll(string(rawBytes), "\r\n", "\n")
	rawText = strings.TrimSuffix(rawText, "\n")
	var allLines []string
	if rawText != "" {
		allLines = stripANSILines(strings.Split(rawText, "\n"))
	} else {
		allLines = []string{}
	}

	doc := logsDocument{
		Source:  "docker:" + match.Name,
		Service: firstNonEmptyStr(match.ComposeService, match.Name),
		Status:  match.State,
		Lines:   []string{},
	}
	if !isContainerRunning(match.State) && match.Status != "" {
		doc.Reason = match.Status
	}

	if opts.FirstError {
		if m := findFirstError(allLines); m != nil {
			m.Text = display.StripANSI(m.Text)
			doc.FirstError = m
		} else {
			doc.NoFirstError = true
		}
		return doc, true, nil
	}

	truncated := len(allLines) > tailLines
	if truncated {
		allLines = allLines[len(allLines)-tailLines:]
	}
	doc.Lines = allLines
	doc.Truncated = truncated
	if opts.MaxBytes > 0 {
		doc = capLogDocumentBytes(doc, opts.MaxBytes, true)
	}
	return doc, true, nil
}
