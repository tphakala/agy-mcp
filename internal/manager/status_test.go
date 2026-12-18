package manager

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
)

// printTimeoutNotice is agy's stderr line when its own --print-timeout expires
// mid-turn, as MEASURED against agy 1.2.9.
const printTimeoutNotice = "[agy] print timeout after 8s with turn in progress; returning partial output"

// The agy 1.5.3 shapes of an expired --print-timeout, as MEASURED: exit 3, an
// ERROR payload carrying finished_reason print_timeout, and three or five stderr
// lines ending in an AGY_ERROR line with retryable false. The conversation id is
// synthetic, the task log path in the background AGY_ERROR line is shortened, and
// the background-abort marker lines use the shared constant's spelling above.
const (
	// A turn still in progress at the deadline.
	finishedPrintTimeoutError  = "print timeout after 12s with the turn still in progress; the response is partial"
	finishedPrintTimeoutStderr = "[agy] print timeout after 12s with turn in progress; returning partial output\n" +
		"error: " + finishedPrintTimeoutError + "\n" +
		wireAgyErrorPrefix + `{"short_error":"` + finishedPrintTimeoutError + `","status":"DEADLINE_EXCEEDED","retryable":false,"reason":"print_timeout"}` + "\n"

	// The deadline fell while the agent was waiting on a background task.
	finishedBackgroundTimeoutError = "print timeout after 25s while the agent was waiting on 1 background task(s); " +
		"the response may be incomplete; terminated 00000000-0000-4000-8000-000000000001/task-2 (sleep 120, running 11s)"
	// The error: and AGY_ERROR lines alone: stderr without the marker lines, as from
	// an agy that stops printing them. NOT MEASURED.
	finishedBackgroundTimeoutTail = "error: " + finishedBackgroundTimeoutError + "\n" +
		wireAgyErrorPrefix + `{"short_error":"` + finishedBackgroundTimeoutError + `","status":"DEADLINE_EXCEEDED","retryable":false,"reason":"print_timeout",` +
		`"tasks":[{"id":"00000000-0000-4000-8000-000000000001/task-2","description":"sleep 120","elapsed_seconds":11,` +
		`"log_uri":"file:///home/user/.gemini/antigravity-cli/brain/00000000-0000-4000-8000-000000000001/.system_generated/tasks/task-2.log"}]}` + "\n"
	finishedBackgroundTimeoutStderr = backgroundAbortNotice +
		"[agy] print timeout after 25s with 1 background task(s) still running; terminating them\n" +
		finishedBackgroundTimeoutTail

	// The deadline fell while the agent was waiting on two background tasks
	// (MEASURED against agy 1.5.3; the conversation id is synthetic and the task log
	// paths are omitted). Both marker lines print ahead of the error lines.
	finishedMultiTaskTimeoutError = "print timeout after 1m10s while the agent was waiting on 2 background task(s); " +
		"the response may be incomplete; terminated 00000000-0000-4000-8000-000000000002/task-2 (sleep 300, running 48s), " +
		"00000000-0000-4000-8000-000000000002/task-3 (sleep 330, running 47s)"
	finishedMultiTaskTimeoutStderr = "root agent idle; waiting up to 1m10s for 2 background task(s)\n" +
		"terminating 2 background task(s) on exit\n" +
		"[agy] print timeout after 1m10s with 2 background task(s) still running; terminating them\n" +
		"error: " + finishedMultiTaskTimeoutError + "\n" +
		wireAgyErrorPrefix + `{"short_error":"` + finishedMultiTaskTimeoutError + `","status":"DEADLINE_EXCEEDED","retryable":false,"reason":"print_timeout",` +
		`"tasks":[{"id":"00000000-0000-4000-8000-000000000002/task-2","description":"sleep 300","elapsed_seconds":48},` +
		`{"id":"00000000-0000-4000-8000-000000000002/task-3","description":"sleep 330","elapsed_seconds":47}]}` + "\n"

	// The deadline fell while the model was still mid-turn with two background tasks
	// already started (MEASURED against agy 1.5.3, same synthetic id): the payload
	// says the turn was in progress and not "background task", and stderr has the
	// terminating line but no "root agent idle" line.
	finishedInProgressTasksError = "print timeout after 30s with the turn still in progress; the response is partial; " +
		"terminated 00000000-0000-4000-8000-000000000003/task-2 (sleep 120, running 10s), " +
		"00000000-0000-4000-8000-000000000003/task-3 (sleep 150, running 9s)"
	finishedInProgressTasksStderr = "[agy] print timeout after 30s with turn in progress; returning partial output\n" +
		"terminating 2 background task(s) on exit\n" +
		"error: " + finishedInProgressTasksError + "\n" +
		wireAgyErrorPrefix + `{"short_error":"` + finishedInProgressTasksError + `","status":"DEADLINE_EXCEEDED","retryable":false,"reason":"print_timeout",` +
		`"tasks":[{"id":"00000000-0000-4000-8000-000000000003/task-2","description":"sleep 120","elapsed_seconds":10},` +
		`{"id":"00000000-0000-4000-8000-000000000003/task-3","description":"sleep 150","elapsed_seconds":9}]}` + "\n"
)

// signInStderr is the stderr of a run with no usable sign-in (issue #214), as
// MEASURED against agy 1.4.8 with AGY_ADC_AUTH=1 on a host that signs in another
// way: exit 1, and an ERROR payload carrying only "authentication failed or
// timed out".
const signInStderr = "Error: authentication required. Run 'agy' to log in.\nerror: authentication failed or timed out\n"

// unknownC1Error is the whole payload error of a run told to continue
// conversation c1 when agy has none with that id (issue #285). The wording is
// MEASURED against agy 1.6.0, where the id was a UUID.
const unknownC1Error = `conversation "c1" not found`

// signInURLStderr is the 7-line stderr of a print-mode run on an empty config
// directory with no stored sign-in (issue #228), as MEASURED against agy 1.4.8
// and 1.5.16: exit 1 after agy's 60s OAuth wait, with an ERROR payload carrying
// "authentication failed or timed out" and finished_reason "error".
// signInURLToken stands in for the redacted OAuth URL line.
const (
	signInURLPrompt = "Authentication required. Please visit the URL to log in:"
	signInURLToken  = "https://accounts.google.com/o/oauth2/auth?client_id=test&state=secret-oauth-state"
	signInURLStderr = signInURLPrompt + "\n" +
		"  " + signInURLToken + "\n" +
		"\n" +
		"Waiting for authentication (timeout 60s)...\n" +
		"Or, paste the authorization code here and press Enter:\n" +
		"\n" +
		"error: authentication failed or timed out\n"
	signInURLStderrRedacted = signInURLPrompt + "\n" +
		"\n" +
		"Waiting for authentication (timeout 60s)...\n" +
		"Or, paste the authorization code here and press Enter:\n" +
		"\n" +
		"error: authentication failed or timed out"
)

func assertNoSignInURLLeak(t *testing.T, got string) {
	t.Helper()
	for _, leak := range []string{"accounts.google.com", "secret-oauth-state"} {
		if strings.Contains(got, leak) {
			t.Errorf("output leaks %q: %q", leak, got)
		}
	}
}

// The two stderr lines agy leaves when a run ends with a background task still
// running. Shape MEASURED against agy 1.2.7 and 1.2.9 (see matchesBackgroundAbort
// in status.go). The matchers ignore the grace and the count, so one fixed
// spelling stands for both.
const (
	backgroundAbortIdleLine = "root agent idle; waiting up to 5s for 1 background task(s)"
	backgroundAbortKillLine = "terminating 1 background task(s) on exit"
	backgroundAbortNotice   = backgroundAbortIdleLine + "\n" + backgroundAbortKillLine + "\n"
)

// TestStatusInterruptedNoOutput: a job whose process is gone with no sentinel
// and no out file is a genuine interruption, reported failed (not done). This
// is the branch TestStatusInterruptedAfterReboot does not cover (that one has
// recovered output and asserts done).
func TestStatusInterruptedNoOutput(t *testing.T) {
	m := newManager(t, managerOpts{})
	// Dead PID from a previous boot, and no out/err/exit_code files at all.
	if _, err := m.store.Create(jobstore.Meta{ID: "j", StartedAt: time.Now(), PID: 999999, BootID: "old-boot"}); err != nil {
		t.Fatal(err)
	}

	st, _ := m.Status("j")
	if st.State != StateFailed {
		t.Fatalf("state = %q, want failed (interrupted, no output)", st.State)
	}
	if !strings.Contains(st.Error, "interrupted") {
		t.Fatalf("error = %q, want it to mention the interruption", st.Error)
	}
	if st.FailureReason != ReasonInterrupted {
		t.Fatalf("failure_reason = %q, want %q", st.FailureReason, ReasonInterrupted)
	}
	if st.Partial {
		t.Fatalf("a no-output interruption is not a partial result: %+v", st)
	}
}

// Two startup errors that repeat a caller-chosen value holding a quota word
// (issue #288, see startupErrorMarkers; the model list is cut to one entry).
const (
	quotaSchemaPathStderr = `Error: invalid --json-schema: failed to read schema file "/tmp/nope/quota.json": open /tmp/nope/quota.json: no such file or directory`
	// What the stderr tail holds when it opens inside the marker.
	quotaSchemaCutTail = `ema: failed to read schema file "/tmp/nope/quota.json"`
	quotaModelError    = `invalid model selection (--model "quota-model" --effort ""): model quota-model is not recognized as a known model or custom model in settings` +
		"\nAvailable models:\n  Gemini 4 Neon (High)"
)

// longQuotaID is a conversation id too long for the stderr tail to hold whole, with
// a quota word at its end.
var longQuotaID = strings.Repeat("x", errTailBytes) + "-quota"

// longUnknownAgentStderr is agy's unknown-agent error, too long for the stderr tail
// to hold whole, with a quota word at the end of its agent list.
var longUnknownAgentStderr = `error: unknown agent "revew" (available: ` +
	strings.Repeat("fact-checker, ", errTailBytes/10) + "quota-watcher)\n"

// TestClassifyAgyError pins the quota/rate-limit matcher: the wording agy has
// been seen to relay and the common provider spellings map to a retryable
// ReasonQuotaExhausted, while an ordinary agy error stays ReasonAgyError. The
// negatives matter as much as the positives: a hard error misread as transient
// would tell a caller to wait out a wall that never clears.
func TestClassifyAgyError(t *testing.T) {
	// Each positive is written to match exactly ONE isQuotaError substring, so
	// deleting any single matcher turns at least one row red. A string matching two
	// matchers at once (say "429 ... rate limit") would leave a deleted matcher
	// silently covered by its neighbour.
	quota := []string{
		"Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 21m50s.", // quota
		"you have hit your rate limit for this model",                                                           // rate limit (space)
		"provider returned a rate-limit response",                                                               // rate-limit (hyphen)
		"the model is resource exhausted right now",                                                             // resource exhausted (space)
		"grpc status resource_exhausted on this request",                                                        // resource_exhausted (underscore)
		"grpc code ResourceExhausted returned",                                                                  // resourceexhausted (camelCase, lowercased)
		"got HTTP 429 from the provider",                                                                        // http 429 (status line, not a bare 429)
		"provider says: Too Many Requests",                                                                      // too many requests
		// Contains "disk quota" (which suppresses the "quota" token) yet still
		// carries a real "rate limit" signal, so it stays retryable. This pins the
		// disk-quota exclusion to the quota token alone: a whole-function early
		// return on "disk quota" would misclassify this as a hard error.
		"disk quota note aside, you hit a rate limit; retry later",
		// agy's AI credits wall (issue #202); wording from agy's changelog for
		// 1.2.15, NOT MEASURED. Matches no other token above.
		"Your AI credits balance is too low to continue.", // credits wall (both phrases on one line)
		// The unknown-agent exclusion is line-scoped: a quota line beside it still
		// classifies, so the exclusion cannot widen into hiding a real wall.
		"unknown agent \"revew\" (available: fact-checker)\nprovider returned a rate limit response", // rate limit
		// The exclusion needs both unknown-agent phrases on one line, so a genuine
		// wall that carries only one of them still classifies; and it keeps a quota
		// line that comes before the unknown-agent line.
		"Individual quota reached (available: 0 requests)",                                           // quota, only "(available:"
		"rate limit hit, unknown agent \"x\" in pool",                                                // rate limit, only the unknown-agent phrase
		"provider returned a rate limit response\nunknown agent \"revew\" (available: fact-checker)", // rate limit, before the unknown-agent line
		// The unknown-conversation exclusion needs both of its phrases too.
		"conversation \"c1\": rate limit exceeded",    // rate limit, only the conversation phrase
		"model \"x\" not found: quota reached for it", // quota, only the not-found phrase
		// A startup error is dropped from its marker on, so a wall before it, on the
		// same line or an earlier one, still classifies.
		"rate limit hit, invalid model selection (--model \"x\" --effort \"\"): model x is not recognized",
		"provider returned a rate limit response\nError: invalid --json-schema: schema is not valid JSON: unexpected end of JSON input",
		// Text that shares only part of a startup marker is not a startup error.
		"invalid model selection: rate limit exceeded",
		"invalid --json-schema value: rate limit exceeded",
	}
	for _, msg := range quota {
		if got := classifyAgyError(msg); got != ReasonQuotaExhausted {
			t.Errorf("classifyAgyError(%q) = %q, want %q", msg, got, ReasonQuotaExhausted)
		}
	}
	other := []string{
		"model unavailable",
		"panic: nil pointer dereference",
		"context deadline exceeded",
		"agy reported an error without a message",
		"", // an ERROR payload with no message must not read as a quota wall
		// EDQUOT contains "quota" but is a hard OS storage error, not a provider
		// wall; it must fall to ReasonAgyError so the caller is not told to wait
		// for a reset that never comes.
		"write /var/data/out.tmp: disk quota exceeded",
		// Near-misses of the credits wall (issue #202): each lacks one phrase, splits
		// the phrases across lines, or names a prepaid credits balance, which is not
		// agy's AI credits wall.
		"AI credits balance refreshed",
		"sample rate too low for playback",
		"AI credits balance: 40\nlatency too low to measure",
		"Prepaid credits balance is too low to process request. Please add funds.",
		// agy lists the available agents on one line of its unknown-agent error
		// (MEASURED against agy 1.4.6, four agents configured), so an agent
		// whose name carries a quota word must not turn a typo into a quota
		// wall. Both delivery forms: the payload error and the stderr summary
		// line.
		`unknown agent "revew" (available: fact-checker, quota-watcher)`,
		`exit 1: error: unknown agent "revew" (available: fact-checker, quota-watcher)`,
		// A startup error (issue #288, see startupErrorMarkers) is dropped through
		// its last line: here a schema's property path and the model list.
		"Error: invalid --json-schema: invalid JSON Schema standard validation: \"schema://schema.json#\" is not valid against metaschema: jsonschema validation failed with 'https://json-schema.org/draft/2020-12/schema#'\n- at '': 'allOf' failed\n    - at '/properties/quota': 'allOf' failed",
		// A name that holds a startup marker does not shield the quota word before it.
		`unknown agent "quota invalid --json-schema: x" (available: fact-checker)`,
		`conversation "quota invalid model selection (--model x" not found`,
		// With both markers on the line, the earlier one is where the error begins.
		`invalid --json-schema: failed to read schema file "/quota invalid model selection (--model x": no such file or directory`,
		`invalid model selection (--model "quota invalid --json-schema: x" --effort ""): model quota invalid --json-schema: x is not recognized`,
		"invalid model selection (--model \"nosuch\" --effort \"\"): model nosuch is not recognized as a known model or custom model in settings\nAvailable models:\n  quota-model",
	}
	for _, msg := range other {
		if got := classifyAgyError(msg); got != ReasonAgyError {
			t.Errorf("classifyAgyError(%q) = %q, want %q", msg, got, ReasonAgyError)
		}
	}
}

func TestMatchesBackgroundAbortRequiresBothMarkers(t *testing.T) {
	// The idle-wait line and the kill-at-exit line, as measured against agy 1.2.7.
	const idleLine = "root agent idle; waiting up to 5s for 2 background task(s)"
	const killLine = "terminating 2 background task(s) on exit"
	for _, tc := range []struct {
		name   string
		stderr string
		want   bool
	}{
		{"both markers, the real abort", idleLine + "\n" + killLine + "\n", true},
		{"kill line alone is a stray leaked task, not an abort", killLine + "\n", false},
		{"idle line alone did not reach the exit kill", idleLine + "\n", false},
		{"neither marker", "some unrelated agy chatter\n", false},
		{"empty stderr", "", false},
		// Near-miss: the tokens exist but split across unrelated lines. An idle line
		// that is not about a background task must not combine with a stray-task kill
		// line to fake the idle-wait marker (the false-positive direction). Matching
		// the whole tail rather than per line would wrongly return true here.
		{"tokens split across unrelated lines", "the session went idle for a while\nterminating 1 background task(s) on exit\n", false},
		// Case-insensitive, and tolerant of a different grace and task count: the
		// variable parts are not part of the match.
		{"mixed case with a different grace and count", "ROOT AGENT IDLE; WAITING UP TO 30S FOR 1 BACKGROUND TASK(S)\nTERMINATING 1 BACKGROUND TASK(S) ON EXIT", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchesBackgroundAbort(tc.stderr); got != tc.want {
				t.Errorf("matchesBackgroundAbort(%q) = %v, want %v", tc.stderr, got, tc.want)
			}
		})
	}
}

func TestMatchesPrintTimeoutRequiresAllPhrasesOnOneLine(t *testing.T) {
	const notice = printTimeoutNotice
	for _, tc := range []struct {
		name   string
		stderr string
		want   bool
	}{
		{"the real notice", notice + "\n", true},
		{"the notice among other lines", "some agy chatter\n" + notice + "\nShell cwd was reset\n", true},
		{"mixed case with a different duration", "[AGY] PRINT TIMEOUT AFTER 1H0M0S WITH TURN IN PROGRESS; RETURNING PARTIAL OUTPUT", true},
		{"print timeout alone", "print timeout after 8s\n", false},
		{"partial output alone", "returning partial output\n", false},
		// Each row below lacks exactly one phrase, so each phrase is pinned alone.
		{"without the print-timeout phrase", "[agy] with turn in progress; returning partial output\n", false},
		{"without the turn-in-progress phrase", "handled the print timeout and saved partial output\n", false},
		{"without the partial-output phrase", "[agy] print timeout after 8s with turn in progress\n", false},
		// All three phrases present, but on separate unrelated lines: they must not
		// combine. Matching the whole tail rather than per line would return true.
		{"phrases split across lines", "the print timeout is 30m\none turn in progress\nwrote partial output to a file\n", false},
		{"the background-abort markers are not a print timeout", backgroundAbortNotice, false},
		{"empty stderr", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchesPrintTimeout(tc.stderr); got != tc.want {
				t.Errorf("matchesPrintTimeout(%q) = %v, want %v", tc.stderr, got, tc.want)
			}
		})
	}
}

// TestLineHasAllIgnoresPhraseCase: the match ignores case on both sides, so a
// caller that spells a phrase in mixed case still matches.
func TestLineHasAllIgnoresPhraseCase(t *testing.T) {
	if !lineHasAll("[agy] Print Timeout after 8s", "PRINT TIMEOUT", "after") {
		t.Error("lineHasAll missed a phrase given in upper case")
	}
	if lineHasAll("[agy] print timeout after 8s", "Print Timeout", "missing") {
		t.Error("lineHasAll matched although one phrase is absent")
	}
}

func TestMatchesSignInRequired(t *testing.T) {
	tests := []struct {
		name string
		msg  string
		want bool
	}{
		{"measured stderr", signInStderr, true},
		{"measured empty-config OAuth URL stderr", signInURLStderr, true},
		{"changelog expiry wording", "Authentication expired. Please log back in.", true},
		// The payload text alone also reads as a timeout, so it is not a key.
		{"payload text alone", "error: authentication failed or timed out", false},
		{"phrases split across lines", "authentication required.\nRun 'agy' to log in.\n", false},
		{"OAuth prompt missing authentication required", "Please visit the URL to log in:\n", false},
		{"OAuth prompt phrases split across lines", "Authentication required.\nPlease visit the URL to log in:\n", false},
		{"unrelated server needing authentication", "MCP server github: authentication required", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchesSignInRequired(tt.msg); got != tt.want {
				t.Errorf("matchesSignInRequired(%q) = %v, want %v", tt.msg, got, tt.want)
			}
		})
	}
}

