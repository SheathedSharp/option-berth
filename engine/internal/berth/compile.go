package berth

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/docker"
	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"gopkg.in/yaml.v3"
)

// composeConfigRunner is injectable in tests so Compose compilation can be
// verified with or without a live Docker CLI.
var composeConfigRunner = docker.ComposeConfigJSON

// Compile builds a canonical BerthGraph from a worktree's native project files
// (Compose, package.json, Procfile, Go, Python, Rust, plus optional oberth.yaml
// overlay) without requiring any proprietary manifest.
func Compile(ctx context.Context, rawRoot string) (BerthGraph, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	abs, err := filepath.Abs(strings.TrimSpace(rawRoot))
	if err != nil {
		return BerthGraph{}, fmt.Errorf("resolve worktree root %q: %w", rawRoot, err)
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return BerthGraph{}, fmt.Errorf("worktree directory %q does not exist", abs)
	}
	root := groups.Canonical(abs)

	wtID := groups.WorktreeTokenFor(root)
	dirBase := filepath.Base(root)
	graph := BerthGraph{
		WorktreeID: wtID,
		Root:       root,
		Name:       dirBase,
		Nodes:      []GraphNode{},
	}

	if co, ok := groups.Locate(root); ok {
		graph.Root = groups.Canonical(co.Root)
		graph.WorktreeID = groups.WorktreeTokenFor(graph.Root)
		dirBase = filepath.Base(graph.Root)
		graph.Name = dirBase
		if strings.TrimSpace(co.Worktree) != "" {
			graph.IsLinked = true
		}
		if strings.TrimSpace(co.Main) != "" {
			mainCanon := groups.Canonical(co.Main)
			if mainCanon != graph.Root {
				graph.ParentRoot = mainCanon
				graph.ParentID = groups.WorktreeTokenFor(mainCanon)
			}
		}
	}
	if tree, gitErr := git.ReadTree(ctx, graph.Root); gitErr == nil && tree.Branch != "" {
		graph.Branch = tree.Branch
	}
	graph.Slug = MakeSlug(graph.Branch, dirBase)

	nodeByName := map[string]int{}
	addNode := func(n GraphNode) {
		if idx, exists := nodeByName[n.Name]; exists {
			// Overlay or enrich existing node.
			existing := graph.Nodes[idx]
			if n.Cmd != "" {
				existing.Cmd = n.Cmd
			}
			if n.Cwd != "" {
				existing.Cwd = n.Cwd
			}
			if len(n.Ports) > 0 {
				existing.Ports = n.Ports
			}
			if n.Health != nil {
				existing.Health = n.Health
			}
			if n.Optional {
				existing.Optional = true
			}
			if len(n.Env) > 0 {
				if existing.Env == nil {
					existing.Env = map[string]string{}
				}
				for k, v := range n.Env {
					existing.Env[k] = v
				}
			}
			graph.Nodes[idx] = existing
			return
		}
		nodeByName[n.Name] = len(graph.Nodes)
		graph.Nodes = append(graph.Nodes, n)
	}

	// 1. Compose adapter (root or shallow nested compose file).
	if relCompose := groups.FindComposeFile(graph.Root); relCompose != "" {
		graph.ComposeFile = relCompose
		graph.Sources = append(graph.Sources, relCompose)
		graph.ComposeHazards = groups.InspectComposeHazards(graph.Root)
		nodes, mounts := compileComposeNodes(ctx, graph.Root, relCompose)
		for _, n := range nodes {
			addNode(n)
		}
		graph.StateMounts = append(graph.StateMounts, mounts...)
	}

	// 2. Native adapters (package.json at root + monorepo subdirs, Procfile, Go, Python).
	nativeNodes, nativeSources := compileNativeNodes(graph.Root)
	for _, s := range nativeSources {
		graph.Sources = append(graph.Sources, s)
	}
	for _, n := range nativeNodes {
		// When a repo already declares a Compose stack, auto-discovered native
		// dev scripts are optional alternatives rather than co-required nodes.
		if graph.ComposeFile != "" {
			n.Optional = true
		}
		// Do not clobber a Compose service with the exact same name unless absent.
		if _, exists := nodeByName[n.Name]; !exists {
			addNode(n)
		}
	}

	// 3. Optional overlay manifest (oberth.yaml / berth.yaml) if present.
	if manifestPath, overlayNodes, overlayMounts := compileOptionalOverlay(graph.Root); manifestPath != "" {
		graph.ManifestPath = manifestPath
		graph.Sources = append(graph.Sources, filepath.Base(manifestPath))
		for _, n := range overlayNodes {
			addNode(n)
		}
		graph.StateMounts = append(graph.StateMounts, overlayMounts...)
	}

	// 4. Git-tracked mutable DB files (e.g., data/notes.db, *.sqlite*).
	for _, m := range detectTrackedSQLiteMounts(ctx, graph.Root) {
		if !hasStateMountPath(graph.StateMounts, m.SourcePath) {
			graph.StateMounts = append(graph.StateMounts, m)
		}
	}

	// 5. Static hardcoded localhost:<port> scanner (read-only).
	graph.StaticRefs = scanStaticPortRefs(graph.Root)

	sort.Slice(graph.Nodes, func(i, j int) bool { return graph.Nodes[i].Name < graph.Nodes[j].Name })
	sort.Slice(graph.StateMounts, func(i, j int) bool { return graph.StateMounts[i].Name < graph.StateMounts[j].Name })
	return graph, nil
}

