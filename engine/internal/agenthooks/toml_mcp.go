package agenthooks

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
)

var tomlTableHeader = regexp.MustCompile(`^\s*\[([^\]]+)\]\s*(?:#.*)?$`)

func parseTomlTableKey(line string) (string, bool) {
	m := tomlTableHeader.FindStringSubmatch(line)
	if m == nil {
		return "", false
	}
	return strings.TrimSpace(m[1]), true
}

func validateTomlDocument(raw string) error {
	trimmed := strings.TrimSpace(stripUTF8BOM(raw))
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	var section string
	keys := map[string]map[string]bool{}
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		if key, ok := parseTomlTableKey(line); ok {
			section = key
			if keys[section] == nil {
				keys[section] = map[string]bool{}
			}
			continue
		}
		eq := strings.Index(line, "=")
		if eq < 0 {
			return fmt.Errorf("line %d: expected key=value or table header", i+1)
		}
		k := strings.TrimSpace(line[:eq])
		if k == "" {
			return fmt.Errorf("line %d: empty key", i+1)
		}
		if section == "" {
			return fmt.Errorf("line %d: key outside of table", i+1)
		}
		if keys[section][k] {
			return fmt.Errorf("line %d: duplicate key %q in [%s]", i+1, k, section)
		}
		keys[section][k] = true
	}
	return nil
}

func sectionBounds(lines []string, tableKey string) (start, end int, found bool) {
	for i, line := range lines {
		key, ok := parseTomlTableKey(line)
		if ok && key == tableKey {
			start = i
			found = true
			for j := i + 1; j < len(lines); j++ {
				if _, ok := parseTomlTableKey(lines[j]); ok {
					return start, j, true
				}
			}
			return start, len(lines), true
		}
	}
	return 0, 0, false
}

func tomlEntryMatches(section []string, binary string, args []string) bool {
	var cmd string
	var argsSeen []string
	for _, line := range section {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		eq := strings.Index(line, "=")
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		switch key {
		case "command":
			cmd = unquoteTomlString(val)
		case "args":
			_ = json.Unmarshal([]byte(val), &argsSeen)
		}
	}
	if cmd != binary {
		return false
	}
	if len(argsSeen) != len(args) {
		return false
	}
	for i := range args {
		if argsSeen[i] != args[i] {
			return false
		}
	}
	return true
}

func unquoteTomlString(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var out string
		_ = json.Unmarshal([]byte(s), &out)
		return out
	}
	return s
}

func renderTomlMCPSection(binary string, args []string) string {
	argJSON, _ := json.Marshal(args)
	cmdJSON, _ := json.Marshal(binary)
	var b strings.Builder
	b.WriteString("[mcp_servers.option_berth]\n")
	b.WriteString("command = ")
	b.Write(cmdJSON)
	b.WriteString("\nargs = ")
	b.Write(argJSON)
	b.WriteByte('\n')
	return b.String()
}

func upsertTomlMCPServer(path string, binary string, args []string) (changed bool, err error) {
	raw := ""
	if b, err := os.ReadFile(path); err != nil && !os.IsNotExist(err) {
		return false, err
	} else if err == nil {
		raw = string(b)
	}
	trimmed := strings.TrimSpace(stripUTF8BOM(raw))
	if trimmed != "" {
		if err := validateTomlDocument(raw); err != nil {
			return false, fmt.Errorf("invalid TOML at %s: %w", path, err)
		}
	}
	table := "mcp_servers." + mcpTomlServerKey
	lines := strings.Split(raw, "\n")
	if raw != "" && !strings.HasSuffix(raw, "\n") {
		// keep non-trailing-newline files stable on rewrite
	} else if raw == "" {
		lines = []string{}
	}
	if start, end, ok := sectionBounds(lines, table); ok {
		section := lines[start:end]
		if tomlEntryMatches(section, binary, args) {
			return false, nil
		}
		newSection := strings.Split(strings.TrimSuffix(renderTomlMCPSection(binary, args), "\n"), "\n")
		out := append(append(lines[:start], newSection...), lines[end:]...)
		body := strings.Join(out, "\n")
		if body != "" {
			body += "\n"
		}
		return true, writeAtomically(path, []byte(body), 0o644)
	}
	appendBlock := renderTomlMCPSection(binary, args)
	var body strings.Builder
	if trimmed != "" {
		body.WriteString(strings.TrimRight(raw, "\n"))
		body.WriteString("\n\n")
	}
	body.WriteString(appendBlock)
	return true, writeAtomically(path, []byte(body.String()), 0o644)
}

func removeTomlMCPServer(path string) (changed bool, err error) {
	raw, err := readFileString(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if err := validateTomlDocument(raw); err != nil {
		return false, fmt.Errorf("invalid TOML at %s: %w", path, err)
	}
	table := "mcp_servers." + mcpTomlServerKey
	lines := strings.Split(raw, "\n")
	start, end, ok := sectionBounds(lines, table)
	if !ok {
		return false, nil
	}
	out := append(lines[:start], lines[end:]...)
	body := strings.Join(out, "\n")
	body = strings.TrimRight(body, "\n")
	if body != "" {
		body += "\n"
	}
	return true, writeAtomically(path, []byte(body), 0o644)
}

func tomlMCPConfigured(path string, binary string, args []string) bool {
	raw, err := readFileString(path)
	if err != nil {
		return false
	}
	if strings.TrimSpace(stripUTF8BOM(raw)) == "" {
		return false
	}
	if validateTomlDocument(raw) != nil {
		return false
	}
	table := "mcp_servers." + mcpTomlServerKey
	lines := strings.Split(raw, "\n")
	start, end, ok := sectionBounds(lines, table)
	if !ok {
		return false
	}
	return tomlEntryMatches(lines[start:end], binary, args)
}