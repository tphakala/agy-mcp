package manager

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
)

// maxReadBytes caps how much of a job's out/err file is read into memory, so a
// runaway agy emitting huge output cannot OOM the server. Reviews are text and
// far smaller than this; anything larger is truncated.
const maxReadBytes = 32 << 20 // 32 MiB

// errTailBytes is how much of the trailing stderr a failed job reports. The tail
// (not the head) is what matters: the final lines carry the actual error.
const errTailBytes = 2000

// backgroundMarkerScanBytes is how much of the trailing stderr readStderrNotices
// scans for the two background-abort markers, which are matched in a wider window
// than the errTailBytes the other notices use. On agy 1.5.3 the markers are the
// first stderr lines and the lines after them grow with each terminated task
// (MEASURED: 921 bytes in all for one task and 1305 for two), so a 2000-byte tail
// can lose them. The bound keeps the read of a polled done job
// small.
const backgroundMarkerScanBytes = 64 << 10

// agyErrorLookback is how many bytes before the errTailBytes window readStderrCopy
// reads, to find where the window's first line (and its preceding line) starts.
// When that line is cut by the window and begins with the AGY_ERROR prefix, or
// is a sign-in OAuth URL line after agy's sign-in URL prompt, its remainder is
// dropped instead of copied (issues #205, #228).
const agyErrorLookback = 64 << 10

// agyErrorWithheld stands in for a stderr tail that held text but reduced to
// nothing once its AGY_ERROR lines were redacted, so Error never claims "no
// stderr output" for a stderr that had content.
const agyErrorWithheld = "<AGY_ERROR line withheld>"

// signInURLWithheld stands in for a stderr tail that held text but reduced to
// nothing once a sign-in OAuth URL line was omitted (issue #228), so Error
// never claims "no stderr output" or renders a dangling prefix for stderr that
// had content.
const signInURLWithheld = "<sign-in URL withheld>"

// copyHead describes whether the first line of a copyWindow slice needs special
// handling because the errTailBytes cut landed inside or immediately after a
// line that must not be copied or classified whole; see copyWindow.
type copyHead uint8

const (
	copyHeadNone copyHead = iota
	copyHeadAgyError
	copyHeadSignInPrompt
	copyHeadSignInURL
	copyHeadUnknownName
)

// Job states reported by Status. These are shared with StartJob and the gate
// watchdog so the producer and consumer of a job's state cannot drift apart.
const (
	StateRunning   = "running"
	StateDone      = "done"
	StateFailed    = "failed"
	StateCancelled = "cancelled"
)

// Failure reasons reported in Status.FailureReason. They classify a StateFailed
// job so a caller can branch on the cause without scraping the free-text Error:
// above all, tell a transient wall it can wait out (ReasonQuotaExhausted) from a
// hard error. The set is small and closed, and grows only by a deliberate,
// backward-compatible addition; an outcome that merely fits none of the existing
// reasons collapses to ReasonUnknown rather than minting a value, and a caller
// that treats an unrecognized reason as unknown (as the wire contract instructs)
// stays correct across such additions.
//
// A reason is set only alongside StateFailed. A cancelled job needs none (its
// state already is the reason), and a running or done job has no failure to
// name.
const (
	ReasonQuotaExhausted = "quota_exhausted" // agy hit a provider quota, rate-limit or AI credits wall; transient unless Status.Retryable is false
	ReasonTimeout        = "timeout"         // the run outlived its timeout: agy-mcp killed it, or agy's own --print-timeout cut the turn short
	ReasonSpawnFailed    = "spawn_failed"    // the agy binary could not be started, or agy itself exited 127 (one exit sentinel covers both)
	ReasonAgyError       = "agy_error"       // agy itself reported an error, exited non-zero, refused tool actions under its permission policy, or returned an indeterminate result
	ReasonInterrupted    = "interrupted"     // the job process vanished without writing a result
	// ReasonBackgroundAborted: agy ended the run itself (a clean exit, with a
	// SUCCESS payload in the run MEASURED against agy 1.2.7, issue #173; a clean
	// exit with no terminal payload and a job recovered from its payload also
	// qualify; so does, from agy 1.5.0, an ERROR payload at exit 3 whose
	// finished_reason says its own --print-timeout cut its wait on the tasks
	// short, MEASURED against agy 1.5.3), but its output shows it went idle with
	// outstanding background shell tasks and killed them at exit, so the "answer"
	// is only progress narration, not usable work. Actionable: re-run and keep
	// verification in the foreground.
	ReasonBackgroundAborted = "background_aborted"
	ReasonUnknown           = "unknown" // a failure that fits none of the above (e.g. the output could not be read)
)

// Status is the observable state of a job.
type Status struct {
	State   string // running | done | failed | cancelled
	Elapsed time.Duration
	// Result is the assistant's response. Every TERMINAL state whose text can be
	// RECOVERED carries one, not done alone: a cancelled, timed-out or crashed
	// run carries whatever it managed to say, so that work is offered back rather
	// than discarded. Recoverable is the operative word, since text can exist on
	// disk and still not be readable: that leaves this empty, reported as an Error
	// where the read was the only possible source of an answer
	// (cleanExitWithoutPayload, recoverInterrupted) and passed over silently where
	// the state was already decided without it (carryText). Consult Partial before
	// treating it as final.
	//
	// A running job deliberately reports none, even once it has streamed text.
	// Status returns above without reading the out file while the job is live,
	// which is what makes polling one cheap (the agy_status tool description
	// promises exactly that); reading per tick would re-read a growing file, and
	// mid-stream text is not an answer. Collect a result once the state is
	// terminal.
	Result string
	Error  string // present when failed: agy's own message, or the exit code and a stderr tail whose AGY_ERROR lines are reduced to their canonical status and whose sign-in OAuth URL lines are omitted (issues #205, #228)
	// FailureReason classifies a StateFailed job into one of the stable Reason
	// constants, so a caller can branch on the cause (most usefully, tell a
	// transient ReasonQuotaExhausted wall from a hard error) without scraping
	// Error. It is set only when State is StateFailed; a cancelled, running or
	// done job leaves it empty. Error still carries the human-readable detail,
	// including a quota wall's reset time when agy's message gives one, which this
	// field deliberately does not parse out.
	FailureReason string
	// Retryable is agy's own verdict on whether the failure is worth retrying,
	// read from the structured AGY_ERROR line on its stderr (issue #183). Nil when
	// no usable line was parsed, which means "no verdict", not "permanent". Set
	// only alongside StateFailed.
	Retryable *bool
	// ErrorID is agy's identifier for the failure from the same line; empty when
	// absent or not a plain id.
	ErrorID string
	// SignInRequired reports that agy's own output shows it is not signed in, or
	// that its sign-in expired (issues #214, #228). It never changes State,
	// FailureReason or Error; the tool layer turns it into recovery advice. Set
	// only alongside StateFailed and ReasonAgyError.
	SignInRequired bool
	// UnknownConversation reports that agy's error payload says it has no
	// conversation with the id the run asked to continue (issue #285). It is a
	// fact about the payload, so a cancel or timeout that lands just after agy
	// wrote it keeps the flag. It never changes State, FailureReason or Error; the
	// tool layer turns it into recovery advice.
	UnknownConversation bool
	// ActionDenied reports that agy's clean-exit (or recovered) result payload
	// carried non-empty denied_actions (issue #244). Set only alongside
	// StateFailed and ReasonAgyError by markDeniedActions; it never changes the
	// MCP wire schema directly. toStatusOutput uses it to withhold the generic
	// "continue this conversation_id" recovery hint because Error already explains
	// why the run stopped.
	ActionDenied   bool
	ConversationID string
	// Model is the model id agy-mcp resolved for this run and persisted to meta:
	// the request's model, or AGY_MCP_DEFAULT_MODEL when none was given, reduced to
	// the id column (see modelID). Empty when neither was set, meaning the server
	// pinned no model and agy ran on its own default (which this build cannot name).
	Model string
	// AgyVersion is the agy version persisted to meta when the job started (see
	// jobstore.Meta.AgyVersion). It is set at construction like Model, so it rides
	// every state; empty for a job started before agy-mcp recorded it.
	AgyVersion string
	// Partial marks a Result this build cannot vouch for as the complete final
	// answer. It follows from where the text came from, not from State:
	//
	//   - Reconstructed from the event stream, because agy never emitted a
	//     terminal result event (it was killed, timed out, or its supervisor died
	//     mid-stream). The text may be truncated or hold intermediate turns.
	//   - Taken from a terminal event agy did emit but did not mark SUCCESS: an
	//     ERROR, an outcome this build does not recognize, or none at all. The
	//     text is whatever the run had produced when it stopped. The same holds
	//     for an event that carries a finished_reason, agy's own statement
	//     (changelog, 1.4.11) that the turn ended early, or non-empty
	//     denied_actions (agy refused tool actions under its permission policy,
	//     issue #244), even when it says SUCCESS.
	//   - Taken from a clean exit, or from a job recovered from its payload after
	//     its supervisor died, whose stderr or payload shows agy ended the run
	//     early: its own --print-timeout expired mid-turn (markPrintTimeout), it
	//     killed outstanding background tasks (markBackgroundAborted), or it
	//     refused tool actions under its permission policy (markDeniedActions).
	//     Any of these overrides a SUCCESS mark, because agy set it on a run that
	//     did not finish.
	//
	// Otherwise, for a non-schema run, a response agy marked SUCCESS (and gave no
	// finished_reason or denied_actions) is authoritative. For a schema run, only
	// SUCCESS structured_output without a finished_reason or denied_actions is
	// authoritative; response is diagnostic and partial when that structured
	// result is missing. Either kind of authoritative result stays complete even
	// if the process then exits via cancel or timeout. The one exception after
	// exit is a timeout (code 124) whose stderr shows agy's own print-timeout had
	// already cut the turn short; a cancel is not checked for that notice.
	//
	// A failed or cancelled status never carries Partial without a Result: with no
	// text there is nothing to qualify. A done status can, only from a stream-json
	// clean exit with no payload and no text (cleanExitWithoutPayload), where it says
	// the empty answer is not verified.
	Partial bool
	// NumTurns and Usage are agy's own accounting, present only once a terminal
	// result event has been recorded. agy reports both for the whole
	// conversation, not for this run (see statusOutput in internal/mcptools).
	NumTurns int
	Usage    *streamjson.Usage
	// StepType names the last stream step agy reported, for progress reporting. It
	// is a hint: empty until the first step arrives, stale by up to one poll, and held
	// on a background command until that command ends (see readReportedWait).
	// It is read from progress.json before the exit-code sentinel is consulted,
	// so a terminal job keeps the last step it recorded rather than clearing it.
	StepType string
	// StepIndex is agy's index for the last step it reported, from the same progress
	// read as StepType. It is nil until a step has been recorded (the supervisor's
	// start marker and a conversation-id-only rewrite leave both index and type
	// zero), so step 0 is distinct from "no step yet". A terminal job keeps the
	// last value, as StepType does.
	StepIndex *int
	// ProgressUpdatedAt is when the supervisor last rewrote progress.json: at
	// start, when agy named the conversation, or when the step index or type
	// changed. It does not advance while one step runs, however long. Zero when
	// there is no readable progress file. A terminal job keeps the last value.
	ProgressUpdatedAt time.Time
	// ReportedWait is what agy reported, on stderr, that it is waiting for, with no
	// step recorded since (see readReportedWait). It is set only alongside StateRunning,
	// and empty when agy reported no such wait.
	ReportedWait string
}

