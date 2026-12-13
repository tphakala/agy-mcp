package mcptools

import (
	"context"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// stageRunningJob writes a job with no exit code into a fresh state dir and
// returns a manager over it with the job's id. The job reads as running because
// its PID is the test process and SupervisorExe names the test binary: with no
// recorded start time, liveness checks the process name on Linux and the image
// name on Windows. darwin fails closed on a job without a start time, so the test
// is skipped there; the posix tests cover darwin with a real job. Never call
// agy_cancel on this job, which would signal the test process.
func stageRunningJob(t *testing.T) (mgr *manager.Manager, jobID string) {
	t.Helper()
	var boot string
	switch runtime.GOOS {
	case "linux":
		b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			t.Fatalf("read boot id: %v", err)
		}
		boot = strings.TrimSpace(string(b))
	case "windows":
		boot = "windows"
	default:
		t.Skipf("a staged job without a start time does not read as running on %s", runtime.GOOS)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stateDir := testutil.StateDir(t)
	jobID = "job-running-staged-1"
	if _, err := jobstore.New(stateDir).Create(jobstore.Meta{
		ID:        jobID,
		StartedAt: time.Now(),
		PID:       os.Getpid(),
		BootID:    boot,
		Args:      []string{"--output-format", "stream-json"},
	}); err != nil {
		t.Fatalf("create job: %v", err)
	}
	mgr = manager.New(config.Config{StateDir: stateDir, DefaultTimeout: time.Minute, MaxConcurrency: 4, SupervisorExe: exe})
	if st, err := mgr.Status(jobID); err != nil || st.State != manager.StateRunning {
		t.Fatalf("staged job reads as %q (err %v), want running", st.State, err)
	}
	return mgr, jobID
}

// TestServeSessionStopEndsBlockedWait pins the stdio stop (issue #267): when ctx
// is cancelled, an agy_wait blocked on a running job answers with the
// still-running shutdown result while the session is still open, the session
// then ends within its grace and returns nil, and the job is not marked
// collected. It runs on Windows, where no other test reaches awaitJob's shutdown
// branch with a running job (issue #268).
func TestServeSessionStopEndsBlockedWait(t *testing.T) {
	mgr, jobID := stageRunningJob(t)
	ct, st := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		served <- serveSession(ctx, mgr, st, stdioStopGrace)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(stdioStopGrace + 5*time.Second):
			t.Error("serveSession did not return after cancel")
		}
	})

	// Stop the server once the wait is known to be blocked: the first progress
	// notification is sent from inside the wait loop.
	var once sync.Once
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) {
			once.Do(cancel)
		},
	})
	cs, err := client.Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = cs.Close() }() // the server side is gone by then

	params := &mcp.CallToolParams{Name: toolAgyWait, Arguments: map[string]any{"job_id": jobID, "wait": "30s"}}
	params.SetProgressToken("tok-stop")
	callCtx, callCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer callCancel()
	// The result arriving at all shows the session was still open when it was
	// written: without the grace, go-sdk closes the session first and the call
	// fails. A check that the session is still running at this point would race
	// the grace on a slow runner, so there is none.
	res, err := cs.CallTool(callCtx, params)
	if err != nil || res.IsError {
		t.Fatalf("agy_wait: err=%v res=%+v", err, res)
	}
	sc := structMap(t, res.StructuredContent)
	note, _ := sc["note"].(string)
	if sc["state"] != manager.StateRunning || sc["job_id"] != jobID {
		t.Fatalf("state %v job_id %v, want running %s", sc["state"], sc["job_id"], jobID)
	}
	if !strings.Contains(note, "server shutting down") || !strings.Contains(note, "once the server is back") {
		t.Fatalf("note %q, want the shutdown note", note)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serveSession returned %v after a stop, want nil", err)
		}
	case <-time.After(stdioStopGrace + 5*time.Second):
		t.Fatal("serveSession did not return after the grace")
	}
	if mgr.Collected(jobID) {
		t.Fatal("a still-running job was marked collected")
	}
}
