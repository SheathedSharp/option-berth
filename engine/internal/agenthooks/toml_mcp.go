package agenthooks

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
)

var (
	tomlTableHeader      = regexp.MustCompile(`^\s*\[([^\[\]]+)\]\s*(?:#.*)?$`)
	tomlArrayTableHeader = regexp.MustCompile(`^\s*\[\[([^\[\]]+)\]\]\s*(?:#.*)?$`)
	codexMCPEnvVars      = []string{"BERTH_HOME", "BERTH_RUNTIME_SERVICE_SOCKET"}
)

func parseTomlTableKey(line string) (string, bool) {
	if m := tomlArrayTableHeader.FindStringSubmatch(line); m != nil {
		return "[[" + strings.TrimSpace(m[1]) + "]]", true
	}
	if m := tomlTableHeader.FindStringSubmatch(line); m != nil {
		return strings.TrimSpace(m[1]), true
	}
	return "", false
}

// validateTomlDocument checks basic structural TOML validity while supporting
// real Codex/Grok configs: top-level keys, comments, multi-line arrays,
// multi-line strings, inline tables, and [[array_of_tables]] headers.
func validateTomlDocument(raw string) error {
	clean := stripUTF8BOM(raw)
	if strings.TrimSpace(clean) == "" {
		return nil
	}
	lines := strings.Split(clean, "\n")
	section := ""
	tableSeq := 0
	keys := map[string]map[string]bool{
		"": {},
	}
	inMultiLineDelim := "" // `"""` or `'''`
	bracketDepth := 0
	braceDepth := 0

	for i, line := range lines {
		lineNo := i + 1
		if inMultiLineDelim != "" {
			if idx := strings.Index(line, inMultiLineDelim); idx >= 0 {
				rest := line[idx+3:]
				inMultiLineDelim = ""
				dBrack, dBrace, delim, err := scanTomlValueState(rest, lineNo)
				if err != nil {
					return err
				}
				bracketDepth += dBrack
				braceDepth += dBrace
				inMultiLineDelim = delim
			}
			continue
		}
		if bracketDepth > 0 || braceDepth > 0 {
			dBrack, dBrace, delim, err := scanTomlValueState(line, lineNo)
			if err != nil {
				return err
			}
			bracketDepth += dBrack
			braceDepth += dBrace
			inMultiLineDelim = delim
			if bracketDepth < 0 || braceDepth < 0 {
				return fmt.Errorf("line %d: unmatched closing bracket or brace", lineNo)
			}
			continue
		}

		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		if strings.HasPrefix(trim, "[") {
			key, ok := parseTomlTableKey(line)
			if !ok || strings.TrimSpace(strings.Trim(key, "[]")) == "" {
				return fmt.Errorf("line %d: malformed table header", lineNo)
			}
			if strings.HasPrefix(key, "[[") {
				tableSeq++
				section = fmt.Sprintf("%s#%d", key, tableSeq)
			} else {
				section = key
			}
			if keys[section] == nil {
				keys[section] = map[string]bool{}
			}
			continue
		}
		eq := indexUnquoted(line, '=')
		if eq < 0 {
			return fmt.Errorf("line %d: expected key = value or table header", lineNo)
		}
		k := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if k == "" {
			return fmt.Errorf("line %d: empty key", lineNo)
		}
		if val == "" {
			return fmt.Errorf("line %d: missing value for key %q", lineNo, k)
		}
		if keys[section][k] {
			return fmt.Errorf("line %d: duplicate key %q", lineNo, k)
		}
		keys[section][k] = true

		dBrack, dBrace, delim, err := scanTomlValueState(val, lineNo)
		if err != nil {
			return err
		}
		bracketDepth += dBrack
		braceDepth += dBrace
		inMultiLineDelim = delim
		if bracketDepth < 0 || braceDepth < 0 {
			return fmt.Errorf("line %d: unmatched closing bracket or brace", lineNo)
		}
	}
	if inMultiLineDelim != "" {
		return fmt.Errorf("unclosed multi-line string (%s)", inMultiLineDelim)
	}
	if bracketDepth != 0 {
		return fmt.Errorf("unclosed array bracket")
	}
	if braceDepth != 0 {
		return fmt.Errorf("unclosed inline table brace")
	}
	return nil
}

func indexUnquoted(s string, target byte) int {
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			if quote == '"' && c == '\\' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '#' {
			return -1
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == target {
			return i
		}
	}
	return -1
}

func scanTomlValueState(s string, lineNo int) (bracketDelta, braceDelta int, openMulti string, err error) {
	for i := 0; i < len(s); {
		c := s[i]
		if c == '#' {
			break
		}
		if strings.HasPrefix(s[i:], `"""`) {
			end := findClosingTripleQuote(s[i+3:], `"""`, true)
			if end < 0 {
				return bracketDelta, braceDelta, `"""`, nil
			}
			i += 3 + end + 3
			continue
		}
		if strings.HasPrefix(s[i:], `'''`) {
			end := findClosingTripleQuote(s[i+3:], `'''`, false)
			if end < 0 {
				return bracketDelta, braceDelta, `'''`, nil
			}
			i += 3 + end + 3
			continue
		}
		if c == '"' {
			end := findClosingQuote(s[i+1:], '"', true)
			if end < 0 {
				return 0, 0, "", fmt.Errorf("line %d: unclosed string", lineNo)
			}
			i += 1 + end + 1
			continue
		}
		if c == '\'' {
			end := findClosingQuote(s[i+1:], '\'', false)
			if end < 0 {
				return 0, 0, "", fmt.Errorf("line %d: unclosed literal string", lineNo)
			}
			i += 1 + end + 1
			continue
		}
		switch c {
		case '[':
			bracketDelta++
		case ']':
			bracketDelta--
		case '{':
			braceDelta++
		case '}':
			braceDelta--
		}
		i++
	}
	return bracketDelta, braceDelta, "", nil
}