// WaitBackgroundTasks is the Status.ReportedWait value for agy's idle notice,
// "root agent idle; waiting up to 4m0s for 1 background task(s)" (MEASURED against
// agy 1.6.0; matchesBackgroundAbort cites earlier versions). A progress notification
// spells a value out after "waiting for", underscores as spaces.
const WaitBackgroundTasks = "background_tasks"

// Status derives a job's status from the on-disk store.
func (m *Manager) Status(id string) (Status, error) {
	meta, err := m.store.Load(id)
	if err != nil {
		return Status{}, err
	}
	dir, err := m.store.Dir(id)
	if err != nil {
		return Status{}, err
	}
	st := Status{
		Elapsed:        time.Since(meta.StartedAt),
		ConversationID: meta.ConversationID,
		Model:          meta.Model,
		AgyVersion:     meta.AgyVersion,
	}
	// The progress file is what makes a running job's conversation id readable:
	// the supervisor records it as soon as agy's init event names the
	// conversation, which is well before the run produces an answer. meta wins
	// when set, since an explicit continuation already knows its conversation.
	//
	// The file's presence proves only that a supervisor started the job, not
	// that agy has spoken: it is created empty before agy is even exec'd (see
	// markStreamJSON, which is why streamJSONRun can read it as a marker). So
	// the conversation id, step type and step index are still absent until the
	// stream supplies them, and none of them may be read as "the run has begun
	// reporting"; ProgressUpdatedAt is present from that first write and holds
	// the supervisor's start time until the stream moves.
	prog, ok := jobstore.ReadProgressDir(dir)
	if ok {
		if st.ConversationID == "" {
			st.ConversationID = prog.ConversationID
		}
		st.StepType = prog.StepType
		if prog.StepType != "" || prog.StepIndex != 0 {
			st.StepIndex = new(prog.StepIndex)
		}
		st.ProgressUpdatedAt = prog.UpdatedAt
	}

	if code, ok := m.store.ExitCode(id); ok {
		return m.statusFromExitCode(dir, meta, st, code), nil
	}

	// No sentinel: decide running vs interrupted.
	if m.processAlive(meta) {
		st.State = StateRunning
		st.ReportedWait = readReportedWait(dir, prog.StderrOffset)
		return st, nil
	}
	// The supervisor may have written the sentinel and exited between the two
	// checks above; re-read once so a job that just finished normally is not
	// misreported as interrupted.
	if code, ok := m.store.ExitCode(id); ok {
		return m.statusFromExitCode(dir, meta, st, code), nil
	}
	// Process is gone without a sentinel. The job is terminal (no supervisor is
	// left to write one), so freeze elapsed at the best available end time before
	// classifying the outcome, so a recovered job's elapsed does not keep growing.
	st.Elapsed = m.frozenElapsed(meta, st.Elapsed)
	return recoverInterrupted(dir, meta, st), nil
}

// recoverInterrupted classifies a job whose supervisor vanished without writing
// the exit-code sentinel (killed by a reboot, say).
//
// A terminal result payload can still be present: the supervisor writes it
// before the sentinel, so a supervisor that died between those two writes left
// agy's own account of the run, which outranks anything reconstructed here. It
// is applied exactly as it would be on the sentinel path, so whether it can be
// vouched for still depends on the status agy gave it, and its text still falls
// back to the stream when the payload carried none.
//
// Only when there is no payload at all does this function decide for itself,
// and then the streamed text is partial. It reads out here rather than through
// carryText because it needs the read ERROR: an out file that exists and cannot
// be read is a failure to report, not an absent answer to pass over.
func recoverInterrupted(dir string, meta jobstore.Meta, st Status) Status {
	if res, ok := readResultPayload(dir); ok {
		// The payload is only written once agy has been reaped, so its stderr is
		// final and the clean-exit notices apply exactly as they do on code 0. The
		// branches below have no payload: agy may still be running in its own
		// session, so its stderr is not read there.
		return applyCleanExitNotices(dir, meta, applyResult(dir, meta, st, res), res, true)
	}
	out, rerr := readFile(jobstore.OutPath(dir))
	switch {
	case rerr != nil:
		st.State = StateFailed
		st.Error = fmt.Sprintf("job process exited and its output could not be read: %v", rerr)
		st.FailureReason = ReasonUnknown
	case out != "":
		st.State = StateDone
		st.Result = out
		st.Partial = true
	default:
		st.State = StateFailed
		st.Error = "job process exited without writing a result (interrupted)"
		st.FailureReason = ReasonInterrupted
	}
	return st
}

// statusFromExitCode fills st from a recorded exit-code sentinel.
//
// agy's own result payload, when present, outranks the exit code for describing
// the outcome: agy reports failures it survives (an unresolvable model, and
// before agy 1.1.28 its own print-timeout) in band with a specific message, where
// the exit code says less; markLegacyPrintTimeout relabels that print-timeout
// report as a timeout. From 1.1.28 to 1.4.x an expired print-timeout exits 0
// instead, which case 0 below detects from stderr or from the payload's
// finished_reason. From 1.5.0 it is an ERROR payload again, at exit 3 with
// finished_reason print_timeout, which markFinishedPrintTimeout relabels in the
// default branch. The code still owns every case where no payload could be
// written, which is exactly the terminations agy-mcp itself performs.
//
// Every non-zero code shares one epilogue rather than repeating it per branch.
// The branches differ only in the state and the explanation they choose; what
// happens to the answer and the accounting afterwards is the same for all of
// them, and this file has regressed three times because that was not true and a
// fix applied to one branch left the identical case open in its sibling.
func (m *Manager) statusFromExitCode(dir string, meta jobstore.Meta, st Status, code int) Status {
	// The job is terminal, so freeze Elapsed at the completion time rather than
	// letting it grow forever as time.Since(StartedAt).
	st.Elapsed = m.frozenElapsed(meta, st.Elapsed)
	res, hasResult := readResultPayload(dir)
	switch code {
	case 0:
		var done Status
		if !hasResult {
			done = cleanExitWithoutPayload(dir, meta, st)
		} else {
			done = applyResult(dir, meta, st, res)
		}
		return applyCleanExitNotices(dir, meta, done, res, hasResult)
	case jobstore.ExitSIGTERM, jobstore.ExitSIGINT:
		st.State = StateCancelled
	case jobstore.ExitTimeout:
		// agy 1.5.16 waits 60s for OAuth sign-in on an empty config directory before
		// exiting 1 (issue #228), so a job timeout of 60s or less fires first and
		// stays ReasonTimeout without consulting markSignInRequired (and without
		// copying stderr or any OAuth URL into Error).
		st.State = StateFailed
		st.Error = "job exceeded its timeout and was terminated"
		st.FailureReason = ReasonTimeout
	case jobstore.ExitSpawnFail:
		// 127 is written both when the supervisor could not exec agy and when agy
		// itself exits 127, so name both causes rather than asserting one, and keep
		// any stderr (a true spawn failure has none; a genuine agy 127 does).
		st.State = StateFailed
		st.Error = spawnFailMessage(dir)
		st.FailureReason = ReasonSpawnFailed
	default:
		st.State = StateFailed
		var classifyText string
		if hasResult && res.Error != "" {
			st.Error = res.Error
			classifyText = res.Error
		} else {
			st.Error, classifyText = errorSummary(dir, code)
		}
		// A non-zero exit's message can still be a quota wall (agy usually reports
		// one in its payload, but may exit non-zero with it only on stderr), so
		// classify the message rather than flatly calling every crash agy_error.
		// The stderr text is classified before its AGY_ERROR reduction: the
		// reduction removes the short_error wording the matcher reads (issue #205).
		st.FailureReason = classifyAgyError(classifyText)
		// A SUCCESS payload means agy vouched for the turn in band, so a stray
		// stderr line is not attached to it.
		if !hasResult || res.Status != streamjson.StatusSuccess {
			st = refineAgyError(dir, meta, st, res)
		}
	}
	// Every non-zero exit is a run cut short: a cancel, a timeout, a crash, an
	// OOM kill, agy exiting 1, and a 127 that is a real agy exit rather than a
	// failed exec. Whatever text they produced is the only answer they will ever
	// have, so they all carry it rather than giving a timed-out run its partial
	// answer and a crashed or 127'd one nothing.
	st = carryText(dir, st, hasResult, res, argsSelectJSONSchema(meta.Args))
	// In a near tie on a timeout, agy's own --print-timeout can fire first and
	// write a SUCCESS payload for the unfinished turn before the hard kill lands.
	// carryText treats that response as authoritative, so the notice flags it
	// partial. stderr is read only when the flag would change.
	if code == jobstore.ExitTimeout && st.Result != "" && !st.Partial && readStderrNotices(dir).printTimeout {
		st.Partial = true
	}
	// A cancelled or timed-out run still has a conversation worth continuing, so
	// carry the id (and the accounting) from any payload that did get written.
	if hasResult {
		st = carryResultMetadata(st, res)
		st.UnknownConversation = isUnknownConversation(meta, res)
	}
	return st
}