func hasStateMountPath(mounts []StateMount, p string) bool {
	for _, m := range mounts {
		if m.SourcePath != "" && m.SourcePath == p {
			return true
		}
	}
	return false
}

// compileComposeNodes parses the project's Compose file via `docker compose config --format json`
// and falls back cleanly to direct YAML parsing when Docker CLI is unavailable.
func compileComposeNodes(ctx context.Context, root, relCompose string) ([]GraphNode, []StateMount) {
	if rawJSON, err := composeConfigRunner(ctx, root, relCompose); err == nil && len(rawJSON) > 0 {
		if nodes, mounts, ok := parseComposeConfigJSON(rawJSON, root, relCompose); ok {
			return nodes, mounts
		}
	}
	rawYAML, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(relCompose)))
	if err != nil {
		return nil, nil
	}
	return parseComposeRawYAML(rawYAML, root, relCompose)
}

func parseComposeConfigJSON(raw []byte, root, relCompose string) ([]GraphNode, []StateMount, bool) {
	var cfg struct {
		Services map[string]struct {
			Image         string         `json:"image"`
			ContainerName string         `json:"container_name"`
			Environment   map[string]any `json:"environment"`
			DependsOn     map[string]any `json:"depends_on"`
			Ports         []struct {
				Published any    `json:"published"`
				Target    int    `json:"target"`
				Protocol  string `json:"protocol"`
			} `json:"ports"`
			Volumes []struct {
				Type     string `json:"type"`
				Source   string `json:"source"`
				Target   string `json:"target"`
				ReadOnly bool   `json:"read_only"`
			} `json:"volumes"`
			Healthcheck *struct {
				Test []string `json:"test"`
			} `json:"healthcheck"`
		} `json:"services"`
		Volumes map[string]any `json:"volumes"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil || len(cfg.Services) == 0 {
		return nil, nil, false
	}

	names := make([]string, 0, len(cfg.Services))
	for name := range cfg.Services {
		names = append(names, name)
	}
	sort.Strings(names)

	var nodes []GraphNode
	var mounts []StateMount
	seenMount := map[string]bool{}

	for _, name := range names {
		svc := cfg.Services[name]
		env := make(map[string]string, len(svc.Environment))
		for k, v := range svc.Environment {
			if v != nil {
				env[k] = fmt.Sprint(v)
			}
		}
		deps := make([]string, 0, len(svc.DependsOn))
		for dep := range svc.DependsOn {
			deps = append(deps, dep)
		}
		sort.Strings(deps)

		var portSpecs []PortSpec
		for _, p := range svc.Ports {
			hp := parsePublishedPort(p.Published)
			if hp <= 0 && p.Target <= 0 {
				continue
			}
			proto := strings.TrimSpace(p.Protocol)
			if proto == "" {
				proto = "tcp"
			}
			portSpecs = append(portSpecs, PortSpec{
				HostPort:      hp,
				ContainerPort: p.Target,
				Protocol:      proto,
			})
		}

		var vols []VolumeMount
		for _, v := range svc.Volumes {
			vtype := strings.TrimSpace(v.Type)
			if vtype == "" {
				vtype = "volume"
			}
			vm := VolumeMount{
				Type:     vtype,
				Source:   strings.TrimSpace(v.Source),
				Target:   strings.TrimSpace(v.Target),
				ReadOnly: v.ReadOnly,
			}
			vols = append(vols, vm)
			if vm.ReadOnly || vm.Source == "" {
				continue
			}
			if vm.Type == "volume" {
				key := "vol:" + vm.Source
				if !seenMount[key] {
					seenMount[key] = true
					mounts = append(mounts, StateMount{
						Name:        "vol-" + vm.Source,
						Driver:      "volume",
						Service:     name,
						VolumeName:  vm.Source,
						TargetPath:  vm.Target,
						DefaultMode: ModeBranch,
					})
				}
			} else if vm.Type == "bind" && isSQLitePath(vm.Source) {
				key := "sqlite:" + vm.Source
				if !seenMount[key] {
					seenMount[key] = true
					mounts = append(mounts, StateMount{
						Name:        "sqlite-" + sanitizeStateName(filepath.Base(vm.Source)),
						Driver:      "sqlite",
						Service:     name,
						SourcePath:  vm.Source,
						TargetPath:  vm.Target,
						DefaultMode: ModeBranch,
					})
				}
			}
		}

		driver := classifyStateDriver(name, svc.Image)
		stateful := driver != ""
		if stateful && !hasServiceStateMount(mounts, name) {
			mounts = append(mounts, StateMount{
				Name:        name,
				Driver:      driver,
				Service:     name,
				DefaultMode: ModeBranch,
			})
		}

		var health *HealthSpec
		if svc.Healthcheck != nil && len(svc.Healthcheck.Test) > 0 {
			health = &HealthSpec{Command: strings.Join(svc.Healthcheck.Test, " ")}
		}

		nodes = append(nodes, GraphNode{
			Name:          name,
			Kind:          NodeCompose,
			Source:        relCompose,
			Cwd:           root,
			Image:         strings.TrimSpace(svc.Image),
			ContainerName: strings.TrimSpace(svc.ContainerName),
			Framework:     "compose",
			Env:           env,
			Ports:         portSpecs,
			DependsOn:     deps,
			Volumes:       vols,
			Health:        health,
			Stateful:      stateful,
			StateDriver:   driver,
		})
	}
	return nodes, mounts, true
}

func parseComposeRawYAML(raw []byte, root, relCompose string) ([]GraphNode, []StateMount) {
	var file struct {
		Services map[string]struct {
			Image         string      `yaml:"image"`
			ContainerName string      `yaml:"container_name"`
			Environment   yaml.Node   `yaml:"environment"`
			DependsOn     yaml.Node   `yaml:"depends_on"`
			Ports         []yaml.Node `yaml:"ports"`
			Volumes       []yaml.Node `yaml:"volumes"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &file); err != nil || len(file.Services) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(file.Services))
	for name := range file.Services {
		names = append(names, name)
	}
	sort.Strings(names)

	var nodes []GraphNode
	var mounts []StateMount
	seenMount := map[string]bool{}
	for _, name := range names {
		svc := file.Services[name]
		env := parseYAMLEnvNode(svc.Environment)
		deps := parseYAMLDependsOn(svc.DependsOn)
		var portSpecs []PortSpec
		for _, pNode := range svc.Ports {
			if hp, cp, proto := parseYAMLPortNode(pNode); hp > 0 || cp > 0 {
				portSpecs = append(portSpecs, PortSpec{HostPort: hp, ContainerPort: cp, Protocol: proto})
			}
		}
		var vols []VolumeMount
		for _, vNode := range svc.Volumes {
			if vm, ok := parseYAMLVolumeNode(vNode, root); ok {
				vols = append(vols, vm)
				if !vm.ReadOnly && vm.Type == "volume" && vm.Source != "" && !seenMount["vol:"+vm.Source] {
					seenMount["vol:"+vm.Source] = true
					mounts = append(mounts, StateMount{
						Name:        "vol-" + vm.Source,
						Driver:      "volume",
						Service:     name,
						VolumeName:  vm.Source,
						TargetPath:  vm.Target,
						DefaultMode: ModeBranch,
					})
				}
			}
		}
		driver := classifyStateDriver(name, svc.Image)
		stateful := driver != ""
		if stateful && !hasServiceStateMount(mounts, name) {
			mounts = append(mounts, StateMount{
				Name:        name,
				Driver:      driver,
				Service:     name,
				DefaultMode: ModeBranch,
			})
		}
		nodes = append(nodes, GraphNode{
			Name:          name,
			Kind:          NodeCompose,
			Source:        relCompose,
			Cwd:           root,
			Image:         strings.TrimSpace(svc.Image),
			ContainerName: strings.TrimSpace(svc.ContainerName),
			Framework:     "compose",
			Env:           env,
			Ports:         portSpecs,
			DependsOn:     deps,
			Volumes:       vols,
			Stateful:      stateful,
			StateDriver:   driver,
		})
	}
	return nodes, mounts
}

