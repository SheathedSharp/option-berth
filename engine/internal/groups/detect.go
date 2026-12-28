package groups

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Declared is a service a project's own file states outright: a package.json
// dev script, a compose service. It is context for whoever writes the manifest,
// with the same standing as a candidate: `oberth init` hands it to Marshal as a
// comment. A declaration in a file that is *not* the manifest is not one of the
// project's services until a person writes it there.
type Declared struct {
	Name string
	Cmd  string
	Port int
	// Source is where the file says it, for the comment: a file name and the
	// key inside it.
	Source string
}

// Detect reads the files a project uses to *declare* what it runs, and reports
// what they state outright.
//
// It is deliberately small. A package manager's dev script and a compose file's
// services are declarations; a Makefile target, a Procfile line or an entry
// point buried in a framework is a guess about someone else's repository, and a
// table of those guesses is never finished. `oberth init draft` is what reads
// the rest — by handing the question to the user's own local coding agent and
// keeping the answer as a draft.
func Detect(root string) []Declared {
	var out []Declared
	if script, ok := detectNodeScript(root); ok {
		out = append(out, script)
	}
	out = append(out, detectCompose(root)...)
	out = append(out, detectProcfile(root)...)
	return out
}

// procfileNames are the standard Procfile spellings checked in order.
var procfileNames = []string{"Procfile.dev", "Procfile"}

// detectProcfile reads standard `<name>: <cmd>` process entries from a Procfile.
func detectProcfile(root string) []Declared {
	for _, name := range procfileNames {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			continue
		}
		var out []Declared
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			svcName, cmd, ok := strings.Cut(trimmed, ":")
			if !ok {
				continue
			}
			svcName = strings.TrimSpace(svcName)
			cmd = strings.TrimSpace(cmd)
			if svcName == "" || cmd == "" {
				continue
			}
			out = append(out, Declared{
				Name:   svcName,
				Cmd:    cmd,
				Source: name,
			})
		}
		return out
	}
	return nil
}

// ComposeHazard describes a static runtime hazard in a project's Docker Compose
// file that makes naive `docker compose up` collide across worktrees or with
// already-running containers.
type ComposeHazard struct {
	Kind    string `json:"kind"`
	Service string `json:"service,omitempty"`
	Source  string `json:"source,omitempty"`
	Detail  string `json:"detail"`
}

