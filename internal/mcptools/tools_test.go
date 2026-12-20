package mcptools

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

// TestToStartRequestRejectsExcessiveTimeout: a client timeout is validated
// positive but must also be capped, so a typo like "1000h" cannot become both
// the agy --print-timeout and a weeks-long supervisor hard-kill window.
func TestToStartRequestRejectsExcessiveTimeout(t *testing.T) {
	t.Parallel()
	_, err := runInput{Prompt: "x", Timeout: "1000h"}.toStartRequest()
	if err == nil || !strings.Contains(err.Error(), "maximum") {
		t.Fatalf("err = %v, want an excessive-timeout rejection", err)
	}
}

// TestToStartRequestTimeoutErrors covers both halves of the timeout check. A
// malformed value keeps ParseDuration's own message, which names what is wrong
// with the input; a well-formed but non-positive value gets the hint instead,
// since ParseDuration has nothing to say about it.
//
// The malformed rows take their expectation from time.ParseDuration itself
// rather than from a copy of its wording. The claim under test is "the parse
// error survives", not "the stdlib phrases it this way", and a hardcoded copy
// would fail on a stdlib reword for a reason unrelated to this package. They
// also assert the error still unwraps, which is what %w buys and what a bare
// %v would silently take away.
func TestToStartRequestTimeoutErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, timeout string
		wrapsParseErr bool
	}{
		{name: "missing unit", timeout: "10", wrapsParseErr: true},
		{name: "not a duration", timeout: "soon", wrapsParseErr: true},
		{name: "zero", timeout: "0s"},
		{name: "negative", timeout: "-5m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := runInput{Prompt: "x", Timeout: tc.timeout}.toStartRequest()
			if err == nil {
				t.Fatalf("timeout %q was accepted, want a rejection", tc.timeout)
			}
			if !strings.Contains(err.Error(), tc.timeout) {
				t.Fatalf("err = %v, want it to quote the rejected value %q", err, tc.timeout)
			}
			if !tc.wrapsParseErr {
				if !strings.Contains(err.Error(), "want a positive Go duration") {
					t.Fatalf("err = %v, want the positive-duration hint", err)
				}
				return
			}
			_, parseErr := time.ParseDuration(tc.timeout)
			if parseErr == nil {
				t.Fatalf("test input %q parses cleanly; it cannot exercise the parse-error branch", tc.timeout)
			}
			if !strings.Contains(err.Error(), parseErr.Error()) {
				t.Fatalf("err = %v, want it to carry the parse error %v", err, parseErr)
			}
			if errors.Unwrap(err) == nil {
				t.Fatalf("err = %v, want the parse error wrapped with %%w so errors.Is/As reach it", err)
			}
		})
	}
}

// TestParseWaitErrors is the table above's counterpart for the wait parameter,
// kept beside it on purpose. The two validators exist to give a caller the same
// quality of answer for wait as for timeout, and issue #88 was first fixed on
// only one of them; a change that improves one and forgets the other now fails
// here instead of shipping as an asymmetry.
func TestParseWaitErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, wait    string
		wrapsParseErr bool
	}{
		{name: "missing unit", wait: "10", wrapsParseErr: true},
		{name: "not a duration", wait: "nope", wrapsParseErr: true},
		{name: "zero", wait: "0s"},
		{name: "negative", wait: "-1s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseWait(tc.wait)
			if err == nil {
				t.Fatalf("wait %q was accepted, want a rejection", tc.wait)
			}
			if !strings.Contains(err.Error(), "invalid wait") || !strings.Contains(err.Error(), tc.wait) {
				t.Fatalf("err = %v, want it to say invalid wait and quote %q", err, tc.wait)
			}
			if !tc.wrapsParseErr {
				if !strings.Contains(err.Error(), "want a positive Go duration") {
					t.Fatalf("err = %v, want the positive-duration hint", err)
				}
				return
			}
			_, parseErr := time.ParseDuration(tc.wait)
			if parseErr == nil {
				t.Fatalf("test input %q parses cleanly; it cannot exercise the parse-error branch", tc.wait)
			}
			if !strings.Contains(err.Error(), parseErr.Error()) {
				t.Fatalf("err = %v, want it to carry the parse error %v", err, parseErr)
			}
			if errors.Unwrap(err) == nil {
				t.Fatalf("err = %v, want the parse error wrapped with %%w so errors.Is/As reach it", err)
			}
		})
	}
}