func findClosingQuote(s string, q byte, allowEscape bool) int {
	escaped := false
	for i := 0; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if allowEscape && s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == q {
			return i
		}
	}
	return -1
}

func findClosingTripleQuote(s, delim string, allowEscape bool) int {
	escaped := false
	for i := 0; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if allowEscape && s[i] == '\\' {
			escaped = true
			continue
		}
		if strings.HasPrefix(s[i:], delim) {
			return i
		}
	}
	return -1
}

func stripInlineTomlComment(val string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(val); i++ {
		c := val[i]
		if escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			if quote == '"' && c == '\\' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' {
			return strings.TrimSpace(val[:i])
		}
	}
	return strings.TrimSpace(val)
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

func tomlEnvVarsMatch(seen []string) bool {
	if len(seen) != len(codexMCPEnvVars) {
		return false
	}
	for i := range codexMCPEnvVars {
		if seen[i] != codexMCPEnvVars[i] {
			return false
		}
	}
	return true
}

func tomlEntryMatches(section []string, binary string, args []string) bool {
	var cmd string
	var argsSeen []string
	var envSeen []string
	envParsed := false
	for _, line := range section {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		if _, isHeader := parseTomlTableKey(line); isHeader {
			continue
		}
		eq := indexUnquoted(line, '=')
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := stripInlineTomlComment(line[eq+1:])
		switch key {
		case "command":
			cmd = unquoteTomlString(val)
		case "args":
			_ = json.Unmarshal([]byte(val), &argsSeen)
		case "env_vars":
			_ = json.Unmarshal([]byte(val), &envSeen)
			envParsed = true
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
	if !envParsed || !tomlEnvVarsMatch(envSeen) {
		return false
	}
	return true
}

func unquoteTomlString(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var out string
		if json.Unmarshal([]byte(s), &out) == nil {
			return out
		}
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return s[1 : len(s)-1]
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
	b.WriteString("\nenv_vars = ")
	envJSON, _ := json.Marshal(codexMCPEnvVars)
	b.Write(envJSON)
	b.WriteByte('\n')
	return b.String()
}

func upsertTomlMCPServer(path string, binary string, args []string) (changed bool, err error) {
	raw := ""
	if b, err := os.ReadFile(path); err != nil && !os.IsNotExist(err) {
		return false, err
	} else if err == nil {
		raw = stripUTF8BOM(string(b))
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" {
		if err := validateTomlDocument(raw); err != nil {
			return false, fmt.Errorf("invalid TOML at %s: %w", path, err)
		}
	}
	table := "mcp_servers." + mcpTomlServerKey
	if trimmed == "" {
		return true, writeAtomically(path, []byte(renderTomlMCPSection(binary, args)), 0o644)
	}
	normalized := strings.TrimRight(raw, "\n")
	lines := strings.Split(normalized, "\n")
	if start, end, ok := sectionBounds(lines, table); ok {
		section := lines[start:end]
		if tomlEntryMatches(section, binary, args) {
			return false, nil
		}
		newSection := strings.Split(strings.TrimSuffix(renderTomlMCPSection(binary, args), "\n"), "\n")
		if end < len(lines) && strings.TrimSpace(lines[end]) != "" {
			newSection = append(newSection, "")
		}
		var out []string
		out = append(out, lines[:start]...)
		out = append(out, newSection...)
		out = append(out, lines[end:]...)
		body := strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n"
		return true, writeAtomically(path, []byte(body), 0o644)
	}
	var body strings.Builder
	body.WriteString(normalized)
	body.WriteString("\n\n")
	body.WriteString(renderTomlMCPSection(binary, args))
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
	clean := stripUTF8BOM(raw)
	if err := validateTomlDocument(clean); err != nil {
		return false, fmt.Errorf("invalid TOML at %s: %w", path, err)
	}
	table := "mcp_servers." + mcpTomlServerKey
	lines := strings.Split(strings.TrimRight(clean, "\n"), "\n")
	start, end, ok := sectionBounds(lines, table)
	if !ok {
		return false, nil
	}
	// Drop one preceding blank separator line if removing a trailing or middle section.
	if start > 0 && strings.TrimSpace(lines[start-1]) == "" {
		if end >= len(lines) || strings.TrimSpace(lines[end]) != "" {
			start--
		}
	}
	var out []string
	out = append(out, lines[:start]...)
	out = append(out, lines[end:]...)
	body := strings.TrimSpace(strings.Join(out, "\n"))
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
	clean := stripUTF8BOM(raw)
	if strings.TrimSpace(clean) == "" {
		return false
	}
	if validateTomlDocument(clean) != nil {
		return false
	}
	table := "mcp_servers." + mcpTomlServerKey
	lines := strings.Split(strings.TrimRight(clean, "\n"), "\n")
	start, end, ok := sectionBounds(lines, table)
	if !ok {
		return false
	}
	if binary == "" {
		return true
	}
	return tomlEntryMatches(lines[start:end], binary, args)
}
