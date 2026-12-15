//go:build linux || darwin

package mcptools

import (
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

func TestAgyWaitReturnsResult(t *testing.T) {
	mgr, _ := newTestManager(t, testutil.FakeAgy{Stdout: "WAITED OK", Exit: 0, Sleep: 500 * time.Millisecond})
	cs := connect(t, mgr, nil)

	runRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "agy_run",
		Arguments: map[string]any{"prompt": "review"},
	})
	if err != nil || runRes.IsError {
		t.Fatalf("agy_run: err=%v res=%+v", err, runRes)
	}
	jobID, _ := structMap(t, runRes.StructuredContent)["job_id"].(string)
	if jobID == "" {
		t.Fatal("empty job id")
	}

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "agy_wait",
		Arguments: map[string]any{"job_id": jobID, "wait": "30s"},
	})
	if err != nil || res.IsError {
		t.Fatalf("agy_wait: err=%v res=%+v", err, res)
	}
	sc := structMap(t, res.StructuredContent)
	if sc["state"] != manager.StateDone {
		t.Fatalf("state = %v, want done", sc["state"])
	}
	if sc["result"] != "WAITED OK" {
		t.Fatalf("result = %v, want WAITED OK", sc["result"])
	}
	if sc["job_id"] != jobID {
		t.Fatalf("job_id = %v, want %q", sc["job_id"], jobID)
	}
}

func TestAgyWaitUnknownJob(t *testing.T) {
	mgr, _ := newTestManager(t, testutil.FakeAgy{Stdout: "x", Exit: 0})
	cs := connect(t, mgr, nil)

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "agy_wait",
		Arguments: map[string]any{"job_id": "no-such-job"},
	})
	if err == nil && !res.IsError {
		t.Fatalf("expected an error for an unknown job, got %+v", res)
	}
}

// TestAgyWaitInvalidWait proves the invalid-wait error comes from parseWait,
// not from an unknown job id. It targets a real, observably running job with
// each invalid wait: if the implementation looked the job up before
// validating wait, a real job id would let the call through, so this only
// passes when wait is rejected first.
func TestAgyWaitInvalidWait(t *testing.T) {
	mgr, stateDir := newTestManager(t, testutil.FakeAgy{Stdout: "OK", Exit: 0, Sleep: 2 * time.Second})
	cs := connect(t, mgr, nil)

	runRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "agy_run",
		Arguments: map[string]any{"prompt": "review"},
	})
	if err != nil || runRes.IsError {
		t.Fatalf("agy_run: err=%v res=%+v", err, runRes)
	}
	jobID, _ := structMap(t, runRes.StructuredContent)["job_id"].(string)
	if jobID == "" {
		t.Fatal("empty job id")
	}
	// Confirm the job is actually running before probing it, so a pass here
	// cannot be explained by the job not existing yet either.
	waitForRunningJob(t, mgr, stateDir, 5*time.Second)

	for _, wait := range []string{"nope", "-1s", "0"} {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "agy_wait",
			Arguments: map[string]any{"job_id": jobID, "wait": wait},
		})
		if err == nil && !res.IsError {
			t.Errorf("wait %q: expected an error, got %+v", wait, res.StructuredContent)
			continue
		}
		text := callToolErrorText(err, res)
		if !strings.Contains(text, "invalid wait") {
			t.Errorf("wait %q: error = %q, want it to contain %q", wait, text, "invalid wait")
		}
	}

	waitForDone(t, mgr, jobID, "OK", 15*time.Second)
}

func TestAgyWaitOverrunReturnsNote(t *testing.T) {
	// The sleep must comfortably outlast the 100ms wait cap even on a stalled
	// CI runner, or the job finishes before the cap and the running assertion
	// flakes.
	mgr, _ := newTestManager(t, testutil.FakeAgy{Stdout: "LATE OK", Exit: 0, Sleep: 2 * time.Second})
	cs := connect(t, mgr, nil)

	runRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "agy_run",
		Arguments: map[string]any{"prompt": "review"},
	})
	if err != nil || runRes.IsError {
		t.Fatalf("agy_run: err=%v res=%+v", err, runRes)
	}
	jobID, _ := structMap(t, runRes.StructuredContent)["job_id"].(string)
	if jobID == "" {
		t.Fatal("empty job id")
	}

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "agy_wait",
		Arguments: map[string]any{"job_id": jobID, "wait": "100ms"},
	})
	if err != nil || res.IsError {
		t.Fatalf("agy_wait: err=%v res=%+v", err, res)
	}
	sc := structMap(t, res.StructuredContent)
	if sc["state"] != manager.StateRunning {
		t.Fatalf("state = %v, want running", sc["state"])
	}
	if note, _ := sc["note"].(string); !strings.Contains(note, "wait cap reached") {
		t.Fatalf("note = %q, want the wait-cap note", note)
	}

	// The overrun must not have cancelled the job: it finishes on its own.
	waitForDone(t, mgr, jobID, "LATE OK", 15*time.Second)
}

