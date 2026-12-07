package mcp

import "context"

// ListToolsForTest returns the tools/list payload for size gate tests.
func ListToolsForTest(readOnly bool) ListToolsResult {
	return listToolsResult(readOnly)
}

// InvokeTool runs one tools/call handler without stdio.
func (s *Server) InvokeTool(ctx context.Context, p CallToolParams) (CallToolResult, error) {
	return s.handleToolsCall(ctx, p)
}

// ReadResourceForTest reads a resource without stdio.
func ReadResourceForTest(s *Server, ctx context.Context, uri string) (ReadResourceResult, error) {
	return s.resources.handleRead(ctx, uri)
}

// SubscribeResourceForTest subscribes to resource updates.
func SubscribeResourceForTest(s *Server, ctx context.Context, uri string) error {
	return s.resources.subscribe(ctx, uri)
}

// UnsubscribeResourceForTest drops a subscription.
func UnsubscribeResourceForTest(s *Server, uri string) {
	s.resources.unsubscribe(uri)
}

// SetRootsForTest seeds cached MCP roots without stdio.
func (s *Server) SetRootsForTest(paths []string) {
	s.setRoots(paths)
}