func hasServiceStateMount(mounts []StateMount, service string) bool {
	for _, m := range mounts {
		if m.Service == service {
			return true
		}
	}
	return false
}

func classifyStateDriver(name, image string) string {
	low := strings.ToLower(name + " " + image)
	switch {
	case strings.Contains(low, "postgres") || strings.Contains(low, "postgis") || strings.Contains(low, "timescale"):
		return "postgres"
	case strings.Contains(low, "redis") || strings.Contains(low, "valkey") || strings.Contains(low, "keydb"):
		return "redis"
	case strings.Contains(low, "mysql") || strings.Contains(low, "mariadb") || strings.Contains(low, "mongo"):
		return "volume"
	default:
		return ""
	}
}

func isSQLitePath(p string) bool {
	low := strings.ToLower(strings.TrimSpace(p))
	return strings.HasSuffix(low, ".db") || strings.HasSuffix(low, ".sqlite") || strings.HasSuffix(low, ".sqlite3")
}

func sanitizeStateName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = slugBadChars.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		return "state"
	}
	return s
}

func parsePublishedPort(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		x = strings.TrimSpace(x)
		if idx := strings.IndexAny(x, "-/"); idx > 0 {
			x = x[:idx]
		}
		n, _ := strconv.Atoi(x)
		return n
	default:
		return 0
	}
}

