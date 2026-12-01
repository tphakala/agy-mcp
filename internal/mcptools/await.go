package mcptools

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

// parseWait validates a caller-supplied inline wait, clamping it to the shared
// ceiling (maxSyncWait) and using that same ceiling as the default when the
// caller names none. agy_run_sync and agy_wait both call it, so the two cannot
// drift on either the default or the cap.
func parseWait(s string) (time.Duration, error) {
	if s == "" {
		return maxSyncWait(), nil
	}
	// parsePositiveDuration is the shared parse-and-positivity half; the wait's own
	// policy is to clamp a too-large value to the sync cap rather than reject it,
	// which is where it legitimately diverges from the timeout validator.
	d, err := parsePositiveDuration("wait", s, "90s")
	if err != nil {
		return 0, err
	}
	return min(d, maxSyncWait()), nil
}

// awaitJob blocks until the job is terminal or the deadline passes, emitting
// once-per-second MCP progress notifications when the client supplied a
// progress token. It is the wait phase shared by agy_run_sync and agy_wait,
// so their semantics cannot drift. On a wait-cap overrun the returned output
// carries the standard still-running note, which names agy_wait before
// agy_status. A terminal outcome is recorded as collected (see markCollected).
func awaitJob(ctx context.Context, req *mcp.CallToolRequest, mgr *manager.Manager, jobID string, deadline time.Time) (runSyncOutput, error) {
	token := req.Params.GetProgressToken()
	// Notify once per elapsed second, not per poll tick: the message has
	// whole-second granularity, so finer cadence is pure stream noise.
	lastNotified := time.Duration(-1)
	onTick := func(st manager.Status) {
		sec := st.Elapsed.Truncate(time.Second)
		if token == nil || sec == lastNotified {
			return
		}
		lastNotified = sec
		// Best effort: the result, not the notifications, is the contract. Bound
		// each send to one poll tick so a client that stopped draining the stream
		// cannot park the wait loop past its cap.
		nctx, ncancel := context.WithTimeout(ctx, manager.WaitPollInterval)
		// Name the step agy is on when the stream has reported one, so the message
		// says what the run is doing rather than only how long it has been at it.
		msg := fmt.Sprintf("job %s running (%s)", jobID, sec)
		if st.StepType != "" {
			msg += ": " + st.StepType
		}
		_ = req.Session.NotifyProgress(nctx, &mcp.ProgressNotificationParams{
			ProgressToken: token,
			Progress:      st.Elapsed.Seconds(),
			Message:       msg,
		})
		ncancel()
	}
	st, terminal, err := mgr.WaitTerminal(ctx, jobID, deadline, onTick)
	if err != nil {
		// Classify by error identity, not context state: ctx can already be
		// Done() in the same poll tick as an unrelated Status() read failure,
		// so checking ctx.Err() != nil alone would mislabel that failure as a
		// cancellation. Only report cancellation when WaitTerminal's error is
		// actually the context error.
		if cerr := ctx.Err(); cerr != nil && errors.Is(err, cerr) {
			// The client gave up on the call; the job stays alive under its
			// detached supervisor. Carry the job id in the error so a client
			// that still reads the response can find the job. Not every client
			// is sent one: a stdio session at protocol 2026-07-28 gets no
			// response to a call it cancelled, while one at 2025-11-25 does
			// (MEASURED against go-sdk 1.9.0).
			return runSyncOutput{}, fmt.Errorf("wait cancelled; job %s is still running, wait for it with agy_wait or check it with agy_status: %w", jobID, err)
		}
		return runSyncOutput{}, fmt.Errorf("job %s status read failed: %w", jobID, err)
	}
	out := runSyncOutput{JobID: jobID, statusOutput: toStatusOutput(st)}
	out.Quota = quotaFor(mgr)
	if terminal {
		markCollected(mgr, jobID)
	} else {
		// Name agy_wait first: one blocking call is cheaper than an agy_status poll
		// loop, and the note is the instruction a caller actually acts on at overrun
		// (the tool description is far away by then). Saying the job is still running
		// also has to be unambiguous, or a caller reads "not done" as "failed" and
		// re-sends the same prompt, paying for the work twice.
		out.Note = "wait cap reached; this is not a failure, the job is still running. " +
			"Call agy_wait with this job_id to block until it finishes, or agy_status to check it now. " +
			"Do not re-send the prompt."
	}
	return out, nil
}

// markCollected records that this tool is returning the job's terminal
// outcome, so hook-wait can skip a wake that would
// repeat it (issue #194). Every tool that returns a job's terminal outcome
// calls it after the outcome is in hand; a caller that saw only a running job
// must not, since the marker suppresses the wake that job still owes.
// The write is best effort: a failed write leaves the marker absent, which costs
// one redundant wake and never a lost one.
func markCollected(mgr *manager.Manager, jobID string) {
	_ = mgr.MarkCollected(jobID)
}
