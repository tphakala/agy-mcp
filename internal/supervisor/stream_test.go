package supervisor

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
)

// consume runs the stream through consumeStream against a fresh job dir and
// returns the dir, an out buffer standing in for the job's out file, and the
// outcome.
func consume(t *testing.T, stream string) (dir string, out *bytes.Buffer, oc streamOutcome) {
	t.Helper()
	dir = t.TempDir()
	out = &bytes.Buffer{}
	oc = consumeStream(dir, strings.NewReader(stream), out, nil)
	return dir, out, oc
}

func readProgress(t *testing.T, dir string) jobstore.Progress {
	t.Helper()
	p, ok := jobstore.ReadProgressDir(dir)
	if !ok {
		t.Fatal("progress file missing or undecodable")
	}
	return p
}

const goodStream = `{"event":"init","conversation_id":"c-1","init":{"cwd":"/tmp/x"}}
{"event":"step_update","step_update":{"step_index":0,"state":"DONE","step_type":"user_input"}}
{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"the answer"}}
{"event":"result","result":{"conversation_id":"c-1","status":"SUCCESS","response":"the answer","num_turns":1,"usage":{"total_tokens":42}}}
`

func TestConsumeStreamHappyPath(t *testing.T) {
	dir, out, oc := consume(t, goodStream)

	if oc.result == nil || oc.result.Response != "the answer" {
		t.Fatalf("result = %+v", oc.result)
	}
	if oc.malformed != 0 {
		t.Fatalf("malformed = %d", oc.malformed)
	}
	if got := out.String(); got != "the answer" {
		t.Fatalf("out = %q, want only the agent_response deltas", got)
	}
	// The progress file must name the conversation and the step reached, which is
	// what makes both readable while the job is still running.
	p := readProgress(t, dir)
	if p.ConversationID != "c-1" || p.StepIndex != 1 || p.StepType != streamjson.StepTypeAgentResponse {
		t.Fatalf("progress = %+v", p)
	}
	if p.UpdatedAt.IsZero() {
		t.Fatal("progress must carry a timestamp")
	}
}

// A run that ends right after its first step has step 0 on record: only the step type
// tells it from "no step yet", and the recovery advice depends on that (issue #300).
func TestConsumeStreamRecordsStepZero(t *testing.T) {
	dir, _, _ := consume(t, `{"event":"init","conversation_id":"c-1"}
{"event":"step_update","step_update":{"step_index":0,"state":"DONE","step_type":"user_input"}}
`)
	if p := readProgress(t, dir); p.StepIndex != 0 || p.StepType != "user_input" {
		t.Fatalf("progress = %+v, want step 0 user_input", p)
	}
}

// Only agent_response deltas make up the response. A step of any other type
// carries progress but must not be mixed into the answer.
func TestConsumeStreamOnlyAppendsAgentResponse(t *testing.T) {
	// The excluded step is placed LAST so progress records it: its text must be
	// dropped BECAUSE its type was decoded and recognised as non-agent_response,
	// not because the line failed to decode.
	stream := `{"event":"init","conversation_id":"c-1"}
{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","text_delta":"kept"}}
{"event":"step_update","step_update":{"step_index":1,"step_type":"tool_call","text_delta":"SHOULD NOT APPEAR"}}
`
	dir, out, oc := consume(t, stream)
	if got := out.String(); got != "kept" {
		t.Fatalf("out = %q, want only the agent_response text", got)
	}
	// Positive control. Without it a typo in the excluded line makes this pass for
	// the wrong reason: an undecodable line is skipped, so its text never reaches
	// out and the absence check holds vacuously.
	if oc.malformed != 0 {
		t.Fatalf("malformed = %d, want 0; a skipped line would satisfy the absence check without proving anything", oc.malformed)
	}
	// Step-recognition control. The trailing tool_call is the last step, so it is
	// what progress holds. Renaming its step_type key leaves the line decodable
	// with an empty StepType, which still excludes its text but empties this
	// assertion, so the exclusion is proven to follow from a recognised type
	// rather than from a decode failure the count above already rules out.
	if p := readProgress(t, dir); p.StepType != "tool_call" {
		t.Fatalf("progress.StepType = %q, want tool_call; the excluded step must have decoded and been recognised", p.StepType)
	}
}

