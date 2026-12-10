package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// ProtocolVersion is the MCP protocol revision this server's contract documents.
const ProtocolVersion = ProtocolVersionLatest

const schemaID = "https://github.com/sheathedsharp/option-berth/engine/docs/schema/mcp.schema.json"

// SchemaDocument is the generated MCP tool and resource contract.
type SchemaDocument struct {
	Schema            string             `json:"$schema"`
	ID                string             `json:"$id"`
	ProtocolVersion   string             `json:"protocol_version"`
	Tools             []Tool             `json:"tools"`
	ReadOnlyTools     []string           `json:"read_only_tools"`
	Resources         []Resource         `json:"resources"`
	ResourceTemplates []ResourceTemplate `json:"resource_templates"`
}

// MarshalToolSchema returns the canonical bytes for docs/schema/mcp.schema.json.
func MarshalToolSchema() []byte {
	readOnly := make([]string, len(roTools()))
	for i, tool := range roTools() {
		readOnly[i] = tool.Name
	}
	doc := SchemaDocument{
		Schema:            "https://json-schema.org/draft/2020-12/schema",
		ID:                schemaID,
		ProtocolVersion:   ProtocolVersion,
		Tools:             allTools(),
		ReadOnlyTools:     readOnly,
		Resources:         mcpResources(),
		ResourceTemplates: mcpResourceTemplates(),
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(doc); err != nil {
		panic(fmt.Sprintf("mcp: marshalling the MCP schema: %v", err))
	}
	return buffer.Bytes()
}
