// Command gen-schema writes the checked-in Option-Berth v5 JSON Schemas to disk:
// protocol.schema.json (Berth Kernel HTTP/SSE + BerthState/Receipt models),
// manifest.schema.json (optional oberth.yaml/berth.yaml schema), and
// mcp.schema.json (3-primitive MCP contract: berth_sense, berth_apply, berth_verify).
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/invopop/jsonschema"
	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/kernel"
	"github.com/sheathedsharp/option-berth/engine/internal/mcp"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

type protocolEnvelope struct {
	BerthState    berth.BerthState     `json:"berth_state"`
	SenseAll      berth.SenseAllResult `json:"sense_all"`
	ActionReceipt berth.ActionReceipt  `json:"action_receipt"`
	VerifyReceipt berth.VerifyReceipt  `json:"verify_receipt"`
	KernelHealth  kernel.HealthStatus  `json:"kernel_health"`
	KernelEvent   kernel.Event         `json:"kernel_event"`
	Port          state.Port           `json:"port"`
	Group         state.Group          `json:"group"`
}

func marshalProtocolSchema() []byte {
	r := &jsonschema.Reflector{DoNotReference: false}
	sc := r.Reflect(&protocolEnvelope{})
	sc.ID = "https://github.com/sheathedsharp/option-berth/engine/docs/schema/protocol.schema.json"
	raw, err := json.Marshal(sc)
	if err != nil {
		panic(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		panic(err)
	}
	doc["protocol_version"] = kernel.ProtocolVersion
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func main() {
	out := flag.String("o", filepath.Join("docs", "schema", "protocol.schema.json"),
		"path of the protocol schema file to write")
	manifestOut := flag.String("manifest-o", "",
		"path of the manifest schema file to write (default: manifest.schema.json next to -o)")
	mcpOut := flag.String("mcp-o", "",
		"path of the MCP schema file to write (default: mcp.schema.json next to -o)")
	flag.Parse()

	manifest := *manifestOut
	if manifest == "" {
		manifest = filepath.Join(filepath.Dir(*out), "manifest.schema.json")
	}
	mcpSchema := *mcpOut
	if mcpSchema == "" {
		mcpSchema = filepath.Join(filepath.Dir(*out), "mcp.schema.json")
	}
	if err := run(*out, marshalProtocolSchema()); err != nil {
		fmt.Fprintln(os.Stderr, "gen-schema:", err)
		os.Exit(1)
	}
	if err := run(manifest, groups.MarshalManifestSchema()); err != nil {
		fmt.Fprintln(os.Stderr, "gen-schema:", err)
		os.Exit(1)
	}
	if err := run(mcpSchema, mcp.MarshalToolSchema()); err != nil {
		fmt.Fprintln(os.Stderr, "gen-schema:", err)
		os.Exit(1)
	}
}

func run(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
