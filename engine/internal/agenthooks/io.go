package agenthooks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func stripUTF8BOM(s string) string {
	return strings.TrimPrefix(s, "\uFEFF")
}

func readFileString(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func writeAtomically(path string, content []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create dirs: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".oberth-hook-*")
	if err != nil {
		return fmt.Errorf("temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err = tmp.Write(content); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err = tmp.Chmod(perm); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err = tmp.Close(); err != nil {
		cleanup()
		return err
	}
	return os.Rename(tmpName, path)
}

func readJSONObject(path string) (map[string]any, bool, error) {
	var raw string
	existed := false
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
		existed = true
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, true, fmt.Errorf("read %s: %w", path, err)
		}
		raw = string(b)
	} else if !os.IsNotExist(err) {
		return nil, false, err
	}
	trimmed := strings.TrimSpace(stripUTF8BOM(raw))
	if trimmed == "" {
		return map[string]any{}, existed, nil
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(trimmed), &root); err != nil {
		return nil, existed, fmt.Errorf("invalid JSON at %s: %w", path, err)
	}
	if root == nil {
		root = map[string]any{}
	}
	return root, existed, nil
}

func writeJSONObject(path string, root map[string]any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(root); err != nil {
		return err
	}
	return writeAtomically(path, buf.Bytes(), 0o644)
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}