func parseYAMLEnvNode(node yaml.Node) map[string]string {
	out := map[string]string{}
	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			out[strings.TrimSpace(node.Content[i].Value)] = node.Content[i+1].Value
		}
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if k, v, ok := strings.Cut(item.Value, "="); ok {
				out[strings.TrimSpace(k)] = v
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseYAMLDependsOn(node yaml.Node) []string {
	var deps []string
	switch node.Kind {
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if s := strings.TrimSpace(item.Value); s != "" {
				deps = append(deps, s)
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			if s := strings.TrimSpace(node.Content[i].Value); s != "" {
				deps = append(deps, s)
			}
		}
	}
	sort.Strings(deps)
	return deps
}

var composeVarDefaultRe = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*:-([^}]*)\}`)

func parseYAMLPortNode(node yaml.Node) (hostPort, containerPort int, proto string) {
	proto = "tcp"
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			k, v := node.Content[i].Value, strings.TrimSpace(node.Content[i+1].Value)
			switch k {
			case "published":
				hostPort = parsePublishedPort(v)
			case "target":
				containerPort, _ = strconv.Atoi(v)
			case "protocol":
				if v != "" {
					proto = v
				}
			}
		}
		return hostPort, containerPort, proto
	}
	if node.Kind != yaml.ScalarNode {
		return 0, 0, proto
	}
	spec := strings.Trim(strings.TrimSpace(node.Value), `"'`)
	spec = composeVarDefaultRe.ReplaceAllString(spec, "$1")
	if base, p, ok := strings.Cut(spec, "/"); ok {
		spec = base
		if p != "" {
			proto = p
		}
	}
	parts := strings.Split(spec, ":")
	switch len(parts) {
	case 1:
		containerPort, _ = strconv.Atoi(parts[0])
	case 2:
		hostPort = parsePublishedPort(parts[0])
		containerPort, _ = strconv.Atoi(parts[1])
	default:
		hostPort = parsePublishedPort(parts[len(parts)-2])
		containerPort, _ = strconv.Atoi(parts[len(parts)-1])
	}
	return hostPort, containerPort, proto
}

