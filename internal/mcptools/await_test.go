package mcptools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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

// TestAwaitJobCancelledCallLeavesJobUncollected pins issue #254: a call whose
// context is already cancelled when it reads a terminal job still returns the
// outcome, for a session that reads the response, but does not record the
// collected marker, since the response may never reach the client and the marker
// would suppress the completion wake that is then its only notice.
func TestAwaitJobCancelledCallLeavesJobUncollected(t *testing.T) {
	mgr, id := stageTerminalJob(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out, err := awaitJob(ctx, &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{}}, mgr, id, time.Now().Add(5*time.Second), nil)
	if err != nil {
		t.Fatalf("awaitJob: %v", err)
	}
	if out.State != manager.StateDone {
		t.Fatalf("state %q, want done", out.State)
	}
	if mgr.Collected(id) {
		t.Fatal("a cancelled call marked the job collected")
	}
}

// TestUntilShutdownWatcherExitsWithCall pins that the watcher goroutine
// untilShutdown starts ends with the call that cancels it, since agy_run,
// agy_wait and agy_run_sync each start one: synctest fails the test when a
// goroutine of the bubble is still blocked at its end. The open-shutdown row is
// the one that guards the exit on the call's own cancel; the nil row would stop
// testing anything if untilShutdown skipped the watcher for a nil channel. The
// closed row checks the cause awaitJob relies on to tell a stop from a client
// cancel.
func TestUntilShutdownWatcherExitsWithCall(t *testing.T) {
	cases := []struct {
		name      string
		open      bool // make a shutdown channel (inside the bubble)
		close     bool // close it before cancelling
		wantCause error
	}{
		{name: "nil shutdown", wantCause: context.Canceled},
		{name: "open shutdown", open: true, wantCause: context.Canceled},
		{name: "closed shutdown", open: true, close: true, wantCause: errServerShutdown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var shutdown chan struct{}
				if tc.open {
					shutdown = make(chan struct{})
				}
				// A parent the test never cancels: the bubble cancels t.Context() before
				// it checks for blocked goroutines, which would also release a watcher
				// that waits on the parent instead of on its own context.
				ctx, cancel := untilShutdown(context.WithoutCancel(t.Context()), shutdown)
				if tc.close {
					close(shutdown)
				} else {
					cancel(nil)
				}
				<-ctx.Done()
				if cause := context.Cause(ctx); !errors.Is(cause, tc.wantCause) {
					t.Fatalf("cause %v, want %v", cause, tc.wantCause)
				}
				cancel(nil)
			})
		})
	}
}