// TestParseWaitCeiling pins the inline-wait ceiling behaviour issues #177 and
// #178 depend on: an empty wait defaults to the ceiling, a larger wait clamps to
// it, a smaller wait passes through, and AGY_MCP_SYNC_WAIT_CAP overrides the
// built-in ceiling (a valid positive duration wins; anything else is ignored).
// The ceiling must stay below common MCP clients' ~120s per-call timeout so
// agy-mcp's own still-running result (carrying the job_id) reaches the caller
// before the client abandons the call.
func TestParseWaitCeiling(t *testing.T) {
	// t.Setenv forbids t.Parallel, and these cases mutate the same process env, so
	// this test and its subtests stay sequential.
	// Neutralize any ambient AGY_MCP_SYNC_WAIT_CAP so the env-agnostic subtests below
	// see the built-in ceiling; maxSyncWait treats "" as unset. The parent is
	// non-parallel, so a parent-level t.Setenv is safe and the per-subtest overrides
	// still win and restore back to "" on cleanup.
	t.Setenv(envSyncWaitCap, "")
	if syncWaitCeiling >= 120*time.Second {
		t.Fatalf("syncWaitCeiling = %v, want it safely below the ~120s MCP client per-call cap", syncWaitCeiling)
	}

	t.Run("default is the ceiling", func(t *testing.T) {
		got, err := parseWait("")
		if err != nil {
			t.Fatal(err)
		}
		if got != syncWaitCeiling {
			t.Fatalf("default wait = %v, want the ceiling %v", got, syncWaitCeiling)
		}
	})
	t.Run("over-ceiling clamps to the ceiling", func(t *testing.T) {
		got, err := parseWait("30m")
		if err != nil {
			t.Fatal(err)
		}
		if got != syncWaitCeiling {
			t.Fatalf("clamped wait = %v, want the ceiling %v", got, syncWaitCeiling)
		}
	})
	t.Run("under-ceiling passes through unchanged", func(t *testing.T) {
		got, err := parseWait("5s")
		if err != nil {
			t.Fatal(err)
		}
		if got != 5*time.Second {
			t.Fatalf("wait = %v, want 5s passed through unchanged", got)
		}
	})
	t.Run("env override raises the cap", func(t *testing.T) {
		t.Setenv(envSyncWaitCap, "3m")
		def, err := parseWait("")
		if err != nil {
			t.Fatal(err)
		}
		if def != 3*time.Minute {
			t.Fatalf("default under override = %v, want 3m", def)
		}
		// A wait the built-in ceiling would have clamped now passes: the override
		// raised the cap above it.
		got, err := parseWait("2m")
		if err != nil {
			t.Fatal(err)
		}
		if got != 2*time.Minute {
			t.Fatalf("wait under override = %v, want 2m (below the raised cap)", got)
		}
	})
	t.Run("env override lowers the cap", func(t *testing.T) {
		t.Setenv(envSyncWaitCap, "30s")
		def, err := parseWait("")
		if err != nil {
			t.Fatal(err)
		}
		if def != 30*time.Second {
			t.Fatalf("default under lowered override = %v, want 30s", def)
		}
		// A wait above the lowered cap clamps down to it.
		got, err := parseWait("60s")
		if err != nil {
			t.Fatal(err)
		}
		if got != 30*time.Second {
			t.Fatalf("wait under lowered override = %v, want it clamped to 30s", got)
		}
	})
	t.Run("invalid override is ignored", func(t *testing.T) {
		for _, bad := range []string{"nonsense", "0s", "-1s"} {
			t.Setenv(envSyncWaitCap, bad)
			got, err := parseWait("")
			if err != nil {
				t.Fatal(err)
			}
			if got != syncWaitCeiling {
				t.Fatalf("override %q: default = %v, want the built-in ceiling %v", bad, got, syncWaitCeiling)
			}
		}
	})
}

func TestToStartRequestAcceptsTimeoutAtLimit(t *testing.T) {
	req, err := runInput{Prompt: "x", Timeout: manager.MaxJobTimeout.String()}.toStartRequest()
	if err != nil || req.Timeout != manager.MaxJobTimeout {
		t.Fatalf("timeout at the limit should be accepted: req=%+v err=%v", req, err)
	}
}

// TestToStartRequestPassesJSONSchema: the json_schema input is threaded verbatim
// into the start request (agy-mcp does not parse or validate it, agy owns schema
// semantics), so buildAgyArgs can forward it as --json-schema. A dropped field
// here would silently ignore a caller's schema request.
func TestToStartRequestPassesJSONSchema(t *testing.T) {
	t.Parallel()
	const schema = `{"type":"object","required":["verdict"]}`
	req, err := runInput{Prompt: "x", JSONSchema: schema}.toStartRequest()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.JSONSchema != schema {
		t.Fatalf("JSONSchema = %q, want it threaded through unchanged as %q", req.JSONSchema, schema)
	}
}

func TestToStartRequestPassesIdempotencyKey(t *testing.T) {
	t.Parallel()
	const key = "retry-123"
	req, err := runInput{Prompt: "x", IdempotencyKey: key}.toStartRequest()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.IdempotencyKey != key {
		t.Fatalf("IdempotencyKey = %q, want %q", req.IdempotencyKey, key)
	}
}

// TestToStartRequestPassesRunOptions: the effort/mode/agent/sandbox inputs are
// threaded into the start request so buildAgyArgs can forward them to agy. A
// dropped field here would silently ignore a caller's run-shaping request.
func TestToStartRequestPassesRunOptions(t *testing.T) {
	t.Parallel()
	req, err := runInput{Prompt: "x", Effort: "high", Mode: "accept-edits", Agent: "reviewer", Sandbox: true}.toStartRequest()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.Effort != "high" {
		t.Errorf("Effort = %q, want high", req.Effort)
	}
	if req.Mode != "accept-edits" {
		t.Errorf("Mode = %q, want accept-edits", req.Mode)
	}
	if req.Agent != "reviewer" {
		t.Errorf("Agent = %q, want reviewer", req.Agent)
	}
	if !req.Sandbox {
		t.Errorf("Sandbox = %v, want true", req.Sandbox)
	}
}

