package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/proc"
)

// listModelsTimeout bounds `agy models`, and listModelsKillGrace bounds how long
// after that deadline the call waits before abandoning its output pipes. Same
// hazard as the version probe: agy's descendants inherit those pipes, so one
// that outlives agy would otherwise hold the call open indefinitely.
const (
	listModelsTimeout   = 30 * time.Second
	listModelsKillGrace = time.Second
)

// Model is one entry from `agy models`: the id agy accepts as --model, and the
// display label it prints beside it.
//
// The two are not interchangeable, which is why this is a pair rather than one
// string. Measured against agy 1.1.11: agy takes either an id or a display
// label as --model on its own, but rejects a whole row ("<id>\t<label>") as an
// unrecognized model. Once --effort is set too, every display label in the 1.1.11
// catalog was refused at every effort, while some ids are accepted alongside
// one. That is why list_models hands callers the id (issue #135).
//
// Which efforts a given id accepts is agy's own business and deliberately not
// restated here: it varies per model and some ids accept none at all. Two
// earlier versions of this comment generalized a rule from a handful of probes
// and were wrong both times, so state only what a probe covered.
type Model struct {
	ID    string
	Label string
}

// splitModelRow splits a "<id>\t<label>" model row into its id and label, the
// reducer modelID applies to a caller-supplied --model value. `agy models` prints
// rows in this shape, so a caller (or AGY_MCP_DEFAULT_MODEL) can paste a whole
// one; this trims the value, cuts on the FIRST tab (so a label that itself
// contains a tab stays whole), and trims each half. A value with no tab yields
// that value as the id and an empty label. Beyond trimming surrounding
// whitespace it neither invents nor drops content; the caller decides what an
// empty id means.
func splitModelRow(row string) (id, label string) {
	id, label, _ = strings.Cut(strings.TrimSpace(row), "\t")
	return strings.TrimSpace(id), strings.TrimSpace(label)
}

// modelID reduces a model value to the id agy accepts.
//
// A caller that copies a whole `agy models` row ("<id>\t<label>"), or an operator
// who sets AGY_MCP_DEFAULT_MODEL to one, supplies a string agy rejects outright
// ("is not recognized as a known model", measured against agy 1.1.11); keeping
// the id column alone turns it back into a value agy accepts.
//
// A value that is not a whole row is forwarded rather than guessed at: agy owns
// the model namespace, and a bare display label in particular is one agy accepts
// on its own. The empty-id case returns v (not "") for the same reason: an empty
// model makes buildAgyArgs omit --model altogether and silently fall back to
// agy's own default, so forwarding the value lets agy refuse it instead, which is
// the loud failure a caller can act on (issue #135).
func modelID(v string) string {
	if id, _ := splitModelRow(v); id != "" {
		return id
	}
	return v
}

// listingArgs builds the argv for a JSON listing: `--output-format json`, one
// `--add-dir` pair per workspace directory, then the subcommand. --add-dir, like
// --output-format, is a global flag agy rejects after the subcommand ("flags
// provided but not defined: -add-dir"; MEASURED against agy 1.3.1 and again
// against agy 1.4.6, on `models`), so every flag
// sits before sub.
func listingArgs(sub string, workspace []string) []string {
	args := []string{outputFormatFlag, jsonOutputFormat}
	for _, d := range workspace {
		args = append(args, addDirFlag, d)
	}
	return append(args, sub)
}