func TestRedactSignInURLLines(t *testing.T) {
	for _, tc := range []struct {
		name              string
		tail              string
		firstLineIsPrompt bool
		want              string
	}{
		{
			name: "measured empty-config OAuth URL stderr drops only the URL line",
			tail: signInURLStderr,
			want: signInURLStderrRedacted,
		},
		{
			name: "unrelated URL in agy error message is kept byte-identical",
			tail: "error: " + measuredAgyErrorLine1 + "\n",
			want: "error: " + measuredAgyErrorLine1 + "\n",
		},
		{
			name: "standalone indented URL without prompt is kept byte-identical",
			tail: "  https://example.com/docs\n",
			want: "  https://example.com/docs\n",
		},
		{
			name: "URL separated from prompt by a blank line is kept byte-identical",
			tail: signInURLPrompt + "\n\n  https://example.com/docs\n",
			want: signInURLPrompt + "\n\n  https://example.com/docs\n",
		},
		{
			name: "second URL after stripped OAuth URL is kept",
			tail: signInURLPrompt + "\n  " + signInURLToken + "\n  https://example.com/keep\n",
			want: signInURLPrompt + "\n  https://example.com/keep",
		},
		{
			name: "URL at end of stderr leaves no dangling trailing newline",
			tail: signInURLPrompt + "\n  " + signInURLToken + "\n",
			want: signInURLPrompt,
		},
		{
			name: "CRLF URL at end of stderr leaves no dangling trailing newline",
			tail: signInURLPrompt + "\r\n  " + signInURLToken + "\r\n",
			want: signInURLPrompt,
		},
		{
			name: "prompt followed by non-URL error line containing inline URL is kept byte-identical",
			tail: signInURLPrompt + "\nError: browser unavailable (see https://example.com/help)\n",
			want: signInURLPrompt + "\nError: browser unavailable (see https://example.com/help)\n",
		},
		{
			name: "prompt followed by non-HTTP URL scheme is kept byte-identical",
			tail: signInURLPrompt + "\n  ftp://example.com/auth\n",
			want: signInURLPrompt + "\n  ftp://example.com/auth\n",
		},
		{
			name: "http URL after prompt is stripped",
			tail: signInURLPrompt + "\n  http://accounts.google.com/o/oauth2/auth?state=secret-oauth-state\nWaiting...",
			want: signInURLPrompt + "\nWaiting...",
		},
		{
			name: "uppercase HTTPS URL after prompt is stripped",
			tail: signInURLPrompt + "\n  HTTPS://accounts.google.com/o/oauth2/auth?state=secret-oauth-state\nWaiting...",
			want: signInURLPrompt + "\nWaiting...",
		},
		{
			name: "multiple prompt and URL pairs strip each paired URL",
			tail: signInURLPrompt + "\n  " + signInURLToken + "\nretrying\n" + signInURLPrompt + "\n  " + signInURLToken + "\ndone",
			want: signInURLPrompt + "\nretrying\n" + signInURLPrompt + "\ndone",
		},
		{
			name:              "firstLineIsPrompt strips URL after a cut prompt fragment",
			tail:              "ase visit the URL to log in:\n  " + signInURLToken + "\nWaiting...",
			firstLineIsPrompt: true,
			want:              "ase visit the URL to log in:\nWaiting...",
		},
		{
			name:              "firstLineIsPrompt applies only to line 1 and keeps a later unrelated URL",
			tail:              "ase visit the URL to log in:\nWaiting...\n  https://example.com/keep\n",
			firstLineIsPrompt: true,
			want:              "ase visit the URL to log in:\nWaiting...\n  https://example.com/keep\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := redactSignInURLLines(tc.tail, tc.firstLineIsPrompt)
			if got != tc.want {
				t.Errorf("redactSignInURLLines(%q, %v) = %q, want %q", tc.tail, tc.firstLineIsPrompt, got, tc.want)
			}
			assertNoSignInURLLeak(t, got)
		})
	}

	t.Run("redactStderrLines runs URL redaction before AGY_ERROR redaction", func(t *testing.T) {
		in := signInURLPrompt + "\n" + wireAgyErrorPrefix + "{bad\n  https://example.com/unrelated\n"
		want := signInURLPrompt + "\n  https://example.com/unrelated"
		if got := redactStderrLines(in); got != want {
			t.Errorf("redactStderrLines(%q) = %q, want %q", in, got, want)
		}
	})
}