// TestToStartRequestPassesModel: model is threaded into the start request
// verbatim, where the manager reduces it (a whole `agy models` row becomes its id)
// and buildAgyArgs forwards it as --model. This layer deliberately does not
// validate or rewrite it, since agy owns the model namespace and the reduction
// has to sit below the AGY_MCP_DEFAULT_MODEL fallback to cover that too.
//
// It completes the pass-through family above: model was the one run option with no
// test here, so dropping `Model: in.Model` from toStartRequest left every test in
// the repo green while silently ignoring a caller's model choice.
func TestToStartRequestPassesModel(t *testing.T) {
	t.Parallel()
	req, err := runInput{Prompt: "x", Model: "gemini-3.1-pro-high"}.toStartRequest()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.Model != "gemini-3.1-pro-high" {
		t.Errorf("Model = %q, want it threaded through unchanged", req.Model)
	}
}

// TestToStartRequestValidatesMode: accept-edits (or empty, meaning omit the flag)
// is the only mode accepted. plan gets a dedicated refusal that names the cause
// (issue #219); any other value is rejected with a message quoting it. Validation
// is exact, so a wrong case is rejected, not folded into plan.
func TestToStartRequestValidatesMode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode string
		wantIn     []string // non-empty means the mode must be rejected with these substrings
	}{
		{name: "empty is ok", mode: ""},
		{name: "accept-edits ok", mode: "accept-edits"},
		{name: "plan refused", mode: "plan", wantIn: []string{`"plan"`, "not supported", "slash command expansion"}},
		{name: "unknown rejected", mode: "planning", wantIn: []string{"planning", "accept-edits"}},
		{name: "wrong case rejected", mode: "Plan", wantIn: []string{"Plan", "accept-edits"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := runInput{Prompt: "x", Mode: tc.mode}.toStartRequest()
			if len(tc.wantIn) > 0 {
				if err == nil {
					t.Fatalf("mode %q was accepted, want a rejection", tc.mode)
				}
				for _, want := range tc.wantIn {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("err = %v, want it to contain %q", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("mode %q was rejected, want accepted: %v", tc.mode, err)
			}
			if req.Mode != tc.mode {
				t.Fatalf("Mode = %q, want %q", req.Mode, tc.mode)
			}
		})
	}
}

// TestToStartRequestProjectRules: project_rules defaults to true, so an omitted
// value and an explicit true both keep project rules on, and only an explicit
// false sets SkipProjectRules. An isolated run has no workspace, so any explicit
// project_rules value is refused with it (only this layer can tell an explicit
// true from an omitted value), and isolated alone maps through.
func TestToStartRequestProjectRules(t *testing.T) {
	t.Parallel()
	on, off := true, false
	for _, tc := range []struct {
		name     string
		in       *bool
		isolated bool
		skip     bool
		wantErr  bool
	}{
		{name: "omitted", in: nil, skip: false},
		{name: "true", in: &on, skip: false},
		{name: "false", in: &off, skip: true},
		{name: "isolated alone", in: nil, isolated: true},
		{name: "isolated with true", in: &on, isolated: true, wantErr: true},
		{name: "isolated with false", in: &off, isolated: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := runInput{Prompt: "x", ProjectRules: tc.in, Isolated: tc.isolated}.toStartRequest()
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "project_rules") || !strings.Contains(err.Error(), "isolated") {
					t.Fatalf("err = %v, want a refusal naming project_rules and isolated", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("toStartRequest: %v", err)
			}
			if req.SkipProjectRules != tc.skip {
				t.Fatalf("SkipProjectRules = %v, want %v", req.SkipProjectRules, tc.skip)
			}
			if req.Isolated != tc.isolated {
				t.Fatalf("Isolated = %v, want %v", req.Isolated, tc.isolated)
			}
		})
	}
}

// TestToStartRequestProjectRulesWireName decodes the tool's JSON arguments, so
// the project_rules wire name is pinned on every OS.
func TestToStartRequestProjectRulesWireName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		json string
		skip bool
	}{
		{name: "project_rules false", json: `{"prompt":"x","project_rules":false}`, skip: true},
		{name: "project_rules omitted", json: `{"prompt":"x"}`, skip: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var in runInput
			if err := json.Unmarshal([]byte(tc.json), &in); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			req, err := in.toStartRequest()
			if err != nil {
				t.Fatalf("toStartRequest: %v", err)
			}
			if req.SkipProjectRules != tc.skip {
				t.Fatalf("SkipProjectRules = %v, want %v", req.SkipProjectRules, tc.skip)
			}
		})
	}
}

