package cmd

import (
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/agenthooks"
	"github.com/sheathedsharp/option-berth/engine/internal/attn"
	attnengine "github.com/sheathedsharp/option-berth/engine/internal/attn/engine"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/paths"
)

func notesObservedForRoot(root string) bool {
	store := attnengine.NoteStore{Home: paths.Dir()}
	doc, err := store.Load(root)
	return err == nil && strings.TrimSpace(doc.WorldRevision) != ""
}

// recordWorktreeFocus merges touched service names into the worktree's note
// document. It is best effort: a hook or MCP call never fails because the
// focus could not be recorded.
func recordWorktreeFocus(root string, services []string) {
	if strings.TrimSpace(root) == "" || len(services) == 0 {
		return
	}
	_ = attnengine.NoteStore{Home: paths.Dir()}.RecordFocus(root, services, time.Now())
}

// markWorktreeNotesDelivered persists MCP piggybacked alert delivery cursors
// under the same per-worktree lock hooks use, so hooks and MCP never repeat an
// already-delivered finding. Best effort: never fails a tool call.
func markWorktreeNotesDelivered(root string, marks []attn.DeliveredNoteMark) {
	if strings.TrimSpace(root) == "" || len(marks) == 0 {
		return
	}
	_ = attnengine.NoteStore{Home: paths.Dir()}.MarkNotesDelivered(root, marks, time.Now())
}

func touchedFocusServices(root string, ev agenthooks.NormalizedEvent) []string {
	if isReadOnlyFocusTool(ev.ToolName) {
		return nil
	}
	cfg := manifestConfig(root)
	if cfg == nil {
		return nil
	}
	cleanRoot := filepath.Clean(root)
	type match struct {
		name   string
		prefix string
	}
	var matches []match
	// A root-cwd service owns no directory prefix of its own: adding the
	// worktree root would make every such service tie on every file in the
	// checkout and poison focus. Root-cwd services match only through their
	// declared sources and prepare inputs; a resolved path that lands on the
	// worktree root (for example `../` from a subdirectory service) is skipped
	// for the same reason.
	addPrefix := func(name, path string) {
		path = filepath.Clean(path)
		if path == cleanRoot {
			return
		}
		matches = append(matches, match{name: name, prefix: path})
	}
	for _, svc := range cfg.Services {
		name := strings.TrimSpace(svc.Name)
		if name == "" {
			continue
		}
		cwd := strings.TrimSpace(svc.Cwd)
		if cwd == "" {
			cwd = "."
		}
		base := filepath.Clean(filepath.Join(cleanRoot, cwd))
		if base != cleanRoot {
			addPrefix(name, base)
		}
		declared := append(append([]string(nil), svc.Sources...), svc.PrepareInputs...)
		for _, rel := range declared {
			rel = strings.TrimSpace(rel)
			if rel == "" {
				continue
			}
			if !filepath.IsAbs(rel) {
				rel = filepath.Join(base, rel)
			}
			addPrefix(name, rel)
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return len(matches[i].prefix) > len(matches[j].prefix)
	})

	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, fp := range ev.FilePaths {
		abs := fp
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(cleanRoot, fp)
		}
		abs = filepath.Clean(abs)
		if abs != cleanRoot && !strings.HasPrefix(abs, cleanRoot+string(filepath.Separator)) {
			continue
		}
		// Add every service tied at the longest matching directory prefix so
		// sibling services sharing a directory or shared/ source both focus,
		// while a root `cwd: .` service does not swallow subdirectory edits.
		bestLen := -1
		for _, m := range matches {
			if abs != m.prefix && !strings.HasPrefix(abs, m.prefix+string(filepath.Separator)) {
				continue
			}
			if bestLen < 0 {
				bestLen = len(m.prefix)
			}
			if len(m.prefix) < bestLen {
				break
			}
			add(m.name)
		}
	}
	if len(out) > 0 {
		return out
	}
	if strings.TrimSpace(ev.Command) == "" {
		return nil
	}
	var activeSegments []string
	for _, seg := range splitShellSegments(ev.Command) {
		if segmentSignalsFocus(seg) {
			activeSegments = append(activeSegments, seg)
		}
	}
	if len(activeSegments) == 0 {
		return nil
	}
	for _, seg := range activeSegments {
		for _, svc := range cfg.Services {
			name := strings.TrimSpace(svc.Name)
			if name != "" && tokenInCommand(seg, name) {
				add(name)
			}
			cwd := strings.TrimSpace(svc.Cwd)
			if cwd != "" && cwd != "." && tokenInCommand(seg, filepath.ToSlash(filepath.Clean(cwd))) {
				add(name)
			}
		}
	}
	return out
}

// isReadOnlyFocusTool returns true for tools that only browse or search files.
// Reading files during orientation must not churn worktree focus or trigger
// repeated triage calls across unrelated services.
func isReadOnlyFocusTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "read", "read_file", "view_file", "view_file_outline", "view_code_item",
		"grep", "grep_search", "glob", "find_by_name", "list_dir", "ls",
		"search_web", "web_search", "web_fetch", "fetch_page_content",
		"todoread", "todowrite", "tasklist", "taskget":
		return true
	default:
		return false
	}
}

