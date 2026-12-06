package mcp

import "encoding/json"

// MCP protocol versions this server speaks.
const (
	ProtocolVersionLatest = "2025-06-18"
)

// SupportedProtocolVersions is negotiated newest-first against the client.
var SupportedProtocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// JSON-RPC 2.0 standard error codes.
const (
	ErrParse      = -32700
	ErrInvalid    = -32600
	ErrNotFound   = -32601
	ErrParams     = -32602
	ErrInternal   = -32603
	ErrNotInit    = -32002
)

// Message is one JSON-RPC 2.0 frame (request, response, or notification).
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}

// JSONRPCError is the wire error object.
type JSONRPCError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

// InitializeParams is the client hello.
type InitializeParams struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ClientCapabilities `json:"capabilities"`
	ClientInfo      Implementation     `json:"clientInfo"`
}

// ClientCapabilities declares optional client features.
type ClientCapabilities struct {
	Roots *struct {
		ListChanged bool `json:"listChanged,omitempty"`
	} `json:"roots,omitempty"`
}

// ServerCapabilities is what this server offers.
type ServerCapabilities struct {
	Tools     *ToolsCapability     `json:"tools,omitempty"`
	Resources *ResourcesCapability `json:"resources,omitempty"`
	Logging   *struct{}            `json:"logging,omitempty"`
}

type ToolsCapability struct {
	ListChanged bool `json:"listChanged"`
}

type ResourcesCapability struct {
	Subscribe   bool `json:"subscribe"`
	ListChanged bool `json:"listChanged"`
}

// Implementation names a party in the handshake.
type Implementation struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// InitializeResult completes the handshake.
type InitializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ServerCapabilities `json:"capabilities"`
	ServerInfo      Implementation     `json:"serverInfo"`
	Instructions    string             `json:"instructions,omitempty"`
}

// Tool is one MCP tool definition.
type Tool struct {
	Name          string          `json:"name"`
	Description   string          `json:"description"`
	InputSchema   json.RawMessage `json:"inputSchema"`
	OutputSchema  json.RawMessage `json:"outputSchema,omitempty"`
	Annotations   ToolAnnotations `json:"annotations"`
}

// ToolAnnotations uses pointers so explicit false always serializes.
type ToolAnnotations struct {
	Title            string `json:"title,omitempty"`
	ReadOnlyHint     *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint  *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint   *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint    *bool  `json:"openWorldHint,omitempty"`
}

// CallToolParams names a tool invocation.
type CallToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Meta      *CallToolMeta   `json:"_meta,omitempty"`
}

// CallToolMeta carries client-controlled tokens.
type CallToolMeta struct {
	ProgressToken any `json:"progressToken,omitempty"`
}

// CallToolResult is a tool response.
type CallToolResult struct {
	Content            []ContentBlock `json:"content"`
	StructuredContent  any            `json:"structuredContent,omitempty"`
	IsError            bool           `json:"isError,omitempty"`
}

// ContentBlock is one piece of tool output.
type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// Resource is a static resource entry.
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// ResourceTemplate describes parameterized resources.
type ResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// ReadResourceParams selects a resource URI.
type ReadResourceParams struct {
	URI string `json:"uri"`
}

// ReadResourceResult returns resource bodies.
type ReadResourceResult struct {
	Contents []ResourceContent `json:"contents"`
}

// ResourceContent is one resource body.
type ResourceContent struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
}

// Root is one client-declared project root.
type Root struct {
	URI  string `json:"uri"`
	Name string `json:"name,omitempty"`
}

// ListRootsResult is the client roots answer.
type ListRootsResult struct {
	Roots []Root `json:"roots"`
}

// ProgressParams is a progress notification.
type ProgressParams struct {
	ProgressToken any     `json:"progressToken"`
	Progress      float64 `json:"progress"`
	Total         float64 `json:"total,omitempty"`
	Message       string  `json:"message,omitempty"`
}

// CancelledParams cancels an in-flight request.
type CancelledParams struct {
	RequestID json.RawMessage `json:"requestId"`
	Reason    string          `json:"reason,omitempty"`
}

// ResourceUpdatedParams names a changed resource.
type ResourceUpdatedParams struct {
	URI string `json:"uri"`
}

// LoggingMessageParams is a log notification.
type LoggingMessageParams struct {
	Level   string `json:"level"`
	Logger  string `json:"logger,omitempty"`
	Data    any    `json:"data"`
}

// ListToolsResult is tools/list output.
type ListToolsResult struct {
	Tools []Tool `json:"tools"`
}

func boolHint(v bool) *bool { return &v }