package berth

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/killer"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/runs"
	"github.com/sheathedsharp/option-berth/engine/internal/spawn"
)

// portAllocatorStart / portAllocatorEnd bound conflict-free ephemeral port
// selection when a service's default host port is already occupied.
const (
	portAllocatorStart = 18000
	portAllocatorEnd   = 28000
)

// isPortBindable verifies with a real loopback TCP listen that port is free on
// this host rather than guessing from a partial listener table.
var isPortBindable = func(port int) bool {
	if port <= 0 || port > 65535 {
		return false
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// AllocatePort chooses preferred when free and not in reserved; otherwise it
// deterministically scans for an unoccupied, loopback-bindable host port.
func AllocatePort(preferred int, reserved map[int]bool) (int, error) {
	return AllocatePortWithSelf(preferred, reserved, nil)
}

// AllocatePortWithSelf behaves like AllocatePort while permitting reuse of
// ports already bound by this same berth's live containers or native runs so
// idempotent re-up never cascades port remaps.
func AllocatePortWithSelf(preferred int, reserved, selfPorts map[int]bool) (int, error) {
	canUse := func(port int) bool {
		if port <= 0 || port > 65535 || reserved[port] {
			return false
		}
		if selfPorts[port] {
			return true
		}
		return isPortBindable(port)
	}
	if preferred > 0 && canUse(preferred) {
		reserved[preferred] = true
		return preferred, nil
	}
	// Try a clean deterministic offset first (e.g., 3000 -> 13000) for readability.
	if preferred > 0 && preferred+10000 < 60000 {
		for offset := 10000; offset <= 30000; offset += 1000 {
			cand := preferred + offset
			if cand < 65000 && canUse(cand) {
				reserved[cand] = true
				return cand, nil
			}
		}
	}
	for p := portAllocatorStart; p <= portAllocatorEnd; p++ {
		if canUse(p) {
			reserved[p] = true
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free TCP port available in %d-%d", portAllocatorStart, portAllocatorEnd)
}

// InjectFrameworkPort appends standard framework port flags when a native dev
// server's port has been remapped away from its default.
func InjectFrameworkPort(framework, cmd string, port int) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || port <= 0 {
		return cmd
	}
	pStr := strconv.Itoa(port)
	// Strip existing explicit port flags before injecting the allocated port.
	cleaned := cliPortFlagRe.ReplaceAllString(cmd, "")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	isPkgRun := strings.HasPrefix(cleaned, "npm run ") ||
		strings.HasPrefix(cleaned, "pnpm run ") ||
		strings.HasPrefix(cleaned, "yarn run ") ||
		strings.HasPrefix(cleaned, "bun run ")

	sep := " "
	if isPkgRun && !strings.Contains(cleaned, " -- ") {
		sep = " -- "
	}
	switch strings.ToLower(strings.TrimSpace(framework)) {
	case "vite":
		return cleaned + sep + "--port " + pStr + " --strictPort"
	case "next":
		return cleaned + sep + "-p " + pStr
	case "nuxt", "astro", "uvicorn", "flask":
		return cleaned + sep + "--port " + pStr
	case "django":
		return cleaned + " 127.0.0.1:" + pStr
	default:
		return cmd
	}
}

// BuildNativeEnv merges os.Environ() with service-declared env, allocated PORT /
// BERTH_PORT, `${<svc>.url}` / `${port}` / `${worktree}` interpolation,
// cascaded remapped URLs, borrowed parent endpoints, and tracked-DB redirects.
func BuildNativeEnv(
	baseEnv map[string]string,
	allocatedPort int,
	portRemap map[int]int,
	borrowedEndpoints map[string]int,
	borrowedOrigPorts map[string]int,
	shieldRedirects map[string]string,
) []string {
	return buildNativeEnvWithGraph("", baseEnv, allocatedPort, nil, portRemap, borrowedEndpoints, borrowedOrigPorts, shieldRedirects)
}

func buildNativeEnvWithGraph(
	worktreeRoot string,
	baseEnv map[string]string,
	allocatedPort int,
	allocatedByNode map[string][]int,
	portRemap map[int]int,
	borrowedEndpoints map[string]int,
	borrowedOrigPorts map[string]int,
	shieldRedirects map[string]string,
) []string {
	merged := map[string]string{}
	for _, entry := range os.Environ() {
		if k, v, ok := strings.Cut(entry, "="); ok {
			merged[k] = v
		}
	}
	for k, v := range baseEnv {
		merged[k] = v
	}
	if allocatedPort > 0 {
		pStr := strconv.Itoa(allocatedPort)
		merged["PORT"] = pStr
		merged["BERTH_PORT"] = pStr
	}
	// Apply template references (${port}, ${url}, ${<svc>.port}, ${<svc>.url}, ${worktree}),
	// localhost port cascades, borrowed service endpoints, and tracked-DB shields.
	for k, v := range merged {
		if k == "PATH" || k == "HOME" || strings.HasPrefix(k, "BERTH_") {
			continue
		}
		updated := v
		if worktreeRoot != "" {
			updated = strings.ReplaceAll(updated, "${worktree}", worktreeRoot)
		}
		if allocatedPort > 0 {
			pStr := strconv.Itoa(allocatedPort)
			updated = strings.ReplaceAll(updated, "${port}", pStr)
			updated = strings.ReplaceAll(updated, "${url}", "http://127.0.0.1:"+pStr)
		}
		for svc, ps := range allocatedByNode {
			if len(ps) > 0 && ps[0] > 0 {
				pStr := strconv.Itoa(ps[0])
				updated = strings.ReplaceAll(updated, "${"+svc+".port}", pStr)
				updated = strings.ReplaceAll(updated, "${"+svc+".url}", "http://127.0.0.1:"+pStr)
			}
		}
		for bSvc, parentPort := range borrowedEndpoints {
			if parentPort <= 0 {
				continue
			}
			pStr := strconv.Itoa(parentPort)
			updated = strings.ReplaceAll(updated, "${"+bSvc+".port}", pStr)
			updated = strings.ReplaceAll(updated, "${"+bSvc+".url}", "http://127.0.0.1:"+pStr)
		}
		for oldP, newP := range portRemap {
			if oldP <= 0 || newP <= 0 || oldP == newP {
				continue
			}
			oldStr, newStr := strconv.Itoa(oldP), strconv.Itoa(newP)
			updated = strings.ReplaceAll(updated, "localhost:"+oldStr, "localhost:"+newStr)
			updated = strings.ReplaceAll(updated, "127.0.0.1:"+oldStr, "127.0.0.1:"+newStr)
		}
		for bSvc, parentPort := range borrowedEndpoints {
			if parentPort <= 0 {
				continue
			}
			if origP := borrowedOrigPorts[bSvc]; origP > 0 {
				updated = strings.ReplaceAll(updated, fmt.Sprintf("%s:%d", bSvc, origP), fmt.Sprintf("127.0.0.1:%d", parentPort))
			}
		}
		for origPath, shieldPath := range shieldRedirects {
			if origPath != "" && shieldPath != "" {
				updated = strings.ReplaceAll(updated, origPath, shieldPath)
			}
		}
		merged[k] = updated
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+merged[k])
	}
	return out
}

// SpawnNativeNode launches a detached, OS-supervised native process owned by
// the berth and records its log path under `$BERTH_HOME/berths/<wt_id>/logs/`.
func SpawnNativeNode(
	ctx context.Context,
	graph BerthGraph,
	node GraphNode,
	allocatedPort int,
	allocatedByNode map[string][]int,
	portRemap map[int]int,
	borrowedEndpoints map[string]int,
	borrowedOrigPorts map[string]int,
	shieldRedirects map[string]string,
) (NativeRunRecord, error) {
	cmdText := node.Cmd
	if allocatedPort > 0 && (len(node.Ports) == 0 || node.Ports[0].HostPort != allocatedPort) {
		cmdText = InjectFrameworkPort(node.Framework, cmdText, allocatedPort)
	}
	cwd := node.Cwd
	if strings.TrimSpace(cwd) == "" {
		cwd = graph.Root
	}
	argv := commandArgv(cmdText, cwd)
	logDir := filepath.Join(paths.BerthDir(graph.WorktreeID), "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return NativeRunRecord{}, err
	}
	logPath := filepath.Join(logDir, sanitizeComposeIdent(node.Name)+".log")
	env := buildNativeEnvWithGraph(graph.Root, node.Env, allocatedPort, allocatedByNode, portRemap, borrowedEndpoints, borrowedOrigPorts, shieldRedirects)

	handle, err := spawn.Spawn(ctx, spawn.Request{
		Argv:     argv,
		Cwd:      cwd,
		Env:      env,
		Group:    graph.Name,
		Name:     node.Name,
		PortHint: allocatedPort,
		Detach:   true,
		LogPath:  logPath,
	})
	if err != nil {
		return NativeRunRecord{}, fmt.Errorf("spawn native node %q: %w", node.Name, err)
	}
	// Mirror into runs registry so existing process-tree attribution stays aligned.
	_ = runs.Add(runs.Entry{
		ID:        handle.ID,
		PID:       handle.PID,
		Group:     graph.Name,
		Name:      node.Name,
		Cmd:       cmdText,
		Argv:      argv,
		Cwd:       cwd,
		PortHint:  allocatedPort,
		LogPath:   handle.LogPath,
		LogOffset: handle.LogOffset,
		StartedAt: handle.StartedAt.UTC().Format(time.RFC3339),
	})

	var portsList []int
	if allocatedPort > 0 {
		portsList = []int{allocatedPort}
	}
	return NativeRunRecord{
		Name:      node.Name,
		RunID:     handle.ID,
		PID:       handle.PID,
		Cmd:       cmdText,
		Argv:      argv,
		Cwd:       cwd,
		Ports:     portsList,
		LogPath:   handle.LogPath,
		LogOffset: handle.LogOffset,
		StartedAt: handle.StartedAt.UTC(),
	}, nil
}

// StopNativeRuns terminates every OS-supervised process tree owned by this
// berth record (verifying birth time to prevent PID recycling kills) and removes
// their run entries cleanly.
func StopNativeRuns(ctx context.Context, list []NativeRunRecord, force bool) []string {
	var stopped []string
	var targets []killer.Target
	for _, r := range list {
		if r.PID <= 0 {
			continue
		}
		targets = append(targets, killer.Target{
			PID:       r.PID,
			StartedAt: r.StartedAt,
			Name:      r.Name,
		})
	}
	if len(targets) > 0 {
		results := killer.KillPorts(ctx, targets, killer.Options{
			Tree:  true,
			Force: force,
			Grace: 3 * time.Second,
		})
		for _, res := range results {
			if res.OK {
				stopped = append(stopped, fmt.Sprintf("%s(pid=%d)", res.Name, res.PID))
			}
		}
	}
	for _, r := range list {
		if r.PID > 0 {
			_ = runs.Remove(r.PID)
		}
	}
	return stopped
}

func commandArgv(cmd, cwd string) []string {
	if argv, ok := splitDirectArgv(cmd); ok && len(argv) > 0 {
		// Resolve explicit relative executables (e.g., `./fixture` or `.\fixture.exe`)
		// against cwd so Go's exec.LookPath runs them directly without an extra shell.
		first := argv[0]
		if !filepath.IsAbs(first) && (strings.HasPrefix(first, "./") || strings.HasPrefix(first, `.\`) || strings.HasPrefix(first, "../") || strings.HasPrefix(first, `..\`)) {
			cand := filepath.Join(cwd, filepath.FromSlash(strings.ReplaceAll(first, `\`, "/")))
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				argv[0] = cand
			}
		}
		return argv
	}
	if runtime.GOOS == "windows" {
		return []string{"cmd.exe", "/C", cmd}
	}
	return []string{"sh", "-c", cmd}
}

func splitDirectArgv(cmd string) ([]string, bool) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return nil, false
	}
	if strings.ContainsAny(cmd, "|&;<>`$\n*?~()") {
		return nil, false
	}
	var args []string
	var cur strings.Builder
	var quote rune
	inTok := false
	for _, r := range cmd {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inTok = true
		case r == ' ' || r == '\t':
			if inTok {
				args = append(args, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteRune(r)
			inTok = true
		}
	}
	if quote != 0 {
		return nil, false
	}
	if inTok {
		args = append(args, cur.String())
	}
	if len(args) == 0 || strings.Contains(args[0], "=") {
		return nil, false
	}
	return args, true
}