func splitShellSegments(command string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	escaped := false
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if quote == 0 && r == '\\' {
			escaped = true
			cur.WriteRune(r)
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			cur.WriteRune(r)
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
			cur.WriteRune(r)
		case ';', '\n', '|':
			flush()
			if r == '|' && i+1 < len(runes) && runes[i+1] == '|' {
				i++
			}
		case '&':
			if i+1 < len(runes) && runes[i+1] == '&' {
				flush()
				i++
			} else {
				cur.WriteRune(r)
			}
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}

func segmentSignalsFocus(segment string) bool {
	fields := strings.Fields(segment)
	// Skip leading env assignments (FOO=bar) and wrappers (`env`, `sudo`, `cd`).
	i := 0
	for i < len(fields) {
		f := fields[i]
		if strings.Contains(f, "=") && !strings.HasPrefix(f, "-") && !strings.HasPrefix(f, "/") {
			i++
			continue
		}
		if f == "env" || f == "command" || f == "time" {
			i++
			continue
		}
		break
	}
	if i >= len(fields) {
		return false
	}
	head := filepath.Base(strings.Trim(fields[i], `"'`))
	rest := fields[i+1:]

	// File redirection (`cat > file`, `echo ... >> file`) is a write, not a read.
	for _, tok := range rest {
		if tok == ">" || tok == ">>" || strings.HasPrefix(tok, ">") {
			if tok != ">/dev/null" && !strings.HasPrefix(tok, "2>") && !strings.HasPrefix(tok, "1>") {
				return true
			}
		}
	}

	switch head {
	case "oberth":
		if len(rest) == 0 {
			return false
		}
		switch rest[0] {
		case "up", "restart", "logs", "start":
			return true
		case "status":
			for _, arg := range rest[1:] {
				if arg == "--only" || strings.HasPrefix(arg, "--only=") {
					return true
				}
			}
			return false
		default:
			return false
		}
	case "cat", "head", "tail", "less", "more", "ls", "ll", "dir", "find", "fd",
		"grep", "egrep", "fgrep", "rg", "ag", "awk", "cut", "sort", "uniq", "wc",
		"tr", "stat", "file", "readlink", "realpath", "dirname", "basename",
		"pwd", "which", "whereis", "type", "id", "whoami", "uname", "date",
		"ps", "pgrep", "ss", "netstat", "lsof", "curl", "wget", "dig", "nc",
		"echo", "printf", "true", "false", "test", "[", "cd", "sleep", "for", "done", "do":
		return false
	case "sed":
		for _, arg := range rest {
			if arg == "-i" || strings.HasPrefix(arg, "-i") {
				return true
			}
		}
		return false
	case "git":
		if len(rest) == 0 {
			return false
		}
		sub := rest[0]
		if sub == "-C" && len(rest) >= 3 {
			sub = rest[2]
		}
		switch sub {
		case "status", "log", "show", "diff", "ls-files", "branch", "rev-parse", "blame", "grep", "tag", "worktree":
			return false
		default:
			return true
		}
	case "go":
		if len(rest) == 0 {
			return false
		}
		switch rest[0] {
		case "test", "build", "run", "generate", "vet":
			return true
		default:
			return false
		}
	case "python", "python3":
		// Inline inspection snippets or unittest runs: allow explicit test/build modules.
		for _, arg := range rest {
			if arg == "unittest" || arg == "pytest" || strings.HasSuffix(arg, ".py") {
				return true
			}
		}
		return false
	case "pytest", "npm", "pnpm", "yarn", "bun", "node", "cargo", "make", "mage", "mvn", "gradle", "tsc", "vite":
		return true
	default:
		// Unknown binaries or mutating tools (cp, mv, rm, tee, patch, etc.) default
		// to signalling focus only when they look like writes or service scripts.
		switch head {
		case "cp", "mv", "rm", "mkdir", "touch", "tee", "patch", "chmod":
			return true
		default:
			return false
		}
	}
}

func manifestConfig(root string) *groups.Config {
	for _, path := range groups.FilesIn(root) {
		cfg, err := groups.Load(path)
		if err == nil && cfg != nil {
			return cfg
		}
	}
	return nil
}

// tokenInCommand matches a declared service name or relative cwd path only at
// shell/path token boundaries (never as an arbitrary substring inside another
// identifier such as "api" inside "rapid").
func tokenInCommand(command, token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	for _, rawField := range strings.Fields(command) {
		for _, part := range splitShellPunctuation(rawField) {
			clean := strings.Trim(part, `"'`)
			clean = strings.TrimPrefix(filepath.ToSlash(clean), "./")
			if clean == "" {
				continue
			}
			if clean == token ||
				strings.HasPrefix(clean, token+"/") ||
				strings.HasSuffix(clean, "/"+token) ||
				strings.Contains(clean, "/"+token+"/") {
				return true
			}
		}
	}
	return false
}

func splitShellPunctuation(field string) []string {
	return strings.FieldsFunc(field, func(r rune) bool {
		switch r {
		case '=', ',', ';', '(', ')', '[', ']', '{', '}', '|', '&', '<', '>', '`':
			return true
		default:
			return false
		}
	})
}