// Several agent_response steps accumulate, so an interrupted multi-step run
// still yields everything the assistant said.
func TestConsumeStreamAccumulatesDeltas(t *testing.T) {
	stream := `{"event":"init","conversation_id":"c-1"}
{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","text_delta":"one "}}
{"event":"step_update","step_update":{"step_index":1,"step_type":"agent_response","text_delta":"two "}}
{"event":"step_update","step_update":{"step_index":2,"step_type":"agent_response","text_delta":"three"}}
`
	_, out, oc := consume(t, stream)
	if got := out.String(); got != "one two three" {
		t.Fatalf("out = %q", got)
	}
	if oc.result != nil {
		t.Fatal("a stream with no result event must report none")
	}
}

// agy streams one agent_response step as MANY text_delta events: successive
// ACTIVE chunks followed by a DONE tail, all sharing one step_index (the shape,
// and the measurement behind it, are recorded at consumeStream's append site in
// stream.go).
//
// This is the shape TestConsumeStreamAccumulatesDeltas does NOT cover: that one
// gives every delta a distinct step_index, so a dedup keyed on step_index keeps
// all three and passes. Here the indexes are identical, so such a dedup keeps
// one delta and drops the rest.
//
// The stream deliberately carries no result event, so out is the only place the
// text can be observed and the assertion cannot pass off the terminal payload.
func TestConsumeStreamAccumulatesChunksWithinOneStep(t *testing.T) {
	stream := `{"event":"init","conversation_id":"c-1"}
{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"chunk one "}}
{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"chunk two "}}
{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"chunk three "}}
{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"the tail"}}
`
	_, out, oc := consume(t, stream)
	const want = "chunk one chunk two chunk three the tail"
	if got := out.String(); got != want {
		t.Fatalf("out = %q, want %q; every delta of a step must be appended, ACTIVE ones included", got, want)
	}
	// Positive control: all four lines decoded, so the equality above cannot be
	// satisfied by lines that were skipped rather than accumulated.
	if oc.malformed != 0 {
		t.Fatalf("malformed = %d, want 0", oc.malformed)
	}
}

// A run cut off before its result event still leaves its conversation behind,
// which is what lets the manager report a continuable partial result. This
// fixture's cut lands mid-line, so the truncated step contributes no text: the
// line is counted as malformed rather than decoded.
func TestConsumeStreamInterruptedKeepsPartial(t *testing.T) {
	stream := `{"event":"init","conversation_id":"c-9"}
{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","text_delta":"half an ans`
	dir, out, oc := consume(t, stream)
	if oc.result != nil {
		t.Fatal("no terminal result should have been decoded")
	}
	if out.Len() != 0 {
		t.Fatalf("out = %q; a truncated line is not a decodable step", out.String())
	}
	// The count is the only observable separating "cut mid-line" from "ended
	// cleanly with no result", which the accumulates-deltas test already covers,
	// and it is what makes persist emit its skipped-lines note.
	if oc.malformed != 1 {
		t.Fatalf("malformed = %d, want 1 for the truncated tail", oc.malformed)
	}
	// The init event is no step: the recovery advice reads a recorded step as "the
	// conversation holds the prompt" (issue #300).
	if p := readProgress(t, dir); p.ConversationID != "c-9" || p.StepIndex != 0 || p.StepType != "" {
		t.Fatalf("progress = %+v, want the conversation and no step recorded before the cut", p)
	}
}

// One corrupt line is counted and skipped; the result after it still lands.
func TestConsumeStreamCountsMalformed(t *testing.T) {
	stream := `{"event":"init","conversation_id":"c-1"}
not json at all
{"event":"result","result":{"conversation_id":"c-1","status":"SUCCESS","response":"ok"}}
`
	_, _, oc := consume(t, stream)
	if oc.malformed != 1 {
		t.Fatalf("malformed = %d, want 1", oc.malformed)
	}
	if oc.result == nil || oc.result.Response != "ok" {
		t.Fatalf("the result after a corrupt line must survive: %+v", oc.result)
	}
}

