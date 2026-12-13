package mcptools

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

// connect wires a NewServer(mgr, nil) to a fresh client over in-memory
// transports and returns the client session.
//
// This lives in an untagged file rather than beside the posix job-supervision
// tests that first used it: nothing in it is platform-specific, and the
// cross-platform tool tests (which must stay green on Windows) need it too.
func connect(t *testing.T, mgr *manager.Manager, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	return connectServer(t, NewServer(mgr, nil), opts)
}

// connectServer is connect for a server the test built itself, for tests that
// need a shutdown signal wired in.
func connectServer(t *testing.T, srv *mcp.Server, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(t.Context(), st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, opts)
	cs, err := client.Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() {
		if err := cs.Close(); err != nil {
			t.Errorf("close client session: %v", err)
		}
	})
	return cs
}

// callToolErrorText extracts the human-readable error message from a failed
// CallTool response, whichever of the two error surfaces the SDK used: a
// transport-level err (context or protocol failure), or a tool-level error
// result whose message lands in the first text content block.
func callToolErrorText(err error, res *mcp.CallToolResult) string {
	if err != nil {
		return err.Error()
	}
	if res != nil {
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				return tc.Text
			}
		}
	}
	return ""
}

// structMap returns a tool result's structured content as a map, failing the
// test (rather than panicking) when the payload is not the expected shape, so a
// response-shape regression reports cleanly instead of crashing the test.
func structMap(t *testing.T, sc any) map[string]any {
	t.Helper()
	m, ok := sc.(map[string]any)
	if !ok {
		t.Fatalf("structured content is %T, want map[string]any: %v", sc, sc)
	}
	return m
}