// applyCleanExitNotices lets agy's stderr notices and payload signals (a
// finished_reason naming a print-timeout, or non-empty denied_actions)
// reclassify a run whose outcome was derived as though agy finished its work:
// a clean exit (code 0), or a recovered job whose supervisor died after
// persisting agy's result payload. The supervisor persists that payload only
// after agy has been reaped (see run in internal/supervisor), so in both cases
// agy's stderr is complete. done is the status derived from the payload (or its
// absence); res and hasResult are that payload.
func applyCleanExitNotices(dir string, meta jobstore.Meta, done Status, res streamjson.Result, hasResult bool) Status {
	// Three signals can show that a run agy vouched for did not finish its work:
	// agy's stderr notices (background-abort and print-timeout), a payload's
	// finished_reason naming a print-timeout, and non-empty denied_actions in
	// the payload (issue #244). The stderr notices reclassify three shapes: a
	// SUCCESS whose state is still done here; a json-schema SUCCESS that never
	// emitted structured_output, which applyResult has already failed as a
	// generic agy_error; and a json-schema run that never wrote any terminal
	// payload, which cleanExitWithoutPayload has likewise failed as agy_error
	// (issue #180). The payload-backed checks (finished_reason and
	// denied_actions) apply only to the two payload-bearing shapes, since
	// denied_actions is gated on hasResult (and res is zero-valued when
	// !hasResult). The third shape is pinned by !hasResult (so done came from
	// cleanExitWithoutPayload) plus its agy_error reason, which excludes that
	// function's read-failure (unknown) branch; a non-schema no-payload clean
	// exit is already StateDone and needs no extra clause. Every other outcome
	// (an ERROR payload, a quota wall, an unrecognized status, an unreadable
	// out file) keeps the more specific reason and message it already has.
	// statusFromExitCode never calls this for a non-zero exit, which already
	// reports a failure or a cancel.
	noPayloadSchemaAbort := !hasResult && argsSelectJSONSchema(meta.Args) && done.FailureReason == ReasonAgyError
	if done.State != StateDone && !schemaSuccessWithoutOutput(meta, res) && !noPayloadSchemaAbort {
		return done
	}
	// The first notice: in headless -p mode agy waits a bounded time after its
	// root agent goes idle for outstanding background shell tasks, then kills
	// any still running and, before agy 1.5.0, exits 0 whose response is only
	// progress narration (issue #173; from 1.5.0 a wait that reaches the
	// --print-timeout deadline exits 3 with an ERROR payload, which the ladders in
	// statusFromExitCode and applyResult handle, and the two markers still print,
	// MEASURED against agy 1.5.3). Before agy 1.2.9 that wait was about 5s; from 1.2.9 it runs
	// to the --print-timeout deadline (capped at 30 minutes per agy's
	// changelog), so a task that finishes in time is no longer killed and the
	// run stays done. Reclassified to background_aborted (issue #176), which is
	// more actionable than agy_error because it tells the caller to move
	// verification to the foreground. It is checked first so that, should both
	// notices ever appear together, the caller gets that advice rather than the
	// generic "continue this conversation" hint a timeout carries, since
	// carrying on with the same task would launch the same background command
	// again.
	notices := readStderrNotices(dir)
	if notices.backgroundAborted {
		return markBackgroundAborted(done)
	}
	// The second notice: from agy 1.1.28 to 1.4.x, an expired --print-timeout
	// makes agy return whatever it has and exit 0 (with a SUCCESS payload in the
	// run MEASURED against agy 1.2.9; before 1.1.28 agy reported the expiry
	// as an in-band ERROR, which markLegacyPrintTimeout relabels above, and from
	// 1.5.0 it is an exit-3 ERROR payload, which markFinishedPrintTimeout
	// relabels). agy-mcp
	// passes the job timeout as --print-timeout and the supervisor arms the
	// same deadline right after starting agy, so the two timers race. The
	// hard kill won when this was MEASURED against agy 1.2.9 (a 15s job
	// ended with exit code 124), but nothing guarantees that order, and
	// this covers the case where agy's timer wins, which would otherwise
	// report a truncated answer as done. agy's structured finished_reason (agy
	// 1.4.11 and later) says the same thing in the payload, so it counts too and
	// timeout verdict does not hinge on the stderr notice surviving the bounded
	// tail. The background-abort check above still reads stderr only, in the wider
	// backgroundMarkerScanBytes window.
	if notices.printTimeout || res.FinishedReason == streamjson.FinishedReasonPrintTimeout {
		return markPrintTimeout(done)
	}
	// The third signal: agy refused one or more tool actions under its permission
	// policy and ended a headless -p run with exit 0 and status SUCCESS (added in
	// agy 1.1.27 per its changelog; MEASURED against agy 1.5.16 in request-review
	// mode; issue #244). Checked after background_aborted and print_timeout so
	// those more specific reasons keep precedence.
	if hasResult && len(res.DeniedActions) > 0 {
		return markDeniedActions(done, res.DeniedActions)
	}
	return done
}

// markBackgroundAborted reclassifies a status derived as though agy finished (a
// clean exit, or a job recovered from its payload) that agy's stderr reveals
// to be an idle-killed background run (issue #173), or an agy 1.5.0+ ERROR payload
// whose finished_reason and wording show its --print-timeout cut a background
// wait short (markFinishedPrintTimeout): a status the caller derived as
// "done", a json-schema SUCCESS that applyResult had already failed for carrying
// no structured_output (issue #176), or a json-schema run that wrote no terminal
// payload at all and cleanExitWithoutPayload had failed for the same reason
// (issue #180). It keeps the text agy did stream (the progress narration names
// what the agent launched) and flags it partial when there is any: with no text
// there is nothing to qualify, and the failed state already says no verified
// answer exists. It states in Error how to recover. The generic issue #151
// "continue this conversation" hint is deliberately withheld for this reason, enforced in
// toStatusOutput so it holds even in the rare case where the narration was empty:
// a blind re-run just launches the same background command and aborts the same
// way, so the guidance is to keep verification in the foreground.
func markBackgroundAborted(st Status) Status {
	st.State = StateFailed
	st.FailureReason = ReasonBackgroundAborted
	st.Partial = st.Result != ""
	msg := "agy went idle with outstanding background shell task(s) and terminated them at exit, " +
		"so its response is only progress narration, not completed work. " +
		"Re-run and have the agent run any verification in the foreground rather than as a background task"
	if st.ConversationID != "" {
		msg += ", optionally continuing this conversation_id"
	}
	st.Error = msg + "."
	return st
}

// markPrintTimeout reclassifies a status derived as though agy finished (a clean
// exit, or a job recovered from its payload) whose stderr notice, or whose
// payload's finished_reason, shows agy's own --print-timeout expired with the
// turn still in progress. agy returns the partial output it has and exits 0 in that case (per agy's changelog, from
// 1.1.28; MEASURED against agy 1.2.9, and from 1.5.0 the expiry exits 3 instead,
// see markFinishedPrintTimeout), so the run did not finish even when the payload
// says SUCCESS. The
// text it did produce is kept and flagged partial. When there is none and the
// run named a conversation, the generic "continue this conversation_id" recovery
// hint in toStatusOutput applies, as it does to a run agy-mcp killed itself.
// The pre-1.1.28 report of the same expiry is an ERROR payload instead and is
// handled by markLegacyPrintTimeout.
func markPrintTimeout(st Status) Status {
	st.State = StateFailed
	st.FailureReason = ReasonTimeout
	st.Partial = st.Result != ""
	st.Error = printTimeoutPartialError
	return st
}

// markDeniedActions reclassifies a clean-exit (or recovered) run whose payload
// carried non-empty denied_actions (issue #244). Any text the run produced is
// preserved and marked partial; when there is none, Partial stays false.
// ActionDenied suppresses the generic continuation Recovery hint in
// toStatusOutput because Error already names the refused actions and advises
// adjusting the prompt or permission policy.
func markDeniedActions(st Status, denied []streamjson.DeniedAction) Status {
	st.State = StateFailed
	st.FailureReason = ReasonAgyError
	st.ActionDenied = true
	st.Partial = st.Result != ""
	st.Error = deniedActionsError(denied)
	return st
}

func deniedActionsError(denied []streamjson.DeniedAction) string {
	if names := formatDeniedActions(denied); names != "" {
		return "agy refused tool action(s) (" + names + ") under its permission policy, so the run did not complete; adjust the prompt or permission policy before retrying."
	}
	return "agy refused tool action(s) under its permission policy, so the run did not complete; adjust the prompt or permission policy before retrying."
}

const maxDeniedActionLabels = 16

func formatDeniedActions(denied []streamjson.DeniedAction) string {
	seen := make(map[string]struct{}, len(denied))
	labels := make([]string, 0, min(len(denied), maxDeniedActionLabels))
	overflow := 0
	for _, d := range denied {
		dn := strings.TrimSpace(d.DisplayName)
		act := strings.TrimSpace(d.Action)
		var label string
		switch {
		case dn != "" && act != "" && !strings.EqualFold(dn, act):
			label = dn + " (" + act + ")"
		case dn != "":
			label = dn
		case act != "":
			label = act
		default:
			continue
		}
		if _, dup := seen[label]; dup {
			continue
		}
		seen[label] = struct{}{}
		if len(labels) < maxDeniedActionLabels {
			labels = append(labels, label)
		} else {
			overflow++
		}
	}
	if overflow > 0 {
		labels = append(labels, fmt.Sprintf("and %d more", overflow))
	}
	return strings.Join(labels, ", ")
}

// printTimeoutExpired is the opening of the Error text every print-timeout
// reclassification reports, so the wording stays in one place.
const printTimeoutExpired = "agy's --print-timeout expired with the turn still in progress"

// printTimeoutPartialError is the full Error text of a print-timeout that agy
// reported with its partial output: markPrintTimeout (exit 0) and
// markFinishedPrintTimeout (exit 3) share it.
const printTimeoutPartialError = printTimeoutExpired + ", so agy returned only the partial output it had"

// legacyPrintTimeoutError is the payload error agy reported for an expired
// --print-timeout before 1.1.28: exit 1, status ERROR, empty response, empty
// stderr (MEASURED against agy 1.1.15 and 1.1.27, issue #192). The agy 1.1.28
// changelog says the CLI stopped failing with a timeout error and returns
// partial output instead, which markPrintTimeout covers; from 1.5.0 the expiry is
// an ERROR payload again, now with finished_reason, which
// markFinishedPrintTimeout covers.
const legacyPrintTimeoutError = "timeout waiting for response"

// legacyPrintTimeoutSlack is how far short of the job's timeout the measured
// run length may read and still count as a full run. The run length ends at a
// file mtime, and a filesystem that stores mtimes at one-second resolution (NOT
// MEASURED on any here) would truncate a real expiry to up to 1s short. A miss
// on a coarser filesystem leaves agy_error, the fail-safe direction.
const legacyPrintTimeoutSlack = time.Second

// markLegacyPrintTimeout relabels the pre-1.1.28 print-timeout expiry (see
// legacyPrintTimeoutError) as a timeout. Text alone is not enough: nothing
// measured rules out an inner RPC timeout with the same wording, so the job must
// also have run its own timeout (less legacyPrintTimeoutSlack), which a failure
// that ends early has not. A job with no recorded timeout is left alone. It
// reads only an agy_error, so callers run it after applyAgyError has had its
// chance to promote the reason to quota_exhausted. The run length is st.Elapsed,
// which the caller has already frozen at jobstore.CompletedAt. The reason and
// the message change; State, Result and Partial are untouched so carryText still
// decides the text.
func markLegacyPrintTimeout(meta jobstore.Meta, st Status, res streamjson.Result) Status {
	if st.FailureReason != ReasonAgyError || res.Status != streamjson.StatusError ||
		res.Error != legacyPrintTimeoutError || meta.Timeout <= 0 {
		return st
	}
	if st.Elapsed < meta.Timeout-legacyPrintTimeoutSlack {
		return st
	}
	st.FailureReason = ReasonTimeout
	st.Error = printTimeoutExpired + " (agy before 1.1.28 reports this as \"" + legacyPrintTimeoutError + "\")"
	return st
}

