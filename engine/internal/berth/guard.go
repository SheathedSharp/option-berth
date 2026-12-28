package berth

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
)

// ProtectedTarget identifies compute resources owned by a sibling berth
// (another Git worktree or another active berth record) that destructive
// shell commands from the active session must never kill or prune.
type ProtectedTarget struct {
	WorktreeID     string   `json:"worktree_id"`
	Root           string   `json:"root"`
	Slug           string   `json:"slug"`
	ComposeProject string   `json:"compose_project,omitempty"`
	Containers     []string `json:"containers,omitempty"`
	PIDs           []int    `json:"pids,omitempty"`
	Ports          []int    `json:"ports,omitempty"`
}

// BlastRadiusHit describes a cross-worktree physical boundary violation caught
// by PreToolUse before a destructive shell command executes.
type BlastRadiusHit struct {
	Scope           string `json:"scope"` // "sibling_container" | "sibling_project" | "sibling_pid" | "global_docker_wipe"
	Target          string `json:"target"`
	OwnerWorktree   string `json:"owner_worktree"`
	OwnerSlug       string `json:"owner_slug,omitempty"`
	Reason          string `json:"reason"`
	SuggestedAction string `json:"suggested_action"`
}

// CollectProtectedTargets gathers all sibling berths' active Compose projects,
// containers, PIDs, and bound ports so PreToolUse can shield them physically.
func CollectProtectedTargets(ctx context.Context, activeRoot string) []ProtectedTarget {
	if ctx == nil {
		ctx = context.Background()
	}
	canonActive := ""
	activeWTID := ""
	if strings.TrimSpace(activeRoot) != "" {
		canonActive = groups.Canonical(activeRoot)
		activeWTID = groups.WorktreeTokenFor(canonActive)
	}

	byID := map[string]*ProtectedTarget{}
	ensure := func(wtID, root, slug string) *ProtectedTarget {
		if t, ok := byID[wtID]; ok {
			return t
		}
		t := &ProtectedTarget{
			WorktreeID: wtID,
			Root:       root,
			Slug:       slug,
		}
		byID[wtID] = t
		return t
	}

	recs, _ := ListRecords()
	for _, r := range recs {
		if activeWTID != "" && r.WorktreeID == activeWTID {
			continue
		}
		if canonActive != "" && groups.Canonical(r.Root) == canonActive {
			continue
		}
		t := ensure(r.WorktreeID, r.Root, r.Slug)
		if r.ComposeProject != "" {
			t.ComposeProject = r.ComposeProject
		}
		for _, nr := range r.NativeRuns {
			if nr.PID > 0 && processAliveFn(nr.PID) {
				t.PIDs = appendUniqueInt(t.PIDs, nr.PID)
				for _, p := range nr.Ports {
					t.Ports = appendUniqueInt(t.Ports, p)
				}
			}
		}
		for _, ps := range r.PortAllocations {
			for _, p := range ps {
				t.Ports = appendUniqueInt(t.Ports, p)
			}
		}
	}

	// Include live sibling Docker containers (even if launched manually in main).
	cCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	containers, err := listContainersFn(cCtx)
	cancel()
	if err == nil {
		for _, c := range containers {
			if !isRunningState(c.State) {
				continue
			}
			wd := strings.TrimSpace(c.ComposeWorkingDir)
			if wd == "" {
				continue
			}
			canonWD := groups.Canonical(wd)
			if canonActive != "" && groups.Under(canonWD, canonActive) {
				continue
			}
			wtID := groups.WorktreeTokenFor(canonWD)
			t := ensure(wtID, canonWD, MakeSlug("", filepath.Base(canonWD)))
			if c.ComposeProject != "" && t.ComposeProject == "" {
				t.ComposeProject = c.ComposeProject
			}
			if c.Name != "" {
				t.Containers = appendUniqueStr(t.Containers, c.Name)
			}
			for _, p := range c.Ports {
				t.Ports = appendUniqueInt(t.Ports, p)
			}
		}
	}

	out := make([]ProtectedTarget, 0, len(byID))
	for _, t := range byID {
		if t.ComposeProject != "" || len(t.Containers) > 0 || len(t.PIDs) > 0 || len(t.Ports) > 0 {
			out = append(out, *t)
		}
	}
	return out
}

