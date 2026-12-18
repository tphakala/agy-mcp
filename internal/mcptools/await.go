package mcptools

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

// errServerShutdown is the cause untilShutdown cancels with when the server
// begins shutting down, so that awaitJob can tell that cancellation apart from
// the client's and answer with the still-running result instead of an error
// (issue #255).
var errServerShutdown = errors.New("server shutting down")

// untilShutdown returns a copy of ctx that is also cancelled, with cause
// errServerShutdown, when shutdown closes. A closed shutdown fires at once, so a
// call that arrives after the stop began is ended too; a nil shutdown never
// fires, so the watcher then exits with the call. The caller must call cancel.
func untilShutdown(ctx context.Context, shutdown <-chan struct{}) (context.Context, context.CancelCauseFunc) {
	waitCtx, cancel := context.WithCancelCause(ctx)
	go func() {
		select {
		case <-shutdown:
			cancel(errServerShutdown)
		case <-waitCtx.Done():
		}
	}()
	return waitCtx, cancel
}

// The notes on a still-running result. Both name agy_wait before agy_status:
// one blocking call is cheaper than an agy_status poll loop, and the note is the
// instruction a caller actually acts on (the tool description is far away by
// then). Saying the job is still running also has to be unambiguous, or a caller
// reads "not done" as "failed" and re-sends the same prompt, paying for the work
// twice. The shutdown note does not say to wait now, since the server is going
// away.
const (
	noteWaitCap = "wait cap reached; this is not a failure, the job is still running. " +
		"Call agy_wait with this job_id to block until it finishes, or agy_status to check it now. " +
		"Do not re-send the prompt."
	noteShutdown = "server shutting down; this is not a failure, the job is still running. " +
		"Call agy_wait with this job_id once the server is back to block until it finishes, or agy_status to check it. " +
		"Do not re-send the prompt."
)

// awaitJob blocks until the job is terminal or the deadline passes, emitting
// once-per-second MCP progress notifications when the client supplied a
// progress token. It is the wait phase shared by agy_run_sync and agy_wait,
// so their semantics cannot drift. On a wait-cap overrun the returned output
// carries the still-running note noteWaitCap. When shutdown closes, the wait
// ends early with the same still-running result carrying noteShutdown (issue
// #255); a nil shutdown never closes. A terminal outcome is recorded as
// collected unless the call was already cancelled (see markCollected), and wins
// over a shutdown that has already begun: the job's status is read before the
// shutdown is observed.
func awaitJob(ctx context.Context, req *mcp.CallToolRequest, mgr *manager.Manager, jobID string, deadline time.Time, shutdown <-chan struct{}) (runSyncOutput, error) {
	waitCtx, cancelWait := untilShutdown(ctx, shutdown)
	defer cancelWait(nil)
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
		// The message names the last step agy reported, its index and the age of the
		// last progress change once the stream has reported them, so it says how far the
		// run got and whether it is moving rather than only how long it has run.
		_ = req.Session.NotifyProgress(nctx, &mcp.ProgressNotificationParams{
			ProgressToken: token,
			Progress:      st.Elapsed.Seconds(),
			Message:       progressMessage(jobID, st, time.Now()),
		})
		ncancel()
	}
	st, terminal, err := mgr.WaitTerminal(waitCtx, jobID, deadline, onTick)
	var shuttingDown bool
	if err != nil {
		// Classify by error identity, not context state: a context can already be
		// Done() in the same poll tick as an unrelated Status() read failure, so
		// checking ctx.Err() != nil alone would mislabel that failure as a
		// cancellation or a shutdown. Only report either when WaitTerminal's error
		// is actually the context error. The client's cancellation is checked
		// first, since it also cancels waitCtx.
		if cerr := ctx.Err(); cerr != nil && errors.Is(err, cerr) {
			// The client gave up on the call; the job stays alive under its
			// detached supervisor. Carry the job id in the error so a client
			// that still reads the response can find the job. Not every client
			// is sent one: a stdio session at protocol 2026-07-28 gets no
			// response to a call it cancelled, while one at 2025-11-25 does
			// (MEASURED against go-sdk 1.9.0).
			return runSyncOutput{}, fmt.Errorf("wait cancelled; job %s is still running, wait for it with agy_wait or check it with agy_status: %w", jobID, err)
		}
		shuttingDown = errors.Is(err, waitCtx.Err()) && errors.Is(context.Cause(waitCtx), errServerShutdown)
		if !shuttingDown {
			return runSyncOutput{}, fmt.Errorf("job %s status read failed: %w", jobID, err)
		}
	}
	out := runSyncOutput{JobID: jobID, statusOutput: toStatusOutput(st)}
	out.Quota = quotaFor(mgr)
	switch {
	case terminal:
		markCollected(ctx, mgr, jobID)
	case shuttingDown:
		out.Note = noteShutdown
	default:
		out.Note = noteWaitCap
	}
	return out, nil
}

// progressMessage is the text of one progress notification: the job, how long it
// has run, and, once the stream has reported a step, its type, its index and how
// long ago progress last changed (see manager.Status.ProgressUpdatedAt), and what agy
// reported since that it is waiting for (see manager.Status.ReportedWait).
func progressMessage(jobID string, st manager.Status, now time.Time) string {
	msg := fmt.Sprintf("job %s running (%s)", jobID, st.Elapsed.Truncate(time.Second))
	var parts []string
	if st.StepType != "" {
		parts = append(parts, st.StepType)
	}
	if st.StepIndex != nil {
		parts = append(parts, fmt.Sprintf("step %d", *st.StepIndex))
	}
	// The age joins only a step part: the start stamp alone would just repeat the
	// elapsed time.
	if len(parts) > 0 && !st.ProgressUpdatedAt.IsZero() {
		// Clamp: the stamp is wall clock read back from JSON, so a clock step
		// backwards could make the age negative.
		age := max(now.Sub(st.ProgressUpdatedAt), 0).Truncate(time.Second)
		parts = append(parts, fmt.Sprintf("progress updated %s ago", age))
	}
	if st.ReportedWait != "" {
		parts = append(parts, "agy reported waiting for "+strings.ReplaceAll(st.ReportedWait, "_", " "))
	}
	if len(parts) == 0 {
		return msg
	}
	return msg + ": " + strings.Join(parts, ", ")
}

// markCollected records that this tool is returning the job's terminal
// outcome, so hook-wait can skip a wake that would
// repeat it (issue #194). Every tool that returns a job's terminal outcome
// calls it after the outcome is in hand; a caller that saw only a running job
// must not, since the marker suppresses the wake that job still owes.
// The write is best effort: a failed write leaves the marker absent, which costs
// one redundant wake and never a lost one.
//
// A call whose context is already done skips the marker, because its response
// may never be written (a stdio session at protocol 2026-07-28 gets no response
// to a call it cancelled, MEASURED against go-sdk 1.9.0) and the marker would
// suppress the wake that is then the caller's only notice; skipping costs at
// most one redundant wake (issue #254). A cancel that lands after the marker is
// written, before the response is, still loses the wake: go-sdk offers no hook
// between the two.
func markCollected(ctx context.Context, mgr *manager.Manager, jobID string) {
	if ctx.Err() != nil {
		return
	}
	_ = mgr.MarkCollected(jobID)
}
