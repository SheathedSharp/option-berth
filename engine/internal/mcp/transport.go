package mcp

import (
	"encoding/json"
	"io"
	"sync"
)

// jsonlWriter serializes one compact JSON object per line to the MCP stream.
type jsonlWriter struct {
	mu  sync.Mutex
	enc *json.Encoder
}

func newJSONLWriter(w io.Writer) *jsonlWriter {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return &jsonlWriter{enc: enc}
}

func (jw *jsonlWriter) write(v any) error {
	jw.mu.Lock()
	defer jw.mu.Unlock()
	return jw.enc.Encode(v)
}

func compactMarshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

func compactString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"error":"marshal"}`
	}
	return string(b)
}