// markFinishedPrintTimeout relabels the agy 1.5.0+ print-timeout expiry: exit 3,
// an ERROR payload whose finished_reason is print_timeout, an `[agy] print
// timeout ...` line and an AGY_ERROR line with retryable false on stderr (MEASURED
// against agy 1.5.3, for a turn in progress and for a background-task wait). The
// structured finished_reason is the only signal read, so a payload without it
// keeps its agy_error. The reason the text classifier gave is not consulted: the
// payload names the terminated command, so text such as "quota" in it would
// otherwise read as a quota wall, and a wall ends the turn with another
// finished_reason (changelog, 1.4.11). The one exception is the structured quota
// status, read the same way applyAgyError reads it: a run whose AGY_ERROR line
// carries it is left as applyAgyError promoted it (the pairing with
// finished_reason print_timeout is NOT MEASURED). Callers run it after
// applyAgyError (for Retryable) and before markLegacyPrintTimeout, so it takes
// precedence over that relabel.
//
// An expiry that cut a background-task wait short is background_aborted, not a
// timeout, with the same precedence as applyCleanExitNotices: continuing the
// conversation would launch the same background command again. It is recognised
// from the payload's own wording first, which skips the stderr read, and then
// from the stderr markers, which are matched in the wider backgroundMarkerScanBytes
// window. The wording is the safety net for markers that are absent (a reworded or
// future agy) or that more than that window of later lines pushes out: the markers
// are the first lines and the error and AGY_ERROR lines after them name each
// terminated task. MEASURED against agy 1.5.3 for one task and for two: the wait
// wording counts them ("waiting on 2 background task(s)") and both marker lines
// print. A four-task attempt produced daemon tasks and no wait. A deadline that
// fell while the turn was still in progress, with background tasks already started,
// is a different shape (MEASURED against agy 1.5.3, two tasks): the payload says
// "the turn still in progress", stderr has the terminating line but no idle line,
// and the run is reported as a timeout, with the terminated tasks named in the
// reported error.
//
// agy's own message is appended to the reported error: it carries the timeout
// value, and for a background wait it names the command that was terminated.
// State is not set here: it runs inside a failure ladder, after the run is already
// failed (the non-zero-exit default branch and applyResult's ERROR branch). Result and
// Partial are left to carryText, which runs after this and decides the text;
// Retryable stays as applyAgyError set it, and the tool layer keeps the
// continue-the-conversation advice for a timeout despite it.
func markFinishedPrintTimeout(dir string, st Status, res streamjson.Result) Status {
	if res.FinishedReason != streamjson.FinishedReasonPrintTimeout {
		return st
	}
	// A structured quota status keeps the quota_exhausted reason applyAgyError set
	// (doc/results.md, failure_reason). Only the structured status counts: payload text is
	// not consulted, so a terminated command that names quota is still relabelled
	// (issue #237).
	if info, ok := readAgyError(dir); ok && info.quotaWall() {
		return st
	}
	// The payload's conversation id must be visible to markBackgroundAborted's
	// conversation clause on the sentinel path, where the epilogue carries it later.
	st = carryResultMetadata(st, res)
	if matchesBackgroundTimeout(res.Error) || readStderrNotices(dir).backgroundAborted {
		st = markBackgroundAborted(st)
		if res.Error != "" {
			st.Error += " agy reported: " + res.Error
		}
		return st
	}
	st.FailureReason = ReasonTimeout
	st.Error = printTimeoutPartialError
	if res.Error != "" {
		st.Error += ". agy reported: " + res.Error
	}
	return st
}

// matchesBackgroundTimeout reports the payload wording of an expired
// --print-timeout that cut a background-task wait short. MEASURED against agy
// 1.5.3: "print timeout after 25s while the agent was waiting on 1 background
// task(s); the response may be incomplete; terminated <conversation>/task-2
// (sleep 120, running 11s)". Both phrases must fall on one line, like the other
// matchers, and the caller consults it only under finished_reason print_timeout.
func matchesBackgroundTimeout(msg string) bool {
	for line := range strings.Lines(msg) {
		if lineHasAll(line, "print timeout", "background task") {
			return true
		}
	}
	return false
}

// cleanExitWithoutPayload classifies a job that exited 0 without ever reaching a
// terminal result event. It reports the streamed text rather than asserting a
// complete empty answer, which is what a bare "done" with nothing in it would
// mean to a caller.
func cleanExitWithoutPayload(dir string, meta jobstore.Meta, st Status) Status {
	out, err := readFile(jobstore.OutPath(dir))
	if err != nil {
		st.State = StateFailed
		st.Error = fmt.Sprintf("job completed but its output could not be read: %v", err)
		st.FailureReason = ReasonUnknown
		return st
	}
	if argsSelectJSONSchema(meta.Args) {
		st.State = StateFailed
		st.Error = "agy completed a json-schema run without a terminal structured_output"
		st.FailureReason = ReasonAgyError
		st.Result = out
		st.Partial = out != ""
		return st
	}
	st.State = StateDone
	st.Result = out
	// A run that produced an event stream but no terminal payload really was cut
	// short, so its text is partial. A job written before that flag existed has a
	// complete plain-text out and no payload to find, so calling it partial would
	// tell the caller a finished answer may be truncated for the whole TTL after
	// an upgrade.
	st.Partial = streamJSONRun(dir, meta)
	return st
}

// applyResult fills st from a terminal result payload, which is agy's own
// description of how the run ended.
//
// It decides the state, the explanation, and the accounting worth reporting
// whatever the outcome (via carryResultMetadata). The answer itself, and
// whether this build can vouch for it, are left to carryText so that a payload
// is read the same way here as on every other terminal path.
func applyResult(dir string, meta jobstore.Meta, st Status, res streamjson.Result) Status {
	st = carryResultMetadata(st, res)
	st.UnknownConversation = isUnknownConversation(meta, res)
	strictSchema := argsSelectJSONSchema(meta.Args)
	switch {
	case res.Status == streamjson.StatusError:
		st.State = StateFailed
		// Classify off agy's own message: this is where a quota wall lands, and
		// telling it apart from a generic error is the whole point of the field.
		st.FailureReason = classifyAgyError(res.Error)
		st.Error = res.Error
		if st.Error == "" {
			// agy said it failed but gave no reason. Say that, rather than
			// reporting a failure with a blank cause.
			st.Error = "agy reported an error without a message"
		}
		// Every caller reaches here with a payload, which the supervisor writes only
		// after agy was reaped, so the stderr this reads is final.
		st = refineAgyError(dir, meta, st, res)
	case res.Status == streamjson.StatusSuccess:
		if schemaSuccessWithoutOutput(meta, res) {
			st.State = StateFailed
			st.Error = "agy reported SUCCESS for a json-schema run without structured_output"
			st.FailureReason = ReasonAgyError
		} else {
			st.State = StateDone
		}
	// An ABSENT status is only treated as success when the payload actually
	// carries an answer. `omitempty` is agy-mcp's own struct tag, so it is
	// evidence about this decoder, not a statement about agy's wire format;
	// reading absence alone as success turns a payload whose recognized fields
	// are all missing (a future agy that renames or restructures them) into a
	// completed, empty, non-partial answer. A response with no status is
	// recoverable; neither is indeterminate, and indeterminate is a failure.
	//
	// Recoverable is not verified: carryText flags it, because a future agy that
	// renames or restructures the status field while keeping a response would
	// otherwise have a run cut short by MAX_TURNS reported as a clean, complete
	// answer, which is the exact failure this branch exists to prevent.
	case res.Status == "" && trimResponse(res.Response) != "" && !strictSchema:
		st.State = StateDone
	case res.Status == "":
		st.State = StateFailed
		if strictSchema {
			st.Error = "agy's json-schema result payload carried no SUCCESS structured_output"
		} else {
			st.Error = "agy's result payload carried no status and no response"
		}
		st.FailureReason = ReasonAgyError
	// A named status this build has never heard of. agyver sets a version floor
	// and no ceiling, so a newer agy may report an outcome such as CANCELLED or
	// MAX_TURNS; deriving success from "not ERROR" would hand those back as
	// clean, complete answers. Report the status, and let carryText keep any
	// response it carried rather than discarding recoverable work.
	default:
		st.State = StateFailed
		st.Error = fmt.Sprintf("agy reported an unrecognized result status %q", res.Status)
		st.FailureReason = ReasonAgyError
	}
	return carryText(dir, st, true, res, strictSchema)
}

// streamJSONRun reports whether a job dir carries evidence that this build, or
// any build that drives agy through --output-format, produced it. It is how
// such a dir is told apart from one an older agy-mcp wrote, which matters
// wherever a missing result payload could mean either "the run was cut short"
// or "this build never wrote one".
//
// Read the name as "not a legacy job dir" rather than as a claim about the
// stream-json format specifically. The args signal below matches ANY output
// format, so a job that asked for --output-format=json also answers true here.
// That is deliberate and conservative for this caller, which uses the answer
// only to decide whether an absent payload means the run was cut short: such a
// job produces no decodable stream either, so treating its output as partial is
// correct. It would NOT be a sound basis for a caller asking the narrower
// question, and #102 tracks tightening it.
//
// Three independent signals, because no one of them is sound alone. Any of them
// is enough; only a job with none, which is what an older build wrote, reads as
// legacy.
//
//   - The persisted args are what this build asked for, but the supervisor
//     appends the flag when a foreign build's args lack it (ensureStreamJSON)
//     and deliberately does not write that back, since rewriting meta.json would
//     race the manager. So args can say "no stream" for a run that streamed.
//   - progress.json is evidence the supervisor itself left behind. It writes the
//     file before agy is even started (markStreamJSON), so every run it drives
//     has one, including a run whose agy emitted nothing at all. That is the
//     half the args cannot cover: an upgraded job whose agy said nothing has no
//     flag in its args either, and once read as legacy its empty output would be
//     reported as a complete answer rather than a cut-short one.
//   - result.json existing at all. Only the supervisor writes it, and only from
//     a decoded terminal event, so its presence proves a stream was decoded even
//     when its contents can no longer be read.
//
// That last signal is why this asks the filesystem rather than reusing the
// caller's decoded payload. The two callers reach here precisely when
// readResultPayload said "no payload", and that answer covers a file that is
// present but corrupt or unreadable as well as one that was never written.
// Without this check such a job has only the other two signals, so an upgraded
// one reads as legacy and its streamed text is reported as a complete, verified
// answer. Both remaining signals fail open in the same direction, which is the
// direction that misreports.
func streamJSONRun(dir string, meta jobstore.Meta) bool {
	if argsSelectOutputFormat(meta.Args) {
		return true
	}
	if _, ok := jobstore.ReadProgressDir(dir); ok {
		return true
	}
	_, err := os.Stat(jobstore.ResultPath(dir))
	return err == nil
}

// argsSelectOutputFormat reports whether persisted args name an output format,
// in either spelling the Go flag package accepts. It exists as a named function
// rather than inline so the test that validates the terminal-contract table can
// ask exactly the question streamJSONRun asks: a second copy of the predicate
// would let a row spelled with the inline form be classified as a legacy job
// dir by the validator and as a stream-json run by the code, which is the one
// disagreement a self-checking table cannot catch.
func argsSelectOutputFormat(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool {
		return a == outputFormatFlag || strings.HasPrefix(a, outputFormatFlag+"=")
	})
}