// TestAgyWaitSendsProgress also pins the notification text awaitJob builds from
// the job's Status: it names the job and the step agy is on (the fake agy's
// progress file reports agent_response at index 0), so a stripped Status or an
// empty message turns it red. awaitJob is shared with agy_run_sync, which this
// test does not drive separately.
func TestAgyWaitSendsProgress(t *testing.T) {
	// The job outlives the two-second inline wait below, so the wait's poll ticks
	// (manager.WaitPollInterval) see it running however long the host takes to
	// reach agy_wait, and the first tick sends a notification; killJobGroup ends
	// the job when the test does.
	mgr, stateDir := newTestManager(t, testutil.FakeAgy{Stdout: "OK", Exit: 0, Sleep: 30 * time.Second})

	opts, tokens, messages := progressCollector()
	cs := connect(t, mgr, opts)

	runRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "agy_run",
		Arguments: map[string]any{"prompt": "review"},
	})
	if err != nil || runRes.IsError {
		t.Fatalf("agy_run: err=%v res=%+v", err, runRes)
	}
	jobID, _ := structMap(t, runRes.StructuredContent)["job_id"].(string)
	if jobID == "" {
		t.Fatal("empty job id")
	}
	killJobGroup(t, stateDir, jobID)

	// The fake supervisor stages the step before agy runs, but the supervisor is
	// a separate process. Wait until a status read reports it, so the first tick
	// of agy_wait already carries the step and every notification can be held
	// to it.
	testutil.WaitFor(t, 5*time.Second, func() bool {
		st, err := mgr.Status(jobID)
		return err == nil && st.StepType != "" && st.StepIndex != nil
	}, "job never reported a step")

	params := &mcp.CallToolParams{
		Name:      "agy_wait",
		Arguments: map[string]any{"job_id": jobID, "wait": "2s"},
	}
	params.SetProgressToken("tok-9")
	res, err := cs.CallTool(t.Context(), params)
	if err != nil || res.IsError {
		t.Fatalf("agy_wait: err=%v res=%+v", err, res)
	}
	if sc := structMap(t, res.StructuredContent); sc["state"] != manager.StateRunning {
		t.Fatalf("state = %v, want running", sc["state"])
	}

	assertProgressToken(t, tokens, "tok-9")
	// The age is a wall-clock value, so only its shape is pinned.
	for _, msg := range messages() {
		if !strings.HasPrefix(msg, "job "+jobID+" running (") ||
			!strings.Contains(msg, "): agent_response, step 0, progress updated ") ||
			!strings.HasSuffix(msg, " ago") {
			t.Errorf("progress message = %q, want it to name job %s, step agent_response, step 0 and the progress age", msg, jobID)
		}
	}
}

// TestAgyWaitAfterShutdownReturnsRunning pins the case where shutdown has
// already begun when agy_wait arrives on a job that is still running: the call
// returns at once with the still-running result and the shutdown note instead
// of blocking for its wait, and the job is neither collected nor cancelled.
func TestAgyWaitAfterShutdownReturnsRunning(t *testing.T) {
	// The job must still be running when agy_wait reads it, after connect and
	// agy_run, even on a loaded runner; a broken shutdown watcher then shows up as
	// a terminal result instead of the shutdown note.
	mgr, stateDir := newTestManager(t, testutil.FakeAgy{Stdout: "LATE OK", Exit: 0, Sleep: 5 * time.Second})
	stopped := make(chan struct{})
	close(stopped)
	cs := connectServer(t, NewServer(mgr, stopped), nil)

	run, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "agy_run", Arguments: map[string]any{"prompt": "review"}})
	if err != nil || run.IsError {
		t.Fatalf("agy_run: err=%v res=%+v", err, run)
	}
	jobID, _ := structMap(t, run.StructuredContent)["job_id"].(string)
	killJobGroup(t, stateDir, jobID)

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "agy_wait",
		Arguments: map[string]any{"job_id": jobID, "wait": "30s"},
	})
	if err != nil || res.IsError {
		t.Fatalf("agy_wait: err=%v res=%+v", err, res)
	}
	sc := structMap(t, res.StructuredContent)
	note, _ := sc["note"].(string)
	if sc["state"] != manager.StateRunning || !strings.Contains(note, "server shutting down") {
		t.Fatalf("state %v note %q, want running with the shutdown note", sc["state"], note)
	}
	if mgr.Collected(jobID) {
		t.Fatal("a still-running job was marked collected")
	}
	waitForDone(t, mgr, jobID, "LATE OK", 15*time.Second)
}
