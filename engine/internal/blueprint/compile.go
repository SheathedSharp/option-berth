package blueprint

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"gopkg.in/yaml.v3"
)

// Candidate holds portable bytes and their local projection. Only Declaration
// may be published. Parsing never expands environment values or allocates ports.
type Candidate struct {
	Declaration string
	Config      *groups.Config
}

const MaxBytes = 512 << 10

// Compile accepts the native service subset of a manifest. Diagnostics name
// the field, never a parser error that may echo a command or environment value.
func Compile(root string, data []byte) (Candidate, error) {
	if len(data) > MaxBytes {
		return Candidate{}, errors.New("blueprint exceeds 512 KiB")
	}
	var input struct {
		Name     string                 `yaml:"name"`
		Services []map[string]yaml.Node `yaml:"services"`
	}
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if decoder.Decode(&input) != nil || len(input.Services) == 0 {
		return Candidate{}, errors.New("expected a blueprint with services and an optional name; external resources are unsupported")
	}
	for i, svc := range input.Services {
		for key := range svc {
			switch key {
			case "name", "cmd", "cwd", "prepare", "prepare_inputs", "sources", "env", "port", "depends_on", "health", "optional", "ready_timeout":
			default:
				return Candidate{}, fmt.Errorf("services[%d]: unsupported field; use native services and secret references instead of env_file", i)
			}
		}
	}
	cfg, err := groups.ParseBlueprint(root, data)
	if err != nil || len(cfg.Services) != len(input.Services) {
		return Candidate{}, errors.New("invalid blueprint: check service fields, port declarations and dependencies")
	}
	cfg.Name = filepath.Base(cfg.Dir)
	ports := map[string]bool{}
	for _, s := range cfg.Services {
		ports[s.Name] = s.HasPort()
	}
	for i, s := range cfg.Services {
		if field := invalidField(s, ports); field != "" {
			return Candidate{}, fmt.Errorf("services[%d].%s: use checkout-relative paths, ./scripts with runtime references, and whole-value environment references", i, field)
		}
	}
	// Use the manifest codec for port:auto, structured health and sources:[].
	// JSON sorts object keys. Service order can affect startup and is retained.
	var node yaml.Node
	var document map[string]any
	if node.Encode(map[string]any{"services": cfg.Services}) != nil || node.Decode(&document) != nil {
		return Candidate{}, errors.New("cannot encode blueprint services")
	}
	encoded, err := json.Marshal(document)
	if err != nil || len(encoded) > MaxBytes {
		return Candidate{}, errors.New("cannot encode blueprint within 512 KiB")
	}
	return Candidate{Declaration: string(encoded), Config: cfg}, nil
}

var (
	namePattern    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	pathPattern    = regexp.MustCompile(`^[a-zA-Z0-9_./-]+$`)
	optionPattern  = regexp.MustCompile(`^--[a-z][a-z0-9-]*$`)
	secretPattern  = regexp.MustCompile(`^\$\{secret:([A-Za-z_][A-Za-z0-9_]*)\}$`)
	runtimePattern = regexp.MustCompile(`^\$\{(?:[A-Za-z0-9_.-]+\.)?(?:port|url)\}$`)
)

func relative(path string) bool {
	if !pathPattern.MatchString(path) || !filepath.IsLocal(path) {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == ".." {
			return false
		}
	}
	return true
}

func invalidField(s groups.Service, ports map[string]bool) string {
	if !namePattern.MatchString(s.Name) {
		return "name"
	}
	if s.Cwd != "" && !relative(s.Cwd) {
		return "cwd"
	}
	for _, path := range s.PrepareInputs {
		if !relative(path) {
			return "prepare_inputs"
		}
	}
	for _, path := range s.Sources {
		if !relative(path) {
			return "sources"
		}
	}
	runtimeRef := func(v string) bool {
		if v == "${worktree}" {
			return true
		}
		if !runtimePattern.MatchString(v) {
			return false
		}
		refs := groups.Refs(v, s.Name)
		return len(refs) == 1 && ports[refs[0]]
	}
	if !script(s.Cmd, runtimeRef) {
		return "cmd"
	}
	if s.Prepare != "" && !script(s.Prepare, runtimeRef) {
		return "prepare"
	}
	h := groups.ParseHealth(s.Health)
	if h.Kind == groups.HealthCommand && !script(h.Command, runtimeRef) {
		return "health.command"
	}
	if h.Path != "" && (!pathPattern.MatchString(h.Path) || strings.HasPrefix(h.Path, "//")) {
		return "health"
	}
	for _, v := range s.Env {
		if !runtimeRef(v) && !secretPattern.MatchString(v) {
			return "env"
		}
	}
	return ""
}

// Arguments are references, optionally preceded by a long option. Shell
// syntax, positional literals and secret references never reach argv.
func script(cmd string, ref func(string) bool) bool {
	args := strings.Split(cmd, " ")
	if !strings.HasPrefix(args[0], "./") || !relative(args[0]) || filepath.Clean(args[0]) == "." {
		return false
	}
	for i := 1; i < len(args); i++ {
		if optionPattern.MatchString(args[i]) {
			i++
		}
		if i >= len(args) || !ref(args[i]) {
			return false
		}
	}
	return true
}
