package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestEncodeJSONIsCompactWhenNotATerminal(t *testing.T) {
	var buf bytes.Buffer
	if err := encodeJSON(&buf, map[string]any{"a": 1, "b": []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	text := strings.TrimSpace(buf.String())
	if strings.Contains(text, "\n") {
		t.Fatalf("piped JSON was indented: %q", text)
	}
	if !json.Valid([]byte(text)) {
		t.Fatalf("invalid JSON: %q", text)
	}
}
