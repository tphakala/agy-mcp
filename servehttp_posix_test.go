//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// TestServeHTTPSignalEndsWaitThenSecondSignalExits pins the real binary's stop
// wiring in HTTP mode (issues #267, #268): a SIGTERM reaches ServeHTTP through
// main's signal context, ends an agy_wait blocked on a running job with the
// still-running shutdown result, and a second SIGTERM during the drain kills the
// process at once. The go-sdk client's standalone event stream holds the 5s
// drain open, so without the second signal's default action the process would
// keep running well past the bound below.
func TestServeHTTPSignalEndsWaitThenSecondSignalExits(t *testing.T) {
	stateDir := testutil.StateDir(t)
	srv := startHTTPServer(t, nil, config.EnvStateDir+"="+stateDir)
	progressed := make(chan struct{})
	var once sync.Once
	cs := connectHTTP(t, srv.url, "", &mcp.ClientOptions{
		ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) {
			once.Do(func() { close(progressed) })
		},
	})
	// Start the job only now, so its run outlasts the call even when the server
	// was slow to start.
	jobID := startRunningJobIn(t, stateDir, 4*time.Second, "conv-serve-stop-test", 10*time.Second)

	type callResult struct {
		res *mcp.CallToolResult
		err error
	}
	results := make(chan callResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		params := &mcp.CallToolParams{Name: "agy_wait", Arguments: map[string]any{"job_id": jobID, "wait": "60s"}}
		params.SetProgressToken("tok-http-stop")
		res, err := cs.CallTool(ctx, params)
		results <- callResult{res, err}
	}()
	select {
	case <-progressed:
	case <-time.After(10 * time.Second):
		t.Fatal("no progress notification: the wait never started blocking")
	}
	if err := srv.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("first SIGTERM: %v", err)
	}
	var got callResult
	select {
	case got = <-results:
	case <-time.After(10 * time.Second):
		t.Fatal("agy_wait did not return after SIGTERM")
	}
	if got.err != nil || got.res.IsError {
		t.Fatalf("agy_wait: err=%v res=%+v", got.err, got.res)
	}
	sc, ok := got.res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("structured content is %T, want map[string]any", got.res.StructuredContent)
	}
	note, _ := sc["note"].(string)
	if sc["state"] != manager.StateRunning || sc["job_id"] != jobID || !strings.Contains(note, "server shutting down") {
		t.Fatalf("state %v job_id %v note %q, want running %s with the shutdown note", sc["state"], sc["job_id"], note, jobID)
	}

	// Leave main's AfterFunc time to restore the default signal handling; the
	// drain still has most of its 5s left.
	time.Sleep(200 * time.Millisecond)
	select {
	case <-srv.exited:
		t.Fatalf("server exited before the second signal (%v); the client's event stream should hold the drain", srv.waitErr)
	default:
	}
	if err := srv.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("second SIGTERM: %v", err)
	}
	select {
	case <-srv.exited:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not exit within 2s of the second SIGTERM")
	}
	exitErr, ok := errors.AsType[*exec.ExitError](srv.waitErr)
	if !ok {
		t.Fatalf("exit %v, want killed by SIGTERM", srv.waitErr)
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Fatalf("exit %v, want killed by SIGTERM", srv.waitErr)
	}
}