func TestPersistWritesResultAndNotesMalformed(t *testing.T) {
	dir := t.TempDir()
	var errBuf bytes.Buffer
	oc := streamOutcome{
		result: &streamjson.Result{
			ConversationID: "c-1", Status: streamjson.StatusSuccess, Response: "done",
			FinishedReason: streamjson.FinishedReasonPrintTimeout,
			DeniedActions:  []streamjson.DeniedAction{{Action: "command", DisplayName: "Bash"}},
		},
		malformed: 3,
	}
	oc.persist(dir, &errBuf)

	b, rerr := jobstore.ReadResultDir(dir)
	if rerr != nil || b == nil {
		t.Fatal("result payload not written")
	}
	var res streamjson.Result
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatalf("result payload: %v", err)
	}
	if res.Response != "done" || res.ConversationID != "c-1" {
		t.Fatalf("result = %+v", res)
	}
	// result.json is the supervisor's re-marshal of the decoded result, not a copy
	// of agy's line, so a field the manager reads must survive that step.
	if res.FinishedReason != streamjson.FinishedReasonPrintTimeout {
		t.Fatalf("finished_reason = %q, want %q: persist dropped it", res.FinishedReason, streamjson.FinishedReasonPrintTimeout)
	}
	if !slices.Equal(res.DeniedActions, oc.result.DeniedActions) {
		t.Fatalf("denied_actions = %+v, want %+v: persist dropped it", res.DeniedActions, oc.result.DeniedActions)
	}
	// Skipped lines must be visible: silently dropping output would make a
	// truncated answer look complete.
	if !strings.Contains(errBuf.String(), "skipped 3 unreadable line") {
		t.Fatalf("stderr = %q, want it to report the skipped lines", errBuf.String())
	}
}

// No terminal result means no result file, which is exactly the signal the
// manager uses to mark a job's output partial.
func TestPersistWritesNoResultFileWhenNoneReached(t *testing.T) {
	dir := t.TempDir()
	var errBuf bytes.Buffer
	streamOutcome{}.persist(dir, &errBuf)

	if b, _ := jobstore.ReadResultDir(dir); b != nil {
		t.Fatal("a run with no terminal result must not write a result file")
	}
	if _, err := os.Stat(filepath.Join(dir, jobstore.ResultFile)); !os.IsNotExist(err) {
		t.Fatalf("result file should be absent, stat err = %v", err)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("stderr = %q, want nothing for a clean partial run", errBuf.String())
	}
}

// readerFunc runs a function when the stream reaches it, and yields no bytes.
type readerFunc func() error

func (f readerFunc) Read([]byte) (int, error) {
	if err := f(); err != nil {
		return 0, err
	}
	return 0, io.EOF
}

// TestConsumeStreamRecordsStderrOffset pins that each recorded step carries the size
// stderr had at that moment, so text agy wrote before the step is not read as written
// after it, and that a repeated update of one step leaves the record alone.
func TestConsumeStreamRecordsStderrOffset(t *testing.T) {
	dir := t.TempDir()
	// Write-only, as the supervisor opens it.
	errF, err := os.OpenFile(jobstore.ErrPath(dir), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = errF.Close() }()
	const notice = "root agent idle; waiting up to 4m0s for 1 background task(s)\n"
	progress := func() (offset int64, updated time.Time) {
		t.Helper()
		p := readProgress(t, dir)
		if p.StderrOffset == nil {
			t.Fatal("progress carries no stderr offset")
		}
		return *p.StderrOffset, p.UpdatedAt
	}
	var toolStepAt time.Time
	stream := io.MultiReader(
		strings.NewReader(`{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"tool"}}`+"\n"),
		readerFunc(func() error {
			var got int64
			if got, toolStepAt = progress(); got != 0 {
				t.Errorf("offset = %d after the tool step, want 0: stderr was empty", got)
			}
			_, err := errF.WriteString(notice)
			return err
		}),
		strings.NewReader(`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool"}}`+"\n"),
		readerFunc(func() error {
			if got, at := progress(); got != 0 || !at.Equal(toolStepAt) {
				t.Errorf("progress = (%d, %v) after the same step again, want it unchanged (0, %v)", got, at, toolStepAt)
			}
			return nil
		}),
		strings.NewReader(`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"agent_response"}}`+"\n"),
	)
	consumeStream(dir, stream, io.Discard, errF)
	if got, _ := progress(); got != int64(len(notice)) {
		t.Errorf("offset = %d after the next step, want %d: the notice came before it", got, len(notice))
	}

	// Unknown is not zero: zero would report a notice from before the step.
	noErrDir, _, _ := consume(t, `{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"tool"}}`+"\n")
	if p := readProgress(t, noErrDir); p.StderrOffset != nil {
		t.Errorf("offset = %d without a stderr file, want none", *p.StderrOffset)
	}
}