var (
	globalDockerWipeRe   = regexp.MustCompile(`(?i)\bdocker\s+(system|container|volume)\s+prune\b|\bdocker\s+(rm|stop|kill)\b[^;&|\n]*\$\(\s*docker\s+ps\b`)
	dockerMutateRe       = regexp.MustCompile(`(?i)\bdocker\s+(rm|stop|kill|restart|pause)\b`)
	dockerComposeDownRe  = regexp.MustCompile(`(?i)\bdocker[\s-]+compose\b[^;&|\n]*\b(down|rm|stop|kill)\b`)
	composeProjectFlagRe = regexp.MustCompile(`(?i)(?:-p|--project-name)[\s=]+["']?([a-zA-Z0-9_.-]+)["']?`)
	killCmdRe            = regexp.MustCompile(`(?i)(^|[;&|]\s*)(?:sudo\s+)?kill\b([^;&|\n]*)`)
	lsofKillPortRe       = regexp.MustCompile(`(?i)lsof\b[^;&|\n]*-[a-zA-Z]*i\s*(?:tcp)?:(\d+)[^;&|\n]*\|\s*xargs[^;&|\n]*kill\b`)
	killSubLsofPortRe    = regexp.MustCompile(`(?i)\bkill\b[^;&|\n]*\$\(\s*lsof\b[^)]*-[a-zA-Z]*i\s*(?:tcp)?:(\d+)`)
	fuserKillPortRe      = regexp.MustCompile(`(?i)fuser\s+-k\s+(\d+)/tcp`)
	pidTokenRe           = regexp.MustCompile(`\b([1-9][0-9]{1,7})\b`)
)