func parseYAMLVolumeNode(node yaml.Node, root string) (VolumeMount, bool) {
	if node.Kind == yaml.MappingNode {
		var vm VolumeMount
		for i := 0; i+1 < len(node.Content); i += 2 {
			k, v := node.Content[i].Value, strings.TrimSpace(node.Content[i+1].Value)
			switch k {
			case "type":
				vm.Type = v
			case "source":
				vm.Source = v
			case "target":
				vm.Target = v
			case "read_only":
				vm.ReadOnly = v == "true"
			}
		}
		if vm.Type == "" {
			vm.Type = "volume"
		}
		return vm, vm.Target != ""
	}
	if node.Kind != yaml.ScalarNode {
		return VolumeMount{}, false
	}
	parts := strings.Split(strings.TrimSpace(node.Value), ":")
	if len(parts) < 2 {
		return VolumeMount{}, false
	}
	src, dst := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	ro := len(parts) >= 3 && strings.Contains(parts[2], "ro")
	vtype := "volume"
	if strings.HasPrefix(src, ".") || strings.HasPrefix(src, "/") || strings.HasPrefix(src, "~") {
		vtype = "bind"
		if strings.HasPrefix(src, ".") {
			src = filepath.Join(root, src)
		}
	}
	return VolumeMount{Type: vtype, Source: src, Target: dst, ReadOnly: ro}, true
}

// compileNativeNodes discovers runnable native Node/Procfile/Go/Python services
// at root and standard 1-level monorepo subdirectories (frontend/, backend/,
// web/, api/, server/).
func compileNativeNodes(root string) ([]GraphNode, []string) {
	var nodes []GraphNode
	var sources []string
	seen := map[string]bool{}

	// Check root + 1-level standard monorepo subdirectories.
	pkgDirs := []struct {
		rel  string
		name string
	}{
		{"", ""},
		{"frontend", "frontend"},
		{"web", "web"},
		{"client", "client"},
		{"backend", "backend"},
		{"server", "server"},
		{"api", "api"},
	}
	for _, entry := range pkgDirs {
		dir := root
		if entry.rel != "" {
			dir = filepath.Join(root, entry.rel)
		}
		node, src, ok := detectPackageJSONNode(root, dir, entry.name)
		if ok && !seen[node.Name] {
			seen[node.Name] = true
			nodes = append(nodes, node)
			sources = append(sources, src)
		}
	}

	// Procfile.dev / Procfile at root.
	for _, d := range groups.Detect(root) {
		if !strings.HasPrefix(d.Source, "Procfile") {
			continue
		}
		if seen[d.Name] {
			continue
		}
		seen[d.Name] = true
		n := GraphNode{
			Name:      d.Name,
			Kind:      NodeNative,
			Source:    d.Source,
			Cmd:       d.Cmd,
			Cwd:       root,
			Framework: detectFrameworkFromCmd(d.Cmd),
		}
		if d.Port > 0 {
			n.Ports = []PortSpec{{HostPort: d.Port, Protocol: "tcp"}}
		}
		nodes = append(nodes, n)
		sources = append(sources, d.Source)
	}

	// Go server detection if backend/ or root has go.mod and isn't already covered.
	for _, candidate := range []struct {
		rel  string
		name string
	}{
		{"", "server"},
		{"backend", "backend"},
		{"server", "server"},
	} {
		dir := root
		if candidate.rel != "" {
			dir = filepath.Join(root, candidate.rel)
		}
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
			continue
		}
		if seen[candidate.name] {
			continue
		}
		if mainPkg := findGoMainPackage(dir); mainPkg != "" {
			relSrc := "go.mod"
			if candidate.rel != "" {
				relSrc = candidate.rel + "/go.mod"
			}
			seen[candidate.name] = true
			nodes = append(nodes, GraphNode{
				Name:      candidate.name,
				Kind:      NodeNative,
				Source:    relSrc,
				Cmd:       "go run " + mainPkg,
				Cwd:       dir,
				Framework: "go",
			})
			sources = append(sources, relSrc)
		}
	}
	return nodes, uniqueStrings(sources)
}

