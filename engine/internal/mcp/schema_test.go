package mcp_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
)

func TestCheckedInMCPSchemaMatchesGenerator(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	schemaPath := filepath.Join(filepath.Dir(file), "..", "..", "docs", "schema", "mcp.schema.json")
	onDisk, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read checked-in schema: %v", err)
	}
	generated := mcp.MarshalToolSchema()
	normalized := bytes.ReplaceAll(onDisk, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(normalized, generated) {
		t.Fatalf("mcp.schema.json differs from mcp.MarshalToolSchema(); run `cd engine && go run ./cmd/gen-schema`")
	}
	var doc struct {
		Tools []struct {
			Name        string `json:"name"`
			Annotations struct {
				ReadOnlyHint    *bool `json:"readOnlyHint"`
				DestructiveHint *bool `json:"destructiveHint"`
				IdempotentHint  *bool `json:"idempotentHint"`
				OpenWorldHint   *bool `json:"openWorldHint"`
			} `json:"annotations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(onDisk, &doc); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	wantNames := []string{"oberth_inspect", "oberth_logs", "oberth_up", "oberth_restart", "oberth_down"}
	if len(doc.Tools) != len(wantNames) {
		t.Fatalf("tools = %d, want %d", len(doc.Tools), len(wantNames))
	}
	for i, name := range wantNames {
		if doc.Tools[i].Name != name {
			t.Fatalf("tool[%d] name = %q, want %q", i, doc.Tools[i].Name, name)
		}
		ann := doc.Tools[i].Annotations
		for _, ptr := range []*bool{ann.ReadOnlyHint, ann.DestructiveHint, ann.IdempotentHint, ann.OpenWorldHint} {
			if ptr == nil {
				t.Fatalf("tool %q has a nil annotation pointer", name)
			}
		}
	}
}
