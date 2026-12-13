//go:build linux || darwin

package mcptools

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// TestHTTPShutdownEndsBlockedWait pins issue #255 end to end over the real HTTP
// stack: an agy_wait or agy_run_sync blocked when the server begins shutting
// down returns the still-running result and the shutdown note instead of
// blocking until the job ends, without collecting or cancelling it. The
// go-sdk client keeps its standalone event stream open, so serveHTTP also has
// to return nil when that stream holds the drain to its deadline.
func TestHTTPShutdownEndsBlockedWait(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{toolAgyWait, toolAgyRunSync} {
		t.Run(tool, func(t *testing.T) {
			t.Parallel()
			mgr, stateDir := newTestManager(t, testutil.FakeAgy{Stdout: "LATE OK", Exit: 0, Sleep: 6 * time.Second})
			// Kill every job group this test started, including the agy_run_sync
			// job whose id is only known from the response.
			t.Cleanup(func() {
				ids, _ := jobstore.New(stateDir).List()
				for _, id := range ids {
					killJobGroup(t, stateDir, id)
				}
			})
			addr, cancel, served := startServeHTTP(t, 3*time.Second, func(s <-chan struct{}) http.Handler {
				return HTTPHandler(mgr, "", s)
			})
			var once sync.Once
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, &mcp.ClientOptions{
				// Start the shutdown on the first progress notification, which the
				// wait sends on its first poll, so the call is known to be blocked.
				ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) {
					once.Do(cancel)
				},
			})
			cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: "http://" + addr}, nil)
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			defer func() { _ = cs.Close() }() // its DELETE fails once the server is gone

			params := &mcp.CallToolParams{Name: tool, Arguments: map[string]any{"prompt": "review", "wait": "60s"}}
			var startedID string
			if tool == toolAgyWait {
				res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: toolAgyRun, Arguments: map[string]any{"prompt": "review"}})
				if err != nil || res.IsError {
					t.Fatalf("agy_run: err=%v res=%+v", err, res)
				}
				startedID, _ = structMap(t, res.StructuredContent)["job_id"].(string)
				params.Arguments = map[string]any{"job_id": startedID, "wait": "60s"}
			}
			params.SetProgressToken("tok-shutdown")

			ctx, ccancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer ccancel()
			res, err := cs.CallTool(ctx, params)
			if err != nil || res.IsError {
				t.Fatalf("%s during shutdown: err=%v res=%+v", tool, err, res)
			}
			sc := structMap(t, res.StructuredContent)
			jobID, _ := sc["job_id"].(string)
			if jobID == "" || (startedID != "" && jobID != startedID) {
				t.Fatalf("job_id = %q, want the started job %q", jobID, startedID)
			}
			if sc["state"] != manager.StateRunning {
				t.Fatalf("state = %v, want running", sc["state"])
			}
			// Check the text the caller reads, not the constant against itself: the
			// note must say why the wait ended and not to wait on this server.
			if note, _ := sc["note"].(string); !strings.Contains(note, "server shutting down") || !strings.Contains(note, "once the server is back") {
				t.Fatalf("note = %q, want the shutdown note", note)
			}
			select {
			case err := <-served:
				if err != nil {
					t.Fatalf("serveHTTP = %v, want nil", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("serveHTTP did not return after shutdown")
			}
			if mgr.Collected(jobID) {
				t.Fatal("a still-running job was marked collected")
			}
			waitForDone(t, mgr, jobID, "LATE OK", 20*time.Second)
		})
	}
}