func TestReadStderrNoticesEmptyOnUnreadableStderr(t *testing.T) {
	dir := t.TempDir()
	// An err path that is a directory makes the read fail on POSIX. This pins the contract
	// that an unreadable stderr leaves the derived state alone rather than guessing
	// a timeout or a background abort. It does not pin the err guard itself:
	// readStderrNotices returns early on a read error, which the matchers would
	// also reject on empty text.
	if err := os.Mkdir(jobstore.ErrPath(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := readStderrNotices(dir); got != (stderrNotices{}) {
		t.Errorf("readStderrNotices = %+v on an unreadable stderr, want no notices", got)
	}
}

// TestErrorSummaryTruncatesOnUTF8Boundary: when the trailing stderr is larger
// than errTailBytes and the cut falls mid-rune, the reported error is advanced
// to a valid UTF-8 boundary rather than emitting a split multi-byte rune.
func TestErrorSummaryTruncatesOnUTF8Boundary(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir := createJob(t, m, "j")
	// 3-byte runes so the last errTailBytes window starts mid-rune (2000 % 3 != 0).
	content := strings.Repeat("€", 1000) // 3000 bytes
	if err := os.WriteFile(jobstore.ErrPath(dir), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = m.store.WriteExitCode("j", 5)

	st, _ := m.Status("j")
	if st.State != StateFailed {
		t.Fatalf("state = %q, want failed", st.State)
	}
	if !utf8.ValidString(st.Error) {
		t.Fatalf("error is not valid UTF-8 (tail split mid-rune): %q", st.Error)
	}
	if len(st.Error) > len("exit 5: ")+errTailBytes {
		t.Fatalf("error length %d exceeds the tail bound", len(st.Error))
	}
}

// errorSummary must tell three cases apart, because this string is all a caller
// sees for a non-zero exit with no error message from a result payload (no
// payload, or a payload whose Error was empty). The empty-stderr case is
// the one that used to render as a dangling "exit N:", which reads as a message
// that got cut off rather than as the absence of one. MEASURED against agy
// 1.1.22: a run terminating non-zero with nothing on stderr does occur, and its
// status Error was exactly "exit 1:".
func TestErrorSummaryDistinguishesEmptyStderr(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stderr     string
		writeIt    bool
		errIsDir   bool
		code       int
		want       string
		wantPrefix bool
	}{
		{name: "stderr with content", stderr: "boom", writeIt: true, code: 1, want: "exit 1: boom"},
		{name: "trailing whitespace trimmed", stderr: "boom\n\n", writeIt: true, code: 2, want: "exit 2: boom"},
		// Leading whitespace is part of the message and must survive: trimStderrTail
		// trims only the trailing end. This pins the parity a TrimRightFunc ->
		// TrimSpace change would break.
		{name: "leading whitespace preserved", stderr: "  boom  \n", writeIt: true, code: 1, want: "exit 1:   boom"},
		{name: "empty stderr file", stderr: "", writeIt: true, code: 1, want: "exit 1 (no stderr output)"},
		{name: "whitespace-only stderr", stderr: "  \t\n ", writeIt: true, code: 3, want: "exit 3 (no stderr output)"},
		{name: "no stderr file at all", writeIt: false, code: 4, want: "exit 4 (no stderr output)"},
		// A directory at the stderr path makes tailFile's read fail, which is the
		// only way to reach errorSummary's <stderr unavailable> branch. POSIX only:
		// see the skip below.
		{name: "unreadable stderr", errIsDir: true, code: 5, want: "exit 5: <stderr unavailable:", wantPrefix: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newManager(t, managerOpts{})
			dir := createJob(t, m, "j")
			switch {
			case tc.errIsDir:
				// A directory reads as an error on POSIX, but not on Windows: there a
				// directory's Size() is 0, so tailFile sizes a zero-length buffer and
				// (*os.File).ReadAt returns (0, nil) without ever reading, leaving
				// tail empty and no error. Skipping keeps this row honest rather than
				// asserting a branch the platform cannot reach. NOT MEASURED on
				// Windows; derived from tailFile's buffer sizing and ReadAt's
				// len(b) > 0 loop.
				if runtime.GOOS == "windows" {
					t.Skip("a directory does not make tailFile's read fail on Windows")
				}
				if err := os.Mkdir(jobstore.ErrPath(dir), 0o755); err != nil {
					t.Fatal(err)
				}
			case tc.writeIt:
				if err := os.WriteFile(jobstore.ErrPath(dir), []byte(tc.stderr), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			got, classify := errorSummary(dir, tc.code)
			// None of these stderr texts holds an AGY_ERROR line, so the reduction
			// changes nothing and the classified text is the shown text.
			if classify != got {
				t.Errorf("classifyMsg = %q, want it equal to msg %q", classify, got)
			}
			if tc.wantPrefix {
				if !strings.HasPrefix(got, tc.want) {
					t.Errorf("errorSummary = %q, want prefix %q", got, tc.want)
				}
				return
			}
			if got != tc.want {
				t.Errorf("errorSummary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCopyWindow(t *testing.T) {
	a := func(n int) string { return strings.Repeat("a", n) }
	const urlLine = "  " + signInURLToken
	for _, tc := range []struct {
		name      string
		raw       string
		fromStart bool
		wantHead  copyHead
	}{
		{name: "short raw from the file start", raw: "abc", fromStart: true, wantHead: copyHeadNone},
		{name: "a whole AGY_ERROR line opens the window", raw: "junk\n" + wireAgyErrorPrefix + a(errTailBytes-len(wireAgyErrorPrefix)), fromStart: true, wantHead: copyHeadNone},
		{name: "the window opens inside an AGY_ERROR line whose start is in the lookback", raw: "old\n" + wireAgyErrorPrefix + a(3000), fromStart: true, wantHead: copyHeadAgyError},
		{name: "the window opens inside the prefix itself", raw: "old\nAGY_ERROR: {" + a(errTailBytes-len("ERROR: {")), fromStart: true, wantHead: copyHeadAgyError},
		{name: "the window opens inside an ordinary line", raw: "old\n" + a(3000), fromStart: true, wantHead: copyHeadNone},
		{name: "a lone AGY_ERROR line from the file start", raw: wireAgyErrorPrefix + a(3000), fromStart: true, wantHead: copyHeadAgyError},
		{name: "a lone ordinary line from the file start", raw: a(3000), fromStart: true, wantHead: copyHeadNone},
		{name: "no line start found and the read did not reach the file start", raw: a(3000), fromStart: false, wantHead: copyHeadNone},
		{
			name:      "window opens at byte 0 of sign-in URL prompt line",
			raw:       "old\n" + signInURLPrompt + "\n" + urlLine + "\n" + a(errTailBytes-len(signInURLPrompt+"\n"+urlLine+"\n")),
			fromStart: true,
			wantHead:  copyHeadNone,
		},
		{
			name:      "window opens inside sign-in URL prompt line",
			raw:       "old\n" + signInURLPrompt + "\n" + urlLine + "\n" + a(errTailBytes-len("visit the URL to log in:\n"+urlLine+"\n")),
			fromStart: true,
			wantHead:  copyHeadSignInPrompt,
		},
		{
			name:      "window opens on sign-in URL prompt line LF",
			raw:       "old\n" + signInURLPrompt + "\n" + urlLine + "\n" + a(errTailBytes-len("\n"+urlLine+"\n")),
			fromStart: true,
			wantHead:  copyHeadSignInPrompt,
		},
		{
			name:      "window opens on sign-in URL prompt line CRLF CR",
			raw:       "old\r\n" + signInURLPrompt + "\r\n" + urlLine + "\r\n" + a(errTailBytes-len("\r\n"+urlLine+"\r\n")),
			fromStart: true,
			wantHead:  copyHeadSignInPrompt,
		},
		{
			name:      "window opens at byte 0 of OAuth URL line after prompt LF",
			raw:       "old\n" + signInURLPrompt + "\n" + urlLine + "\n" + a(errTailBytes-len(urlLine+"\n")),
			fromStart: true,
			wantHead:  copyHeadSignInURL,
		},
		{
			name:      "window opens inside OAuth URL line",
			raw:       "old\n" + signInURLPrompt + "\n" + urlLine + "\n" + a(errTailBytes-40),
			fromStart: true,
			wantHead:  copyHeadSignInURL,
		},
		{
			// The URL carries a state token, so withholding it wins over leaving the
			// line out of classification.
			name:      "window opens inside OAuth URL line that also holds an unknown conversation error",
			raw:       "old\n" + signInURLPrompt + "\n" + urlLine + "\rerror: conversation \"c1\" not found\n" + a(errTailBytes-60),
			fromStart: true,
			wantHead:  copyHeadSignInURL,
		},
		{
			name:      "window opens inside CRLF OAuth URL line",
			raw:       "old\r\n" + signInURLPrompt + "\r\n" + urlLine + "\r\n" + a(errTailBytes-40),
			fromStart: true,
			wantHead:  copyHeadSignInURL,
		},
		{
			name:      "prompt at offset 0 with fromStart true classifies following URL line",
			raw:       signInURLPrompt + "\n" + urlLine + "\n" + a(errTailBytes-40),
			fromStart: true,
			wantHead:  copyHeadSignInURL,
		},
		{
			name:      "window opens on non-URL error line after prompt",
			raw:       "old\n" + signInURLPrompt + "\nError: browser unavailable\n" + a(errTailBytes-len("Error: browser unavailable\n")),
			fromStart: true,
			wantHead:  copyHeadNone,
		},
		{
			name:      "window opens inside lone URL line without prompt",
			raw:       "old\n" + urlLine + "\n" + a(errTailBytes-40),
			fromStart: true,
			wantHead:  copyHeadNone,
		},
		{
			name:      "window opens inside prompt line with no prior newline and fromStart false",
			raw:       signInURLPrompt + a(3000),
			fromStart: false,
			wantHead:  copyHeadNone,
		},
		{
			name:      "prompt at offset 0 with fromStart false does not treat preceding line as complete",
			raw:       signInURLPrompt + "\n" + urlLine + "\n" + a(errTailBytes-40),
			fromStart: false,
			wantHead:  copyHeadNone,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			window, head := copyWindow(tc.raw, tc.fromStart)
			if want := tc.raw[max(0, len(tc.raw)-errTailBytes):]; window != want {
				t.Errorf("window = %d bytes, want the last %d bytes of raw", len(window), len(want))
			}
			if head != tc.wantHead {
				t.Errorf("copyHead = %v, want %v", head, tc.wantHead)
			}
		})
	}
}

func TestErrorSummaryOmitsSignInURL(t *testing.T) {
	const (
		urlLine = "  " + signInURLToken
		waiting = "Waiting for authentication (timeout 60s)..."
	)
	padToWindow := func(prefix, suffix string) string {
		if len(suffix) > errTailBytes {
			t.Fatalf("test suffix %d exceeds errTailBytes %d", len(suffix), errTailBytes)
		}
		return prefix + suffix + strings.Repeat("x", errTailBytes-len(suffix))
	}
	for _, tc := range []struct {
		name       string
		stderr     string
		wantExact  string
		wantPrefix string
	}{
		{
			name:      "short measured stderr omits URL and preserves classifyMsg",
			stderr:    signInURLStderr,
			wantExact: "exit 1: " + signInURLStderrRedacted,
		},
		{
			name:       "cut inside prompt line omits URL and keeps remainder",
			stderr:     padToWindow("Authentication required. Ple", "ase visit the URL to log in:\n"+urlLine+"\n\n"+waiting+"\n"),
			wantPrefix: "exit 1: ase visit the URL to log in:\n\n" + waiting,
		},
		{
			name:       "cut on prompt LF trims orphaned blank line after dropped URL",
			stderr:     padToWindow(signInURLPrompt, "\n"+urlLine+"\n\n"+waiting+"\n"),
			wantPrefix: "exit 1: " + waiting,
		},
		{
			name:       "cut on prompt CRLF CR trims orphaned blank line after dropped URL",
			stderr:     padToWindow(signInURLPrompt, "\r\n"+urlLine+"\r\n\r\n"+waiting+"\r\n"),
			wantPrefix: "exit 1: " + waiting,
		},
		{
			name:       "cut on prompt LF without head URL preserves leading newline even when later URL drops",
			stderr:     padToWindow(signInURLPrompt, "\n"+waiting+"\n"+signInURLPrompt+"\n"+urlLine+"\nend\n"),
			wantPrefix: "exit 1: \n" + waiting + "\n" + signInURLPrompt + "\nend",
		},
		{
			name:       "cut at byte 0 of URL line after prompt LF trims orphaned blank line",
			stderr:     padToWindow(signInURLPrompt+"\n", urlLine+"\n\n"+waiting+"\n"),
			wantPrefix: "exit 1: " + waiting,
		},
		{
			name:       "cut inside URL line with trailing lines omits URL tail",
			stderr:     padToWindow(signInURLPrompt+"\n  https://accounts.google.com/o/oauth2/auth?", "client_id=test&state=secret-oauth-state\n\n"+waiting+"\n"),
			wantPrefix: "exit 1: " + waiting,
		},
		{
			name:      "cut inside over-long URL line with nothing after it returns signInURLWithheld",
			stderr:    signInURLPrompt + "\n  " + signInURLToken + "&pad=" + strings.Repeat("z", errTailBytes+100) + "\n",
			wantExact: "exit 1: " + signInURLWithheld,
		},
		{
			name:      "CRLF cut at prompt CR with only URL after it returns signInURLWithheld",
			stderr:    signInURLPrompt + "\r\n  " + signInURLToken + "&pad=" + strings.Repeat("z", errTailBytes-len("\r\n  "+signInURLToken+"&pad=")-2) + "\r\n",
			wantExact: "exit 1: " + signInURLWithheld,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(jobstore.ErrPath(dir), []byte(tc.stderr), 0o600); err != nil {
				t.Fatal(err)
			}
			got, classify := errorSummary(dir, 1)
			assertNoSignInURLLeak(t, got)
			if tc.wantExact != "" && got != tc.wantExact {
				t.Errorf("msg = %q, want %q", got, tc.wantExact)
			}
			if tc.wantPrefix != "" && !strings.HasPrefix(got, tc.wantPrefix) {
				t.Errorf("msg = %q, want prefix %q", got, tc.wantPrefix)
			}
			tail, err := unreducedTail(dir)
			if err != nil {
				t.Fatal(err)
			}
			if want := "exit 1: " + tail; classify != want {
				t.Errorf("classifyMsg = %q, want %q", classify, want)
			}
		})
	}

	t.Run("spawnFailMessage omits sign-in OAuth URL", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(jobstore.ErrPath(dir), []byte(signInURLStderr), 0o600); err != nil {
			t.Fatal(err)
		}
		got := spawnFailMessage(dir)
		assertNoSignInURLLeak(t, got)
		if !strings.Contains(got, signInURLStderrRedacted) {
			t.Errorf("spawnFailMessage = %q, want redacted stderr %q", got, signInURLStderrRedacted)
		}
	})
}

func TestErrorSummaryReducesAgyErrorLines(t *testing.T) {
	const reduced = wireAgyErrorPrefix + "NOT_FOUND (code 404)"
	measuredReduced := "error: " + measuredAgyErrorLine1 + "\n" + reduced
	// longLine is an AGY_ERROR line longer than errTailBytes whose leaky text sits
	// near its start, so the errTailBytes window opens inside it.
	longLine := wireAgyErrorPrefix + `{"short_error":"NOT_FOUND (code 404): example-project ` + strings.Repeat("x", 2500) + `","retryable":false}`
	for _, tc := range []struct {
		name         string
		stderr       string
		want         string
		wantSuffix   string // when set, msg is only checked to end with it
		wantClassify string // "" means msg itself
	}{
		{name: "measured stderr", stderr: measuredAgyErrorStderr,
			want:         "exit 3: " + measuredReduced,
			wantClassify: "exit 3: " + strings.TrimRight(measuredAgyErrorStderr, "\n")},
		{name: "measured stderr after filler that pushes the window into the lookback",
			stderr:     strings.Repeat("filler line\n", 275) + measuredAgyErrorStderr,
			wantSuffix: measuredReduced, wantClassify: "-",
		},
		{name: "the window opens inside a long AGY_ERROR line, then another line", stderr: longLine + "\nlast line\n",
			want: "exit 3: last line", wantClassify: "-"},
		{name: "the window opens inside a long AGY_ERROR line with nothing after it", stderr: longLine + "\n",
			want: "exit 3: " + agyErrorWithheld, wantClassify: "-"},
		{name: "only a malformed AGY_ERROR line", stderr: wireAgyErrorPrefix + `{"retryable":fal` + "\n",
			want:         "exit 3: " + agyErrorWithheld,
			wantClassify: "exit 3: " + wireAgyErrorPrefix + `{"retryable":fal`},
		{name: "an ordinary first line longer than the lookback is kept",
			stderr: strings.Repeat("x", errTailBytes+agyErrorLookback+10) + "\nend",
			want:   "exit 3: " + strings.Repeat("x", errTailBytes-len("\nend")) + "\nend"},
		{name: "a newline-free stderr longer than the lookback is kept",
			stderr: strings.Repeat("y", errTailBytes+agyErrorLookback+10),
			want:   "exit 3: " + strings.Repeat("y", errTailBytes)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(jobstore.ErrPath(dir), []byte(tc.stderr), 0o600); err != nil {
				t.Fatal(err)
			}
			got, classify := errorSummary(dir, 3)
			if tc.wantSuffix != "" {
				// The window keeps only the last errTailBytes of the filler, so the
				// start of the message is not pinned byte for byte.
				if !strings.HasPrefix(got, "exit 3: ") || !strings.Contains(got, "filler line") || !strings.HasSuffix(got, tc.wantSuffix) {
					t.Errorf("msg = %q, want filler text ending in %q", got, tc.wantSuffix)
				}
			} else if got != tc.want {
				t.Errorf("msg = %q, want %q", got, tc.want)
			}
			assertNoLeak(t, got)
			switch tc.wantClassify {
			case "":
				if classify != got {
					t.Errorf("classifyMsg = %q, want it equal to msg", classify)
				}
			case "-":
				// The unreduced text is exactly the last errTailBytes of the file,
				// trimmed, which unreducedTail reads straight from it.
				tail, err := unreducedTail(dir)
				if err != nil {
					t.Fatal(err)
				}
				if want := "exit 3: " + tail; classify != want {
					t.Errorf("classifyMsg = %q, want %q", classify, want)
				}
			default:
				if classify != tc.wantClassify {
					t.Errorf("classifyMsg = %q, want %q", classify, tc.wantClassify)
				}
			}
		})
	}

	t.Run("an ordinary cut tail is byte-identical to the unreduced tail", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(jobstore.ErrPath(dir), []byte(strings.Repeat("plain text ", 300)+"\nend"), 0o600); err != nil {
			t.Fatal(err)
		}
		tail, err := unreducedTail(dir)
		if err != nil {
			t.Fatal(err)
		}
		got, classify := errorSummary(dir, 3)
		if got != "exit 3: "+tail || classify != got {
			t.Errorf("msg = %q, classifyMsg = %q, want both %q", got, classify, "exit 3: "+tail)
		}
	})
}

// unreducedTail is the oracle for "the stderr window errorSummary reports before
// its AGY_ERROR reduction": the last errTailBytes of the file, trimmed by
// trimStderrTail.
func unreducedTail(dir string) (string, error) {
	tail, err := tailFile(jobstore.ErrPath(dir), errTailBytes)
	if err != nil {
		return "", err
	}
	return trimStderrTail(tail), nil
}

// The same absence, seen through Status, which is where a caller actually meets
// it. Pinned separately so the message cannot regress only on the path that
// matters while the unit test above still passes.
func TestStatusFailedWithMissingStderrNamesTheAbsence(t *testing.T) {
	m := newManager(t, managerOpts{})
	createJob(t, m, "j")
	_ = m.store.WriteExitCode("j", 1)

	st, err := m.Status("j")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.State != StateFailed {
		t.Fatalf("state = %q, want failed", st.State)
	}
	if st.Error != "exit 1 (no stderr output)" {
		t.Fatalf("error = %q, want the absence named rather than a dangling colon", st.Error)
	}
}

func TestStatusDone(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir := createJob(t, m, "j")
	writeResultPayload(t, dir, streamjson.Result{
		ConversationID: "cid-1",
		Status:         streamjson.StatusSuccess,
		Response:       "the review",
		NumTurns:       2,
		Usage:          &streamjson.Usage{TotalTokens: 42},
	})
	_ = m.store.WriteExitCode("j", 0)

	st, err := m.Status("j")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateDone || st.Result != "the review" {
		t.Fatalf("status = %+v", st)
	}
	if st.Partial {
		t.Fatalf("a job with a terminal result must not be marked partial: %+v", st)
	}
	if st.ConversationID != "cid-1" {
		t.Fatalf("conversation_id = %q, want cid-1 from the result payload", st.ConversationID)
	}
	if st.NumTurns != 2 || st.Usage == nil || st.Usage.TotalTokens != 42 {
		t.Fatalf("accounting not surfaced: %+v", st)
	}
}

// writeResultPayload stages the terminal result the supervisor would have
// written for a job.
func writeResultPayload(t *testing.T, dir string, res streamjson.Result) {
	t.Helper()
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteResultDir(dir, b); err != nil {
		t.Fatal(err)
	}
}

// terminalCase is one staged job directory and the status it must produce.
type terminalCase struct {
	name string
	code int
	// res is the terminal payload; nil means the run never reached one.
	res         *streamjson.Result
	continues   string // conversation the run was asked to continue, "" for a fresh run
	out         string // streamed text on disk, "" writes no out file
	errFile     string // captured stderr, "" writes no err file
	args        []string
	timeout     time.Duration // the job's recorded timeout; zero records none
	ranFor      time.Duration // how long before the sentinel the job started
	wantState   string
	wantResult  string
	wantPartial bool
	wantErrSub  string
	noErrSub    string // text the error must not mention, "" not asserted
	wantReason  string // FailureReason; required on every failed row, forbidden elsewhere
	wantConvID  string // conversation carried off the payload, "" not asserted
	wantTurns   int    // agy's own accounting, 0 not asserted
	// wantRetryable and wantErrorID are asserted on every row (nil and "" mean
	// none), so no row without an AGY_ERROR line can gain either.
	wantRetryable *bool
	wantErrorID   string
	// wantSignIn is asserted on every row, so no path can gain the sign-in flag
	// unnoticed.
	wantSignIn bool
	// wantUnknownConv is asserted on every row, so no path can gain the
	// unknown-conversation flag unnoticed.
	wantUnknownConv bool
	// wantActionDenied is asserted on every row, so no path can gain the
	// action-denied flag unnoticed.
	wantActionDenied bool
}

// terminalCases is the whole Result/Partial contract in one table, consumed by
// TestStatusTerminalContract (does the code agree?) and by
// TestStatusTerminalContractTableIsWellFormed (does the table itself?).
//
// It exists because this file regressed under three successive incremental fix
// waves, each of which closed one branch's case and left the identical case
// open in a sibling branch: no single test held all the cases together, so a
// change could satisfy the test it was written for while breaking an untested
// peer. Every terminal path appears here, so that cannot happen silently.
//
// The contract the rows encode:
//
//   - Every terminal state carries whatever answer the run produced. A cancel, a
//     timeout, a crash and a 127 all lose the same work, so none of them may
//     report nothing while a sibling reports text.
//   - Partial is decided by where that text came from, not by the state. A
//     response agy itself marked SUCCESS is complete even if the job was then
//     killed, unless the timed-out run's stderr has the print-timeout notice; a
//     clean exit whose stderr shows agy ended the run early (the print-timeout
//     and background-abort rows) is partial too. Any other payload status is agy
//     declining to vouch for it; text rebuilt from the stream is partial. The
//     one exception is a job an older build wrote, whose plain-text out really
//     is complete.
//   - Whichever way a run ended, a payload that reached disk still supplies the
//     conversation to continue and agy's own accounting.
func terminalCases() []terminalCase {
	streamArgs := []string{outputFormatFlag, streamJSONFormat, "-p", "hi"}
	legacyArgs := []string{"--dangerously-skip-permissions", "-p", "hi"}
	return []terminalCase{
		// --- clean exit, terminal payload present -------------------------------
		{
			name: "success payload is the complete answer",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusSuccess, Response: "final"},
			out: "streamed", wantState: StateDone, wantResult: "final",
		}, {
			// agy vouched for the run but the payload carried no text, so the stream
			// is the only answer there is; reporting done-and-empty would assert a
			// completed empty answer.
			name: "success payload with no text falls back to the stream",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusSuccess},
			out: "streamed", wantState: StateDone, wantResult: "streamed", wantPartial: true,
		}, {
			// The bug: an ERROR payload's response used to be discarded entirely on a
			// clean exit, while the unrecognized-status branch beside it kept exactly
			// this text.
			name: "error payload keeps the text it carried",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusError, Response: "got this far", Error: "model unavailable"},
			out: "streamed", wantState: StateFailed, wantResult: "got this far", wantPartial: true,
			wantErrSub: "model unavailable", wantReason: ReasonAgyError,
		}, {
			name: "error payload with no text falls back to the stream",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusError, Error: "model unavailable"},
			out: "streamed", wantState: StateFailed, wantResult: "streamed", wantPartial: true,
			wantErrSub: "model unavailable", wantReason: ReasonAgyError,
		}, {
			name: "error payload with no message still explains itself",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusError},
			wantState: StateFailed, wantErrSub: "without a message", wantReason: ReasonAgyError,
		}, {
			// A quota or rate-limit wall arrives as an ERROR payload like any other,
			// but is transient: it must be told apart from a hard error so a caller
			// can wait out the reset rather than give up. The reset time stays in the
			// message; the reason is what makes it branchable.
			name: "a quota wall is classified as retryable, not a hard error",
			code: 0, res: &streamjson.Result{
				Status: streamjson.StatusError,
				Error:  "Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 21m50s.",
			},
			wantState: StateFailed, wantErrSub: "Resets in 21m50s", wantReason: ReasonQuotaExhausted,
		}, {
			// agy's AI credits wall (issue #202) is the same retryable class, carried
			// in an ERROR payload like a quota wall.
			name: "a credits wall in an error payload is retryable",
			code: 0, res: &streamjson.Result{
				Status: streamjson.StatusError,
				Error:  "Your AI credits balance is too low to continue.",
			},
			wantState: StateFailed, wantErrSub: "credits balance", wantReason: ReasonQuotaExhausted,
		}, {
			// The bug: a response with no status used to report done and NOT partial,
			// so a future agy that renames the status field would have a run cut
			// short by MAX_TURNS reported as a clean, complete answer.
			name: "a response with no status is recoverable but unverified",
			code: 0, res: &streamjson.Result{Response: "an answer"},
			wantState: StateDone, wantResult: "an answer", wantPartial: true,
		}, {
			name: "a payload with no recognized field at all is indeterminate",
			code: 0, res: &streamjson.Result{},
			wantState: StateFailed, wantErrSub: "no status and no response", wantReason: ReasonAgyError,
		}, {
			// A response of only newlines is no text once trimmed, so it is as
			// indeterminate as a payload with no response at all.
			name: "a status-less payload whose response is only a newline is indeterminate",
			code: 0, res: &streamjson.Result{Response: "\n"},
			wantState: StateFailed, wantErrSub: "no status and no response", wantReason: ReasonAgyError,
		}, {
			// The newline-only response must neither count as the payload's text nor
			// hide the streamed text behind it.
			name: "an error payload whose response is only a newline falls back to the stream",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Response: "\n", Error: "model unavailable"},
			out: "streamed", wantState: StateFailed, wantResult: "streamed", wantPartial: true,
			wantErrSub: "model unavailable", wantReason: ReasonAgyError,
		}, {
			// A CRLF line ending is a line ending too: a response of only "\r\n" is no
			// text, in the payload checks and in the streamed fallback alike.
			name: "an error payload whose response is only a CRLF falls back to the stream",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Response: "\r\n", Error: "model unavailable"},
			out: "streamed\r\n", wantState: StateFailed, wantResult: "streamed", wantPartial: true,
			wantErrSub: "model unavailable", wantReason: ReasonAgyError,
		}, {
			name: "a status-less payload whose response is only a CRLF is indeterminate",
			code: 0, res: &streamjson.Result{Response: "\r\n"},
			wantState: StateFailed, wantErrSub: "no status and no response", wantReason: ReasonAgyError,
		}, {
			name: "an indeterminate payload still falls back to the stream",
			code: 0, res: &streamjson.Result{},
			out: "streamed", wantState: StateFailed, wantResult: "streamed", wantPartial: true,
			wantErrSub: "no status and no response", wantReason: ReasonAgyError,
		}, {
			name: "an unrecognized status keeps its response",
			code: 0, res: &streamjson.Result{Status: "MAX_TURNS", Response: "as far as I got"},
			wantState: StateFailed, wantResult: "as far as I got", wantPartial: true,
			wantErrSub: "unrecognized result status", wantReason: ReasonAgyError,
		}, {
			// The no-text sibling of the row above. Every other payload status has
			// one, and the asymmetry is what let this case lose its coverage when
			// four older tests were folded into this table.
			name: "an unrecognized status with no response",
			code: 0, res: &streamjson.Result{Status: "MAX_TURNS"},
			wantState: StateFailed, wantErrSub: "unrecognized result status", wantReason: ReasonAgyError,
		}, {
			name: "an unrecognized status with no response falls back to the stream",
			code: 0, res: &streamjson.Result{Status: "MAX_TURNS"},
			out: "streamed", wantState: StateFailed, wantResult: "streamed", wantPartial: true,
			wantErrSub: "unrecognized result status", wantReason: ReasonAgyError,
		},
		// --- clean exit, but agy killed its outstanding background tasks (#173) --
		{
			// Issue #173: agy exits 0 with a SUCCESS payload, but its stderr shows
			// the root agent went idle and killed outstanding background shell tasks,
			// so the "answer" is only progress narration. Reported as done, a caller
			// trusting state consumes a phantom result, so it is downgraded to a
			// failure that still carries the narration (partial) and the conversation
			// to continue.
			name: "an idle-killed background run is a failure, not a phantom success",
			code: 0, res: &streamjson.Result{
				Status: streamjson.StatusSuccess, Response: "I am waiting for the background task to complete.",
				ConversationID: "cid-bg", NumTurns: 1,
			},
			errFile:   backgroundAbortNotice,
			wantState: StateFailed, wantResult: "I am waiting for the background task to complete.",
			wantPartial: true, wantErrSub: "in the foreground", wantReason: ReasonBackgroundAborted,
			wantConvID: "cid-bg", wantTurns: 1,
		}, {
			// The precision guard: a run that finished its answer and merely leaked a
			// stray background process prints the kill line WITHOUT the idle-wait
			// line, so it is a genuine success and must not be downgraded.
			name: "a stray killed background task without the idle-wait marker stays done",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusSuccess, Response: "the real answer"},
			errFile:   backgroundAbortKillLine + "\n",
			wantState: StateDone, wantResult: "the real answer",
		}, {
			// With no narration there is no text to qualify: the failed state already
			// says no verified answer exists, so partial must not be raised on an
			// empty result.
			name: "an idle-killed background run with no narration is not partial",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusSuccess},
			errFile:   backgroundAbortNotice,
			wantState: StateFailed, wantReason: ReasonBackgroundAborted,
			wantErrSub: "in the foreground",
		}, {
			// The no-payload sibling: cleanExitWithoutPayload marks an outcome-less
			// stream-json run partial even when it has no text, which must not
			// survive the relabel to a failed state.
			name: "a stream-json run with no payload and no text that agy idle-killed is not partial",
			code: 0, args: streamArgs,
			errFile:   backgroundAbortNotice,
			wantState: StateFailed, wantReason: ReasonBackgroundAborted,
			wantErrSub: "in the foreground",
		}, {
			// A hand-staged combination: the exit-0 SUCCESS finished_reason shape was
			// MEASURED against agy 1.4.11 and 1.4.12 with an empty response and no
			// background markers. The filler stands for the lines that follow the two
			// markers in the measured 1.5.3 shape, enough to push them out of the
			// errTailBytes window.
			name: "a SUCCESS print_timeout whose background markers sit beyond the 2000-byte tail is background_aborted",
			code: 0, res: &streamjson.Result{
				Status: streamjson.StatusSuccess, Response: "waiting on the build",
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			errFile:   backgroundAbortNotice + strings.Repeat("some agy chatter line\n", 150),
			wantState: StateFailed, wantResult: "waiting on the build", wantPartial: true,
			wantErrSub: "in the foreground", wantReason: ReasonBackgroundAborted,
		},
		// --- clean exit, but agy's own --print-timeout cut the turn short -------
		{
			// agy returns what it has and exits 0 when its --print-timeout expires
			// mid-turn, with a SUCCESS payload. This is the shape MEASURED against agy
			// 1.2.9: empty response, only the stderr notice to say the turn never
			// finished. Reported as done it would be a complete empty answer.
			name: "a print-timeout expiry with an empty SUCCESS is a timeout, not done",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusSuccess, ConversationID: "cid-pt"},
			errFile:   printTimeoutNotice + "\n",
			wantState: StateFailed, wantErrSub: "--print-timeout expired", wantReason: ReasonTimeout,
			wantConvID: "cid-pt",
		}, {
			// The same expiry after some text streamed: the text is kept, but flagged
			// partial because agy marked SUCCESS on a turn it had not finished.
			name: "a print-timeout expiry keeps the partial response it returned",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusSuccess, Response: "the first half"},
			errFile:   printTimeoutNotice + "\n",
			wantState: StateFailed, wantResult: "the first half", wantPartial: true,
			wantErrSub: "--print-timeout expired", wantReason: ReasonTimeout,
		}, {
			// agy 1.4.11 added finished_reason to the result. A SUCCESS payload that
			// names print_timeout is agy's own structured statement that the turn was
			// cut short, so it must not depend on the stderr notice, which a bounded
			// tail can lose. This row has text and no notice; the shape agy 1.4.11
			// and 1.4.12 produced (MEASURED) has an empty response and the notice, see
			// the next row.
			name: "a SUCCESS payload with finished_reason print_timeout is a timeout without the stderr notice",
			code: 0, res: &streamjson.Result{
				Status: streamjson.StatusSuccess, Response: "the first half",
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			wantState: StateFailed, wantResult: "the first half", wantPartial: true,
			wantErrSub: "--print-timeout expired", wantReason: ReasonTimeout,
		}, {
			// MEASURED against agy 1.4.11 and 1.4.12 (--print-timeout 8s, a foreground
			// sleep): exit 0, a SUCCESS payload with an empty response and
			// finished_reason print_timeout, the stderr notice, no AGY_ERROR line.
			name: "a 1.4.x expiry at exit 0 with an empty SUCCESS and finished_reason is a timeout with no result",
			code: 0, res: &streamjson.Result{
				Status: streamjson.StatusSuccess, ConversationID: "cid-pt14",
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			errFile:   printTimeoutNotice + "\n",
			wantState: StateFailed, wantErrSub: "--print-timeout expired", wantReason: ReasonTimeout,
			wantConvID: "cid-pt14",
		}, {
			// Only the background markers are matched in the wide window; the
			// print-timeout notice counts only in the last errTailBytes. A notice with
			// more than that after it is not read as this run's expiry.
			name: "a print-timeout notice beyond the 2000-byte tail does not downgrade a done run",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusSuccess, Response: "the real answer"},
			errFile:   printTimeoutNotice + "\n" + strings.Repeat("some agy chatter line\n", 150),
			wantState: StateDone, wantResult: "the real answer",
		}, {
			// With no terminal payload the streamed text is the answer, as on every
			// other no-payload path, and it is partial.
			name: "a print-timeout expiry with no payload carries the stream",
			code: 0, out: "streamed so far", args: streamArgs,
			errFile:   printTimeoutNotice + "\n",
			wantState: StateFailed, wantResult: "streamed so far", wantPartial: true,
			wantErrSub: "--print-timeout expired", wantReason: ReasonTimeout,
		}, {
			// The notice must not overwrite a more specific failure agy already
			// reported. A quota wall keeps its reason and its reset window, so the
			// caller is still told to wait rather than to continue at once.
			name: "a quota wall with the print-timeout notice stays quota_exhausted",
			code: 0, res: &streamjson.Result{
				Status: streamjson.StatusError,
				Error:  "Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 21m50s.",
			},
			errFile:   printTimeoutNotice + "\n",
			wantState: StateFailed, wantErrSub: "Resets in 21m50s", wantReason: ReasonQuotaExhausted,
		}, {
			// The same for an ordinary ERROR payload: agy's own message survives.
			name: "an error payload with the print-timeout notice keeps its message",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusError, Error: "model unavailable"},
			errFile:   printTimeoutNotice + "\n",
			wantState: StateFailed, wantErrSub: "model unavailable", wantReason: ReasonAgyError,
		}, {
			// Should both notices ever appear together, background_aborted wins: its
			// advice (keep verification in the foreground) is the safe one, where a
			// timeout's "continue this conversation" invites launching the same
			// background command again.
			name: "the background-abort markers take precedence over the print-timeout notice",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusSuccess, Response: "waiting on the build"},
			errFile:   backgroundAbortNotice + printTimeoutNotice + "\n",
			wantState: StateFailed, wantResult: "waiting on the build", wantPartial: true,
			wantErrSub: "in the foreground", wantReason: ReasonBackgroundAborted,
		}, {
			// The near tie: agy's timer fired first and wrote a SUCCESS payload for the
			// unfinished turn, then the hard kill landed and the sentinel reads 124.
			// The response is kept, but it is not the complete answer agy's SUCCESS
			// would otherwise vouch for.
			name: "a hard-killed run whose stderr has the print-timeout notice is partial",
			code: jobstore.ExitTimeout, res: &streamjson.Result{Status: streamjson.StatusSuccess, Response: "the first half"},
			errFile:   printTimeoutNotice + "\n",
			wantState: StateFailed, wantResult: "the first half", wantPartial: true,
			wantErrSub: "timeout", wantReason: ReasonTimeout,
		}, {
			// The empty sibling of the near-tie row: with no text there is nothing to
			// flag, so Partial stays false.
			name: "a hard-killed run with an empty response and the notice is not partial",
			code: jobstore.ExitTimeout, res: &streamjson.Result{Status: streamjson.StatusSuccess},
			errFile:   printTimeoutNotice + "\n",
			wantState: StateFailed, wantErrSub: "timeout", wantReason: ReasonTimeout,
		}, {
			// The negative control: a line that mentions the print timeout but not
			// the partial-output return is not agy's expiry notice.
			name: "a print timeout mention without the partial-output notice stays done",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusSuccess, Response: "the real answer"},
			errFile:   "note: print timeout is set to 30m\n",
			wantState: StateDone, wantResult: "the real answer",
		},
		// --- agy 1.5.0+: an expired --print-timeout exits 3 with finished_reason --
		{
			// MEASURED against agy 1.5.3. The turn-in-progress text has "print timeout"
			// but no "background task", so this row also pins the precision of the
			// background wording matcher.
			name: "a 1.5 print-timeout expiry at exit 3 with no text is a timeout",
			code: 3, res: &streamjson.Result{
				Status: streamjson.StatusError, Error: finishedPrintTimeoutError,
				FinishedReason: streamjson.FinishedReasonPrintTimeout, ConversationID: "cid-pt5",
			},
			errFile:   finishedPrintTimeoutStderr,
			wantState: StateFailed, wantReason: ReasonTimeout, wantConvID: "cid-pt5",
			wantErrSub:    ". agy reported: print timeout after 12s",
			wantRetryable: new(false),
		}, {
			// The relabel leaves the text and the partial flag to carryText, which a
			// row with no text cannot show.
			name: "a 1.5 print-timeout expiry keeps the text it returned, flagged partial",
			code: 3, res: &streamjson.Result{
				Status: streamjson.StatusError, Response: "the first half", Error: finishedPrintTimeoutError,
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			errFile:   finishedPrintTimeoutStderr,
			wantState: StateFailed, wantResult: "the first half", wantPartial: true,
			wantReason: ReasonTimeout, wantErrSub: "--print-timeout expired",
			wantRetryable: new(false),
		}, {
			// The same physical event as the exit-0 background abort of agy 1.2.9 to
			// 1.4.x, so it gets the same reason: continuing the conversation would
			// launch the background command again.
			name: "a 1.5 background-task expiry at exit 3 is background_aborted",
			code: 3, res: &streamjson.Result{
				Status: streamjson.StatusError, Response: "started\n", Error: finishedBackgroundTimeoutError,
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			errFile:   finishedBackgroundTimeoutStderr,
			wantState: StateFailed, wantResult: "started", wantPartial: true,
			wantReason: ReasonBackgroundAborted, wantErrSub: "in the foreground",
			wantRetryable: new(false),
		}, {
			// Stderr holds only the error: and AGY_ERROR lines (the marker lines are
			// absent, as from an agy that stops printing them; NOT MEASURED). The
			// payload's own wording must then carry the classification, and it names the
			// command terminated.
			name: "a 1.5 background-task expiry without the stderr markers is still background_aborted",
			code: 3, res: &streamjson.Result{
				Status: streamjson.StatusError, Response: "started\n", Error: finishedBackgroundTimeoutError,
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			errFile:   finishedBackgroundTimeoutTail,
			wantState: StateFailed, wantResult: "started", wantPartial: true,
			wantReason: ReasonBackgroundAborted, wantErrSub: "agy reported: print timeout after 25s",
			wantRetryable: new(false),
		}, {
			// MEASURED against agy 1.5.3 with two background tasks: the wait wording
			// counts them ("2 background task(s)") and names each terminated command.
			name: "a 1.5 two-task background wait expiry is background_aborted",
			code: 3, res: &streamjson.Result{
				Status: streamjson.StatusError, Response: "started\n", Error: finishedMultiTaskTimeoutError,
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			errFile:   finishedMultiTaskTimeoutStderr,
			wantState: StateFailed, wantResult: "started", wantPartial: true,
			wantReason: ReasonBackgroundAborted, wantErrSub: "agy reported: print timeout after 1m10s",
			wantRetryable: new(false),
		}, {
			// MEASURED against agy 1.5.3: tasks were already running when the deadline
			// cut the turn, but the payload says the turn was in progress and stderr
			// lacks the idle line, so neither background signal fires and the run is a
			// timeout whose reported error names the terminated tasks.
			name: "a 1.5 in-progress expiry that terminated started tasks is a timeout",
			code: 3, res: &streamjson.Result{
				Status: streamjson.StatusError, Error: finishedInProgressTasksError,
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			errFile:   finishedInProgressTasksStderr,
			wantState: StateFailed, wantReason: ReasonTimeout,
			wantErrSub:    "terminated 00000000-0000-4000-8000-000000000003/task-2 (sleep 120",
			wantRetryable: new(false),
		}, {
			// The payload names the terminated command, and the text classifier reads
			// "quota" anywhere in it. finished_reason is the structured signal, so a
			// command that mentions quota must not make the run quota_exhausted.
			name: "a 1.5 background-task expiry whose command mentions quota is still background_aborted",
			code: 3, res: &streamjson.Result{
				Status: streamjson.StatusError, Response: "started\n",
				Error:          strings.ReplaceAll(finishedBackgroundTimeoutError, "sleep 120", "go test -run TestQuota ./..."),
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			errFile:   strings.ReplaceAll(finishedBackgroundTimeoutStderr, "sleep 120", "go test -run TestQuota ./..."),
			wantState: StateFailed, wantResult: "started", wantPartial: true,
			wantReason: ReasonBackgroundAborted, wantErrSub: "in the foreground",
			wantRetryable: new(false),
		}, {
			// An expiry before any narration: nothing to flag partial, so the
			// relabel must not raise the flag for a result that is empty.
			name: "a 1.5 background-task expiry with no text is not partial",
			code: 3, res: &streamjson.Result{
				Status: streamjson.StatusError, Error: finishedBackgroundTimeoutError,
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			errFile:   finishedBackgroundTimeoutStderr,
			wantState: StateFailed, wantReason: ReasonBackgroundAborted,
			wantErrSub: "in the foreground", wantRetryable: new(false),
		}, {
			// The marker leg alone: the payload wording here is synthetic (it names no
			// background task, as a reworded future message might), so only the
			// stderr markers can classify it.
			name: "a 1.5 print-timeout expiry with the background-abort markers is background_aborted",
			code: 3, res: &streamjson.Result{
				Status: streamjson.StatusError, Response: "started\n",
				Error:          "print timeout after 25s; the response may be incomplete",
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			errFile:   finishedBackgroundTimeoutStderr,
			wantState: StateFailed, wantResult: "started", wantPartial: true,
			wantReason: ReasonBackgroundAborted, wantErrSub: "in the foreground",
			wantRetryable: new(false),
		}, {
			// A structured RESOURCE_EXHAUSTED status keeps the quota_exhausted reason
			// applyAgyError promoted, even when finished_reason names the expiry. The
			// payload error deliberately does not read as quota, so the reason can only
			// come from the structured line. Synthetic, NOT MEASURED: no 429 capture
			// exists (issue #183).
			name: "a 1.5 print-timeout expiry with a structured quota status stays quota_exhausted",
			code: 3, res: &streamjson.Result{
				Status: streamjson.StatusError, Error: "request failed",
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			errFile: "[agy] print timeout after 12s with turn in progress; returning partial output\n" +
				wireAgyErrorPrefix + `{"short_error":"RESOURCE_EXHAUSTED (code 429): try later","retryable":true,"error_id":"e-1"}` + "\n",
			wantState: StateFailed, wantReason: ReasonQuotaExhausted,
			wantErrSub: "request failed", noErrSub: "--print-timeout expired",
			wantRetryable: new(true), wantErrorID: "e-1",
		}, {
			// The same expiry when the quota status arrives only in the line's own
			// status key. The agy 1.5.3 print-timeout lines MEASURED here carry one (it
			// reads DEADLINE_EXCEEDED) while their short_error has no canonical prefix.
			// Synthetic, NOT MEASURED: no quota line has been captured.
			name: "a 1.5 print-timeout expiry with a quota status key stays quota_exhausted",
			code: 3, res: &streamjson.Result{
				Status: streamjson.StatusError, Error: "request failed",
				FinishedReason: streamjson.FinishedReasonPrintTimeout,
			},
			errFile: "[agy] print timeout after 12s with turn in progress; returning partial output\n" +
				wireAgyErrorPrefix + `{"short_error":"request failed","status":"RESOURCE_EXHAUSTED","retryable":true}` + "\n",
			wantState: StateFailed, wantReason: ReasonQuotaExhausted,
			wantErrSub: "request failed", noErrSub: "--print-timeout expired",
			wantRetryable: new(true),
		},
		// --- clean exit, no terminal payload ------------------------------------
		{
			name: "a stream-json run with no payload was cut short",
			code: 0, out: "half an answer", args: streamArgs,
			wantState: StateDone, wantResult: "half an answer", wantPartial: true,
		}, {
			// A job an older agy-mcp wrote has a complete plain-text out and no
			// payload, because that build never wrote one. Calling it partial would
			// tell the caller a finished answer may be truncated for the whole TTL
			// after an upgrade.
			name: "a legacy job's plain-text output is complete",
			code: 0, out: "a complete v1 answer", args: legacyArgs,
			wantState: StateDone, wantResult: "a complete v1 answer",
		},
		// --- cancelled ----------------------------------------------------------
		{
			name: "a cancel with no payload carries the stream",
			code: jobstore.ExitSIGTERM, out: "got this far",
			wantState: StateCancelled, wantResult: "got this far", wantPartial: true,
		}, {
			// agy printed its result and then hung, so the run was killed with a
			// finished answer already on disk. Preferring the stream, or flagging the
			// payload because the state is not done, would both discard a complete
			// answer the caller asked for.
			name: "a cancel after a success payload is not partial",
			code: jobstore.ExitSIGTERM,
			res: &streamjson.Result{
				Status: streamjson.StatusSuccess, Response: "finished",
				ConversationID: "cid-cancelled", NumTurns: 4,
			},
			out: "streamed", wantState: StateCancelled, wantResult: "finished",
			// A run cut short still has a conversation worth continuing and
			// accounting worth reporting, and both come off the payload rather
			// than the exit code. Nothing pinned that on a non-zero exit, so
			// deleting the epilogue that carries them passed the whole suite.
			wantConvID: "cid-cancelled", wantTurns: 4,
		}, {
			// The control above has no finished_reason. agy's changelog (1.4.11) says
			// the field names why a turn ended early, so a SUCCESS response that
			// carries one is not the complete answer. MEASURED against agy 1.5.3, a
			// SIGTERM mid-run wrote an ERROR payload with finished_reason interrupted and
			// an empty response; this SUCCESS variant is hand-staged to pin carryText's
			// finished_reason clause.
			name: "a cancel after a SUCCESS payload agy marked interrupted is partial",
			code: jobstore.ExitSIGTERM,
			res: &streamjson.Result{
				Status: streamjson.StatusSuccess, Response: "finished so far", FinishedReason: "interrupted",
			},
			wantState: StateCancelled, wantResult: "finished so far", wantPartial: true,
		}, {
			// The bug: the payload branch never set Partial, so truncated text
			// arriving with an ERROR status was reported as a complete answer.
			name: "a cancel after an error payload is partial",
			code: jobstore.ExitSIGTERM, res: &streamjson.Result{Status: streamjson.StatusError, Response: "partial text"},
			out: "streamed", wantState: StateCancelled, wantResult: "partial text", wantPartial: true,
		}, {
			name: "a SIGINT is a cancel like a SIGTERM",
			code: jobstore.ExitSIGINT, out: "got this far",
			wantState: StateCancelled, wantResult: "got this far", wantPartial: true,
		}, {
			// The failed half of "a response agy marked SUCCESS is complete even
			// when the job then ended badly". Only the cancelled half was pinned,
			// so a rule that flagged every non-done state as partial passed the
			// whole suite.
			name: "a timeout after a success payload is not partial",
			code: jobstore.ExitTimeout, res: &streamjson.Result{Status: streamjson.StatusSuccess, Response: "finished"},
			out: "streamed", wantState: StateFailed, wantResult: "finished",
			wantErrSub: "timeout", wantReason: ReasonTimeout,
		}, {
			name: "a crash after a success payload is not partial",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusSuccess, Response: "finished"},
			out: "streamed", wantState: StateFailed, wantResult: "finished",
			wantErrSub: "exit 1", wantReason: ReasonAgyError,
		},
		// --- timed out, crashed, spawn-failed -----------------------------------
		{
			name: "a timeout carries the stream",
			code: jobstore.ExitTimeout, out: "as far as I got",
			wantState: StateFailed, wantResult: "as far as I got", wantPartial: true,
			wantErrSub: "timeout", wantReason: ReasonTimeout,
		}, {
			// The bug: 127 never carried any text, though the branch beside it
			// argues that a crashed run loses its answer exactly as a timed-out one
			// does. A true spawn failure has no text, so nothing is lost there; a
			// genuine agy exiting 127 does.
			name: "a real agy 127 carries the stream",
			code: jobstore.ExitSpawnFail, out: "agy said this much",
			wantState: StateFailed, wantResult: "agy said this much", wantPartial: true,
			wantErrSub: "could not exec the agy binary", wantReason: ReasonSpawnFailed,
		}, {
			name:      "a true spawn failure has nothing to carry",
			code:      jobstore.ExitSpawnFail,
			wantState: StateFailed, wantErrSub: "could not exec the agy binary", wantReason: ReasonSpawnFailed,
		}, {
			name: "a crash carries the stream and the stderr tail",
			code: 1, out: "partial", errFile: "panic: boom",
			wantState: StateFailed, wantResult: "partial", wantPartial: true,
			wantErrSub: "panic: boom", wantReason: ReasonAgyError,
		}, {
			// A non-zero exit whose stderr is a quota wall (agy usually reports one in
			// its payload, but may exit non-zero with it only on stderr) is still
			// classified as retryable off the stderr tail, not flatly as agy_error.
			name: "a non-zero exit with a quota wall on stderr is retryable",
			code: 1, errFile: "Error: 429 Too Many Requests: rate limit exceeded",
			wantState: StateFailed, wantErrSub: "rate limit", wantReason: ReasonQuotaExhausted,
		}, {
			// The credits wall on one stderr line among others still classifies (the
			// matcher is line-scoped, not whole-message).
			name: "a non-zero exit with a credits wall on a stderr line is retryable",
			code: 1, errFile: "starting turn\nYour AI credits balance is too low to continue.\n",
			wantState: StateFailed, wantErrSub: "credits balance", wantReason: ReasonQuotaExhausted,
		}, {
			// A payload's own message outranks the stderr tail: agy reports failures
			// it survives in band, where the exit code says less.
			name: "a crash with an error payload uses its message and text",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Response: "partial text", Error: "model unavailable"},
			out: "streamed", errFile: "some stderr",
			wantState: StateFailed, wantResult: "partial text", wantPartial: true,
			wantErrSub: "model unavailable", wantReason: ReasonAgyError,
		},
		// --- agy before 1.1.28 reports an expired --print-timeout as an in-band
		// ERROR (MEASURED against agy 1.1.15 and 1.1.27, issue #192): exit 1, the
		// exact text below, empty stderr. It is a timeout only when the job ran
		// its own timeout; the same text arriving early is some other failure.
		{
			name: "pre-1.1.28 print-timeout expiry at its deadline is a timeout",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Error: "timeout waiting for response", ConversationID: "c1"},
			timeout: 8 * time.Second, ranFor: 9 * time.Second,
			wantState: StateFailed, wantErrSub: "--print-timeout expired", wantReason: ReasonTimeout, wantConvID: "c1",
		}, {
			// CompletedAt is a file mtime, so a coarse filesystem can read a real
			// expiry up to a second short.
			name: "pre-1.1.28 expiry read within the mtime slack is still a timeout",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Error: legacyPrintTimeoutError, ConversationID: "c1"},
			timeout: 8 * time.Second, ranFor: 7500 * time.Millisecond,
			wantState: StateFailed, wantErrSub: "--print-timeout expired", wantReason: ReasonTimeout, wantConvID: "c1",
		}, {
			name: "the same error long before the deadline stays agy_error",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Error: legacyPrintTimeoutError, ConversationID: "c1"},
			timeout:   30 * time.Minute,
			wantState: StateFailed, wantErrSub: legacyPrintTimeoutError, wantReason: ReasonAgyError, wantConvID: "c1",
		}, {
			name: "a near-miss timeout error at the deadline stays agy_error",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Error: legacyPrintTimeoutError + " from MCP server"},
			timeout: 8 * time.Second, ranFor: 9 * time.Second,
			wantState: StateFailed, wantErrSub: legacyPrintTimeoutError + " from MCP server", wantReason: ReasonAgyError,
		}, {
			// A structured quota line on stderr outranks the print-timeout reading:
			// the reason stays quota_exhausted and agy's own text stays the error.
			name: "the same error at the deadline with a quota line on stderr stays quota_exhausted",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Error: legacyPrintTimeoutError},
			errFile: wireAgyErrorPrefix + `{"short_error":"RESOURCE_EXHAUSTED (code 429): try later","retryable":true}` + "\n",
			timeout: 8 * time.Second, ranFor: 9 * time.Second,
			wantState: StateFailed, wantErrSub: legacyPrintTimeoutError, noErrSub: "--print-timeout expired",
			wantReason: ReasonQuotaExhausted, wantRetryable: new(true),
		}, {
			name: "the same error on a job with no recorded timeout stays agy_error",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Error: legacyPrintTimeoutError},
			ranFor:    9 * time.Second,
			wantState: StateFailed, wantErrSub: legacyPrintTimeoutError, wantReason: ReasonAgyError,
		},
		// --- agy's structured AGY_ERROR stderr line (issue #183) ------------------
		{
			name: "exit 3 with an error payload reads agy's AGY_ERROR line",
			code: 3, res: &streamjson.Result{Status: streamjson.StatusError, Error: measuredAgyErrorLine1, ConversationID: "c1"},
			errFile:   measuredAgyErrorStderr,
			wantState: StateFailed, wantErrSub: measuredAgyErrorLine1, wantReason: ReasonAgyError, wantConvID: "c1",
			wantRetryable: new(false), wantErrorID: measuredAgyErrorID,
		}, {
			// MEASURED against agy 1.5.3 for a model the account's region does not serve:
			// exit 3, the payload text is agy's own wording with finished_reason error, and
			// the AGY_ERROR line keeps its `NOT_FOUND (code 404):` prefix, with retryable
			// false, an error_id and no status key. The line's object is the 1.3.1 fixture.
			name: "a 1.5 model-not-served failure keeps the AGY_ERROR verdict and agy_error",
			code: 3, res: &streamjson.Result{
				Status: streamjson.StatusError, ConversationID: "c15", FinishedReason: "error",
				Error: "Selected model is not supported in the selected location.",
			},
			errFile:   "error: Selected model is not supported in the selected location.\n" + wireAgyErrorPrefix + measuredAgyErrorJSON + "\n",
			wantState: StateFailed, wantErrSub: "Selected model is not supported", wantReason: ReasonAgyError, wantConvID: "c15",
			wantRetryable: new(false), wantErrorID: measuredAgyErrorID,
		}, {
			name: "exit 0 error payload reads agy's AGY_ERROR line",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusError, Error: measuredAgyErrorLine1, ConversationID: "c1"},
			errFile:   measuredAgyErrorStderr,
			wantState: StateFailed, wantErrSub: measuredAgyErrorLine1, wantReason: ReasonAgyError, wantConvID: "c1",
			wantRetryable: new(false), wantErrorID: measuredAgyErrorID,
		}, {
			// The error text is the stderr tail with its AGY_ERROR line reduced to the
			// canonical status (issue #205); the retryable and error_id fields come
			// from the line itself.
			name: "exit 3 with no payload reads agy's AGY_ERROR line",
			code: 3, errFile: measuredAgyErrorStderr,
			wantState: StateFailed, wantErrSub: "exit 3: error: " + measuredAgyErrorLine1 + "\n" + wireAgyErrorPrefix + "NOT_FOUND (code 404)", wantReason: ReasonAgyError,
			wantRetryable: new(false), wantErrorID: measuredAgyErrorID,
		}, {
			name: "a 127 reduces agy's AGY_ERROR line in the stderr it appends",
			code: jobstore.ExitSpawnFail, errFile: measuredAgyErrorStderr,
			wantState: StateFailed, wantErrSub: "; stderr: error: " + measuredAgyErrorLine1 + "\n" + wireAgyErrorPrefix + "NOT_FOUND (code 404)", wantReason: ReasonSpawnFailed,
		}, {
			// Synthetic wording. The status UNAVAILABLE does not promote in
			// applyAgyError, so the quota_exhausted reason can only come from
			// classifying the stderr text before the reduction removed "quota".
			name: "classification reads short_error wording before the reduction",
			code: 3, errFile: wireAgyErrorPrefix + `{"short_error":"UNAVAILABLE (code 503): Individual quota reached. Resets in 21m50s.","retryable":true,"error_id":"e-2"}` + "\n",
			wantState: StateFailed, wantErrSub: "exit 3: AGY_ERROR: UNAVAILABLE (code 503)", wantReason: ReasonQuotaExhausted,
			wantRetryable: new(true), wantErrorID: "e-2",
		}, {
			// Synthetic: no captured RESOURCE_EXHAUSTED sample exists.
			name: "a RESOURCE_EXHAUSTED status is a quota wall",
			code: 3, res: &streamjson.Result{Status: streamjson.StatusError, Error: "request failed"},
			errFile:   wireAgyErrorPrefix + `{"short_error":"RESOURCE_EXHAUSTED (code 429): try later","retryable":true,"error_id":"e-1"}` + "\n",
			wantState: StateFailed, wantErrSub: "request failed", wantReason: ReasonQuotaExhausted,
			wantRetryable: new(true), wantErrorID: "e-1",
		}, {
			name: "a wording-matched quota wall is not demoted by another status",
			code: 3, res: &streamjson.Result{Status: streamjson.StatusError, Error: "Individual quota reached. Resets in 21m50s."},
			errFile:   measuredAgyErrorStderr,
			wantState: StateFailed, wantErrSub: "Individual quota reached", wantReason: ReasonQuotaExhausted,
			wantRetryable: new(false), wantErrorID: measuredAgyErrorID,
		}, {
			name: "a malformed AGY_ERROR line changes nothing",
			code: 3, res: &streamjson.Result{Status: streamjson.StatusError, Error: "boom"},
			errFile:   wireAgyErrorPrefix + `{"retryable":fal` + "\n",
			wantState: StateFailed, wantErrSub: "boom", wantReason: ReasonAgyError,
		}, {
			name: "a success payload ignores an AGY_ERROR line",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusSuccess, Response: "final"},
			errFile: measuredAgyErrorStderr, wantState: StateDone, wantResult: "final",
		}, {
			name: "a non-zero exit after a SUCCESS payload ignores an AGY_ERROR line",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusSuccess, Response: "final"},
			errFile:   measuredAgyErrorStderr,
			wantState: StateFailed, wantResult: "final", wantErrSub: "exit 1", wantReason: ReasonAgyError,
		}, {
			// The payload error alone is ambiguous; the flag comes from stderr. State,
			// reason and error stay what they were before the flag existed (issue #214).
			name: "a sign-in failure keeps agy_error and is flagged for recovery advice",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Error: "authentication failed or timed out"},
			errFile:   signInStderr,
			wantState: StateFailed, wantErrSub: "authentication failed or timed out", wantReason: ReasonAgyError,
			wantSignIn: true,
		}, {
			// Empty-config OAuth URL prompt MEASURED against agy 1.4.8 and 1.5.16 (issue #228).
			name: "empty-config OAuth URL sign-in failure with ERROR payload keeps agy_error and sets SignInRequired",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Error: "authentication failed or timed out", FinishedReason: "error"},
			errFile:   signInURLStderr,
			wantState: StateFailed, wantErrSub: "authentication failed or timed out", noErrSub: "accounts.google.com",
			wantReason: ReasonAgyError, wantSignIn: true,
		}, {
			name: "empty-config OAuth URL sign-in failure without result payload omits URL from error and sets SignInRequired",
			code: 1, errFile: signInURLStderr,
			wantState: StateFailed, wantErrSub: "Please visit the URL to log in:", noErrSub: "accounts.google.com",
			wantReason: ReasonAgyError, wantSignIn: true,
		}, {
			// When errTailBytes cuts inside an over-long OAuth URL line, readStderrCopy
			// withholds the URL and readStderrNotices still flags SignInRequired via
			// copyWindow so detection and redaction stay aligned (issue #228).
			name: "empty-config OAuth URL cut by errTailBytes withholds URL and still sets SignInRequired",
			code: 1, errFile: signInURLPrompt + "\n  " + signInURLToken + "&pad=" + strings.Repeat("z", errTailBytes+100) + "\n",
			wantState: StateFailed, wantErrSub: "exit 1: " + signInURLWithheld, noErrSub: "secret-oauth-state",
			wantReason: ReasonAgyError, wantSignIn: true,
		}, {
			// agy 1.5.16 waits 60s for OAuth before exiting 1; a shorter job timeout
			// kills it with ExitTimeout (124), which stays ReasonTimeout without
			// SignInRequired or any URL echoed (issue #228).
			name: "short timeout beating agy's 60s OAuth wait stays timeout without SignInRequired or URL",
			code: jobstore.ExitTimeout, errFile: signInURLStderr,
			wantState: StateFailed, wantErrSub: "exceeded its timeout", noErrSub: "accounts.google.com",
			wantReason: ReasonTimeout, wantSignIn: false,
		}, {
			// MEASURED against agy 1.6.0 (issue #285): the id agy does not have is
			// echoed in the payload and quoted in its error, and stderr carries no
			// AGY_ERROR line.
			name: "an unknown conversation keeps agy_error and is flagged for recovery advice",
			code: 1, continues: "c1",
			res:       &streamjson.Result{Status: streamjson.StatusError, Error: unknownC1Error, ConversationID: "c1", FinishedReason: "error"},
			errFile:   "error: " + unknownC1Error + "\n",
			wantState: StateFailed, wantErrSub: unknownC1Error, wantReason: ReasonAgyError, wantConvID: "c1",
			wantUnknownConv: true,
		}, {
			// The same payload read by applyResult, which is also how a job whose
			// supervisor died before writing the sentinel is classified.
			name: "an unknown conversation is flagged from the payload without a non-zero exit",
			code: 0, continues: "c1",
			res:       &streamjson.Result{Status: streamjson.StatusError, Error: unknownC1Error, ConversationID: "c1", FinishedReason: "error"},
			wantState: StateFailed, wantErrSub: unknownC1Error, wantReason: ReasonAgyError, wantConvID: "c1",
			wantUnknownConv: true,
		}, {
			// The payload's own conversation id is not proof of a continuation: this
			// run asked for none, so telling it to drop conversation_id would be wrong
			// advice. Exit 0, because applyResult takes the payload's id into the
			// status before the check.
			name:      "a fresh run whose error names its own conversation is not flagged",
			code:      0,
			res:       &streamjson.Result{Status: streamjson.StatusError, Error: unknownC1Error, ConversationID: "c1"},
			wantState: StateFailed, wantErrSub: unknownC1Error, wantReason: ReasonAgyError, wantConvID: "c1",
		}, {
			// MEASURED against agy 1.6.0: the id is quoted as Go's %q does.
			name: "an unknown conversation id that needs escaping is flagged",
			code: 1, continues: `"c1"`,
			res:       &streamjson.Result{Status: streamjson.StatusError, Error: `conversation "\"c1\"" not found`, ConversationID: `"c1"`},
			wantState: StateFailed, wantErrSub: "not found", wantReason: ReasonAgyError, wantConvID: `"c1"`,
			wantUnknownConv: true,
		}, {
			// MEASURED against agy 1.6.0. The payload error is classified on one path and
			// the stderr line on the other, so the next row drops the payload.
			name: "an unknown conversation id that holds a quota word stays agy_error",
			code: 1, continues: "quota-review",
			res:       &streamjson.Result{Status: streamjson.StatusError, Error: `conversation "quota-review" not found`, ConversationID: "quota-review"},
			wantState: StateFailed, wantErrSub: "not found", wantReason: ReasonAgyError, wantConvID: "quota-review",
			wantUnknownConv: true,
		}, {
			name: "an unknown conversation id that holds a quota word stays agy_error from stderr alone",
			code: 1, continues: "quota-review",
			errFile:   `error: conversation "quota-review" not found` + "\n",
			wantState: StateFailed, wantErrSub: "not found", wantReason: ReasonAgyError, wantConvID: "quota-review",
		}, {
			// The stderr tail opens inside the id, so one of the two phrases that
			// identify the line is before it (issue #289).
			name: "an unknown conversation line that the stderr tail cuts stays agy_error",
			code: 1, continues: longQuotaID,
			errFile:   `error: conversation "` + longQuotaID + `" not found` + "\n",
			wantState: StateFailed, wantErrSub: `-quota" not found`, wantReason: ReasonAgyError, wantConvID: longQuotaID,
		}, {
			name: "an unknown agent line that the stderr tail cuts stays agy_error",
			code: 1, errFile: longUnknownAgentStderr,
			wantState: StateFailed, wantErrSub: "quota-watcher)", wantReason: ReasonAgyError,
		}, {
			name: "a quota wall after an unknown agent line that the stderr tail cuts stays quota_exhausted",
			code: 1, errFile: longUnknownAgentStderr + "provider returned a rate limit response\n",
			wantState: StateFailed, wantErrSub: "quota-watcher)\nprovider returned", wantReason: ReasonQuotaExhausted,
		}, {
			name: "a json_schema path that holds a quota word stays agy_error",
			code: 1, errFile: quotaSchemaPathStderr + "\n",
			wantState: StateFailed, wantErrSub: "exit 1: " + quotaSchemaPathStderr, wantReason: ReasonAgyError,
		}, {
			// About six mistyped properties make agy's error longer than the tail
			// (MEASURED against agy 1.6.0), so the tail holds only its later lines.
			name:      "a json_schema error longer than the stderr tail stays agy_error",
			code:      1,
			errFile:   "Error: invalid --json-schema: invalid JSON Schema standard validation\n" + strings.Repeat("    - at '/properties/quota': 'allOf' failed\n", errTailBytes/40),
			wantState: StateFailed, wantErrSub: "- at '/properties/quota': 'allOf' failed", wantReason: ReasonAgyError,
		}, {
			name:      "a json_schema error longer than the stderr lookback stays agy_error",
			code:      1,
			errFile:   "Error: invalid --json-schema: invalid JSON Schema standard validation\n" + strings.Repeat("    - at '/properties/quota': 'allOf' failed\n", (errTailBytes+agyErrorLookback)/40),
			wantState: StateFailed, wantErrSub: "- at '/properties/quota': 'allOf' failed", wantReason: ReasonAgyError,
		}, {
			name:      "a json_schema error whose marker the stderr tail cuts stays agy_error",
			code:      1,
			errFile:   "Error: invalid --json-sch" + quotaSchemaCutTail + strings.Repeat("x", errTailBytes-len(quotaSchemaCutTail)),
			wantState: StateFailed, wantErrSub: "exit 1: " + quotaSchemaCutTail, wantReason: ReasonAgyError,
		}, {
			name:      "a quota wall before a json_schema error on stderr stays quota_exhausted",
			code:      1,
			errFile:   "provider returned a rate limit response\n" + quotaSchemaPathStderr + "\n",
			wantState: StateFailed, wantErrSub: "exit 1: provider returned a rate limit response", wantReason: ReasonQuotaExhausted,
		}, {
			name:      "a model name that holds a quota word stays agy_error",
			code:      1,
			res:       &streamjson.Result{Status: streamjson.StatusError, Error: quotaModelError},
			errFile:   "error: " + quotaModelError + "\n",
			wantState: StateFailed, wantErrSub: quotaModelError, wantReason: ReasonAgyError,
		}, {
			name:      "a fresh run is not flagged for an empty id",
			code:      1,
			res:       &streamjson.Result{Status: streamjson.StatusError, Error: `conversation "" not found`},
			wantState: StateFailed, wantErrSub: "not found", wantReason: ReasonAgyError,
		}, {
			// agy answered before the kill landed, so continuing the id cannot work.
			name: "a cancel just after agy reported an unknown conversation keeps the flag",
			code: jobstore.ExitSIGTERM, continues: "c1",
			res:       &streamjson.Result{Status: streamjson.StatusError, Error: unknownC1Error, ConversationID: "c1"},
			wantState: StateCancelled, wantConvID: "c1", wantUnknownConv: true,
		}, {
			name: "a timeout just after agy reported an unknown conversation keeps the flag",
			code: jobstore.ExitTimeout, continues: "c1",
			res:       &streamjson.Result{Status: streamjson.StatusError, Error: unknownC1Error, ConversationID: "c1"},
			wantState: StateFailed, wantErrSub: "exceeded its timeout", wantReason: ReasonTimeout, wantConvID: "c1",
			wantUnknownConv: true,
		}, {
			name: "a longer error that quotes the unknown-conversation text is not flagged",
			code: 1, continues: "c1",
			res:       &streamjson.Result{Status: streamjson.StatusError, Error: "tool failed: " + unknownC1Error, ConversationID: "c1"},
			wantState: StateFailed, wantErrSub: unknownC1Error, wantReason: ReasonAgyError, wantConvID: "c1",
		}, {
			// The sign-in notice counts only in the last errTailBytes, like the
			// print-timeout notice; an older one with more than that after it does not
			// flag this run.
			name: "a sign-in notice beyond the 2000-byte tail is not flagged",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Error: "request failed"},
			errFile:   signInStderr + strings.Repeat("some agy chatter line\n", 150),
			wantState: StateFailed, wantErrSub: "request failed", wantReason: ReasonAgyError,
		}, {
			// Changelog wording, NOT MEASURED; carried by the payload on a clean exit.
			name: "agy's changelog expiry wording in an error payload is flagged",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusError, Error: "Authentication expired. Please log back in."},
			wantState: StateFailed, wantErrSub: "Authentication expired", wantReason: ReasonAgyError,
			wantSignIn: true,
		}, {
			name: "a quota wall is not flagged as a sign-in failure even beside the sign-in notice",
			code: 1, res: &streamjson.Result{
				Status: streamjson.StatusError,
				Error:  "Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 21m50s.",
			},
			errFile:   signInStderr,
			wantState: StateFailed, wantErrSub: "Resets in 21m50s", wantReason: ReasonQuotaExhausted,
		}, {
			name: "a non-zero exit with the changelog expiry wording in the payload is flagged without stderr",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Error: "Authentication expired. Please log back in."},
			wantState: StateFailed, wantErrSub: "Authentication expired", wantReason: ReasonAgyError,
			wantSignIn: true,
		}, {
			// The payload text alone also reads as a timeout, so without the stderr
			// line there is nothing to flag.
			name: "a non-zero exit with only the ambiguous payload text is not flagged",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Error: "authentication failed or timed out"},
			wantState: StateFailed, wantErrSub: "authentication failed or timed out", wantReason: ReasonAgyError,
		}, {
			name: "a non-zero exit after a SUCCESS payload is not flagged beside the sign-in notice",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusSuccess, Response: "final"},
			errFile:   signInStderr,
			wantState: StateFailed, wantResult: "final", wantErrSub: "exit 1", wantReason: ReasonAgyError,
		}, {
			// The quota promotion comes from the AGY_ERROR line, so the sign-in check
			// has to run after applyAgyError for the flag to stay off.
			name: "a quota promotion from an AGY_ERROR line beats the sign-in notice at a non-zero exit",
			code: 1, res: &streamjson.Result{Status: streamjson.StatusError, Error: "request failed"},
			errFile:   wireAgyErrorPrefix + `{"short_error":"RESOURCE_EXHAUSTED (code 429): try later","retryable":true,"error_id":"e-1"}` + "\n" + signInStderr,
			wantState: StateFailed, wantErrSub: "request failed", wantReason: ReasonQuotaExhausted,
			wantRetryable: new(true), wantErrorID: "e-1",
		}, {
			// On a clean exit, an agy_error that did not come from an ERROR payload
			// gets no flag: there the ERROR branch of applyResult is the only sign-in
			// check.
			name: "an unrecognized status on a clean exit is not flagged beside the sign-in notice",
			code: 0, res: &streamjson.Result{Status: "MAX_TURNS"},
			errFile:   signInStderr,
			wantState: StateFailed, wantErrSub: "unrecognized result status", wantReason: ReasonAgyError,
		}, {
			name: "a quota promotion from an AGY_ERROR line beats the sign-in notice on a clean exit",
			code: 0, res: &streamjson.Result{Status: streamjson.StatusError, Error: "request failed"},
			errFile:   wireAgyErrorPrefix + `{"short_error":"RESOURCE_EXHAUSTED (code 429): try later","retryable":true,"error_id":"e-1"}` + "\n" + signInStderr,
			wantState: StateFailed, wantErrSub: "request failed", wantReason: ReasonQuotaExhausted,
			wantRetryable: new(true), wantErrorID: "e-1",
		},
		// --- clean exit, but agy refused tool actions (denied_actions, #244) ---
		{
			// MEASURED against agy 1.5.16 in request-review mode: exit 0, status
			// SUCCESS, empty response, denied_actions naming Bash (command), and
			// stderr starting "jetski: no output produced".
			name: "denied_actions with empty response fails closed as agy_error and is not partial",
			code: 0, res: &streamjson.Result{
				Status:        streamjson.StatusSuccess,
				DeniedActions: []streamjson.DeniedAction{{Action: "command", DisplayName: "Bash"}},
			},
			errFile:   "jetski: no output produced (refused command permission)\n",
			wantState: StateFailed, wantReason: ReasonAgyError, wantActionDenied: true,
			wantErrSub: "Bash (command)",
		}, {
			name: "denied_actions with opening narration fails closed and keeps text as partial",
			code: 0, res: &streamjson.Result{
				Status:        streamjson.StatusSuccess,
				Response:      "I'll run the tests now.",
				DeniedActions: []streamjson.DeniedAction{{Action: "command", DisplayName: "Bash"}},
			},
			wantState: StateFailed, wantResult: "I'll run the tests now.", wantPartial: true,
			wantReason: ReasonAgyError, wantActionDenied: true,
			wantErrSub: "Bash (command)",
		}, {
			name: "background_aborted beats denied_actions on clean exit",
			code: 0, res: &streamjson.Result{
				Status:        streamjson.StatusSuccess,
				Response:      "waiting",
				DeniedActions: []streamjson.DeniedAction{{Action: "command", DisplayName: "Bash"}},
			},
			errFile:   backgroundAbortNotice,
			wantState: StateFailed, wantResult: "waiting", wantPartial: true,
			wantReason: ReasonBackgroundAborted, wantErrSub: "in the foreground",
		}, {
			name: "print_timeout beats denied_actions on clean exit",
			code: 0, res: &streamjson.Result{
				Status:        streamjson.StatusSuccess,
				Response:      "half",
				DeniedActions: []streamjson.DeniedAction{{Action: "command", DisplayName: "Bash"}},
			},
			errFile:   printTimeoutNotice + "\n",
			wantState: StateFailed, wantResult: "half", wantPartial: true,
			wantReason: ReasonTimeout, wantErrSub: "--print-timeout expired",
		}, {
			name: "ERROR payload quota wall beats denied_actions on clean exit",
			code: 0, res: &streamjson.Result{
				Status:        streamjson.StatusError,
				Error:         "Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 21m50s.",
				DeniedActions: []streamjson.DeniedAction{{Action: "command", DisplayName: "Bash"}},
			},
			wantState: StateFailed, wantReason: ReasonQuotaExhausted,
			wantErrSub: "Resets in 21m50s", noErrSub: "permission policy",
		}, {
			name: "cancel after SUCCESS response carrying denied_actions marks response partial",
			code: jobstore.ExitSIGTERM, res: &streamjson.Result{
				Status:        streamjson.StatusSuccess,
				Response:      "started",
				DeniedActions: []streamjson.DeniedAction{{Action: "command", DisplayName: "Bash"}},
			},
			wantState: StateCancelled, wantResult: "started", wantPartial: true,
		},
	}
}