// argsSelectJSONSchema reports whether persisted args enable --json-schema, in
// either spelling. It scans only option tokens: the token after -p is the
// caller's free-text prompt, so a prompt that is literally "--json-schema" (or
// begins with "--json-schema=") must not be read as selecting a schema run. That
// misread would wrongly reject the run's normal successful response for lacking
// structured_output, since buildAgyArgs persists the prompt into the same arg
// vector this scans.
func argsSelectJSONSchema(args []string) bool {
	for i := 0; i < len(args); i++ {
		if args[i] == promptFlag {
			i++ // skip the prompt value; it is caller text, not an option
			continue
		}
		if args[i] == jsonSchemaFlag || strings.HasPrefix(args[i], jsonSchemaFlag+"=") {
			return true
		}
	}
	return false
}

// carryText attaches the answer a run produced and records whether this build
// can vouch for it as the final one.
//
// It is where every path that HAS a payload to consider makes both decisions,
// which is all of statusFromExitCode and applyResult. Two terminal paths decide
// for themselves, and agy's stderr can still override the decision afterwards
// (on a clean exit, a job recovered from its payload, or a timeout); these are
// the exceptions to look for before assuming a change here reaches everything:
//
//   - cleanExitWithoutPayload, whose text is always streamed and which carries
//     the one deliberate exception to "streamed text is partial" (a job an older
//     build wrote, whose plain-text out really is complete).
//   - recoverInterrupted's no-payload branch, which reads out itself because it
//     must tell an unreadable file (a failure) from an empty one, a distinction
//     this function deliberately discards.
//   - markBackgroundAborted and markPrintTimeout, and the print-timeout check on
//     the timeout path, which run after this function and flag text partial
//     when agy's stderr shows it ended the run early, whatever its payload says.
//
// There are exactly two sources of text, and which one supplied it is the whole
// of this function's Partial decision:
//
//   - agy's terminal payload. For a non-schema run, a SUCCESS response is
//     authoritative. For a schema run, a SUCCESS structured_output is the
//     authoritative result instead; a response is retained only as partial
//     diagnostics when that structured result is missing. An authoritative
//     result remains complete even when the process then exits badly: agy can
//     print its result and hang, or be cancelled a moment later. Any other
//     terminal status is agy declining to vouch for the text, so it is handed
//     back and flagged rather than discarded. So is a payload that carries a
//     finished_reason, which agy's changelog (1.4.11) defines as why a turn
//     ended early, or non-empty denied_actions (agy refused tool actions under
//     its permission policy, issue #244): either overrides a SUCCESS mark.
//   - the streamed out file, reached when there is no payload or the payload
//     carried no text. It is reconstructed from a stream that stopped, so it may
//     be truncated or hold intermediate turns, and is partial.
//
// Note that the second case can follow a SUCCESS payload: a non-schema response
// can be empty, or a schema run can lack structured_output, leaving only fallback
// text. In both cases the text handed back is not the authoritative final result
// for that run and is flagged accordingly.
//
// Provenance, not state, is what decides Partial. State cannot tell the two
// apart: a cancelled run holds a complete answer in the first case and a
// truncated one in the second, and a done run holds an unverifiable one
// whenever the payload's status is absent.
//
// A read failure is not surfaced as an error because the job's state is already
// decided by its exit code or its payload; the absent text is simply not
// reported.
func carryText(dir string, st Status, hasResult bool, res streamjson.Result, strictSchema bool) Status {
	if hasResult && strictSchema && res.Status == streamjson.StatusSuccess && len(res.StructuredOutput) > 0 {
		st.Result = string(res.StructuredOutput)
		st.Partial = st.Partial || res.FinishedReason != "" || len(res.DeniedActions) > 0
		return st
	}
	// Match readFile's trimming so a result reads identically whether it came
	// from the payload or from the streamed fallback. The emptiness test uses the
	// trimmed text for the same reason: a response of only line endings is no text, and
	// must neither set an empty Result with Partial raised nor skip the fallback.
	resp := trimResponse(res.Response)
	if hasResult && resp != "" {
		st.Result = resp
		// Raised, never lowered. Partial is a pessimistic flag: the only safe
		// operation on it is to set it. No caller sets it before calling here
		// today, so this is currently the same as an assignment, but a caller
		// that learns the text is untrustworthy for its own reason (skipped
		// lines in the stream, say) must not have that silently cleared by a
		// payload agy happened to mark SUCCESS.
		st.Partial = st.Partial || res.Status != streamjson.StatusSuccess || strictSchema || res.FinishedReason != "" || len(res.DeniedActions) > 0
		return st
	}
	out, err := readFile(jobstore.OutPath(dir))
	if err != nil || out == "" {
		return st
	}
	st.Result = out
	st.Partial = true
	return st
}

// carryResultMetadata copies the fields that are worth reporting regardless of
// how the run ended: the conversation to continue, and agy's own accounting.
func carryResultMetadata(st Status, res streamjson.Result) Status {
	if st.ConversationID == "" {
		st.ConversationID = res.ConversationID
	}
	st.NumTurns = res.NumTurns
	st.Usage = res.Usage
	return st
}

// readResultPayload reads a job's terminal result event. ok is false when the
// run never reached one, which is what marks its captured output partial.
//
// A file that exists but cannot be read or decoded is also reported absent, but
// loudly: the supervisor wrote it, so the cause is corruption or a permission
// problem on disk, and silently calling a complete answer partial would hide
// that. Reporting the streamed text as partial is still the right outcome; it
// just must not be silent.
func readResultPayload(dir string) (streamjson.Result, bool) {
	b, err := jobstore.ReadResultDir(dir)
	if err != nil {
		log.Printf("job dir %s: result payload could not be read: %v", dir, err)
		return streamjson.Result{}, false
	}
	if b == nil {
		return streamjson.Result{}, false
	}
	var res streamjson.Result
	if err := json.Unmarshal(b, &res); err != nil {
		log.Printf("job dir %s: result payload could not be decoded: %v", dir, err)
		return streamjson.Result{}, false
	}
	return res, true
}

// State returns just the job's state, without paying to read its (potentially
// large) out file when the state can be decided from the exit-code sentinel
// alone. agy_cancel uses it: every actual cancel leaves a non-zero sentinel
// (SIGTERM/SIGINT, or a timeout/spawn-fail kill), so the common path reads no
// out/err at all. State never disagrees with Status: the one terminal case
// whose done-vs-failed split depends on reading the job's files (a clean exit,
// code 0, whose out readability and stderr notices both matter) is not
// fast-pathed but deferred to Status, as is the running/recovery path.
func (m *Manager) State(id string) (string, error) {
	// Fast path: a terminal sentinel other than a clean exit decides the state
	// from the code alone. A clean exit (0) is excluded because Status downgrades
	// a successful-but-unreadable out, or one whose stderr shows agy ended the run
	// early, to failed, distinctions that require the reads State is trying to
	// avoid.
	if code, ok := m.store.ExitCode(id); ok && code != 0 {
		return stateForCode(code), nil
	}
	// Clean exit, or no sentinel yet: defer to Status, which reads the out file
	// and stderr to tell a clean/recovered result (done) from an unreadable or
	// absent one, or one agy ended early (failed), and handles the running and
	// post-exit race exactly as the poller sees it. Deferring here keeps State
	// and Status from ever diverging.
	st, err := m.Status(id)
	if err != nil {
		return "", err
	}
	return st.State, nil
}

// stateForCode maps a terminal exit-code sentinel to a job state. It is the
// shared source of truth for the code->state mapping; State uses it for the
// non-zero terminal codes (a clean exit's done-vs-failed split also depends on
// out readability and stderr notices, so State handles 0 via Status rather than
// this mapping).
func stateForCode(code int) string {
	switch code {
	case 0:
		return StateDone
	case jobstore.ExitSIGTERM, jobstore.ExitSIGINT:
		return StateCancelled
	default: // timeout, spawn-fail, or any other nonzero code
		return StateFailed
	}
}

// frozenElapsed returns a terminal job's run duration measured to its recorded
// completion time (see jobstore.CompletedAt), so a long-finished job does not
// report an ever-growing elapsed. It falls back to the passed-in running
// duration (time.Since(StartedAt)) only when no completion time exists at all;
// if the completion time implausibly precedes StartedAt (clock skew) it clamps
// to 0, because the job is terminal and elapsed must stay frozen rather than
// resume growing.
func (m *Manager) frozenElapsed(meta jobstore.Meta, running time.Duration) time.Duration {
	end, ok := m.store.CompletedAt(meta.ID)
	if !ok {
		return running
	}
	if d := end.Sub(meta.StartedAt); d >= 0 {
		return d
	}
	return 0
}

// readFile returns the file's contents (trailing line endings trimmed), capped at
// maxReadBytes. A missing file yields "" with no error: a job may legitimately
// have produced no output. Any other error is returned so callers can tell an
// unreadable file (report a failure) from an empty one (a clean empty result).
//
// The read is pre-sized from the file's own size, so a large out file is not
// rebuilt by the grow-and-copy an unsized io.ReadAll performs. What pays for
// this is the fallback paths rather than every terminal status: a run whose
// terminal payload carried a response is answered from that and never opens out
// at all (see carryText). The callers that do open it are the runs cut short,
// the recovered ones, and a legacy job dir, and those are polled like any other.
// The size is only a hint: the LimitReader still owns the cap (so an out over it
// is truncated, not read whole), and the buffer still grows on its own if the
// file changed since the Stat.
func readFile(p string) (string, error) {
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	var buf bytes.Buffer
	// Pre-size from the file's own size, plus bytes.MinRead of headroom. The
	// headroom is what keeps ReadFrom's last pass from reallocating: it grows by
	// MinRead before every read, which is a free reslice while that much spare
	// capacity remains and a full grow-and-copy once it is not. That applies to
	// an oversized file too, so this deliberately reserves MinRead more than the
	// LimitReader can ever deliver; reserving exactly maxReadBytes instead buys
	// back those 512 bytes and pays a 32 MiB copy to discover EOF (measured on a
	// file over the cap: 100.7 MB allocated per read against 33.6 MB, and 3.5ms
	// against 2.4ms). A Stat failure costs only the pre-sizing, so it is not
	// reported; a zero or negative size skips it (Grow panics on a negative
	// argument).
	if info, serr := f.Stat(); serr == nil && info.Size() > 0 {
		buf.Grow(int(min(info.Size(), maxReadBytes) + bytes.MinRead))
	}
	if _, err := buf.ReadFrom(io.LimitReader(f, maxReadBytes)); err != nil {
		return "", err
	}
	return trimResponse(buf.String()), nil
}

// trimResponse strips trailing line endings, LF and CRLF alike, from a response
// or a streamed out file. A response is tested for emptiness and copied into a
// result through it, so a payload and the streamed fallback read identically and
// a response of only line endings is no text.
func trimResponse(s string) string { return strings.TrimRight(s, "\r\n") }