// runJSONListing execs `agy --output-format json [--add-dir <dir>]... <sub>` and
// returns its stdout, applying the version gate, a bounded timeout, and the
// WaitDelay tolerance that list_models and list_agents share. Only the
// subcommand, its workspace and working directory, its timeout pair, and (at the
// caller) the decoder differ between the two, so they run through here
// rather than each carrying its own copy of this delicate ctx-and-error handling.
// The quota probe shares the same body through runJSONProbe, which also lets it
// run in its own session (see newSession there).
//
// This is NOT the sharing issue #160 item 7 weighed and rejected: that was about
// folding the VERSION probe together with a listing, and the two genuinely differ
// (readAgyVersion merges stdout and stderr into one bounded writer and tolerates a
// non-zero exit because --version's exit status is not a contract, while a
// listing keeps stdout apart from stderr and treats any non-zero exit as a
// failure). The two JSON listings share every one
// of those decisions, so nothing delicate is being generalized across a real
// difference here; the version probe stays separate, as that note intends.
func (m *Manager) runJSONListing(ctx context.Context, sub, dir string, workspace []string, timeout, killGrace time.Duration) ([]byte, error) {
	return m.runJSONProbe(ctx, sub, listingArgs(sub, workspace), dir, false, timeout, killGrace)
}

// runJSONProbe execs agy with args and returns its stdout. On a non-zero exit it
// returns the error together with whatever stdout agy printed, so a caller can
// still inspect a reply that came with a failure exit; the listings ignore it.
// The error carries agy's stderr with sign-in OAuth URL lines omitted and each
// AGY_ERROR line reduced to its canonical status (redactStderrLines), so
// neither an OAuth URL (issue #228; `agy --output-format json -p /usage` prints
// the OAuth URL prompt on empty config, MEASURED against agy 1.5.16) nor the
// cloud project and region from short_error (issue #209) reaches the tool
// caller. The wrapped *exec.ExitError is a copy whose Stderr is
// the reduced text, so unwrapping the error does not recover the original. Stderr
// is captured whole up to probeOutputLimit rather than through os/exec's head and
// tail copy, whose cut can leave a fragment of an AGY_ERROR line without its
// prefix; a line cut at that limit keeps its prefix and fails to decode, so the
// reduction drops it.
// label names the probe
// in errors ("agy <label>: ..."). newSession runs agy in its own session
// (proc.ConfigureSession): agy 1.2.x opens /dev/tty in -p mode and stops on
// SIGTTOU in a background process group that shares a controlling terminal (see
// proc.ConfigureSession), so the -p quota probe needs it. The listing subcommands
// pass false; they have not been seen to touch the tty (NOT MEASURED). A
// non-empty dir is the process's working directory, so a missing one fails the
// call; an empty dir inherits the server's working directory.
func (m *Manager) runJSONProbe(ctx context.Context, label string, args []string, dir string, newSession bool, timeout, killGrace time.Duration) ([]byte, error) {
	// Version-gated like the job path even though a listing itself does not need
	// stream-json: an agy too old to drive is a configuration problem, and one
	// clear message about it beats a listing from a binary that cannot run a job.
	agy, _, err := m.agyBinaryChecked(ctx)
	if err != nil {
		return nil, err
	}
	// Bounded and WaitDelay'd for the same reason as the version probe: Output()
	// collects through pipes that agy's descendants inherit, so one that outlives
	// agy holds the read open and parks this call for as long as the client keeps
	// it. The caller's ctx alone is not a bound, since it is the raw request
	// context and a client may hold that open indefinitely.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// --output-format is agy's global print-mode flag, so it must precede the
	// subcommand; agy rejects `<sub> --output-format json` outright (the subcommand
	// flagset does not define it). The listing banner stays on stderr, so stdout is
	// the envelope alone.
	cmd := probeCmd(ctx, agy, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if newSession {
		proc.ConfigureSession(cmd)
	}
	cmd.WaitDelay = killGrace
	var stdout bytes.Buffer
	stderr := &probeOutput{}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	err = cmd.Run()
	out := stdout.Bytes()
	if err != nil {
		// Check the deadline BEFORE classifying the exec error, exactly as
		// readAgyVersion does. A ctx-killed process surfaces as *exec.ExitError,
		// indistinguishable from a binary that merely exited non-zero, so without
		// this a timeout this call imposed would surface as "agy <label>: signal:
		// killed" and blame agy for a deadline it set (issue #160). Name the real
		// cause instead.
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(ctxErr, context.Canceled) {
				// The caller gave up; say so rather than blaming a binary that was
				// answering fine.
				return nil, fmt.Errorf("agy %s was cancelled: %w", label, ctxErr)
			}
			return nil, fmt.Errorf("agy %s did not complete within %s: %w", label, timeout, ctxErr)
		}
		// WaitDelay fired while the deadline had NOT: agy answered and exited, but a
		// descendant kept the output pipe open, so exec abandoned the copy. The
		// envelope it printed is already buffered in out, and it is the whole point
		// of the call. Refusing here would reject a working agy for the exact reason
		// WaitDelay was set, so return the buffer and let the caller's decoder decide;
		// a genuinely truncated envelope then fails at the parse with a message that
		// says so. This mirrors readAgyVersion, which carries the same reasoning for
		// the version probe (issue #161). Unlike --version, a non-zero exit is still
		// a failure here, so every other error (ExitError included) is returned.
		if !errors.Is(err, exec.ErrWaitDelay) {
			// Include agy's stderr so a real cause (an auth prompt, a usage error) is
			// visible instead of a bare "exit status 1". Sign-in OAuth URL lines are
			// omitted (issue #228) and each AGY_ERROR line is reduced first: its
			// short_error carries the cloud project and region, and this error reaches
			// the callers of list_models, list_agents and agy_usage (issue #209; the
			// job path does the same, issues #205, #228).
			if ee, ok := errors.AsType[*exec.ExitError](err); ok {
				reduced := strings.TrimSpace(redactStderrLines(stderr.String()))
				reduced = keepTail(reduced, probeErrorLimit)
				// A copy, so errors.As on the returned error cannot reach the raw text.
				clean := &exec.ExitError{ProcessState: ee.ProcessState, Stderr: []byte(reduced)}
				if reduced != "" {
					return out, fmt.Errorf("agy %s: %w: %s", label, clean, reduced)
				}
				return out, fmt.Errorf("agy %s: %w", label, clean)
			}
			return out, fmt.Errorf("agy %s: %w", label, err)
		}
	}
	return out, nil
}