// TestStatusTerminalContractTableIsWellFormed checks the TABLE, not the code.
//
// The per-row assertions in TestStatusTerminalContract can only compare a row
// against itself, so a future row declaring an outcome the contract forbids
// would pass by being wrong twice: once in the want, once in the code it was
// written to match. This reads only the declared wants, so it is the one place
// that can catch that.
func TestStatusTerminalContractTableIsWellFormed(t *testing.T) {
	for _, tc := range terminalCases() {
		vouched := tc.res != nil && tc.res.Status == streamjson.StatusSuccess && tc.res.Response != "" &&
			tc.res.FinishedReason == "" && len(tc.res.DeniedActions) == 0
		// Ask the production predicate, not a copy of it: a validator that
		// classified a row differently from the code would pass exactly the rows
		// it exists to catch.
		legacy := tc.res == nil && tc.code == 0 && !argsSelectOutputFormat(tc.args)
		if tc.wantResult != "" && !tc.wantPartial && !vouched && !legacy {
			t.Errorf("row %q declares a result that is neither partial, nor vouched for by a SUCCESS payload response, nor a legacy job dir", tc.name)
		}
		if tc.wantResult == "" && tc.wantPartial {
			t.Errorf("row %q declares partial with no result, which says nothing to a caller", tc.name)
		}
		// FailureReason is set with, and only with, StateFailed: a failed row that
		// declares no reason would leave the field blank exactly where a caller
		// reaches for it, and a done or cancelled row that declares one asserts a
		// reason the code must never set.
		if tc.wantState == StateFailed && tc.wantReason == "" {
			t.Errorf("row %q is a failure but declares no failure_reason", tc.name)
		}
		if tc.wantState != StateFailed && tc.wantReason != "" {
			t.Errorf("row %q is not a failure yet declares failure_reason %q", tc.name, tc.wantReason)
		}
		// Retryable and ErrorID are set only alongside StateFailed.
		if tc.wantState != StateFailed && (tc.wantRetryable != nil || tc.wantErrorID != "") {
			t.Errorf("row %q is not a failure yet declares retryable or error_id", tc.name)
		}
		// SignInRequired is set only on an agy_error failure.
		if tc.wantSignIn && (tc.wantState != StateFailed || tc.wantReason != ReasonAgyError) {
			t.Errorf("row %q declares a sign-in flag on something other than a failed agy_error", tc.name)
		}
		// ActionDenied is set only on an agy_error failure.
		if tc.wantActionDenied && (tc.wantState != StateFailed || tc.wantReason != ReasonAgyError) {
			t.Errorf("row %q declares an action-denied flag on something other than a failed agy_error", tc.name)
		}
	}
}