func detectPackageJSONNode(repoRoot, dir, subName string) (GraphNode, string, bool) {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return GraphNode{}, "", false
	}
	var pkg struct {
		Name    string            `json:"name"`
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return GraphNode{}, "", false
	}
	scriptKey := ""
	scriptBody := ""
	for _, candidate := range []string{"dev", "start"} {
		if body := strings.TrimSpace(pkg.Scripts[candidate]); body != "" {
			scriptKey = candidate
			scriptBody = body
			break
		}
	}
	if scriptKey == "" {
		return GraphNode{}, "", false
	}
	pm := detectNodePM(repoRoot, dir)
	name := subName
	if name == "" {
		name = scriptKey
	}
	fw := detectFrameworkFromCmd(scriptBody)
	port := inferFrameworkDefaultPort(fw, scriptBody)
	relSrc := "package.json"
	if subName != "" {
		relSrc = subName + "/package.json"
	}
	node := GraphNode{
		Name:      name,
		Kind:      NodeNative,
		Source:    fmt.Sprintf("%s (scripts.%s)", relSrc, scriptKey),
		Cmd:       pm + " run " + scriptKey,
		Cwd:       dir,
		Framework: fw,
	}
	if port > 0 {
		node.Ports = []PortSpec{{HostPort: port, Protocol: "tcp", EnvVar: "PORT"}}
	}
	return node, relSrc, true
}

func detectNodePM(repoRoot, dir string) string {
	checks := []struct{ file, cmd string }{
		{"pnpm-lock.yaml", "pnpm"},
		{"yarn.lock", "yarn"},
		{"bun.lockb", "bun"},
		{"bun.lock", "bun"},
	}
	for _, d := range []string{dir, repoRoot} {
		for _, c := range checks {
			if _, err := os.Stat(filepath.Join(d, c.file)); err == nil {
				return c.cmd
			}
		}
	}
	return "npm"
}

func detectFrameworkFromCmd(cmd string) string {
	low := strings.ToLower(cmd)
	switch {
	case strings.Contains(low, "vite"):
		return "vite"
	case strings.Contains(low, "next"):
		return "next"
	case strings.Contains(low, "nuxt"):
		return "nuxt"
	case strings.Contains(low, "astro"):
		return "astro"
	case strings.Contains(low, "uvicorn"):
		return "uvicorn"
	case strings.Contains(low, "flask"):
		return "flask"
	case strings.Contains(low, "manage.py runserver"):
		return "django"
	case strings.Contains(low, "go run"):
		return "go"
	case strings.Contains(low, "node "):
		return "node"
	default:
		return "generic"
	}
}

var cliPortFlagRe = regexp.MustCompile(`(?:--port|-p)\s*=?\s*(\d{2,5})`)

func inferFrameworkDefaultPort(framework, scriptBody string) int {
	if m := cliPortFlagRe.FindStringSubmatch(scriptBody); len(m) == 2 {
		if p, err := strconv.Atoi(m[1]); err == nil && p > 0 {
			return p
		}
	}
	switch framework {
	case "vite":
		return 5173
	case "next", "nuxt":
		return 3000
	case "astro":
		return 4321
	case "uvicorn", "django":
		return 8000
	case "flask":
		return 5000
	default:
		return 0
	}
}

func findGoMainPackage(dir string) string {
	if _, err := os.Stat(filepath.Join(dir, "main.go")); err == nil {
		return "."
	}
	entries, err := os.ReadDir(filepath.Join(dir, "cmd"))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, "cmd", e.Name(), "main.go")); err == nil {
			return "./cmd/" + e.Name()
		}
	}
	return ""
}