// tailFile returns the last n bytes of the file at path. Unlike a LimitReader
// from offset 0 (which keeps the FIRST n bytes), it seeks to the end, so the
// tail is the real end of the stream even when the file is far larger than n.
// A missing file yields "" with no error.
func tailFile(path string, n int64) (string, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	start := int64(0)
	if size := info.Size(); size > n {
		start = size - n
	}
	buf := make([]byte, info.Size()-start)
	// A terminal job's file is normally static, but guard the TOCTOU window: if
	// the file shrank between Stat and ReadAt, ReadAt fills fewer than len(buf)
	// bytes and returns io.EOF. Slice to what was actually read so the tail is not
	// padded with NUL bytes from the unfilled allocation.
	read, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return string(buf[:read]), nil
}

// trimStderrTail trims trailing whitespace from a stderr window and advances it
// to a UTF-8 rune start. Trimming all trailing whitespace, not just newlines,
// means a caller's tail != "" check distinguishes a real message from a
// whitespace-only tail that would otherwise render as a message after a separator.
func trimStderrTail(s string) string {
	s = strings.TrimRightFunc(s, unicode.IsSpace)
	// tailFile may have started mid-rune; advance to a valid UTF-8 boundary so a
	// multi-byte rune is not split.
	for s != "" && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

// copyWindow splits the last errTailBytes of raw (the window) off the bytes
// readStderrCopy read, and classifies the window's first line into a copyHead
// state (issues #205, #228, #289):
//
//   - copyHeadNone: no cut-boundary redaction is needed (whole in-window lines
//     are left to redactSignInURLLines and redactAgyErrorLines).
//   - copyHeadAgyError: the window opens mid-line inside an AGY_ERROR line, so
//     its remainder must be dropped.
//   - copyHeadSignInPrompt: the window opens mid-line inside agy's sign-in URL
//     prompt (including its trailing \r or \n), so a URL on the next line must
//     be dropped even though the prompt line itself is cut.
//   - copyHeadSignInURL: the window opens at byte 0 of, or mid-line inside, a
//     URL line whose immediately preceding line is agy's sign-in URL prompt, so
//     the URL line (or its remainder) must be dropped.
//   - copyHeadUnknownName: the window opens mid-line inside an unknown-agent or
//     unknown-conversation error, so its remainder is shown but not classified.
//
// fromStart says raw begins at offset 0 of the stderr file. When a required
// preceding line start is not found in the lookback and raw does not start the
// file, nothing confirms the cut line's identity, so it is kept: an AGY_ERROR,
// OAuth URL, unknown-agent or unknown-conversation line longer than
// agyErrorLookback is the known gap, which the measured lines (well under 1 KiB)
// do not approach. Line starts are looked for after a newline only, so a cut
// segment after a bare carriage return is a second gap.
func copyWindow(raw string, fromStart bool) (window string, head copyHead) {
	winStart := max(0, len(raw)-errTailBytes)
	window = raw[winStart:]
	if winStart == 0 {
		return window, copyHeadNone
	}
	midLine := raw[winStart-1] != '\n'
	curStart := winStart
	if midLine {
		curStart = strings.LastIndexByte(raw[:winStart], '\n') + 1
		if curStart == 0 && !fromStart {
			return window, copyHeadNone
		}
	}
	curLine, _, _ := strings.Cut(raw[curStart:], "\n")
	// A window that opens inside the prefix or prompt text itself is covered too:
	// the line's full start, not the window's, is inspected.
	if midLine && strings.HasPrefix(curLine, agyErrorPrefix) {
		return window, copyHeadAgyError
	}
	if midLine && isSignInURLPromptLine(curLine) {
		return window, copyHeadSignInPrompt
	}
	if curStart > 0 && isURLLine(curLine) {
		prevStart := strings.LastIndexByte(raw[:curStart-1], '\n') + 1
		if prevStart > 0 || fromStart {
			prevLine := raw[prevStart : curStart-1]
			if isSignInURLPromptLine(prevLine) {
				return window, copyHeadSignInURL
			}
		}
	}
	// Checked last: what must not be shown wins over what must not be classified.
	if midLine && isUnknownNameLine(curLine) {
		return window, copyHeadUnknownName
	}
	return window, copyHeadNone
}

// redactSignInURLLines returns tail with every HTTP/HTTPS URL line that
// immediately follows agy's sign-in URL prompt omitted (issue #228). When
// firstLineIsPrompt is true, tail's first line is treated as a cut sign-in URL
// prompt fragment so a URL on the second line is still omitted. Unrelated URLs
// (including URLs not immediately after the prompt) are left byte-identical.
func redactSignInURLLines(tail string, firstLineIsPrompt bool) string {
	out, _ := stripSignInURLLines(tail, firstLineIsPrompt)
	return out
}

// stripSignInURLLines implements redactSignInURLLines and also reports whether
// the line immediately following a firstLineIsPrompt head was dropped, so
// readStderrCopy only trims leading terminators when that head URL was removed.
// The output builder is allocated lazily on the first dropped line so inputs
// with unrelated URLs incur zero allocations.
func stripSignInURLLines(tail string, firstLineIsPrompt bool) (out string, droppedAfterFirst bool) {
	if !strings.Contains(tail, "://") {
		return tail, false
	}
	var b strings.Builder
	afterPrompt, dropped := false, false
	pos, lineNum := 0, 0
	for line := range strings.Lines(tail) {
		if afterPrompt && isURLLine(line) {
			if !dropped {
				b.Grow(len(tail) - len(line))
				b.WriteString(tail[:pos])
				dropped = true
			}
			if firstLineIsPrompt && lineNum == 1 {
				droppedAfterFirst = true
			}
			afterPrompt = false
			pos += len(line)
			lineNum++
			continue
		}
		if dropped {
			b.WriteString(line)
		}
		afterPrompt = (lineNum == 0 && firstLineIsPrompt) || isSignInURLPromptLine(line)
		pos += len(line)
		lineNum++
	}
	if !dropped {
		return tail, false
	}
	// A dropped last line must not leave a dangling trailing newline.
	return trimStderrTail(b.String()), droppedAfterFirst
}

// redactStderrLines omits sign-in OAuth URL lines and reduces AGY_ERROR lines
// in a full stderr capture (issues #205, #209, #211, #228). Sign-in URL
// redaction runs before AGY_ERROR redaction so dropping an intervening
// malformed AGY_ERROR line cannot make an unrelated URL adjacent to a sign-in
// prompt.
func redactStderrLines(tail string) string {
	return redactAgyErrorLines(redactSignInURLLines(tail, false))
}

// readStderrCopy reads the stderr tail that an error message copies, the last
// errTailBytes of the stderr file trimmed by trimStderrTail. shown is that tail
// with sign-in OAuth URL lines omitted (issue #228), any cut AGY_ERROR first
// line dropped, and other AGY_ERROR lines reduced by redactAgyErrorLines (issue
// #205). shown is empty only when the tail is: omitting a sign-in URL that
// empties a non-empty tail yields signInURLWithheld, and an AGY_ERROR reduction
// that empties it yields agyErrorWithheld, so a caller cannot report "no stderr
// output" or a dangling prefix for stderr that had content.
//
// classify is the unreduced tail, for classifyAgyError. It is empty when a startup
// error (startupErrorMarkers) begins before the tail, since the tail is then the
// rest of that error and repeats caller-chosen text without the marker that
// withoutRequestErrors looks for (issue #288). The error's start is looked for in
// the lookback below and, when that does not reach the start of the file, in the
// file's head. It leaves out only the tail's first line when that is the rest of an
// unknown-agent or unknown-conversation error (issue #289), since other lines may
// follow one.
//
// It reads agyErrorLookback bytes more than the window to find where the window's
// first line (and preceding line) starts. A file of exactly that many bytes plus
// the window is treated as not reaching its start, so its first line, if cut, is
// kept (see copyWindow).
func readStderrCopy(dir string) (shown, classify string, err error) {
	const n = errTailBytes + agyErrorLookback
	b, err := tailFile(jobstore.ErrPath(dir), n)
	if err != nil {
		return "", "", err
	}
	window, head := copyWindow(b, int64(len(b)) < n)
	raw := trimStderrTail(window)
	shown, classify = raw, raw
	begins := startupErrorIndex(b)
	if begins >= 0 && begins < len(b)-len(window) || int64(len(b)) == n && headHoldsStartupError(dir) {
		classify = "" // the window is the rest of that error
	}
	switch head {
	case copyHeadAgyError:
		// Drop the cut AGY_ERROR fragment through its newline (all of it when
		// there is none).
		_, shown, _ = strings.Cut(raw, "\n")
		if shown == "" && raw != "" {
			return agyErrorWithheld, classify, nil
		}
	case copyHeadSignInURL:
		// Drop the sign-in URL line (or its cut tail) through its newline, along
		// with any orphaned leading blank line agy prints right after the URL.
		_, shown, _ = strings.Cut(raw, "\n")
		shown = strings.TrimLeft(shown, "\r\n")
		if shown == "" && raw != "" {
			return signInURLWithheld, classify, nil
		}
	case copyHeadUnknownName:
		// Only the cut line goes: a quota wall on a later line still classifies.
		_, classify, _ = strings.Cut(classify, "\n")
	case copyHeadNone, copyHeadSignInPrompt:
		// No head line dropped before redactSignInURLLines.
	}
	var droppedAfterHead bool
	shown, droppedAfterHead = stripSignInURLLines(shown, head == copyHeadSignInPrompt)
	if droppedAfterHead && raw != "" && (raw[0] == '\n' || raw[0] == '\r') {
		// The window opened on the prompt line's \r or \n terminator and the
		// following URL line was dropped; trim the leftover leading terminators and
		// agy's post-URL blank line.
		shown = strings.TrimLeft(shown, "\r\n")
	}
	if shown == "" && raw != "" {
		return signInURLWithheld, classify, nil
	}
	shown = redactAgyErrorLines(shown)
	if shown == "" && raw != "" {
		shown = agyErrorWithheld
	}
	return shown, classify, nil
}

// stderrNotices is what a terminal job's captured stderr says about how agy
// ended the run. Every field comes from ONE read of the bounded stderr tail:
// backgroundAborted from the whole backgroundMarkerScanBytes window, the other two
// from its last errTailBytes (the window errorSummary reports, before its AGY_ERROR
// reduction; signInRequired also checks copyWindow so a sign-in prompt or URL
// cut by the errTailBytes boundary stays aligned with readStderrCopy, issue #228).
// An unreadable stderr yields the zero value, which leaves the derived state
// untouched rather than guessing a failure.
type stderrNotices struct {
	backgroundAborted bool // agy killed outstanding background shell tasks at exit (issue #173)
	printTimeout      bool // agy's own --print-timeout expired with the turn in progress
	signInRequired    bool // agy reported it needs a sign-in (issues #214, #228)
}

func readStderrNotices(dir string) stderrNotices {
	raw, err := tailFile(jobstore.ErrPath(dir), backgroundMarkerScanBytes)
	if err != nil {
		return stderrNotices{}
	}
	window, head := copyWindow(raw, int64(len(raw)) < backgroundMarkerScanBytes)
	tail := trimStderrTail(window)
	return stderrNotices{
		backgroundAborted: matchesBackgroundAbort(raw),
		printTimeout:      matchesPrintTimeout(tail),
		signInRequired:    matchesSignInRequired(tail) || head == copyHeadSignInPrompt || head == copyHeadSignInURL,
	}
}

// markSignInRequired flags an agy_error run whose own output says agy needs a
// sign-in (issues #214, #228), from the payload's error text or the captured
// stderr. It sets only SignInRequired: State, FailureReason, Error and Result
// stay as classified, so a caller branching on failure_reason sees no change.
// It runs after applyAgyError so that a quota promotion wins, and the agy_error
// gate keeps the flag off every other failure reason. The payload is checked
// first so a hit there skips the stderr read.
func markSignInRequired(dir string, st Status, payloadErr string) Status {
	if st.FailureReason != ReasonAgyError {
		return st
	}
	if matchesSignInRequired(payloadErr) || readStderrNotices(dir).signInRequired {
		st.SignInRequired = true
	}
	return st
}

// refineAgyError refines a status already classified from agy's message. Both
// paths that report agy's own failure go through it, so they cannot drift.
//
// The order matters. agy's structured stderr line supplies the retryable verdict
// and can promote the reason to quota_exhausted (issue #183). A print-timeout
// expiry arrives as an ERROR payload: from agy 1.5.0 it names itself in
// finished_reason (markFinishedPrintTimeout), before agy 1.1.28 it did not
// (markLegacyPrintTimeout, issue #192). The sign-in check (issues #214, #228)
// comes last, because it flags only an agy_error that is still one after the
// steps above.
func refineAgyError(dir string, meta jobstore.Meta, st Status, res streamjson.Result) Status {
	st = applyAgyError(dir, st)
	st = markFinishedPrintTimeout(dir, st, res)
	st = markLegacyPrintTimeout(meta, st, res)
	return markSignInRequired(dir, st, res.Error)
}

// isUnknownConversation reports whether agy's payload says it has no conversation
// with the id the run asked to continue (issue #285), whether the caller passed
// that id or continue_latest took it from agy's cache.
//
// MEASURED against agy 1.6.0: exit 1, an ERROR payload whose whole error is
// `conversation "<id>" not found` with the id quoted as Go's %q quotes it, and no
// AGY_ERROR line. agy fails a headless run on an unknown --conversation since
// 1.5.20; before that it started a new conversation (changelog).
//
// The error must be exactly that text around the id in meta, which only a
// continuation sets, so a fresh run or an error that merely mentions a
// conversation does not match. A miss (reworded text, or no payload) leaves the
// other advice in place.
func isUnknownConversation(meta jobstore.Meta, res streamjson.Result) bool {
	return meta.ConversationID != "" && res.Status == streamjson.StatusError &&
		res.Error == fmt.Sprintf("conversation %q not found", meta.ConversationID)
}

// lineHasAll reports whether line contains every one of phrases, ignoring case.
func lineHasAll(line string, phrases ...string) bool {
	l := strings.ToLower(line)
	for _, p := range phrases {
		if !strings.Contains(l, strings.ToLower(p)) {
			return false
		}
	}
	return true
}

// matchesPrintTimeout tests stderr text for agy's print-timeout notice. All
// three stable phrases must fall on one line, which biases toward precision as
// matchesBackgroundAbort does: a missed notice only leaves the pre-existing
// reporting in place, while a false match downgrades a finished answer. The
// duration is not matched. MEASURED against agy 1.2.9, a run given
// --print-timeout 8s exited 0 with a SUCCESS payload carrying an empty response,
// and wrote this line to stderr:
//
//	[agy] print timeout after 8s with turn in progress; returning partial output
//
// A separate run, whose background-task wait reached the deadline, printed only
// the background-abort markers and not this line. Should both ever appear, the
// background-abort check in applyCleanExitNotices runs first.
//
// MEASURED against agy 1.5.3, the same line appears on the exit-3 expiry of a
// turn in progress (with a different duration). That shape is classified from
// the payload's finished_reason, so this matcher runs only on the exit-0,
// recovered and 124 paths. The 1.5.3 background-task expiry instead prints
// "[agy] print timeout after 25s with 1 background task(s) still running;
// terminating them", which this does not match, besides the two background-abort
// markers.
func matchesPrintTimeout(stderr string) bool {
	for line := range strings.Lines(stderr) {
		if lineHasAll(line, "print timeout", "turn in progress", "partial output") {
			return true
		}
	}
	return false
}

// isSignInURLPromptLine reports whether line is agy's empty-config OAuth URL
// sign-in prompt (issue #228). Shared by matchesSignInRequired and
// redactSignInURLLines / copyWindow so detection and URL omission cannot drift.
func isSignInURLPromptLine(line string) bool {
	return lineHasAll(line, "authentication required", "visit the url to log in")
}

// isURLLine reports whether line's trimmed text starts with http:// or https://
// (case-insensitive). Used only in tandem with isSignInURLPromptLine so
// unrelated URLs in stderr are never stripped.
func isURLLine(line string) bool {
	t := strings.TrimSpace(line)
	return (len(t) >= len("https://") && strings.EqualFold(t[:len("https://")], "https://")) ||
		(len(t) >= len("http://") && strings.EqualFold(t[:len("http://")], "http://"))
}

// matchesSignInRequired reports agy's sign-in notice (issues #214, #228).
//
// The first phrase pair is MEASURED against agy 1.4.8 (with AGY_ADC_AUTH=1 on a
// host that signs in another way): exit 1, stderr carries
// "Error: authentication required. Run 'agy' to log in.", and its ERROR payload
// carries only "authentication failed or timed out".
//
// The second pair (isSignInURLPromptLine) is MEASURED against agy 1.4.8 and
// 1.5.16 (empty config directory, no stored sign-in): agy prints
// "Authentication required. Please visit the URL to log in:" followed by an
// indented OAuth URL line, waits 60s ("Waiting for authentication (timeout
// 60s)..."), and exits 1 with an ERROR payload carrying "authentication failed
// or timed out" and finished_reason "error" (issue #228).
//
// The third pair is quoted from agy's changelog for 1.3.3 ("the agent now says
// `Authentication expired. Please log back in.`") and was NOT MEASURED, nor how
// a headless run delivers it, so it is matched in payload and stderr alike and
// a delivery as response text on a SUCCESS run stays unflagged.
//
// "authentication failed or timed out" alone is not matched because it also
// reads as a timeout. Each pair must fall on one line, so an unrelated line such
// as "MCP server github: authentication required" cannot pair with a "Run 'agy'
// to log in" or "visit the URL to log in" elsewhere in the tail. A false match
// changes only the recovery note of an already failed agy_error run that has no
// text (the sign-in advice replaces the note it would otherwise get); a miss
// leaves the earlier reporting in place.
func matchesSignInRequired(msg string) bool {
	for line := range strings.Lines(msg) {
		if lineHasAll(line, "authentication required", "run 'agy' to log in") ||
			isSignInURLPromptLine(line) ||
			lineHasAll(line, "authentication expired", "log back in") {
			return true
		}
	}
	return false
}

// schemaSuccessWithoutOutput reports a json-schema run agy marked SUCCESS that
// carried no structured_output. It is the single source of truth for that shape,
// used at both ends so they cannot drift: applyResult fails it as a generic
// ReasonAgyError, and applyCleanExitNotices lets agy's stderr notices and
// payload signals reclassify that same failure: the background-abort markers to
// background_aborted (issue #176, whose real cause is an idle background-abort,
// issue #173), the print-timeout notice or payload finished_reason to timeout,
// and non-empty denied_actions to an action-denied agy_error (issue #244). It
// is deliberately narrow: an indeterminate payload (empty status) and an
// unrecognized status both fail the StatusSuccess test and keep their agy_error
// reason, so this cannot mask an unrelated failure.
func schemaSuccessWithoutOutput(meta jobstore.Meta, res streamjson.Result) bool {
	return res.Status == streamjson.StatusSuccess &&
		len(res.StructuredOutput) == 0 &&
		argsSelectJSONSchema(meta.Args)
}

// matchesBackgroundAbort tests stderr text for BOTH of agy's background-abort
// markers. It is a heuristic, not an infallible signal: before agy 1.5.0 agy
// exits 0 either way, so its stderr is the only record of the abort. Requiring both markers biases
// toward precision, because the two failure directions are not equally costly. A
// false negative (a marker absent, or pushed out of the backgroundMarkerScanBytes
// window by verbose interleaved output) leaves the run reported as it would be
// without the markers: done, or timeout when the print-timeout notice or
// finished_reason names an expiry. A false positive downgrades a genuinely
// complete answer, so it is the one to avoid; the inference behind requiring both is that a run which finished
// its answer and merely leaked a stray background task need not also have gone
// idle waiting on it, so demanding the idle-wait line as well as the kill line
// rejects that case. That inference is not verified against agy, so even a false
// positive is made safe by markBackgroundAborted, which preserves the run's text
// (it relabels, never empties). Split out from readStderrNotices so the
// token matching is unit-testable without staging a job directory.
//
// Each marker's tokens must fall on a SINGLE line: matching them across the whole
// tail would let an unrelated line carrying one token (a stray "idle" in some
// other diagnostic) combine with a kill line to fake the idle-wait marker, which
// is the false-positive direction this heuristic exists to avoid. The grace and
// task count are still not matched, so wording variation in those stays tolerated.
//
// MEASURED against agy 1.2.7 (issue #173): the err file carried only agy's own
// control lines, not the background command's output, ending with
//
//	root agent idle; waiting up to 5s for 2 background task(s)
//	terminating 2 background task(s) on exit
//
// so both marker lines fall in the scanned window, and only the stable tokens are
// matched, not the variable grace or count. Re-MEASURED against agy 1.2.9, where
// the wait runs to the --print-timeout deadline (capped at 30 minutes per agy's
// changelog): a background task that outlived a 60s budget produced the same
// two lines (the first reading "waiting up to 1m0s"), and one that finished in
// time left only the idle-wait line, which on its own does not match. Re-MEASURED
// against agy 1.5.3, where such a run exits 3 with an ERROR payload: both marker
// lines still print, ahead of the print-timeout, error and AGY_ERROR lines. A run
// whose background commands became daemon tasks (MEASURED against agy 1.5.3, four
// sleeps) printed only "terminating 4 daemon task(s) on exit", which matches
// neither marker: the run exited 0 with SUCCESS and no finished_reason, and is
// reported done, since agy cut no wait short (changelog, 1.2.9: daemon processes
// terminate when a headless run ends).
func matchesBackgroundAbort(stderr string) bool {
	var idleWaiting, killedAtExit bool
	for line := range strings.Lines(stderr) {
		if lineHasAll(line, "idle", "background task") {
			idleWaiting = true
		}
		if lineHasAll(line, "terminating", "background task", "on exit") {
			killedAtExit = true
		}
	}
	return idleWaiting && killedAtExit
}

// reportedWaitScanBytes is how much stderr readReportedWait reads past the last
// recorded step, as much as backgroundMarkerScanBytes allows for the same notice on a
// finished job. A notice further on is missed, which bounds a status poll however much
// stderr a run writes.
const reportedWaitScanBytes = 64 << 10

// readReportedWait returns WaitBackgroundTasks when agy's idle notice is on stderr
// past stderrOffset, the size stderr had at the last recorded step.
//
// It says what agy reported, not what agy is doing now. MEASURED against agy 1.6.0:
// nothing on stderr says that the agent resumed, and the stream reports no step after
// a background command until that command ends, so an agent woken by another task
// works unseen. The notice was not printed again when the agent went idle a second
// time with a task from the first wait still running, so that wait is missed. Other
// lines may follow the notice.
//
// All three phrases are required, which is stricter than matchesBackgroundAbort: a
// false match here would state something agy did not say.
func readReportedWait(dir string, stderrOffset *int64) string {
	if stderrOffset == nil {
		return ""
	}
	for line := range strings.Lines(readStderrAt(dir, *stderrOffset, reportedWaitScanBytes)) {
		if lineHasAll(line, "root agent idle", "waiting", "background task") {
			return WaitBackgroundTasks
		}
	}
	return ""
}

// readStderrAt returns up to n bytes of the job's stderr from offset off, or "" when
// it cannot be read.
func readStderrAt(dir string, off, n int64) string {
	f, err := os.Open(jobstore.ErrPath(dir))
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	b, _ := io.ReadAll(io.NewSectionReader(f, off, n)) // keeps what was read before an error
	return string(b)
}

// classifyAgyError maps an error message agy produced (a terminal ERROR
// payload, or the text readStderrCopy returns to classify) to a failure reason. A
// provider quota, rate-limit or AI credits wall is the one case treated as
// transient (unless agy's structured line marks it not retryable) and is told apart
// as ReasonQuotaExhausted; everything else agy reports is ReasonAgyError.
// applyAgyError may then promote the result to ReasonQuotaExhausted from agy's
// structured status; it never demotes.
//
// It is only ever called on the branches that would otherwise be a flat
// ReasonAgyError, so it never has to name the structural reasons (timeout,
// spawn-fail, interrupted) that their own branches already know.
func classifyAgyError(msg string) string {
	if isQuotaError(withoutRequestErrors(msg)) {
		return ReasonQuotaExhausted
	}
	return ReasonAgyError
}

// startupErrorMarkers open the errors agy prints when it refuses a json_schema or
// a model before any model call (issue #288). MEASURED against agy 1.6.0: each
// repeats caller-chosen text both quoted and bare, on the same line and on later
// ones (the failing property paths of a schema, a newline in the model name, the
// `Available models:` list), and the run ends there with exit 1. The schema error
// is on stderr alone, the model error in the payload as well.
var startupErrorMarkers = []string{"invalid --json-schema: ", "invalid model selection (--model "}

// startupErrorIndex returns where the first startup error in s begins, or -1.
func startupErrorIndex(s string) int {
	first := -1
	for _, marker := range startupErrorMarkers {
		if i := strings.Index(s, marker); i >= 0 && (first < 0 || i < first) {
			first = i
		}
	}
	return first
}

// headHoldsStartupError reports whether a startup error begins in the first
// errTailBytes of the job's stderr. agy writes such an error first (MEASURED against
// agy 1.6.0), and its length has no bound: a 10 KB schema with a wrong type on every
// field made it 87 KB long. A head that cannot be read counts as holding none.
func headHoldsStartupError(dir string) bool {
	return startupErrorIndex(readStderrAt(dir, 0, errTailBytes)) >= 0
}

// withoutRequestErrors drops the parts of msg where agy refuses a value the caller
// chose, so the quota check does not read the names in them. Otherwise a quota word
// there would turn a typo into ReasonQuotaExhausted, telling the caller to wait for
// a reset that never comes. Reworded text stops being excluded, which is never a
// new match.
//
// A startup error (startupErrorMarkers) is the last thing agy writes, so it is
// dropped through the end of msg; what comes before it is kept. One that begins
// before the stderr tail is dropped by readStderrCopy.
//
// The unknown-agent and unknown-conversation errors are dropped line by line, and
// whole even when the name in one holds a startup error marker. One that the stderr
// tail cuts is dropped by readStderrCopy.
//
// The unknown-agent error lists the available agents, so an agent called
// quota-watcher is enough. MEASURED against agy 1.4.6 with four agents configured:
// the payload error is one line, `unknown agent "<name>" (available: <agents>)`,
// and the stderr line is `error: ` followed by that text; errorSummary prefixes
// `exit 1: `. agy has failed an unknown --agent this way since 1.3.4 (changelog);
// an older agy runs its default agent (changelog).
//
// The unknown-conversation error quotes the requested id (issue #285), in the shape
// isUnknownConversation records. MEASURED against agy 1.6.0 with the id
// quota-review.
func withoutRequestErrors(msg string) string {
	var b strings.Builder
	for line := range strings.Lines(msg) {
		startup := startupErrorIndex(line)
		switch {
		case isUnknownNameLine(line):
			// Dropped whole, also when the name itself holds a startup marker.
		case startup >= 0:
			b.WriteString(line[:startup])
		default:
			b.WriteString(line)
		}
		if startup >= 0 {
			break
		}
	}
	return b.String()
}

// isUnknownNameLine reports agy's unknown-agent or unknown-conversation error, in
// the shapes withoutRequestErrors records.
func isUnknownNameLine(line string) bool {
	return lineHasAll(line, `unknown agent "`, "(available:") || lineHasAll(line, `conversation "`, `" not found`)
}

// isQuotaError reports whether an error message describes a provider quota or
// rate-limit wall, or agy's AI credits wall (plan quota used up and too few AI
// credits to cover the request): a condition that waiting for the quota to reset
// can clear, distinct from a hard failure. agy relays the provider's own wording
// (observed as "Individual
// quota reached. Please upgrade your subscription to increase your limits.
// Resets in 21m50s."), which agy-mcp does not control, so the match is a
// case-insensitive scan for the phrases that wording and the common provider
// spellings (including gRPC RESOURCE_EXHAUSTED and HTTP 429) use.
//
// The match is a substring heuristic, so it is not exact in either direction.
// The two directions are not equally safe. A provider phrasing none of these
// catch falls back to ReasonAgyError: a real quota wall then reads as a generic
// error, which still tells the truth and only loses the retryable hint. The
// dangerous direction is the reverse, a hard error whose text merely contains one
// of these words being called retryable, because the caller is then told to wait
// for a reset that never comes. The one common collision, EDQUOT's "disk quota
// exceeded", is excluded outright; other collisions (a local "resource exhausted"
// from an OOM, say) remain a small accepted risk, since agy surfaces provider
// wording far more often than raw OS errors. So this does not claim to never
// mislabel a hard error, only to bias toward under-matching and to rule out the
// one hard-error phrase seen in practice.
func isQuotaError(msg string) bool {
	l := strings.ToLower(msg)
	// "disk quota exceeded" (EDQUOT) is a hard OS storage error that contains
	// "quota" but never clears on its own, so it must never read as retryable. The
	// exclusion is scoped to the "quota" token alone, not the whole function, so a
	// message that somehow carried both "disk quota" and a genuine rate-limit
	// signal still classifies as retryable off that other signal.
	quota := strings.Contains(l, "quota") && !strings.Contains(l, "disk quota")
	return quota ||
		strings.Contains(l, "rate limit") ||
		strings.Contains(l, "rate-limit") ||
		// "http 429", not a bare "429": the status line is a strong rate-limit
		// signal, while the lone number would collide with any offset, id or count.
		strings.Contains(l, "http 429") ||
		strings.Contains(l, "resource exhausted") ||
		strings.Contains(l, "resource_exhausted") ||
		strings.Contains(l, "resourceexhausted") ||
		strings.Contains(l, "too many requests") ||
		matchesCreditsWall(msg)
}

// matchesCreditsWall reports agy's AI credits wall (issue #202). The wording,
// "Your AI credits balance is too low to continue.", is quoted from agy's
// changelog for 1.2.15, which says it is shown once the plan quota is used up and
// the AI credits balance cannot cover a request; it was NOT MEASURED. How a
// headless stream-json run delivers it is not measured either, so it is matched
// wherever classifyAgyError already looks, and a delivery as a SUCCESS response
// stays unclassified.
//
// Both phrases must fall on one line, as matchesPrintTimeout requires of its
// phrases, so a stray "AI credits balance" and an unrelated "too low" on
// different lines of a stderr tail cannot pair up. "ai" is required before
// "credits balance" to keep the match to agy's own wording: a low prepaid or
// application credits balance is not a plan quota wall, so it must not read as
// retryable.
func matchesCreditsWall(msg string) bool {
	for line := range strings.Lines(msg) {
		if lineHasAll(line, "ai credits balance", "too low") {
			return true
		}
	}
	return false
}

// errorSummary summarizes a non-zero exit for which no error message came from a
// result payload: either agy left no payload, or the payload's Error was empty.
// It distinguishes three stderr outcomes, kept distinct because a caller reading
// only this string cannot otherwise tell them apart: stderr had content, stderr
// was empty or absent, or stderr could not be read at all.
//
// msg is what Status.Error carries: the stderr tail with each sign-in OAuth URL
// line omitted (issue #228) and each AGY_ERROR line reduced to its canonical
// status or dropped (issue #205). classifyMsg is the same summary built from
// readStderrCopy's classify text, for classifyAgyError, so redaction cannot change
// a failure_reason.
func errorSummary(dir string, code int) (msg, classifyMsg string) {
	shown, classify, err := readStderrCopy(dir)
	if err != nil {
		// The stderr file exists but cannot be read; say so rather than implying
		// the run produced no error output.
		msg = fmt.Sprintf("exit %d: <stderr unavailable: %v>", code, err)
		return msg, msg
	}
	if shown == "" {
		// A readable but empty stderr. Naming it beats the dangling "exit N:" that
		// trimming a colon with nothing after it used to leave behind, which read
		// as a truncated message rather than as an absence of one.
		msg = fmt.Sprintf("exit %d (no stderr output)", code)
		return msg, msg
	}
	prefix := "exit " + strconv.Itoa(code) + ": "
	return prefix + shown, prefix + classify
}

// spawnFailMessage explains a 127 exit. The supervisor writes 127 both when it
// could not exec agy (the intended meaning) and when agy itself exits 127, so it
// names both causes and appends the stderr tail, with sign-in OAuth URL lines
// omitted and AGY_ERROR lines reduced as errorSummary does, instead of masking it.
func spawnFailMessage(dir string) string {
	msg := "agy exited 127: the supervisor could not exec the agy binary (check the configured agy path), or agy itself exited 127"
	shown, _, err := readStderrCopy(dir)
	switch {
	case err != nil:
		// The stderr file exists but cannot be read; name it, as errorSummary does,
		// rather than silently dropping it.
		msg += fmt.Sprintf("; stderr unavailable: %v", err)
	case shown != "":
		msg += "; stderr: " + shown
	}
	return msg
}