// TestToStartRequestValidatesEffort: effort is validated against the levels this server accepts (low, medium, high, xhigh),
// so a bad value must fail fast at the tool boundary with a message that quotes
// the bad value and names the accepted values, rather than reaching agy. An empty
// effort is valid and means "omit the flag". Validation is exact, so a wrong case
// is rejected.
func TestToStartRequestValidatesEffort(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, effort string
		wantErr      bool
	}{
		{name: "empty is ok", effort: "", wantErr: false},
		{name: "low ok", effort: "low", wantErr: false},
		{name: "medium ok", effort: "medium", wantErr: false},
		{name: "high ok", effort: "high", wantErr: false},
		{name: "xhigh ok", effort: "xhigh", wantErr: false},
		{name: "max rejected", effort: "max", wantErr: true},
		{name: "unknown rejected", effort: "maximum", wantErr: true},
		{name: "wrong case rejected", effort: "High", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := runInput{Prompt: "x", Effort: tc.effort}.toStartRequest()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("effort %q was accepted, want a rejection", tc.effort)
				}
				for _, want := range append([]string{tc.effort}, agyEfforts...) {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("err = %v, want it to contain %q (the bad value and every accepted level)", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("effort %q was rejected, want accepted: %v", tc.effort, err)
			}
			if req.Effort != tc.effort {
				t.Fatalf("Effort = %q, want %q", req.Effort, tc.effort)
			}
		})
	}
}