// InspectComposeHazards inspects the repository's compose file (read-only) for
// structural collision hazards such as hardcoded `container_name` or fixed host
// ports inside a linked Git worktree.
func InspectComposeHazards(root string) []ComposeHazard {
	source, data, ok := readComposeFile(root)
	if !ok {
		return nil
	}
	var file struct {
		Services map[string]struct {
			ContainerName string      `yaml:"container_name"`
			Ports         []yaml.Node `yaml:"ports"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil
	}
	_, worktree, _ := Find(root)
	linkedWorktree := strings.TrimSpace(worktree) != ""

	names := make([]string, 0, len(file.Services))
	for name := range file.Services {
		names = append(names, name)
	}
	sort.Strings(names)

	var out []ComposeHazard
	for _, name := range names {
		svc := file.Services[name]
		if cname := strings.TrimSpace(svc.ContainerName); cname != "" {
			out = append(out, ComposeHazard{
				Kind:    "hardcoded_container_name",
				Service: name,
				Source:  source,
				Detail:  fmt.Sprintf("%s sets container_name: %q; running a second checkout or different compose project will collide unless isolated with a separate compose file/override", name, cname),
			})
		}
		if linkedWorktree {
			for _, entry := range svc.Ports {
				if port := hostPort(entry); port > 0 {
					out = append(out, ComposeHazard{
						Kind:    "linked_worktree_fixed_port",
						Service: name,
						Source:  source,
						Detail:  fmt.Sprintf("%s publishes fixed host port %d in linked worktree %q; override ports or isolate the compose project before starting alongside the primary checkout", name, port, worktree),
					})
					break
				}
			}
		}
	}
	return out
}

// nodeScripts is the preference order for package.json scripts: the one a
// developer starts the project with.
var nodeScripts = [...]string{"dev", "start"}

// detectNodeScript reads the dev script from package.json, run through the
// package manager the committed lockfile names.
func detectNodeScript(root string) (Declared, bool) {
	data, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		return Declared{}, false
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return Declared{}, false
	}
	for _, name := range nodeScripts {
		if strings.TrimSpace(pkg.Scripts[name]) == "" {
			continue
		}
		return Declared{
			Name:   name,
			Cmd:    packageManager(root) + " run " + name,
			Source: "package.json (scripts." + name + ")",
		}, true
	}
	return Declared{}, false
}

// packageManagers is the lockfile each package manager commits, in the order
// they are checked.
var packageManagers = []struct{ lockfile, command string }{
	{"pnpm-lock.yaml", "pnpm"},
	{"yarn.lock", "yarn"},
	{"bun.lockb", "bun"},
	{"bun.lock", "bun"},
}

// packageManager is the one this project's lockfile commits it to.
func packageManager(root string) string {
	for _, manager := range packageManagers {
		if _, err := os.Stat(filepath.Join(root, manager.lockfile)); err == nil {
			return manager.command
		}
	}
	return "npm"
}

// composeFiles are the names Docker Compose looks for, in its own order.
var composeFiles = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

var composePreferredDirs = map[string]bool{
	"docker":      true,
	"deploy":      true,
	"deployments": true,
	"compose":     true,
	"infra":       true,
	"ops":         true,
	"dev":         true,
	"local":       true,
}

var composeSkipDirs = map[string]bool{
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	"target":       true,
	"__pycache__":  true,
	"venv":         true,
	"testdata":     true,
	"fixtures":     true,
	"examples":     true,
	"docs":         true,
	"doc":          true,
	"test":         true,
	"tests":        true,
	"e2e":          true,
}

// ComposePortSpec is one published host port declared in a project's Compose file.
type ComposePortSpec struct {
	Service string
	Port    int
	Source  string
}

// ComposePublishedPorts returns every distinct (service, hostPort) mapping
// declared in the repository's Compose file, in deterministic order.
func ComposePublishedPorts(root string) []ComposePortSpec {
	source, data, ok := readComposeFile(root)
	if !ok {
		return nil
	}
	var file struct {
		Services map[string]struct {
			Ports []yaml.Node `yaml:"ports"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil
	}
	names := make([]string, 0, len(file.Services))
	for name := range file.Services {
		names = append(names, name)
	}
	sort.Strings(names)

	var out []ComposePortSpec
	for _, name := range names {
		seen := map[int]struct{}{}
		for _, entry := range file.Services[name].Ports {
			port := hostPort(entry)
			if port <= 0 {
				continue
			}
			if _, dup := seen[port]; dup {
				continue
			}
			seen[port] = struct{}{}
			out = append(out, ComposePortSpec{Service: name, Port: port, Source: source})
		}
	}
	return out
}

// detectCompose reads a compose file's services: one entry each, with the port
// it publishes. Services come back in name order — a YAML mapping has none of
// its own.
func detectCompose(root string) []Declared {
	source, data, ok := readComposeFile(root)
	if !ok {
		return nil
	}
	var file struct {
		Services map[string]struct {
			Ports []yaml.Node `yaml:"ports"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil
	}
	names := make([]string, 0, len(file.Services))
	for name := range file.Services {
		names = append(names, name)
	}
	sort.Strings(names)

	cmdPrefix := "docker compose up "
	if strings.Contains(source, "/") {
		cmdPrefix = "docker compose -f " + source + " up "
	}
	out := make([]Declared, 0, len(names))
	for _, name := range names {
		d := Declared{Name: name, Cmd: cmdPrefix + name, Source: source}
		for _, entry := range file.Services[name].Ports {
			if port := hostPort(entry); port > 0 {
				d.Port = port
				break
			}
		}
		out = append(out, d)
	}
	return out
}

// HasComposeFile reports whether root contains a standard Docker Compose file
// at the root or inside a shallow deployment subdirectory.
func HasComposeFile(root string) bool {
	_, _, ok := readComposeFile(root)
	return ok
}

// FindComposeFile returns the slash-separated relative path of the project's
// primary Compose file (root or shallow nested deployment directory), or ""
// when none exists.
func FindComposeFile(root string) string {
	rel, _, ok := readComposeFile(root)
	if !ok {
		return ""
	}
	return rel
}

// readComposeFile locates the project's primary compose file (preferring root
// files in Docker Compose's own order, then shallow nested deployment files up
// to depth 3) and returns its slash-separated relative path and bytes.
func readComposeFile(root string) (string, []byte, bool) {
	for _, name := range composeFiles {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err == nil {
			return name, data, true
		}
	}
	type candidate struct {
		rel       string
		data      []byte
		preferred bool
		depth     int
		nameRank  int
	}
	nameRank := make(map[string]int, len(composeFiles))
	for i, name := range composeFiles {
		nameRank[name] = i
	}
	const maxDepth = 3
	var found []candidate
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path == root {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil
		}
		slash := filepath.ToSlash(rel)
		parts := strings.Split(slash, "/")
		if d.IsDir() {
			base := strings.ToLower(d.Name())
			if strings.HasPrefix(base, ".") || composeSkipDirs[base] || len(parts) > maxDepth {
				return filepath.SkipDir
			}
			return nil
		}
		rank, ok := nameRank[d.Name()]
		if !ok || len(parts) < 2 || len(parts) > maxDepth+1 {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil || !composeFileHasServices(data) {
			return nil
		}
		found = append(found, candidate{
			rel:       slash,
			data:      data,
			preferred: composePreferredDirs[strings.ToLower(parts[0])],
			depth:     len(parts) - 1,
			nameRank:  rank,
		})
		return nil
	})
	if len(found) == 0 {
		return "", nil, false
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].preferred != found[j].preferred {
			return found[i].preferred
		}
		if found[i].depth != found[j].depth {
			return found[i].depth < found[j].depth
		}
		if found[i].nameRank != found[j].nameRank {
			return found[i].nameRank < found[j].nameRank
		}
		return found[i].rel < found[j].rel
	})
	return found[0].rel, found[0].data, true
}

func composeFileHasServices(data []byte) bool {
	var file struct {
		Services map[string]yaml.Node `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return false
	}
	return len(file.Services) > 0
}

// hostPort reads the host side of one compose port entry, in either of the
// forms compose accepts: a string mapping, or the long syntax's `published`.
func hostPort(entry yaml.Node) int {
	switch entry.Kind {
	case yaml.ScalarNode:
		return hostPortOf(entry.Value)
	case yaml.MappingNode:
		if published := mappingValue(&entry, "published"); published != nil {
			return firstPort(published.Value)
		}
	}
	return 0
}

// hostPortOf reads "8080:80" and "127.0.0.1:8080:80" as 8080. A bare "80"
// publishes nothing fixed — compose picks the host port — so it is no port at
// all as far as a service declaration goes.
//
// A `${VAR:-8000}` is read as its default, after the substitution below. That
// matters more than it looks: without it the colon inside `${…}` was read as
// the mapping's separator, so every compose file that spells its ports that way
// — the common way to make them configurable — reported **no port at all**.
func hostPortOf(spec string) int {
	parts := strings.Split(expandComposeDefaults(strings.Trim(spec, `"'`)), ":")
	if len(parts) < 2 {
		return 0
	}
	return firstPort(parts[len(parts)-2])
}

// composeVar matches one `${VAR}`, `${VAR:-default}` or `${VAR-default}`.
var composeVar = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-?([^}]*))?\}`)

// expandComposeDefaults replaces every `${…}` with what the file itself states
// about it: its default, or nothing when it states none.
//
// Compose resolves these from the shell and the project's `.env` at `up` time.
// This reads a declaration, where neither is at hand, so the default is the only
// honest answer — and it is the one the file was written to fall back on.
func expandComposeDefaults(spec string) string {
	if !strings.Contains(spec, "${") {
		return spec
	}
	return composeVar.ReplaceAllStringFunc(spec, func(match string) string {
		return composeVar.FindStringSubmatch(match)[3]
	})
}

// firstPort reads a port, taking the first of a range and ignoring a protocol
// suffix: "3000-3005" and "3000/tcp" are both 3000.
func firstPort(spec string) int {
	spec = strings.Trim(strings.TrimSpace(spec), `"'`)
	if cut := strings.IndexAny(spec, "-/"); cut >= 0 {
		spec = spec[:cut]
	}
	port, err := strconv.Atoi(spec)
	if err != nil || port < 1 || port > 65535 {
		return 0
	}
	return port
}