// CheckBlastRadius inspects a shell command before execution and blocks any
// destructive container/process action that would hit a sibling berth.
func CheckBlastRadius(command string, targets []ProtectedTarget) *BlastRadiusHit {
	cmd := strings.TrimSpace(command)
	if cmd == "" || len(targets) == 0 {
		return nil
	}

	// 1. Blanket Docker wipe commands threaten every sibling worktree's containers/volumes.
	if globalDockerWipeRe.MatchString(cmd) {
		for _, t := range targets {
			if len(t.Containers) > 0 || t.ComposeProject != "" {
				return &BlastRadiusHit{
					Scope:           "global_docker_wipe",
					Target:          "all Docker containers/volumes",
					OwnerWorktree:   t.Root,
					OwnerSlug:       t.Slug,
					Reason:          fmt.Sprintf("command performs a global Docker wipe while sibling berth %q (%s) has live containers", t.Slug, t.Root),
					SuggestedAction: "Use berth_apply(action='down') to stop only the current worktree's isolated berth.",
				}
			}
		}
	}

	// 2. Direct `docker rm|stop|kill` naming a sibling container or project prefix.
	if dockerMutateRe.MatchString(cmd) {
		for _, t := range targets {
			for _, cname := range t.Containers {
				if cname != "" && containsToken(cmd, cname) {
					return &BlastRadiusHit{
						Scope:           "sibling_container",
						Target:          cname,
						OwnerWorktree:   t.Root,
						OwnerSlug:       t.Slug,
						Reason:          fmt.Sprintf("container %q belongs to sibling berth %q (%s)", cname, t.Slug, t.Root),
						SuggestedAction: "Do not kill sibling containers; run berth_apply(action='up') to launch an isolated berth with automatic port remapping.",
					}
				}
			}
		}
	}

	// 3. `docker compose -p <sibling_project> down|rm|stop|kill`.
	if dockerComposeDownRe.MatchString(cmd) {
		if m := composeProjectFlagRe.FindStringSubmatch(cmd); len(m) == 2 {
			proj := m[1]
			for _, t := range targets {
				if t.ComposeProject != "" && t.ComposeProject == proj {
					return &BlastRadiusHit{
						Scope:           "sibling_project",
						Target:          proj,
						OwnerWorktree:   t.Root,
						OwnerSlug:       t.Slug,
						Reason:          fmt.Sprintf("Compose project %q belongs to sibling berth %q (%s)", proj, t.Slug, t.Root),
						SuggestedAction: "Run berth_apply(action='down') in the target worktree or berth_apply(action='up') here instead.",
					}
				}
			}
		}
	}

	// 4. `lsof -ti :PORT | xargs kill`, `kill $(lsof -ti :PORT)`, or `fuser -k PORT/tcp` targeting a sibling port.
	portHit := 0
	if m := lsofKillPortRe.FindStringSubmatch(cmd); len(m) == 2 {
		portHit, _ = strconv.Atoi(m[1])
	} else if m := killSubLsofPortRe.FindStringSubmatch(cmd); len(m) == 2 {
		portHit, _ = strconv.Atoi(m[1])
	} else if m := fuserKillPortRe.FindStringSubmatch(cmd); len(m) == 2 {
		portHit, _ = strconv.Atoi(m[1])
	}
	if portHit > 0 {
		for _, t := range targets {
			for _, p := range t.Ports {
				if p == portHit {
					return &BlastRadiusHit{
						Scope:           "sibling_pid",
						Target:          fmt.Sprintf("port %d", portHit),
						OwnerWorktree:   t.Root,
						OwnerSlug:       t.Slug,
						Reason:          fmt.Sprintf("port %d is owned by sibling berth %q (%s)", portHit, t.Slug, t.Root),
						SuggestedAction: "Never kill port squatters in sibling worktrees; run berth_apply(action='up') to remap ports automatically.",
					}
				}
			}
		}
	}

	// 5. Explicit `kill [-9] <pid>` targeting a sibling berth's supervised PID.
	if matches := killCmdRe.FindAllStringSubmatch(cmd, -1); len(matches) > 0 {
		pidSet := map[int]ProtectedTarget{}
		for _, t := range targets {
			for _, pid := range t.PIDs {
				pidSet[pid] = t
			}
		}
		if len(pidSet) > 0 {
			for _, m := range matches {
				args := m[2]
				for _, tok := range strings.Fields(args) {
					if strings.HasPrefix(tok, "-") {
						continue
					}
					if p, err := strconv.Atoi(tok); err == nil {
						if owner, ok := pidSet[p]; ok {
							return &BlastRadiusHit{
								Scope:           "sibling_pid",
								Target:          fmt.Sprintf("PID %d", p),
								OwnerWorktree:   owner.Root,
								OwnerSlug:       owner.Slug,
								Reason:          fmt.Sprintf("PID %d is supervised by sibling berth %q (%s)", p, owner.Slug, owner.Root),
								SuggestedAction: "Use berth_apply(action='up') for isolated ports or berth_apply(action='down') in that worktree.",
							}
						}
					}
				}
			}
		}
	}

	return nil
}

func containsToken(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	idx := strings.Index(haystack, needle)
	if idx < 0 {
		return false
	}
	beforeOK := idx == 0 || isTokenDelim(haystack[idx-1])
	end := idx + len(needle)
	afterOK := end == len(haystack) || isTokenDelim(haystack[end])
	return beforeOK && afterOK
}

func isTokenDelim(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '"' || b == '\'' || b == '=' || b == ';' || b == '|' || b == '&'
}

func appendUniqueStr(list []string, s string) []string {
	for _, x := range list {
		if x == s {
			return list
		}
	}
	return append(list, s)
}

func appendUniqueInt(list []int, v int) []int {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}