// TestStatusOutputEchoesModelAndAgyVersion: toStatusOutput echoes the resolved
// model onto the wire (issue #138 item 2) and the agy version recorded at job
// start (issue #274), and omits each key entirely when it is empty, so neither
// field becomes a required member of the generated schema (cf. #138 item 8).
func TestStatusOutputEchoesModelAndAgyVersion(t *testing.T) {
	got := toStatusOutput(manager.Status{State: manager.StateDone, Model: "gemini-3.1-pro-high", AgyVersion: "1.5.31"})
	if got.Model != "gemini-3.1-pro-high" {
		t.Errorf("Model = %q, want it echoed from the status", got.Model)
	}
	if got.AgyVersion != "1.5.31" {
		t.Errorf("AgyVersion = %q, want it echoed from the status", got.AgyVersion)
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"model":"gemini-3.1-pro-high"`) {
		t.Errorf("marshaled output missing model: %s", b)
	}
	if !strings.Contains(string(b), `"agy_version":"1.5.31"`) {
		t.Errorf("marshaled output missing agy_version: %s", b)
	}
	b2, err := json.Marshal(toStatusOutput(manager.Status{State: manager.StateDone}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b2), `"model"`) {
		t.Errorf("an empty model must be omitted from the wire, got: %s", b2)
	}
	if strings.Contains(string(b2), `"agy_version"`) {
		t.Errorf("an empty agy_version must be omitted from the wire, got: %s", b2)
	}
}

// TestStatusOutputRecoveryHint: toStatusOutput sets the recovery hint only when a
// run ended terminally with no text to offer but a conversation worth continuing,
// the timeout/cancel-before-any-output case from issue #151. A run that produced
// text (even a partial one), has no conversation_id, is still running, or finished
// successfully gets no hint, and the omitempty key is absent from the wire then.
func TestStatusOutputRecoveryHint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		st       manager.Status
		wantHint bool
	}{
		{"timeout kill, no text, has conversation", manager.Status{State: manager.StateFailed, ConversationID: "c1"}, true},
		// A timeout, whether agy-mcp's hard kill or agy's own --print-timeout, gets
		// the generic hint when it produced no text, as markPrintTimeout's doc promises.
		{"timeout reason, no text, has conversation", manager.Status{State: manager.StateFailed, FailureReason: manager.ReasonTimeout, ConversationID: "c1"}, true},
		{"cancel before any output", manager.Status{State: manager.StateCancelled, ConversationID: "c1"}, true},
		{"failed but no conversation to continue", manager.Status{State: manager.StateFailed}, false},
		{"failed with a partial result already offered", manager.Status{State: manager.StateFailed, ConversationID: "c1", Result: "as far as I got", Partial: true}, false},
		{"done and successful needs no recovery", manager.Status{State: manager.StateDone, ConversationID: "c1"}, false},
		{"running is not terminal", manager.Status{State: manager.StateRunning, ConversationID: "c1"}, false},
		// A background-aborted run whose narration came back empty still gets NO
		// generic recovery hint: its Error carries the correct foreground advice, and
		// the generic "continue this thread" hint would contradict it (issue #173).
		{"background-aborted with empty narration is excluded", manager.Status{State: manager.StateFailed, FailureReason: manager.ReasonBackgroundAborted, ConversationID: "c1"}, false},
		// A run failed because agy refused tool actions (denied_actions) also gets
		// NO generic recovery hint: its Error already names the refused actions and
		// advises adjusting the prompt or permission policy (issue #244).
		{"action-denied with empty output is excluded", manager.Status{State: manager.StateFailed, FailureReason: manager.ReasonAgyError, ActionDenied: true, ConversationID: "c1"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := toStatusOutput(tt.st)
			if (got.Recovery != "") != tt.wantHint {
				t.Errorf("Recovery = %q, want hint present = %v", got.Recovery, tt.wantHint)
			}
			if tt.wantHint && !strings.Contains(got.Recovery, "conversation_id") {
				t.Errorf("a recovery hint must tell the caller to reuse conversation_id, got %q", got.Recovery)
			}
			b, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), `"recovery"`) != tt.wantHint {
				t.Errorf("recovery key on wire = %v, want %v: %s", strings.Contains(string(b), `"recovery"`), tt.wantHint, b)
			}
		})
	}
}

// TestStatusOutputRecoverySignIn: a sign-in failure (issue #214) gets its own
// recovery note, given even without a conversation, naming the sign-in on the
// server host first and the conversation_id only as a follow-up. A run that
// produced text gets none, whatever the flag says.
func TestStatusOutputRecoverySignIn(t *testing.T) {
	t.Parallel()
	signIn := func(mut func(*manager.Status)) manager.Status {
		st := manager.Status{State: manager.StateFailed, FailureReason: manager.ReasonAgyError, SignInRequired: true}
		if mut != nil {
			mut(&st)
		}
		return st
	}
	t.Run("no conversation says to sign in and retry the run", func(t *testing.T) {
		t.Parallel()
		got := toStatusOutput(signIn(nil)).Recovery
		if !strings.Contains(got, "not signed in") || !strings.Contains(got, "AGY_ADC_AUTH") || !strings.Contains(got, "retry the run") || strings.Contains(got, "conversation_id") {
			t.Errorf("Recovery = %q, want sign-in advice ending in retry the run, without conversation_id", got)
		}
	})
	t.Run("with a conversation the sign-in advice still comes first", func(t *testing.T) {
		t.Parallel()
		got := toStatusOutput(signIn(func(s *manager.Status) { s.ConversationID, s.StepIndex = "c1", new(0) })).Recovery
		if !strings.Contains(got, "not signed in") || !strings.HasSuffix(got, " Then start a fresh agy_run with this conversation_id to continue the thread.") {
			t.Errorf("Recovery = %q, want sign-in advice then the conversation_id continuation", got)
		}
	})
	t.Run("recovered text means no recovery note", func(t *testing.T) {
		t.Parallel()
		got := toStatusOutput(signIn(func(s *manager.Status) { s.Result, s.Partial = "as far as I got", true })).Recovery
		if got != "" {
			t.Errorf("Recovery = %q, want none when a result was recovered", got)
		}
	})
	t.Run("a retryable=false verdict does not hide the sign-in advice", func(t *testing.T) {
		t.Parallel()
		got := toStatusOutput(signIn(func(s *manager.Status) { s.Retryable = new(false) })).Recovery
		if !strings.Contains(got, "not signed in") {
			t.Errorf("Recovery = %q, want sign-in advice despite retryable=false", got)
		}
	})
}

// TestStatusOutputRecoverySpawnFailed: a continuation whose agy could not be
// started fails the same way when it is sent again, so the note says to fix the
// cause before it names the continuation (issue #299).
func TestStatusOutputRecoverySpawnFailed(t *testing.T) {
	t.Parallel()
	st := manager.Status{State: manager.StateFailed, FailureReason: manager.ReasonSpawnFailed, ConversationID: "c1"}
	got := toStatusOutput(st).Recovery
	fix := strings.Index(got, "Fix the cause named in error")
	resume := strings.Index(got, "with this conversation_id")
	if fix < 0 || resume < fix {
		t.Errorf("Recovery = %q, want fixing the cause first, then continuing the conversation", got)
	}
	// agy never received the prompt, so a bare "continue" would drop the task.
	if !strings.Contains(got, "send the prompt again") || strings.Contains(got, "continue the thread") {
		t.Errorf("Recovery = %q, want it to say the prompt must be sent again", got)
	}

	st.ConversationID = ""
	if got := toStatusOutput(st).Recovery; got != "" {
		t.Errorf("Recovery = %q, want none without a conversation to continue", got)
	}
}

// TestStatusOutputRecoveryUnknownConversation: a run that asked for a conversation
// agy does not have (issue #285) is told to start fresh, not to continue the id
// that just failed, whatever else the status reports. Like every note, it is
// absent when text was recovered.
func TestStatusOutputRecoveryUnknownConversation(t *testing.T) {
	t.Parallel()
	for name, st := range map[string]manager.Status{
		"agy_error":   {State: manager.StateFailed, FailureReason: manager.ReasonAgyError},
		"sign-in too": {State: manager.StateFailed, FailureReason: manager.ReasonAgyError, SignInRequired: true},
		"quota wall":  {State: manager.StateFailed, FailureReason: manager.ReasonQuotaExhausted},
		"timeout":     {State: manager.StateFailed, FailureReason: manager.ReasonTimeout},
		"cancelled":   {State: manager.StateCancelled},
	} {
		st.ConversationID, st.UnknownConversation = "c1", true
		got := toStatusOutput(st).Recovery
		if !strings.Contains(got, "neither conversation_id nor continue_latest") || strings.Contains(got, "to continue the thread") {
			t.Errorf("%s: Recovery = %q, want advice to start fresh without continuing the conversation", name, got)
		}
	}
	st := manager.Status{
		State: manager.StateFailed, FailureReason: manager.ReasonAgyError, ConversationID: "c1", UnknownConversation: true,
		Result: "as far as I got", Partial: true,
	}
	if got := toStatusOutput(st).Recovery; got != "" {
		t.Errorf("Recovery = %q, want none when a result was recovered", got)
	}
}

// TestStatusOutputFailureReason: toStatusOutput echoes FailureReason to the wire
// (omitempty, so absent unless set), and a quota wall gets its own recovery
// advice, which takes priority over the generic issue #151 hint and points the
// caller at the reset time rather than at continuing a lost thread.
func TestStatusOutputFailureReason(t *testing.T) {
	t.Parallel()

	// The reason is echoed verbatim and the omitempty key is absent when unset.
	failed := toStatusOutput(manager.Status{State: manager.StateFailed, FailureReason: manager.ReasonAgyError, Error: "model unavailable"})
	if failed.FailureReason != manager.ReasonAgyError {
		t.Errorf("FailureReason = %q, want %q", failed.FailureReason, manager.ReasonAgyError)
	}
	done, err := json.Marshal(toStatusOutput(manager.Status{State: manager.StateDone}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(done), `"failure_reason"`) {
		t.Errorf("failure_reason key must be absent on a clean done: %s", done)
	}

	// Quota recovery: present, names the transient/reset nature, and reuses the
	// conversation when one exists.
	withConv := toStatusOutput(manager.Status{
		State: manager.StateFailed, FailureReason: manager.ReasonQuotaExhausted,
		Error: "Individual quota reached. Resets in 21m50s.", ConversationID: "c1",
	})
	if withConv.Recovery == "" {
		t.Fatal("a quota wall must carry recovery advice")
	}
	if !strings.Contains(withConv.Recovery, "reset") {
		t.Errorf("quota recovery should point at the reset, got %q", withConv.Recovery)
	}
	if !strings.Contains(withConv.Recovery, "conversation_id") {
		t.Errorf("quota recovery with a conversation should tell the caller to reuse it, got %q", withConv.Recovery)
	}

	// A quota wall with no conversation still gets advice (wait then retry the
	// run), where the generic issue #151 hint would have stayed silent.
	noConv := toStatusOutput(manager.Status{
		State: manager.StateFailed, FailureReason: manager.ReasonQuotaExhausted,
		Error: "Individual quota reached. Resets in 21m50s.",
	})
	if noConv.Recovery == "" {
		t.Error("a quota wall must carry recovery advice even without a conversation_id")
	}

	// A quota wall that DID stream partial text keeps the Recovery invariant:
	// recovery is present only when there is no result, so a caller can read its
	// presence as "no usable result". The partial text is in Result, and
	// failure_reason still signals the transient wall. Before the guard, this job
	// shape flipped recovery from absent to present (a regression).
	withText := toStatusOutput(manager.Status{
		State: manager.StateFailed, FailureReason: manager.ReasonQuotaExhausted,
		Error:  "Individual quota reached. Resets in 21m50s.",
		Result: "partial analysis", ConversationID: "c1",
	})
	if withText.Recovery != "" {
		t.Errorf("a quota wall carrying partial text must not set recovery (result already holds the text), got %q", withText.Recovery)
	}
	if withText.Result != "partial analysis" {
		t.Errorf("partial text must be preserved in result, got %q", withText.Result)
	}
	if withText.FailureReason != manager.ReasonQuotaExhausted {
		t.Errorf("failure_reason must still signal the quota wall even with partial text, got %q", withText.FailureReason)
	}
}

func TestToStartRequestValidatesPriority(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"", ""},
		{"normal", manager.PriorityNormal},
		{"optional", manager.PriorityOptional},
	} {
		req, err := runInput{Prompt: "p", Priority: tc.in}.toStartRequest()
		if err != nil {
			t.Fatalf("priority %q: %v", tc.in, err)
		}
		if req.Priority != tc.want {
			t.Errorf("priority %q mapped to %q, want %q", tc.in, req.Priority, tc.want)
		}
	}
	_, err := runInput{Prompt: "p", Priority: "urgent"}.toStartRequest()
	if err == nil || !strings.Contains(err.Error(), `invalid priority "urgent"`) {
		t.Fatalf("priority urgent error = %v, want an invalid priority error", err)
	}
}

func TestToQuotaOutput(t *testing.T) {
	t.Parallel()
	reset := time.Date(2026, 10, 4, 11, 32, 45, 0, time.FixedZone("x", 3*3600))
	snap := manager.QuotaSnapshot{
		CheckedAt: time.Date(2026, 10, 4, 10, 0, 0, 0, time.UTC),
		Groups: []manager.QuotaGroup{{
			Name:    "Gemini Models",
			Buckets: []manager.QuotaBucket{{ID: "5h", Name: "5h limit", Window: "5h", RemainingFraction: 0.0356, ResetTime: reset}},
		}},
	}
	weekly := manager.QuotaBucket{ID: "weekly", Name: "Weekly limit", Window: "weekly", RemainingFraction: 0.2, ResetTime: reset.Add(-24 * time.Hour)}
	levels := []manager.GroupQuota{{
		Group: snap.Groups[0], Level: manager.QuotaCritical, Remaining: 0.0356, Binding: snap.Groups[0].Buckets[0],
		Buckets: []manager.BucketQuota{
			{QuotaBucket: snap.Groups[0].Buckets[0]},
			{QuotaBucket: weekly, Refilled: true},
		},
	}}
	out := toQuotaOutput(snap, levels)
	g := out.Groups[0]
	if g.Level != "critical" || g.RemainingPercent != 3 || g.Window != "5h" || g.ResetTime != "2026-10-04T08:32:45Z" {
		t.Fatalf("group = %+v", g)
	}
	// Buckets come from the evaluated buckets, refilled flag included.
	if len(g.Buckets) != 2 {
		t.Fatalf("buckets = %+v, want 2", g.Buckets)
	}
	if b := g.Buckets[0]; b.ID != "5h" || b.Window != "5h" || b.RemainingFraction != 0.0356 || b.Refilled {
		t.Fatalf("5h bucket = %+v, want unrefilled", b)
	}
	if b := g.Buckets[1]; b.ID != "weekly" || b.Window != "weekly" || b.RemainingFraction != 0.2 || !b.Refilled {
		t.Fatalf("weekly bucket = %+v, want refilled", b)
	}
	if out.CheckedAt != "2026-10-04T10:00:00Z" {
		t.Fatalf("checked_at = %q", out.CheckedAt)
	}
	// Arrays are never null on the wire, even with nothing in them.
	raw, err := json.Marshal(toQuotaOutput(manager.QuotaSnapshot{}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"groups":[]`) {
		t.Fatalf("empty output = %s, want groups as an empty array", raw)
	}
	sum := toQuotaSummary(snap, levels)
	if sum.Groups[0].RemainingPercent != 3 || sum.Groups[0].Level != "critical" {
		t.Fatalf("summary = %+v", sum.Groups[0])
	}
}