func compileOptionalOverlay(root string) (string, []GraphNode, []StateMount) {
	candidates := append([]string{"berth.yaml"}, groups.ConfigNames()...)
	for _, name := range candidates {
		p := filepath.Join(root, name)
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		cfg, parseErr := groups.Parse(p, data)
		if parseErr != nil {
			continue
		}
		var nodes []GraphNode
		for _, svc := range cfg.Services {
			cwd := root
			if svc.Cwd != "" {
				if filepath.IsAbs(svc.Cwd) {
					cwd = svc.Cwd
				} else {
					cwd = filepath.Join(root, svc.Cwd)
				}
			}
			n := GraphNode{
				Name:      svc.Name,
				Kind:      NodeNative,
				Source:    name,
				Cmd:       svc.Cmd,
				Cwd:       cwd,
				Env:       svc.Env,
				DependsOn: svc.DependsOn,
				Framework: detectFrameworkFromCmd(svc.Cmd),
				Optional:  svc.Optional,
			}
			if svc.Port > 0 {
				n.Ports = []PortSpec{{HostPort: svc.Port, Protocol: "tcp"}}
			} else if svc.PortAuto {
				n.Ports = []PortSpec{{HostPort: 0, Protocol: "tcp", EnvVar: "BERTH_PORT"}}
			}
			if svc.Health != "" {
				parsed := groups.ParseHealth(svc.Health)
				switch parsed.Kind {
				case groups.HealthHTTP:
					n.Health = &HealthSpec{HTTPPath: parsed.Path}
				case groups.HealthCommand:
					n.Health = &HealthSpec{Command: parsed.Command}
				default:
					if svc.Port > 0 {
						n.Health = &HealthSpec{TCPPort: svc.Port}
					}
				}
			}
			nodes = append(nodes, n)
		}
		var mounts []StateMount
		for _, st := range cfg.State {
			mode := NodeMode(st.EffectiveMode())
			srcPath := strings.TrimSpace(st.Source.DataDir)
			if srcPath == "" {
				srcPath = strings.TrimSpace(st.Source.SnapshotDir)
			}
			mounts = append(mounts, StateMount{
				Name:        st.Name,
				Driver:      st.Driver,
				SourcePath:  srcPath,
				SourceURL:   strings.TrimSpace(st.Source.URL),
				DefaultMode: mode,
			})
		}
		return p, nodes, mounts
	}
	return "", nil, nil
}

// detectTrackedSQLiteMounts uses read-only `git ls-files` to discover
// repository-tracked SQLite files that will dirty `git status` if an app
// writes to them in place during boot.
func detectTrackedSQLiteMounts(ctx context.Context, root string) []StateMount {
	cmd := exec.CommandContext(ctx, "git", "--no-pager", "--no-optional-locks", "-C", root, "ls-files", "-z")
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return nil
	}
	var mounts []StateMount
	for _, raw := range strings.Split(string(out), "\x00") {
		rel := strings.TrimSpace(raw)
		if rel == "" || !isSQLitePath(rel) {
			continue
		}
		mounts = append(mounts, StateMount{
			Name:         "tracked-" + sanitizeStateName(rel),
			Driver:       "sqlite",
			SourcePath:   filepath.Join(root, filepath.FromSlash(rel)),
			TargetPath:   rel,
			TrackedByGit: true,
			DefaultMode:  ModeBranch,
		})
	}
	return mounts
}

var staticLocalhostPortRe = regexp.MustCompile(`https?://(?:localhost|127\.0\.0\.1):(\d{2,5})`)

// scanStaticPortRefs inspects well-known config files (read-only, bounded) for
// hardcoded localhost:<port> URLs so agents and virtualization know what can
// vs cannot be rewritten purely through environment variables.
func scanStaticPortRefs(root string) []StaticPortRef {
	candidates := []string{
		".env", ".env.example", ".env.local",
		"vite.config.ts", "vite.config.js", "vite.config.mjs",
		"next.config.js", "next.config.mjs", "next.config.ts",
		"frontend/vite.config.ts", "frontend/vite.config.js",
		"web/vite.config.ts", "web/vite.config.js",
		"client/vite.config.ts", "client/vite.config.js",
	}
	var refs []StaticPortRef
	for _, rel := range candidates {
		full := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Stat(full)
		if err != nil || info.IsDir() || info.Size() > 64<<10 {
			continue
		}
		f, err := os.Open(full)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		lineNo := 0
		rewritable := strings.HasPrefix(filepath.Base(rel), ".env")
		for sc.Scan() {
			lineNo++
			line := sc.Text()
			if m := staticLocalhostPortRe.FindStringSubmatch(line); len(m) == 2 {
				port, _ := strconv.Atoi(m[1])
				if port <= 0 {
					continue
				}
				snippet := strings.TrimSpace(line)
				if len(snippet) > 120 {
					snippet = snippet[:120] + "..."
				}
				refs = append(refs, StaticPortRef{
					File:       rel,
					Line:       lineNo,
					Port:       port,
					Snippet:    snippet,
					Rewritable: rewritable || strings.Contains(line, "process.env") || strings.Contains(line, "import.meta.env"),
				})
			}
		}
		_ = f.Close()
	}
	return refs
}

func uniqueStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