// probeOutputLimit bounds the output kept from a probe: stderr in runJSONProbe and
// the merged output of `agy --version` in readAgyVersion. Either is a short banner
// or error, so the limit is only a guard against a runaway writer.
const probeOutputLimit = 1 << 20

// probeErrorLimit bounds the reduced agy text placed in an error to its last
// bytes: the probe stderr in runJSONProbe, as os/exec's own capture did before
// stderr was read whole, and the version output in versionOutputForMessage
// (issue #211).
const probeErrorLimit = 64 << 10

// keepTail returns the last limit bytes of s, without a rune the cut split. A
// negative limit keeps nothing.
func keepTail(s string, limit int) string {
	limit = max(limit, 0)
	if len(s) <= limit {
		return s
	}
	return strings.ToValidUTF8(s[len(s)-limit:], "")
}

// probeOutput collects a probe's output up to probeOutputLimit and discards the
// rest. It keeps the head, never a tail, so every line it holds is whole except
// possibly the last. Used as both Stdout and Stderr of one command it is a bounded
// CombinedOutput, and os/exec then calls Write from one goroutine at a time.
type probeOutput struct{ buf bytes.Buffer }

func (w *probeOutput) Write(p []byte) (int, error) {
	if room := probeOutputLimit - w.buf.Len(); room > 0 {
		w.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (w *probeOutput) String() string { return w.buf.String() }

// ListModels lists agy's available models. It decodes the JSON envelope from
// `agy --output-format json models` (agy 1.1.12+) rather than tab-splitting the
// text rows, so the ids and labels come from a typed field instead of a guessed
// column.
func (m *Manager) ListModels(ctx context.Context) ([]Model, error) {
	out, err := m.runJSONListing(ctx, "models", "", nil, listModelsTimeout, listModelsKillGrace)
	if err != nil {
		return nil, err
	}
	return decodeModelsEnvelope(out)
}

const (
	// jsonOutputFormat is the --output-format value ListModels passes for the
	// models listing: the single-object envelope, distinct from the stream-json
	// format the job pipeline drives (streamJSONFormat).
	jsonOutputFormat = "json"
	// modelsCommandName is the command name decodeModelsEnvelope requires before it
	// trusts the listing (see validateListingFraming). It is the literal agy prints,
	// mirrored in internal/testutil/fakeagy.go.
	modelsCommandName = "models"
)

// modelsEnvelope is the subset of agy's `--output-format json models` output that
// list_models needs: the status/command framing that proves the payload is the
// models listing, and the id/label objects under command.data.models. Fields agy
// also emits (a redundant `response` text column plus usage and timing metadata)
// are ignored.
//
// Models is a POINTER so decodeModelsEnvelope can tell an absent or null array
// (nil, which a `data`/`models` rename or drop produces) from a present-but-empty
// one (a non-nil pointer to an empty slice, a legitimate empty catalog). A plain
// slice collapses both to nil and would read a renamed field as an empty catalog.
type modelsEnvelope struct {
	Status  string `json:"status"`
	Command struct {
		Name string `json:"name"`
		Data struct {
			Models *[]struct {
				ID    string `json:"id"`
				Label string `json:"label"`
			} `json:"models"`
		} `json:"data"`
	} `json:"command"`
}

// listingEnvelopeStatusOK is the status agy stamps on a successful listing
// envelope (models or agents); both decoders require it before trusting the
// payload. It is the literal agy prints, mirrored in internal/testutil/fakeagy.go.
const listingEnvelopeStatusOK = "SUCCESS"

// validateListingFraming checks the status and command framing shared by agy's
// `--output-format json <command>` listing envelopes, so decodeModelsEnvelope and
// decodeAgentsEnvelope cannot describe the same framing failure two different
// ways. command is both the expected command.name and the error prefix. The
// per-decoder json.Unmarshal and the absent-array nil check stay in each decoder,
// since the payload types differ (a []Model vs a []string), which is the one part
// the two genuinely do not share.
func validateListingFraming(command, status, name string) error {
	if status != listingEnvelopeStatusOK {
		return fmt.Errorf("agy %s: envelope status %q, want %q", command, status, listingEnvelopeStatusOK)
	}
	if name != command {
		return fmt.Errorf("agy %s: envelope command %q, want %q", command, name, command)
	}
	return nil
}

// decodeModelsEnvelope turns agy's JSON models envelope into Models, validating
// the framing before it trusts the list. It is an error, not a silently empty
// catalog, when the status is not SUCCESS, the command is not `models`, or the
// command.data.models array is absent or null: each is a shape agy-mcp does not
// recognize (a future field rename or restructure, or an error envelope that
// still exited 0), and cmd.Output() only catches a non-zero exit, so a
// well-formed-but-renamed envelope on exit 0 would otherwise decode to zero
// models and mask the change. An envelope that IS the models command and carries
// an explicit empty array is a legitimately empty catalog and returns an empty,
// non-nil slice.
func decodeModelsEnvelope(raw []byte) ([]Model, error) {
	var env modelsEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("agy models: parse json envelope: %w", err)
	}
	if err := validateListingFraming(modelsCommandName, env.Status, env.Command.Name); err != nil {
		return nil, err
	}
	// nil, not empty: an absent or null command.data.models (a renamed or dropped
	// field), as opposed to a present "models":[] which is a real empty catalog.
	if env.Command.Data.Models == nil {
		return nil, errors.New("agy models: envelope has no command.data.models array")
	}
	rows := *env.Command.Data.Models
	models := make([]Model, 0, len(rows))
	for _, mo := range rows {
		models = append(models, Model{ID: mo.ID, Label: mo.Label})
	}
	return models, nil
}