// With no snapshot quotaFor returns nil, so quota is omitted from the wire.
func TestQuotaFieldOmittedWhenNil(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(runOutput{JobID: "j", State: "running"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "quota") {
		t.Fatalf("runOutput without quota = %s", raw)
	}
}

// TestServerInstructionsKeepSafetyAndNotesInView: some clients keep only the
// start of a server's instructions. An earlier Claude Code cut them at 2048
// characters (MEASURED); 2.1.353 delivered this text whole. Everything before
// the tool guide, the safety paragraph and the notes, must fit in that window.
func TestServerInstructionsKeepSafetyAndNotesInView(t *testing.T) {
	t.Parallel()
	const clientLimit = 2048
	head, _, ok := strings.Cut(serverInstructions, "\n\nChoosing a tool:")
	if !ok {
		t.Fatal("instructions have no \"Choosing a tool:\" section")
	}
	if len(head) > clientLimit {
		t.Errorf("the text before the tool guide is %d characters, want at most %d", len(head), clientLimit)
	}
	for _, section := range []string{"\n\nTreating a result safely:", "\n\nNotes:\n"} {
		if !strings.Contains(head, section) {
			t.Errorf("section %q does not come before the tool guide", section)
		}
	}
}

// TestStatusOutputRecoveryNotRetryable: when agy reported retryable=false (issue
// #183), the recovery text stops advising a continuation, while whether a note is
// present is unchanged.
func TestStatusOutputRecoveryNotRetryable(t *testing.T) {
	t.Parallel()
	no, yes := new(false), new(true)
	const genericHint = "no result text was recovered. Start a fresh agy_run with this conversation_id to continue the thread without restating the task."
	failed := func(r *bool, mut func(*manager.Status)) manager.Status {
		st := manager.Status{State: manager.StateFailed, FailureReason: manager.ReasonAgyError, ConversationID: "c1", StepIndex: new(0), Retryable: r}
		if mut != nil {
			mut(&st)
		}
		return st
	}
	quota := func(r *bool, mut func(*manager.Status)) manager.Status {
		st := failed(r, func(s *manager.Status) { s.FailureReason = manager.ReasonQuotaExhausted })
		if mut != nil {
			mut(&st)
		}
		return st
	}

	t.Run("generic note says fix the cause", func(t *testing.T) {
		t.Parallel()
		// No step: the fix-the-cause note must still win over the send-again one.
		got := toStatusOutput(failed(no, func(s *manager.Status) { s.StepIndex = nil })).Recovery
		if got == "" || strings.Contains(got, "conversation_id") || !strings.Contains(got, "not retryable") {
			t.Errorf("Recovery = %q, want a not-retryable note without conversation_id", got)
		}
	})
	// agy marks its own expired --print-timeout not retryable (MEASURED against
	// agy 1.5.3), yet continuing the conversation is how a cut-short run is carried
	// on, so the fix-the-cause note would be wrong advice.
	t.Run("a timeout keeps the continue-the-conversation note when not retryable", func(t *testing.T) {
		t.Parallel()
		got := toStatusOutput(failed(no, func(s *manager.Status) { s.FailureReason = manager.ReasonTimeout })).Recovery
		if got != genericHint {
			t.Errorf("Recovery = %q, want %q", got, genericHint)
		}
	})
	t.Run("retryable true or unknown keeps today's text", func(t *testing.T) {
		t.Parallel()
		for _, r := range []*bool{yes, nil} {
			if got := toStatusOutput(failed(r, nil)).Recovery; got != genericHint {
				t.Errorf("Recovery = %q, want %q", got, genericHint)
			}
		}
	})
	t.Run("quota note keeps the reset advice, drops the conversation clause and names the verdict", func(t *testing.T) {
		t.Parallel()
		got := toStatusOutput(quota(no, func(s *manager.Status) { s.StepIndex = nil })).Recovery
		if !strings.Contains(got, "wait for that reset") || !strings.Contains(got, "then retry the run") || strings.Contains(got, "conversation_id") {
			t.Errorf("Recovery = %q, want the wait-for-reset and retry-the-run advice without conversation_id", got)
		}
		if !strings.Contains(got, "not retryable") || !strings.Contains(got, "fix the cause") || strings.Contains(got, "transient") {
			t.Errorf("Recovery = %q, want it to say agy marked the error not retryable and to fix the cause, without calling it transient", got)
		}
	})
	// The literals are written out, not built from quotaTransientAdvice, so a reword
	// of the production text fails here instead of moving the expectation with it.
	t.Run("quota note for a retryable or absent verdict is pinned exactly", func(t *testing.T) {
		t.Parallel()
		const withConv = "agy's model quota, rate limit or AI credits balance is exhausted. This is transient, not a hard failure: wait for the quota reset (the error message carries the reset time when agy gives one, and agy_usage reports reset times), then retry with this conversation_id to continue the thread without restating the task."
		const noConv = "agy's model quota, rate limit or AI credits balance is exhausted. This is transient, not a hard failure: wait for the quota reset (the error message carries the reset time when agy gives one, and agy_usage reports reset times), then retry the run."
		for _, r := range []*bool{yes, nil} {
			if got := toStatusOutput(quota(r, nil)).Recovery; got != withConv {
				t.Errorf("Recovery with a conversation = %q, want %q", got, withConv)
			}
			noID := func(s *manager.Status) { s.ConversationID = "" }
			if got := toStatusOutput(quota(r, noID)).Recovery; got != noConv {
				t.Errorf("Recovery without a conversation = %q, want %q", got, noConv)
			}
		}
	})
	t.Run("quota note with no verdict keeps the conversation clause", func(t *testing.T) {
		t.Parallel()
		if got := toStatusOutput(quota(nil, nil)).Recovery; !strings.Contains(got, "conversation_id") {
			t.Errorf("Recovery = %q, want conversation_id", got)
		}
	})
	t.Run("a result keeps recovery absent", func(t *testing.T) {
		t.Parallel()
		if got := toStatusOutput(failed(no, func(s *manager.Status) { s.Result = "partial" })).Recovery; got != "" {
			t.Errorf("Recovery = %q, want none", got)
		}
	})
	t.Run("no conversation keeps recovery absent", func(t *testing.T) {
		t.Parallel()
		if got := toStatusOutput(failed(no, func(s *manager.Status) { s.ConversationID = "" })).Recovery; got != "" {
			t.Errorf("Recovery = %q, want none", got)
		}
	})
	t.Run("a promoted quota job with no conversation gets the quota note", func(t *testing.T) {
		t.Parallel()
		got := toStatusOutput(quota(yes, func(s *manager.Status) { s.ConversationID, s.StepIndex = "", nil })).Recovery
		if !strings.HasSuffix(got, "then retry the run.") {
			t.Errorf("Recovery = %q, want a note ending %q", got, "then retry the run.")
		}
	})
	t.Run("wire", func(t *testing.T) {
		t.Parallel()
		b, err := json.Marshal(toStatusOutput(failed(no, func(s *manager.Status) { s.ErrorID = "e-1" })))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`"retryable":false`, `"error_id":"e-1"`} {
			if !strings.Contains(string(b), want) {
				t.Errorf("wire output missing %s: %s", want, b)
			}
		}
		b, err = json.Marshal(toStatusOutput(failed(nil, nil)))
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{`"retryable"`, `"error_id"`} {
			if strings.Contains(string(b), bad) {
				t.Errorf("wire output has %s with no verdict: %s", bad, b)
			}
		}
	})
}