// stageTerminalJob writes the job directory a case describes and returns the
// status the manager derives from it.
func stageTerminalJob(t *testing.T, tc terminalCase) Status {
	t.Helper()
	m := newManager(t, managerOpts{})
	dir, err := m.store.Create(jobstore.Meta{
		ID: "j", StartedAt: time.Now().Add(-tc.ranFor), BootID: readBootID(), Args: tc.args,
		Timeout: tc.timeout, ConversationID: tc.continues,
	})
	if err != nil {
		t.Fatal(err)
	}
	if tc.res != nil {
		writeResultPayload(t, dir, *tc.res)
	}
	writeIfSet(t, jobstore.OutPath(dir), tc.out)
	writeIfSet(t, jobstore.ErrPath(dir), tc.errFile)
	if err := m.store.WriteExitCode("j", tc.code); err != nil {
		t.Fatal(err)
	}
	st, err := m.Status("j")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// writeIfSet stages one job-dir file, leaving it absent when the case supplies
// no content. Absent and empty are different inputs here: an empty out file
// reads back as no text, while a missing one is what a run that never started
// leaves behind.
func writeIfSet(t *testing.T, path, content string) {
	t.Helper()
	if content == "" {
		return
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertTerminalStatus(t *testing.T, st Status, tc terminalCase) {
	t.Helper()
	if st.State != tc.wantState {
		t.Errorf("state = %q, want %q", st.State, tc.wantState)
	}
	if st.Result != tc.wantResult {
		t.Errorf("result = %q, want %q", st.Result, tc.wantResult)
	}
	if st.Partial != tc.wantPartial {
		t.Errorf("partial = %v, want %v", st.Partial, tc.wantPartial)
	}
	if tc.wantErrSub == "" {
		if st.Error != "" {
			t.Errorf("error = %q, want none", st.Error)
		}
	} else if !strings.Contains(st.Error, tc.wantErrSub) {
		t.Errorf("error = %q, want it to mention %q", st.Error, tc.wantErrSub)
	}
	if tc.noErrSub != "" && strings.Contains(st.Error, tc.noErrSub) {
		t.Errorf("error = %q, want it not to mention %q", st.Error, tc.noErrSub)
	}
	// No row may surface the cloud project or region that short_error carries
	// (issue #205).
	assertNoLeak(t, st.Error)
	if st.FailureReason != tc.wantReason {
		t.Errorf("failure_reason = %q, want %q", st.FailureReason, tc.wantReason)
	}
	if tc.wantConvID != "" && st.ConversationID != tc.wantConvID {
		t.Errorf("conversation_id = %q, want %q carried off the payload", st.ConversationID, tc.wantConvID)
	}
	if tc.wantTurns != 0 && st.NumTurns != tc.wantTurns {
		t.Errorf("num_turns = %d, want %d carried off the payload", st.NumTurns, tc.wantTurns)
	}
	if !equalBoolPtr(st.Retryable, tc.wantRetryable) {
		t.Errorf("retryable = %v, want %v", derefBool(st.Retryable), derefBool(tc.wantRetryable))
	}
	if st.ErrorID != tc.wantErrorID {
		t.Errorf("error_id = %q, want %q", st.ErrorID, tc.wantErrorID)
	}
	if st.SignInRequired != tc.wantSignIn {
		t.Errorf("sign_in_required = %v, want %v", st.SignInRequired, tc.wantSignIn)
	}
	if st.UnknownConversation != tc.wantUnknownConv {
		t.Errorf("unknown_conversation = %v, want %v", st.UnknownConversation, tc.wantUnknownConv)
	}
	if st.ActionDenied != tc.wantActionDenied {
		t.Errorf("action_denied = %v, want %v", st.ActionDenied, tc.wantActionDenied)
	}
}

func TestStatusTerminalContract(t *testing.T) {
	for _, tc := range terminalCases() {
		t.Run(tc.name, func(t *testing.T) {
			assertTerminalStatus(t, stageTerminalJob(t, tc), tc)
		})
	}
}

// TestStatusEmptyDeniedActionsArrayStaysDone stages raw JSON containing an
// explicit empty denied_actions array ("denied_actions":[]), which decodes to a
// non-nil empty slice in Go. Bypassing writeResultPayload (whose omitempty
// would strip an empty slice) ensures status derivation checks length rather
// than nil-ness.
func TestStatusEmptyDeniedActionsArrayStaysDone(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir := createJob(t, m, "j")
	if err := jobstore.WriteResultDir(dir, []byte(`{"status":"SUCCESS","response":"final","denied_actions":[]}`)); err != nil {
		t.Fatal(err)
	}
	if err := m.store.WriteExitCode("j", 0); err != nil {
		t.Fatal(err)
	}
	st, err := m.Status("j")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateDone || st.Result != "final" || st.Partial || st.ActionDenied {
		t.Fatalf("status = %+v, want done result %q partial=false action_denied=false", st, "final")
	}
}

func TestDeniedActionsError(t *testing.T) {
	const suffix = " under its permission policy, so the run did not complete; adjust the prompt or permission policy before retrying."
	many := make([]streamjson.DeniedAction, maxDeniedActionLabels+2)
	wantMany := make([]string, 0, maxDeniedActionLabels+1)
	for i := range many {
		name := "tool-" + strconv.Itoa(i)
		many[i] = streamjson.DeniedAction{Action: name}
		if i < maxDeniedActionLabels {
			wantMany = append(wantMany, name)
		}
	}
	wantMany = append(wantMany, "and 2 more")

	for _, tc := range []struct {
		name   string
		denied []streamjson.DeniedAction
		want   string
	}{
		{
			name: "duplicates deduplicated in first-seen order",
			denied: []streamjson.DeniedAction{
				{Action: "command", DisplayName: "Bash"},
				{Action: "write", DisplayName: "Edit"},
				{Action: "command", DisplayName: "Bash"},
			},
			want: "agy refused tool action(s) (Bash (command), Edit (write))" + suffix,
		},
		{
			name:   "missing display name uses action",
			denied: []streamjson.DeniedAction{{Action: "command"}},
			want:   "agy refused tool action(s) (command)" + suffix,
		},
		{
			name:   "missing action uses display name",
			denied: []streamjson.DeniedAction{{DisplayName: "Bash"}},
			want:   "agy refused tool action(s) (Bash)" + suffix,
		},
		{
			name:   "case-insensitive equal display name and action not repeated",
			denied: []streamjson.DeniedAction{{Action: "command", DisplayName: "Command"}},
			want:   "agy refused tool action(s) (Command)" + suffix,
		},
		{
			name:   "surrounding whitespace trimmed",
			denied: []streamjson.DeniedAction{{Action: " command ", DisplayName: " Bash "}},
			want:   "agy refused tool action(s) (Bash (command))" + suffix,
		},
		{
			name:   "whitespace-only fields fall back without empty parens",
			denied: []streamjson.DeniedAction{{Action: "  ", DisplayName: "\t"}},
			want:   "agy refused tool action(s)" + suffix,
		},
		{
			name:   "empty entry falls back without empty parens",
			denied: []streamjson.DeniedAction{{}},
			want:   "agy refused tool action(s)" + suffix,
		},
		{
			name:   "more than maxDeniedActionLabels caps list with overflow count",
			denied: many,
			want:   "agy refused tool action(s) (" + strings.Join(wantMany, ", ") + ")" + suffix,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := deniedActionsError(tc.denied); got != tc.want {
				t.Errorf("deniedActionsError(%+v) = %q, want %q", tc.denied, got, tc.want)
			}
		})
	}
}

func TestArgsSelectJSONSchemaAcceptsBothFlagSpellings(t *testing.T) {
	for _, args := range [][]string{
		{jsonSchemaFlag, `{"type":"object"}`},
		{jsonSchemaFlag + `={"type":"object"}`},
	} {
		if !argsSelectJSONSchema(args) {
			t.Fatalf("argsSelectJSONSchema(%q) = false, want true", args)
		}
	}
	if argsSelectJSONSchema([]string{"--not-json-schema", "x"}) {
		t.Fatal("unrelated flag was classified as json-schema")
	}
	// The prompt value after -p is caller free text, not an option: a prompt that
	// is (or begins with) the flag must NOT be read as selecting a schema run,
	// which would wrongly fail the run's normal response for lacking structured_output.
	for _, args := range [][]string{
		{promptFlag, jsonSchemaFlag},
		{promptFlag, jsonSchemaFlag + "={}"},
		{outputFormatFlag, streamJSONFormat, promptFlag, jsonSchemaFlag},
	} {
		if argsSelectJSONSchema(args) {
			t.Fatalf("argsSelectJSONSchema(%q) = true, want false: a prompt value must not be classified as an option", args)
		}
	}
	// A genuine --json-schema option before the prompt is still detected even when
	// the prompt itself happens to look like the flag.
	if !argsSelectJSONSchema([]string{jsonSchemaFlag, "{}", promptFlag, jsonSchemaFlag}) {
		t.Fatal("real --json-schema option before the prompt was not detected")
	}
}

func TestStatusJSONSchemaResultSelection(t *testing.T) {
	schemaArgs := []string{outputFormatFlag, streamJSONFormat, jsonSchemaFlag, `{"type":"object"}`, "-p", "hi"}
	responseWithToolMetadata := `{"business":"ok","toolAction":"Finishing task","toolSummary":"Task completion"}`

	for _, tc := range []terminalCase{
		{
			name: "schema success returns structured output instead of response metadata",
			code: 0,
			args: schemaArgs,
			res: &streamjson.Result{
				Status:           streamjson.StatusSuccess,
				Response:         responseWithToolMetadata,
				StructuredOutput: json.RawMessage(`{"business":"ok"}`),
			},
			wantState: StateDone, wantResult: `{"business":"ok"}`,
		}, {
			// The structured_output branch of carryText: a schema SUCCESS is only
			// authoritative when agy gave no finished_reason. Hand-staged, not MEASURED.
			name: "a schema SUCCESS structured_output that agy marked with a finished_reason is partial",
			code: 0,
			args: schemaArgs,
			res: &streamjson.Result{
				Status: streamjson.StatusSuccess, StructuredOutput: json.RawMessage(`{"business":"ok"}`),
				FinishedReason: "interrupted",
			},
			wantState: StateDone, wantResult: `{"business":"ok"}`, wantPartial: true,
		}, {
			name:      "schema success without structured output fails closed",
			code:      0,
			args:      schemaArgs,
			res:       &streamjson.Result{Status: streamjson.StatusSuccess, Response: responseWithToolMetadata},
			wantState: StateFailed, wantResult: responseWithToolMetadata, wantPartial: true,
			wantErrSub: "without structured_output", wantReason: ReasonAgyError,
		}, {
			name: "non schema success keeps response behavior",
			code: 0,
			res: &streamjson.Result{
				Status:           streamjson.StatusSuccess,
				Response:         responseWithToolMetadata,
				StructuredOutput: json.RawMessage(`{"business":"ok"}`),
			},
			wantState: StateDone, wantResult: responseWithToolMetadata,
		}, {
			name: "schema clean exit without terminal event fails closed",
			code: 0, args: schemaArgs, out: "streamed diagnostic",
			wantState: StateFailed, wantResult: "streamed diagnostic", wantPartial: true,
			wantErrSub: "without a terminal structured_output", wantReason: ReasonAgyError,
		}, {
			name: "cancel after schema success keeps complete structured output",
			code: jobstore.ExitSIGTERM, args: schemaArgs,
			res: &streamjson.Result{
				Status:           streamjson.StatusSuccess,
				Response:         responseWithToolMetadata,
				StructuredOutput: json.RawMessage(`{"business":"ok"}`),
			},
			wantState: StateCancelled, wantResult: `{"business":"ok"}`,
		}, {
			name: "timeout after schema success keeps complete structured output",
			code: jobstore.ExitTimeout, args: schemaArgs,
			res: &streamjson.Result{
				Status:           streamjson.StatusSuccess,
				Response:         responseWithToolMetadata,
				StructuredOutput: json.RawMessage(`{"business":"ok"}`),
			},
			wantState: StateFailed, wantResult: `{"business":"ok"}`,
			wantErrSub: "timeout", wantReason: ReasonTimeout,
		}, {
			// Issue #173 for a schema run: structured_output produced before the
			// agent's background verification was killed is likewise suspect, so a
			// clean SUCCESS whose stderr shows the idle-kill downgrades too, carrying
			// the now-partial JSON.
			name: "idle-killed schema run downgrades and keeps its structured output",
			code: 0, args: schemaArgs,
			res:       &streamjson.Result{Status: streamjson.StatusSuccess, StructuredOutput: json.RawMessage(`{"business":"ok"}`)},
			errFile:   backgroundAbortNotice,
			wantState: StateFailed, wantResult: `{"business":"ok"}`, wantPartial: true,
			wantErrSub: "in the foreground", wantReason: ReasonBackgroundAborted,
		}, {
			// A json-schema run cut short by agy's own --print-timeout never emits
			// structured_output, which applyResult fails as a generic agy_error. The
			// stderr notice names the real cause, so it reclassifies to timeout.
			name: "print-timeout schema run without structured output reclassifies to timeout",
			code: 0, args: schemaArgs,
			res:       &streamjson.Result{Status: streamjson.StatusSuccess},
			errFile:   printTimeoutNotice + "\n",
			wantState: StateFailed, wantErrSub: "--print-timeout expired", wantReason: ReasonTimeout,
		}, {
			// The no-payload sibling: a schema run that exited 0 without a terminal
			// event is failed as agy_error by cleanExitWithoutPayload; the notice
			// names the real cause.
			name: "print-timeout schema run with no terminal payload reclassifies to timeout",
			code: 0, args: schemaArgs, out: "streamed diagnostic",
			errFile:   printTimeoutNotice + "\n",
			wantState: StateFailed, wantResult: "streamed diagnostic", wantPartial: true,
			wantErrSub: "--print-timeout expired", wantReason: ReasonTimeout,
		}, {
			// structured_output agy returned on a turn its own print-timeout cut short
			// is kept but cannot be vouched for.
			name: "print-timeout schema run keeps its structured output as partial",
			code: 0, args: schemaArgs,
			res:       &streamjson.Result{Status: streamjson.StatusSuccess, StructuredOutput: json.RawMessage(`{"business":"ok"}`)},
			errFile:   printTimeoutNotice + "\n",
			wantState: StateFailed, wantResult: `{"business":"ok"}`, wantPartial: true,
			wantErrSub: "--print-timeout expired", wantReason: ReasonTimeout,
		}, {
			// Issue #176: the same idle-kill on a schema run that never emitted
			// structured_output. applyResult fails it as a generic agy_error, but the
			// stderr markers show the real cause is the background-abort, so it
			// reclassifies to the more actionable background_aborted. The "fails
			// closed" case above, with no markers, is the negative control that keeps
			// its agy_error reason.
			name: "idle-killed schema run without structured output reclassifies to background_aborted",
			code: 0, args: schemaArgs,
			res:       &streamjson.Result{Status: streamjson.StatusSuccess, Response: responseWithToolMetadata},
			errFile:   backgroundAbortNotice,
			wantState: StateFailed, wantResult: responseWithToolMetadata, wantPartial: true,
			wantErrSub: "in the foreground", wantReason: ReasonBackgroundAborted,
		}, {
			// Issue #180: the no-payload sibling of the row above. A schema run that
			// idle-killed its background tasks and exited 0 WITHOUT ever writing a
			// terminal result event goes through cleanExitWithoutPayload, which fails
			// it as a generic agy_error for lacking structured_output. The stderr
			// markers show the real cause is the idle background-abort, so it
			// reclassifies to the more actionable background_aborted, matching the
			// with-payload sibling above. The "schema clean exit without terminal
			// event fails closed" row, with no markers, is the negative control that
			// keeps its agy_error reason.
			name: "idle-killed schema run with no terminal payload reclassifies to background_aborted",
			code: 0, args: schemaArgs, out: "streamed diagnostic",
			errFile:   backgroundAbortNotice,
			wantState: StateFailed, wantResult: "streamed diagnostic", wantPartial: true,
			wantErrSub: "in the foreground", wantReason: ReasonBackgroundAborted,
		}, {
			name: "schema success without structured_output carrying denied_actions reclassifies with refused actions",
			code: 0, args: schemaArgs,
			res: &streamjson.Result{
				Status:        streamjson.StatusSuccess,
				Response:      responseWithToolMetadata,
				DeniedActions: []streamjson.DeniedAction{{Action: "command", DisplayName: "Bash"}},
			},
			wantState: StateFailed, wantResult: responseWithToolMetadata, wantPartial: true,
			wantReason: ReasonAgyError, wantActionDenied: true,
			wantErrSub: "Bash (command)", noErrSub: "without structured_output",
		}, {
			name: "schema success with structured_output carrying denied_actions fails closed as partial",
			code: 0, args: schemaArgs,
			res: &streamjson.Result{
				Status:           streamjson.StatusSuccess,
				StructuredOutput: json.RawMessage(`{"business":"ok"}`),
				DeniedActions:    []streamjson.DeniedAction{{Action: "command", DisplayName: "Bash"}},
			},
			wantState: StateFailed, wantResult: `{"business":"ok"}`, wantPartial: true,
			wantReason: ReasonAgyError, wantActionDenied: true,
			wantErrSub: "Bash (command)",
		}, {
			name: "cancel after schema success with structured_output carrying denied_actions marks output partial",
			code: jobstore.ExitSIGTERM, args: schemaArgs,
			res: &streamjson.Result{
				Status:           streamjson.StatusSuccess,
				StructuredOutput: json.RawMessage(`{"business":"ok"}`),
				DeniedActions:    []streamjson.DeniedAction{{Action: "command", DisplayName: "Bash"}},
			},
			wantState: StateCancelled, wantResult: `{"business":"ok"}`, wantPartial: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertTerminalStatus(t, stageTerminalJob(t, tc), tc)
		})
	}

	for _, raw := range []string{`{"k":1}`, `[1,2]`, `"scalar"`, `null`} {
		t.Run("shape "+raw, func(t *testing.T) {
			st := stageTerminalJob(t, terminalCase{
				name: "shape", code: 0, args: schemaArgs,
				res: &streamjson.Result{Status: streamjson.StatusSuccess, StructuredOutput: json.RawMessage(raw)},
			})
			if st.State != StateDone || st.Result != raw || st.Partial {
				t.Fatalf("status = %+v, want done result %q partial false", st, raw)
			}
		})
	}
}

func TestStatusHistoricalSchemaJobWithoutStructuredOutputFailsClosed(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir, err := m.store.Create(jobstore.Meta{
		ID: "old-schema", StartedAt: time.Now(), BootID: readBootID(),
		Args: []string{outputFormatFlag, streamJSONFormat, jsonSchemaFlag, `{"type":"object"}`, "-p", "hi"},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeResultPayload(t, dir, streamjson.Result{Status: streamjson.StatusSuccess, Response: `{"legacy":"response"}`})
	if err := m.store.WriteExitCode("old-schema", 0); err != nil {
		t.Fatal(err)
	}
	st, err := m.Status("old-schema")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateFailed || st.FailureReason != ReasonAgyError || !st.Partial {
		t.Fatalf("historical schema status = %+v, want failed/agy_error/partial", st)
	}
	if st.Result != `{"legacy":"response"}` || !strings.Contains(st.Error, "without structured_output") {
		t.Fatalf("historical schema diagnostic = %+v", st)
	}
}

// A cancelled job carries no result, but it does carry the conversation, so the
// thread it started can still be continued.
func TestStatusCancelledKeepsConversationID(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir := createJob(t, m, "j")
	if err := jobstore.WriteProgressDir(dir, jobstore.Progress{ConversationID: "cid-mid-run"}); err != nil {
		t.Fatal(err)
	}
	_ = m.store.WriteExitCode("j", jobstore.ExitSIGTERM)

	st, err := m.Status("j")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateCancelled {
		t.Fatalf("state = %q, want cancelled", st.State)
	}
	if st.ConversationID != "cid-mid-run" {
		t.Fatalf("conversation_id = %q, want the id recorded mid-run", st.ConversationID)
	}
}

func TestStatusFailed(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir := createJob(t, m, "j")
	_ = os.WriteFile(jobstore.ErrPath(dir), []byte("boom"), 0o644)
	_ = m.store.WriteExitCode("j", 5)

	st, _ := m.Status("j")
	if st.State != StateFailed || st.Error == "" {
		t.Fatalf("status = %+v", st)
	}
}

func TestStatusTimedOut(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir := createJob(t, m, "j")
	_ = os.WriteFile(jobstore.ErrPath(dir), []byte("partial"), 0o644)
	_ = m.store.WriteExitCode("j", jobstore.ExitTimeout)

	st, _ := m.Status("j")
	if st.State != StateFailed || !strings.Contains(st.Error, "timeout") {
		t.Fatalf("status = %+v, want failed with a timeout error", st)
	}
}

func TestTailFileReturnsRealEnd(t *testing.T) {
	p := filepath.Join(t.TempDir(), "err")
	// Content longer than the requested tail; the tail must come from the END,
	// not the start (the bug: an io.LimitReader from offset 0 keeps the first N).
	content := strings.Repeat("A", 5000) + "THE-REAL-END"
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := tailFile(p, 20)
	if err != nil {
		t.Fatalf("tailFile: %v", err)
	}
	if got != content[len(content)-20:] {
		t.Fatalf("tail = %q, want the last 20 bytes", got)
	}
	if !strings.HasSuffix(got, "THE-REAL-END") {
		t.Fatalf("tail %q is not from the real end of the file", got)
	}
}

func TestTailFileShorterThanRequested(t *testing.T) {
	p := filepath.Join(t.TempDir(), "err")
	if err := os.WriteFile(p, []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := tailFile(p, 4096)
	if err != nil {
		t.Fatalf("tailFile: %v", err)
	}
	if got != "short" {
		t.Fatalf("tail = %q, want the whole short file", got)
	}
}

// TestStatusUnreadableOutputKeepsReasonDespitePrintTimeout: an unreadable out
// file is already a failure with its own diagnostic, and the print-timeout
// notice must not replace it with a timeout that hides the I/O error.
func TestStatusUnreadableOutputKeepsReasonDespitePrintTimeout(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir := createJob(t, m, "j")
	if err := os.Mkdir(filepath.Join(dir, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jobstore.ErrPath(dir), []byte(printTimeoutNotice+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = m.store.WriteExitCode("j", 0)

	st, _ := m.Status("j")
	if st.FailureReason != ReasonUnknown || !strings.Contains(st.Error, "could not be read") {
		t.Fatalf("status = %+v, want reason %q with the read error kept", st, ReasonUnknown)
	}
}

// TestStatusUnreadableSchemaOutputKeepsReasonDespiteNotices: the json-schema
// sibling. A schema run with no payload is eligible for stderr reclassification
// only when cleanExitWithoutPayload failed it as agy_error; its read-failure
// branch (unknown) must keep its reason whichever notice stderr carries.
func TestStatusUnreadableSchemaOutputKeepsReasonDespiteNotices(t *testing.T) {
	for name, stderr := range map[string]string{
		"print-timeout notice":     printTimeoutNotice + "\n",
		"background-abort markers": backgroundAbortNotice,
	} {
		t.Run(name, func(t *testing.T) {
			m := newManager(t, managerOpts{})
			dir, err := m.store.Create(jobstore.Meta{
				ID: "j", StartedAt: time.Now(), BootID: readBootID(),
				Args: []string{outputFormatFlag, streamJSONFormat, jsonSchemaFlag, `{"type":"object"}`, "-p", "hi"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(dir, "out"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(jobstore.ErrPath(dir), []byte(stderr), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := m.store.WriteExitCode("j", 0); err != nil {
				t.Fatal(err)
			}
			st, _ := m.Status("j")
			if st.FailureReason != ReasonUnknown || !strings.Contains(st.Error, "could not be read") {
				t.Fatalf("status = %+v, want reason %q with the read error kept", st, ReasonUnknown)
			}
		})
	}
}

// TestStatusDoneButOutputUnreadable: a job that exited 0 whose out file cannot
// be read must report failed, not done with an empty result. Making out a
// directory lets os.Open succeed while the read fails, exposing the old
// readFile that collapsed every IO error into "".
func TestStatusDoneButOutputUnreadable(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir := createJob(t, m, "j")
	if err := os.Mkdir(filepath.Join(dir, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = m.store.WriteExitCode("j", 0)

	st, _ := m.Status("j")
	if st.State != StateFailed || st.Error == "" {
		t.Fatalf("status = %+v, want failed when the output file cannot be read", st)
	}
	// An unreadable output is not agy's failure and cannot be classified further,
	// so it is ReasonUnknown; pin it so the reason cannot silently regress to
	// ReasonAgyError (which would tell a caller agy itself errored).
	if st.FailureReason != ReasonUnknown {
		t.Fatalf("failure_reason = %q, want %q for an unreadable output", st.FailureReason, ReasonUnknown)
	}
}

// TestStatusInterruptedOutputUnreadable exercises the recovery path (dead PID,
// no exit-code sentinel) when the output file also cannot be read: the job is a
// failure this build cannot describe from agy's own account, so it is
// ReasonUnknown. This is the status.go recoverInterrupted read-error branch,
// which no other test reaches.
func TestStatusInterruptedOutputUnreadable(t *testing.T) {
	m := newManager(t, managerOpts{})
	// BootID differs from current -> the recorded PID is from a previous boot, so
	// the process cannot be alive and there is no sentinel: the recovery path.
	dir, _ := m.store.Create(jobstore.Meta{ID: "j", StartedAt: time.Now(), PID: 999999, BootID: "old-boot"})
	// A directory at the out path makes readFile fail, unlike a missing file
	// (which reads as an empty, clean interruption).
	if err := os.Mkdir(filepath.Join(dir, "out"), 0o755); err != nil {
		t.Fatal(err)
	}

	st, _ := m.Status("j")
	if st.State != StateFailed || st.Error == "" {
		t.Fatalf("status = %+v, want failed when the interrupted output cannot be read", st)
	}
	if st.FailureReason != ReasonUnknown {
		t.Fatalf("failure_reason = %q, want %q for an unreadable interrupted output", st.FailureReason, ReasonUnknown)
	}
}

// TestRecoverInterruptedSignInRequired exercises recoverInterrupted with a dead
// supervisor, no exit_code sentinel, a measured ERROR result.json, and
// signInURLStderr (issue #228): applyResult must still run markSignInRequired
// and never echo the OAuth URL.
func TestRecoverInterruptedSignInRequired(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir, err := m.store.Create(jobstore.Meta{ID: "j", StartedAt: time.Now(), PID: 999999, BootID: "old-boot"})
	if err != nil {
		t.Fatal(err)
	}
	writeResultPayload(t, dir, streamjson.Result{
		Status:         streamjson.StatusError,
		Error:          "authentication failed or timed out",
		FinishedReason: "error",
	})
	if err := os.WriteFile(jobstore.ErrPath(dir), []byte(signInURLStderr), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := m.Status("j")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateFailed || st.FailureReason != ReasonAgyError {
		t.Fatalf("status = (%q, %q), want (%q, %q)", st.State, st.FailureReason, StateFailed, ReasonAgyError)
	}
	if !st.SignInRequired {
		t.Fatalf("SignInRequired = false, want true")
	}
	if st.Error != "authentication failed or timed out" {
		t.Fatalf("Error = %q, want %q", st.Error, "authentication failed or timed out")
	}
	assertNoSignInURLLeak(t, st.Error)
}

// TestStatusSpawnFail: ExitSpawnFail (127) with no stderr (a true spawn failure)
// gets a dedicated message instead of a bare "exit 127:".
func TestStatusSpawnFail(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir := createJob(t, m, "j")
	_ = os.WriteFile(jobstore.ErrPath(dir), []byte(""), 0o644)
	_ = m.store.WriteExitCode("j", jobstore.ExitSpawnFail)

	st, _ := m.Status("j")
	if st.State != StateFailed {
		t.Fatalf("state = %q, want failed", st.State)
	}
	if !strings.Contains(st.Error, "could not exec the agy binary") {
		t.Fatalf("error = %q, want a dedicated spawn-failure message", st.Error)
	}
}

// TestStatusExit127SurfacesStderr: 127 is also a valid agy exit code, so when
// agy itself exits 127 (with stderr) the message must surface that stderr rather
// than masking it behind the spawn-failure text.
// spawnFailMessage names an unreadable stderr rather than dropping the error,
// the same way errorSummary does. Without this the branch has no coverage at
// all, and removing it leaves the whole package green.
//
// POSIX only, for the reason TestErrorSummaryDistinguishesEmptyStderr's
// unreadable row is: on Windows a directory's Size() is 0, so tailFile sizes a
// zero-length buffer and ReadAt returns (0, nil) without reading, so the read
// never fails and there is no error to name.
func TestStatusSpawnFailNamesUnreadableStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a directory does not make tailFile's read fail on Windows")
	}
	m := newManager(t, managerOpts{})
	dir := createJob(t, m, "j")
	if err := os.Mkdir(jobstore.ErrPath(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.store.WriteExitCode("j", jobstore.ExitSpawnFail); err != nil {
		t.Fatalf("WriteExitCode: %v", err)
	}

	st, err := m.Status("j")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !strings.Contains(st.Error, "stderr unavailable:") {
		t.Fatalf("error = %q, want the unreadable stderr named", st.Error)
	}
	// The 127 explanation must survive alongside it, so the added clause
	// supplements the message rather than replacing it.
	if !strings.Contains(st.Error, "could not exec the agy binary") {
		t.Fatalf("error = %q, want the spawn-failure explanation kept", st.Error)
	}
}

func TestStatusExit127SurfacesStderr(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir := createJob(t, m, "j")
	_ = os.WriteFile(jobstore.ErrPath(dir), []byte("agy: internal tool not found\n"), 0o644)
	_ = m.store.WriteExitCode("j", jobstore.ExitSpawnFail)

	st, _ := m.Status("j")
	if st.State != StateFailed || !strings.Contains(st.Error, "internal tool not found") {
		t.Fatalf("error = %q, want it to surface agy's stderr for a real 127 exit", st.Error)
	}
}

func TestStatusInterruptedAfterReboot(t *testing.T) {
	m := newManager(t, managerOpts{})
	// BootID differs from current -> the recorded PID is from a previous boot.
	dir, _ := m.store.Create(jobstore.Meta{ID: "j", StartedAt: time.Now(), PID: 999999, BootID: "old-boot"})
	_ = os.WriteFile(filepath.Join(dir, "out"), []byte("partial"), 0o644)

	st, _ := m.Status("j")
	if st.State != StateDone { // no sentinel, but output present and process cannot be alive
		t.Fatalf("state = %q, want done (recovered output)", st.State)
	}
	if st.Result != "partial" {
		t.Fatalf("result = %q", st.Result)
	}
	// The supervisor never wrote a sentinel, so the recovered output may be
	// truncated; it must be flagged so a caller does not treat it as complete.
	if !st.Partial {
		t.Fatalf("recovered output without a sentinel must be marked partial: %+v", st)
	}
}

// TestStatusElapsedFrozenAtCompletion: a terminal job's elapsed must reflect the
// run's real duration (start to the sentinel's completion time), not an
// ever-growing time.Since(StartedAt) for a job that finished long ago.
func TestStatusElapsedFrozenAtCompletion(t *testing.T) {
	m := newManager(t, managerOpts{})
	start := time.Now().Add(-time.Hour)
	dir, _ := m.store.Create(jobstore.Meta{ID: "j", StartedAt: start, BootID: readBootID()})
	_ = os.WriteFile(filepath.Join(dir, "out"), []byte("done"), 0o644)
	_ = m.store.WriteExitCode("j", 0)
	// Pin the sentinel mtime to 10 minutes after start: completion is well in the
	// past, so a correct Elapsed is ~10m, not the ~1h time.Since(start) would give.
	end := start.Add(10 * time.Minute)
	if err := os.Chtimes(filepath.Join(dir, "exit_code"), end, end); err != nil {
		t.Fatal(err)
	}

	st, _ := m.Status("j")
	if st.State != StateDone {
		t.Fatalf("state = %q, want done", st.State)
	}
	if d := st.Elapsed; d < 9*time.Minute || d > 11*time.Minute {
		t.Fatalf("elapsed = %v, want ~10m frozen at completion (not time.Since start)", d)
	}
}

// TestStatusRecoveredElapsedFrozen: a job recovered without a completion
// sentinel (process gone) is terminal, so its elapsed must freeze at the best
// available end time rather than growing forever as time.Since(StartedAt). That
// is the out file's mtime for a recovery with no payload, and result.json's
// mtime when there is one, because out is created at spawn and stays at the
// spawn time when the run streamed no text (issue #233).
func TestStatusRecoveredElapsedFrozen(t *testing.T) {
	tests := []struct {
		name        string
		stage       func(t *testing.T, dir string, start, end time.Time)
		wantState   string
		wantPartial bool
	}{
		{
			name: "out mtime bounds a recovery with no payload",
			stage: func(t *testing.T, dir string, _, end time.Time) {
				t.Helper()
				outPath := jobstore.OutPath(dir)
				if err := os.WriteFile(outPath, []byte("recovered"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(outPath, end, end); err != nil {
					t.Fatal(err)
				}
			},
			wantState:   StateDone,
			wantPartial: true,
		},
		{
			name: "result.json bounds a recovery that streamed no text",
			stage: func(t *testing.T, dir string, start, end time.Time) {
				t.Helper()
				for _, p := range []string{jobstore.OutPath(dir), jobstore.ErrPath(dir)} {
					if err := os.WriteFile(p, nil, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(p, start, start); err != nil {
						t.Fatal(err)
					}
				}
				writeResultPayload(t, dir, streamjson.Result{Status: streamjson.StatusError, Error: "model unavailable"})
				if err := os.Chtimes(jobstore.ResultPath(dir), end, end); err != nil {
					t.Fatal(err)
				}
			},
			wantState: StateFailed,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := newManager(t, managerOpts{})
			start := time.Now().Add(-time.Hour)
			dir, err := m.store.Create(jobstore.Meta{ID: "j", StartedAt: start, PID: 999999, BootID: "old-boot"})
			if err != nil {
				t.Fatal(err)
			}
			// Pin the end to 10 minutes after start; a correct elapsed is ~10m, not
			// the ~1h time.Since(start) would give for a job that "finished" an hour
			// ago, nor the ~0 a file left at the spawn time would give.
			tc.stage(t, dir, start, start.Add(10*time.Minute))

			st, err := m.Status("j")
			if err != nil {
				t.Fatal(err)
			}
			if st.State != tc.wantState || st.Partial != tc.wantPartial {
				t.Fatalf("status = %+v, want state %q partial=%v", st, tc.wantState, tc.wantPartial)
			}
			if d := st.Elapsed; d < 9*time.Minute || d > 11*time.Minute {
				t.Fatalf("elapsed = %v, want ~10m frozen at the recovered end", d)
			}
		})
	}
}

// TestStatusElapsedClampedOnClockSkew: when the recorded completion time
// implausibly precedes StartedAt (clock skew), a terminal job's elapsed must
// stay frozen (clamped to 0), not fall back to an ever-growing time.Since.
func TestStatusElapsedClampedOnClockSkew(t *testing.T) {
	m := newManager(t, managerOpts{})
	start := time.Now().Add(-time.Hour)
	dir, _ := m.store.Create(jobstore.Meta{ID: "j", StartedAt: start, BootID: readBootID()})
	_ = os.WriteFile(filepath.Join(dir, "out"), []byte("done"), 0o644)
	_ = m.store.WriteExitCode("j", 0)
	skewed := start.Add(-time.Hour) // sentinel mtime before StartedAt
	if err := os.Chtimes(filepath.Join(dir, "exit_code"), skewed, skewed); err != nil {
		t.Fatal(err)
	}

	st, _ := m.Status("j")
	if st.State != StateDone {
		t.Fatalf("state = %q, want done", st.State)
	}
	if st.Elapsed != 0 {
		t.Fatalf("elapsed = %v, want 0 (clamped under clock skew, not time.Since)", st.Elapsed)
	}
}

// TestStateMatchesStatusState: the cheap State accessor (used by agy_cancel,
// which only needs the state and must not pay to read a large out file) must
// agree with Status's full state across every terminal exit code.
func TestStateMatchesStatusState(t *testing.T) {
	cases := []struct {
		code int
		want string
	}{
		{0, StateDone},
		{jobstore.ExitSIGTERM, StateCancelled},
		{jobstore.ExitSIGINT, StateCancelled},
		{jobstore.ExitTimeout, StateFailed},
		{jobstore.ExitSpawnFail, StateFailed},
		{5, StateFailed},
	}
	m := newManager(t, managerOpts{})
	for _, c := range cases {
		id := "code-" + strconv.Itoa(c.code)
		dir, _ := m.store.Create(jobstore.Meta{ID: id, StartedAt: time.Now(), BootID: readBootID()})
		_ = os.WriteFile(filepath.Join(dir, "out"), []byte("x"), 0o644)
		_ = m.store.WriteExitCode(id, c.code)

		gotState, err := m.State(id)
		if err != nil {
			t.Fatalf("State(%d): %v", c.code, err)
		}
		if gotState != c.want {
			t.Fatalf("State for exit %d = %q, want %q", c.code, gotState, c.want)
		}
		st, _ := m.Status(id)
		if gotState != st.State {
			t.Fatalf("State %q disagrees with Status.State %q for exit %d", gotState, st.State, c.code)
		}
	}
}

// TestStateMatchesStatusOnUnreadableCleanExit pins the one edge case where a
// naive cheap path would diverge: a job that exited 0 but whose out file cannot
// be read. Status downgrades that to failed (an unreadable success is not a
// success), and State must report the same, not a bare "done" from the code.
// Making out a directory lets os.Open succeed while the read fails.
func TestStateMatchesStatusOnUnreadableCleanExit(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir := createJob(t, m, "j")
	if err := os.Mkdir(filepath.Join(dir, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = m.store.WriteExitCode("j", 0)

	gotState, err := m.State("j")
	if err != nil {
		t.Fatal(err)
	}
	st, _ := m.Status("j")
	if gotState != StateFailed {
		t.Fatalf("State = %q, want failed when a clean exit's output is unreadable", gotState)
	}
	if gotState != st.State {
		t.Fatalf("State %q disagrees with Status.State %q", gotState, st.State)
	}
}

// A job an older manager queued and a newer supervisor ran has no output-format
// flag in its persisted args, because the upgrade is applied to a copy at exec
// time. If its agy then emits nothing at all and exits 0, the args are the only
// thing left to go on and they say "legacy", so the run reads as a complete,
// empty answer: an outcome-less run reported as a verified one. The supervisor's
// spawn-time marker is what closes that, and this is the manager side of it.
func TestStatusUpgradedJobWithNoEventsIsPartial(t *testing.T) {
	m := newManager(t, managerOpts{})
	// The shape an older manager persisted: no output format anywhere in args.
	dir, err := m.store.Create(jobstore.Meta{
		ID: "j", StartedAt: time.Now(), BootID: readBootID(),
		Args: []string{"--dangerously-skip-permissions", "-p", "hi"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// What the supervisor leaves before exec: a progress file with nothing in it
	// yet, because agy has not spoken.
	if werr := jobstore.WriteProgressDir(dir, jobstore.Progress{UpdatedAt: time.Now().UTC()}); werr != nil {
		t.Fatal(werr)
	}
	// agy exited 0 having emitted neither an event stream nor a result.
	if werr := m.store.WriteExitCode("j", 0); werr != nil {
		t.Fatal(werr)
	}

	st, err := m.Status("j")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateDone || st.Result != "" {
		t.Fatalf("status = %+v, want done with no result", st)
	}
	if !st.Partial {
		t.Fatal("an upgraded run that produced no outcome must not be reported as a verified empty answer")
	}
	if st.ConversationID != "" {
		t.Fatalf("conversation_id = %q, want empty: the marker carries no id", st.ConversationID)
	}
}

// A result payload that exists but cannot be decoded reports as absent, so the
// job lands in the no-payload branch with only the args and progress signals
// left. Both of those fail open, so an upgraded job dir (legacy args, no
// progress file) read as one an older build wrote and had its streamed text
// reported as a complete, verified answer. The file's existence is proof a
// stream was decoded, whatever state its contents are in.
func TestStatusCorruptResultPayloadIsStillAStreamJSONRun(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir, err := m.store.Create(jobstore.Meta{
		ID: "j", StartedAt: time.Now(), BootID: readBootID(),
		Args: []string{"--dangerously-skip-permissions", "-p", "hi"}, // legacy: no output format
	})
	if err != nil {
		t.Fatal(err)
	}
	// Present but undecodable, and no progress file: the two other signals are
	// both silent.
	if werr := jobstore.WriteResultDir(dir, []byte("{not json")); werr != nil {
		t.Fatal(werr)
	}
	if werr := os.WriteFile(jobstore.OutPath(dir), []byte("half an answer"), 0o600); werr != nil {
		t.Fatal(werr)
	}
	if werr := m.store.WriteExitCode("j", 0); werr != nil {
		t.Fatal(werr)
	}

	st, err := m.Status("j")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateDone || st.Result != "half an answer" {
		t.Fatalf("status = %+v, want done with the streamed text", st)
	}
	if !st.Partial {
		t.Fatal("a run whose result payload is unreadable must not report its streamed text as a verified answer")
	}
}

// A job recovered without an exit-code sentinel takes its outcome from the
// terminal payload when the supervisor managed to write one before dying. The
// same Result/Partial contract applies: TestStatusTerminalContract covers the
// sentinel paths, this covers the recovery path that bypasses them.
//
// The stderr rows pin that a supervisor that died after persisting agy's result
// payload but before the exit-code sentinel still gets agy's stderr notices
// applied: agy was already reaped by then, so they must reclassify the SUCCESS
// exactly as on a clean exit, rather than the recovered job reading as a complete
// done (issue #186). The json-schema rows pin the eligibility gate on this path
// too: a schema SUCCESS without structured_output is reclassified, an ERROR keeps
// its reason.
func TestStatusRecoveredFromPayload(t *testing.T) {
	schemaArgs := []string{jsonSchemaFlag, "{}"}
	for _, tc := range []struct {
		name             string
		args             []string
		res              streamjson.Result
		out              string
		stderr           string
		wantState        string
		wantReason       string
		wantResult       string
		wantPartial      bool
		wantActionDenied bool
		wantErrSub       string
	}{
		// A supervisor that died between writing the result and writing the
		// sentinel left a complete, trustworthy answer.
		{name: "success payload", res: streamjson.Result{Status: streamjson.StatusSuccess, Response: "complete"}, out: "streamed", wantState: StateDone, wantResult: "complete"},
		{name: "error payload keeps its text", res: streamjson.Result{Status: streamjson.StatusError, Response: "got this far"}, wantState: StateFailed, wantReason: ReasonAgyError, wantResult: "got this far", wantPartial: true},
		{name: "a response with no status is unverified", res: streamjson.Result{Response: "an answer"}, wantState: StateDone, wantResult: "an answer", wantPartial: true},
		{name: "an empty payload falls back to the stream", res: streamjson.Result{}, out: "streamed", wantState: StateFailed, wantReason: ReasonAgyError, wantResult: "streamed", wantPartial: true},
		// The no-stream sibling, so the recovery path pins the indeterminate
		// verdict itself and not only the fallback that usually hides it.
		{name: "an empty payload with no stream is indeterminate", res: streamjson.Result{}, wantState: StateFailed, wantReason: ReasonAgyError},
		{name: "an unrecognized status", res: streamjson.Result{Status: "MAX_TURNS"}, wantState: StateFailed, wantReason: ReasonAgyError},
		// Stderr notices on the recovery path (issue #186).
		{name: "print timeout", res: streamjson.Result{Status: streamjson.StatusSuccess, Response: "half an answer"}, stderr: printTimeoutNotice + "\n", wantState: StateFailed, wantReason: ReasonTimeout, wantResult: "half an answer", wantPartial: true},
		{name: "SUCCESS print timeout named only by finished_reason", res: streamjson.Result{Status: streamjson.StatusSuccess, Response: "half an answer", FinishedReason: streamjson.FinishedReasonPrintTimeout}, wantState: StateFailed, wantReason: ReasonTimeout, wantResult: "half an answer", wantPartial: true},
		{name: "background abort", res: streamjson.Result{Status: streamjson.StatusSuccess, Response: "half an answer"}, stderr: backgroundAbortNotice, wantState: StateFailed, wantReason: ReasonBackgroundAborted, wantResult: "half an answer", wantPartial: true},
		// The agy 1.5 shape: an ERROR payload whose finished_reason names the expiry.
		{name: "1.5 print timeout", res: streamjson.Result{Status: streamjson.StatusError, Error: finishedPrintTimeoutError, FinishedReason: streamjson.FinishedReasonPrintTimeout}, stderr: finishedPrintTimeoutStderr, wantState: StateFailed, wantReason: ReasonTimeout},
		{name: "no notice stays done", res: streamjson.Result{Status: streamjson.StatusSuccess, Response: "half an answer"}, stderr: "some agy chatter\n", wantState: StateDone, wantResult: "half an answer"},
		{name: "schema success without output, background abort", args: schemaArgs, res: streamjson.Result{Status: streamjson.StatusSuccess, Response: "half an answer"}, stderr: backgroundAbortNotice, wantState: StateFailed, wantReason: ReasonBackgroundAborted, wantResult: "half an answer", wantPartial: true},
		{name: "schema error keeps its reason despite background abort", args: schemaArgs, res: streamjson.Result{Status: streamjson.StatusError, Response: "half an answer"}, stderr: backgroundAbortNotice, wantState: StateFailed, wantReason: ReasonAgyError, wantResult: "half an answer", wantPartial: true},
		{name: "denied actions", res: streamjson.Result{Status: streamjson.StatusSuccess, DeniedActions: []streamjson.DeniedAction{{Action: "command", DisplayName: "Bash"}}}, wantState: StateFailed, wantReason: ReasonAgyError, wantActionDenied: true, wantErrSub: "Bash (command)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newManager(t, managerOpts{})
			// A dead PID from a previous boot and no sentinel: the recovery path.
			dir, err := m.store.Create(jobstore.Meta{ID: "j", Args: tc.args, StartedAt: time.Now(), PID: 999999, BootID: "old-boot"})
			if err != nil {
				t.Fatal(err)
			}
			writeResultPayload(t, dir, tc.res)
			if tc.out != "" {
				if werr := os.WriteFile(jobstore.OutPath(dir), []byte(tc.out), 0o600); werr != nil {
					t.Fatal(werr)
				}
			}
			if tc.stderr != "" {
				if werr := os.WriteFile(jobstore.ErrPath(dir), []byte(tc.stderr), 0o600); werr != nil {
					t.Fatal(werr)
				}
			}

			st, err := m.Status("j")
			if err != nil {
				t.Fatal(err)
			}
			if st.State != tc.wantState || st.FailureReason != tc.wantReason || st.Result != tc.wantResult || st.Partial != tc.wantPartial || st.ActionDenied != tc.wantActionDenied {
				t.Fatalf("status = %+v, want state %q reason %q result %q partial %v action_denied %v",
					st, tc.wantState, tc.wantReason, tc.wantResult, tc.wantPartial, tc.wantActionDenied)
			}
			// A failure must say why. The table this replaced asserted it and the
			// fold dropped it, leaving applyResult's two default messages
			// unpinned on the recovery path.
			if tc.wantState == StateFailed && st.Error == "" {
				t.Fatal("a failed recovery must carry an explanation")
			}
			if tc.wantErrSub != "" && !strings.Contains(st.Error, tc.wantErrSub) {
				t.Fatalf("error = %q, want substring %q", st.Error, tc.wantErrSub)
			}
		})
	}
}

// TestStatusRecoveredLegacyPrintTimeoutIsTimeout pins that a job recovered from
// its payload (supervisor died before writing the sentinel) gets the same
// pre-1.1.28 print-timeout relabelling as the sentinel path (issue #192). With no
// exit_code file the completion time is result.json's mtime (issue #233). The
// supervisor creates out and err when the job starts and the legacy expiry
// writes nothing to either, so the test stages them at StartedAt: the elapsed
// check fails if the run length were measured from them.
func TestStatusRecoveredLegacyPrintTimeoutIsTimeout(t *testing.T) {
	m := newManager(t, managerOpts{})
	started := time.Now().Add(-9 * time.Second)
	dir, err := m.store.Create(jobstore.Meta{
		ID: "j", StartedAt: started, PID: 999999, BootID: "old-boot",
		Timeout: 8 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{jobstore.OutPath(dir), jobstore.ErrPath(dir)} {
		if werr := os.WriteFile(p, nil, 0o600); werr != nil {
			t.Fatal(werr)
		}
		if werr := os.Chtimes(p, started, started); werr != nil {
			t.Fatal(werr)
		}
	}
	writeResultPayload(t, dir, streamjson.Result{Status: streamjson.StatusError, Error: "timeout waiting for response", ConversationID: "c1"})
	st, err := m.Status("j")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateFailed || st.FailureReason != ReasonTimeout || st.ConversationID != "c1" {
		t.Fatalf("status = %+v, want failed with reason %q and conversation c1", st, ReasonTimeout)
	}
	if st.Elapsed < 8*time.Second {
		t.Fatalf("elapsed = %v, want at least the 8s timeout the relabelling rests on", st.Elapsed)
	}
}

// TestStatusRecoveredLegacyPrintTimeoutGuards pins what keeps the legacy
// print-timeout relabelling from firing on the recovered path (issue #192),
// where the job has no exit_code sentinel and the run length comes from
// result.json. The out, err and result.json mtimes are set at a fixed offset
// from StartedAt, as the supervisor leaves a job whose agy wrote nothing after
// the files were created.
func TestStatusRecoveredLegacyPrintTimeoutGuards(t *testing.T) {
	const quotaLine = wireAgyErrorPrefix + `{"short_error":"RESOURCE_EXHAUSTED (code 429): try later","retryable":true}` + "\n"
	for _, tc := range []struct {
		name       string
		resultAge  time.Duration // result.json mtime, after StartedAt
		stderr     string
		wantReason string
		wantErrSub string
		noErrSub   string
	}{
		{
			// A failure that ended a second into an 8s job is not an expiry, however
			// long ago the job started.
			name:      "a job that failed early stays agy_error",
			resultAge: time.Second, wantReason: ReasonAgyError, wantErrSub: legacyPrintTimeoutError,
			noErrSub: "--print-timeout expired",
		}, {
			// The quota promotion by applyAgyError comes first, so the relabelling
			// neither fires nor rewrites agy's own error text.
			name:      "a quota line keeps quota_exhausted and agy's error text",
			resultAge: 9 * time.Second, stderr: quotaLine, wantReason: ReasonQuotaExhausted, wantErrSub: legacyPrintTimeoutError,
			noErrSub: "--print-timeout expired",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newManager(t, managerOpts{})
			started := time.Now().Add(-9 * time.Second)
			dir, err := m.store.Create(jobstore.Meta{
				ID: "j", StartedAt: started, PID: 999999, BootID: "old-boot",
				Timeout: 8 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			writeResultPayload(t, dir, streamjson.Result{Status: streamjson.StatusError, Error: legacyPrintTimeoutError})
			if werr := os.WriteFile(jobstore.OutPath(dir), nil, 0o600); werr != nil {
				t.Fatal(werr)
			}
			if werr := os.WriteFile(jobstore.ErrPath(dir), []byte(tc.stderr), 0o600); werr != nil {
				t.Fatal(werr)
			}
			at := started.Add(tc.resultAge)
			for _, p := range []string{jobstore.OutPath(dir), jobstore.ErrPath(dir), jobstore.ResultPath(dir)} {
				if werr := os.Chtimes(p, at, at); werr != nil {
					t.Fatal(werr)
				}
			}
			st, err := m.Status("j")
			if err != nil {
				t.Fatal(err)
			}
			if st.State != StateFailed || st.FailureReason != tc.wantReason {
				t.Fatalf("status = %+v, want failed with reason %q", st, tc.wantReason)
			}
			if !strings.Contains(st.Error, tc.wantErrSub) || strings.Contains(st.Error, tc.noErrSub) {
				t.Fatalf("error = %q, want it to mention %q and not %q", st.Error, tc.wantErrSub, tc.noErrSub)
			}
		})
	}
}

// TestStatusEchoesModelAndAgyVersion: Status echoes the resolved model persisted
// to meta (issue #138 item 2), so a caller can see which model actually ran, and
// the agy version recorded when the job started (issue #274). Both are set at
// construction, before the terminal-vs-running branch, so they ride every state;
// an empty meta.Model stays empty (the server pinned no model) and an empty
// meta.AgyVersion stays empty (a job started before agy-mcp recorded it is never
// back-filled).
func TestStatusEchoesModelAndAgyVersion(t *testing.T) {
	boot := readBootID()
	for _, tc := range []struct {
		name           string
		metaModel      string
		metaAgyVersion string
		pid            int
		bootID         string
		done           bool
		want           string
	}{
		{"done state carries the model", "gemini-3.1-pro-high", "1.5.31", 0, boot, true, "gemini-3.1-pro-high"},
		{"interrupted state carries the model too", "gemini-3.1-pro-high", "1.5.31", 999999, "old-boot", false, "gemini-3.1-pro-high"},
		{"no pinned model stays empty", "", "", 0, boot, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newManager(t, managerOpts{})
			dir, err := m.store.Create(jobstore.Meta{ID: "j", StartedAt: time.Now(), PID: tc.pid, BootID: tc.bootID, Model: tc.metaModel, AgyVersion: tc.metaAgyVersion})
			if err != nil {
				t.Fatal(err)
			}
			if tc.done {
				writeResultPayload(t, dir, streamjson.Result{Status: streamjson.StatusSuccess, Response: "x"})
				_ = m.store.WriteExitCode("j", 0)
			}
			st, err := m.Status("j")
			if err != nil {
				t.Fatal(err)
			}
			if st.Model != tc.want {
				t.Errorf("st.Model = %q, want %q (state %q)", st.Model, tc.want, st.State)
			}
			if st.AgyVersion != tc.metaAgyVersion {
				t.Errorf("st.AgyVersion = %q, want %q (state %q)", st.AgyVersion, tc.metaAgyVersion, st.State)
			}
		})
	}
}
