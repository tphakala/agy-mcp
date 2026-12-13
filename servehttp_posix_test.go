//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"os"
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
// process before the drain ends. The go-sdk client's standalone event stream
// holds the 5s drain open, so without the second signal's default action the
// process exits on its own once the drain ends, and the exit status and drain
// log checks at the end fail.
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
	// was slow to start. The run is long enough that a slow runner cannot reach
	// the first SIGTERM after it ends (a finished job would answer done, not the
	// shutdown note); cleanup waits for it to end on its own.
	jobID := startRunningJobIn(t, stateDir, 12*time.Second, "conv-serve-stop-test", 30*time.Second)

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

	// The client's event stream holds the 5s drain, so the server must still be
	// running a moment after the stop began.
	time.Sleep(200 * time.Millisecond)
	select {
	case <-srv.exited:
		t.Fatalf("server exited before the second signal (%v); the client's event stream should hold the drain", srv.waitErr)
	default:
	}
	// Repeat the second signal until the process exits: main restores the
	// default handling from a goroutine, so a signal sent before that runs is
	// absorbed. Without the restore every signal is absorbed and the process
	// exits on its own once the drain ends, which the status check below fails.
	deadline := time.After(10 * time.Second)
signalLoop:
	for {
		if err := srv.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Fatalf("second SIGTERM: %v", err)
		}
		select {
		case <-srv.exited:
			break signalLoop
		case <-time.After(100 * time.Millisecond):
		case <-deadline:
			t.Fatal("server did not exit within 10s of the second SIGTERM")
		}
	}
	exitErr, ok := errors.AsType[*exec.ExitError](srv.waitErr)
	if !ok {
		t.Fatalf("exit %v, want killed by SIGTERM", srv.waitErr)
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Fatalf("exit %v, want killed by SIGTERM", srv.waitErr)
	}
	// A signal that lands after serve returned (its deferred stop also restores
	// the default handling) kills the process too, but only once the drain has
	// ended, and serveHTTP logs that end. The kill must come before it.
	if out := srv.stderr(t); strings.Contains(out, "drain window of") {
		t.Fatalf("server was killed only after the drain ended; stderr:\n%s", out)
	}
}