// sendAgain is the advice for a run with no recorded step, written out so that a
// reword of resendAdvice fails here.
const sendAgain = "send the prompt again in a fresh agy_run with this conversation_id: no step was recorded for this run, so the conversation may not hold the prompt."

// TestStatusOutputRecoveryNoStep: the notes ask for the prompt again when no step was
// recorded, since the conversation may not hold it (issue #300).
func TestStatusOutputRecoveryNoStep(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		st   manager.Status
		want string
	}{
		"sign-in": {
			st:   manager.Status{State: manager.StateFailed, FailureReason: manager.ReasonAgyError, SignInRequired: true, ConversationID: "c1"},
			want: "or unset the variable. Then " + sendAgain,
		},
		"quota": {
			st:   manager.Status{State: manager.StateFailed, FailureReason: manager.ReasonQuotaExhausted, ConversationID: "c1"},
			want: "agy_usage reports reset times), then " + sendAgain,
		},
		"generic": {
			st:   manager.Status{State: manager.StateFailed, FailureReason: manager.ReasonAgyError, ConversationID: "c1"},
			want: "no result text was recovered. To carry on, fix any cause named in error, then " + sendAgain,
		},
		"timeout, not retryable": {
			st:   manager.Status{State: manager.StateFailed, FailureReason: manager.ReasonTimeout, Retryable: new(false), ConversationID: "c1"},
			want: "no result text was recovered. To carry on, fix any cause named in error, then " + sendAgain,
		},
	} {
		if got := toStatusOutput(tt.st).Recovery; !strings.HasSuffix(got, tt.want) {
			t.Errorf("%s: Recovery = %q, want it to end %q", name, got, tt.want)
		}
	}
}
