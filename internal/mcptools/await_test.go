package mcptools

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

// TestAwaitJobAfterShutdownStarted pins the two boundaries of awaitJob's
// shutdown branch with the signal already closed when the call arrives: a status
// read failure stays a tool error rather than turning into a still-running
// result, and a job that is already terminal returns its outcome and is marked
// collected rather than getting the shutdown note.
func TestAwaitJobAfterShutdownStarted(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T) (*manager.Manager, string)
		check func(t *testing.T, mgr *manager.Manager, jobID string, res *mcp.CallToolResult, err error)
	}{
		{
			name: "unknown job reports the read failure",
			setup: func(t *testing.T) (*manager.Manager, string) {
				t.Helper()
				return testManager(t), "no-such-job"
			},
			check: func(t *testing.T, _ *manager.Manager, _ string, res *mcp.CallToolResult, err error) {
				t.Helper()
				if err == nil && !res.IsError {
					t.Fatalf("want a tool error, got %+v", res.StructuredContent)
				}
				if msg := callToolErrorText(err, res); !strings.Contains(msg, "status read failed") {
					t.Fatalf("error %q, want it to name the status read failure", msg)
				}
			},
		},
		{
			name: "terminal job wins over shutdown",
			setup: func(t *testing.T) (*manager.Manager, string) {
				t.Helper()
				return stageTerminalJob(t)
			},
			check: func(t *testing.T, mgr *manager.Manager, jobID string, res *mcp.CallToolResult, err error) {
				t.Helper()
				if err != nil || res.IsError {
					t.Fatalf("agy_wait: err=%v res=%+v", err, res)
				}
				sc := structMap(t, res.StructuredContent)
				if sc["state"] != manager.StateDone || sc["result"] != "RESULT" {
					t.Fatalf("state %v result %v, want done RESULT", sc["state"], sc["result"])
				}
				if note, ok := sc["note"]; ok {
					t.Fatalf("terminal result carries note %q, want none", note)
				}
				if !mgr.Collected(jobID) {
					t.Fatal("terminal outcome returned but the job was not marked collected")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr, jobID := tc.setup(t)
			stopped := make(chan struct{})
			close(stopped)
			cs := connectServer(t, NewServer(mgr, stopped), nil)
			res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      toolAgyWait,
				Arguments: map[string]any{"job_id": jobID, "wait": "5s"},
			})
			tc.check(t, mgr, jobID, res, err)
		})
	}
}
