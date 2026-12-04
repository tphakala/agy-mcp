// Package testutil provides test doubles for agy-mcp.
package testutil

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/agyver"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
)

// defaultFakeConversationID is the conversation id a FakeAgy reports when the
// test does not pin one. It is a well-formed UUID so it reads like a real agy
// value in failure output. Tests read it through ConvID rather than directly,
// which is why it is not exported.
const defaultFakeConversationID = "11111111-2222-3333-4444-555555555555"

// FakeAgy configures a stand-in agy binary for tests.
//
// The generated script reproduces agy's `--output-format stream-json` print
// mode: an init event naming the conversation, one agent_response step carrying
// the text, and a terminal result event. The event stream is marshalled in Go at
// setup time and replayed with cat, so arbitrary response text survives without
// hand-rolling JSON escaping in shell.
type FakeAgy struct {
	// Stdout is the response text. It is emitted as the agent_response step's
	// text_delta (one delta, or several when StreamChunks splits it) and as the
	// terminal result's response, mirroring what real agy does for a single-turn
	// run.
	Stdout string
	Stderr string        // printed to stderr
	Exit   int           // exit code
	Sleep  time.Duration // delay before printing (simulate a long run); bash sleep honors fractions
	// IgnoreSIGTERM makes the script trap and ignore SIGTERM and loop forever, so
	// only SIGKILL can stop it. Used to exercise the supervisor's SIGKILL
	// escalation after killGrace. Mutually exclusive with the output fields (the
	// process never reaches them).
	IgnoreSIGTERM bool

	// ConversationID overrides the conversation id in the emitted events.
	// Defaults to defaultFakeConversationID.
	ConversationID string
	// NoConversationID emits events with no conversation id, reproducing a run
	// that failed before agy created a conversation (an unresolvable model, say).
	// It overrides ConversationID.
	NoConversationID bool
	// Status is the terminal result's status. Defaults to SUCCESS.
	Status string
	// ResultError populates the terminal result's error field, for an ERROR
	// status.
	ResultError string
	// DeniedActions populates the terminal result's denied_actions array
	// (issue #244). MEASURED against agy 1.5.16 in request-review mode:
	// [{"action": "command", "display_name": "Bash"}].
	DeniedActions []streamjson.DeniedAction
	// OmitResult emits the init and step events but no terminal result, standing
	// in for a run cut short before agy could summarize it.
	OmitResult bool

	// StreamChunks splits Stdout across up to that many agent_response text_delta
	// events on a SINGLE step: every delta but the last in ACTIVE state, the last
	// as the DONE tail. The count is an upper bound, clamped to one piece per rune,
	// so a value above the rune count yields one delta per rune rather than empty
	// ones. It reproduces the SHAPE of how agy streams a response long enough to
	// chunk (several ACTIVE deltas on one step, then a DONE tail), not agy's own
	// size distribution: the pieces here are roughly equal, so this tail is
	// chunk-sized, where agy's measured tail is many times one of its chunks. See
	// stream.go for the measured distribution.
	//
	// Zero, one or a negative value emits the single DONE delta carrying the whole
	// response, which is what agy does for a response short enough to fit one chunk
	// (MEASURED against agy 1.1.22) and what every existing test expects. Splitting
	// is by rune, so a chunk boundary never lands inside a multi-byte character.
	//
	// Whatever the value, the deltas concatenate to Stdout as it appears on the
	// wire, which is also the Response the terminal result carries, so a consumer
	// that accumulates every delta reproduces the result exactly. At the Go-string
	// level an invalid-UTF-8 Stdout differs, since the rune split substitutes
	// U+FFFD; json.Marshal coerces both sides identically, so the wire forms match.
	//
	// Only WriteFakeAgy honors this, so it must be set on a FakeAgy driven directly
	// (through WriteFakeAgy), not on a FakeSupervisor.Agy: WriteFakeSupervisor stages
	// the terminal result and progress files itself and never replays the fake's
	// stdout, so through that path the chunking is inert and a test relying on it
	// would silently exercise none.
	StreamChunks int

	// Version is what the script reports for `agy --version`, which the manager
	// probes once before it will run anything. Defaults to the minimum agy-mcp
	// accepts; set it lower to exercise the refusal.
	Version string

	// Models is the catalog the fake reports for `agy --output-format json models`,
	// one {id,label} object per entry in the envelope's command.data.models array.
	// An empty Models yields a well-formed envelope with an empty (non-null) models
	// array, so the empty-catalog path can be exercised. It is independent of
	// Stdout, which is the run response text and no longer doubles as the listing.
	Models []FakeModel

	// Agents is the catalog the fake reports for `agy --output-format json agents`,
	// one plain name string per entry in the envelope's command.data.agents array.
	// Unlike Models these are bare names, not {id,label} objects, matching what real
	// agy prints (measured against agy 1.1.24). An empty Agents yields a well-formed
	// envelope with an empty (non-null) agents array, so the empty-catalog path can
	// be exercised.
	Agents []string

	// ProjectDir and ProjectAgents model a project's .agents/agents/ catalog: the
	// agents listing serves Agents plus ProjectAgents when some --add-dir value
	// equals ProjectDir exactly, and Agents alone otherwise. This follows the
	// rule MEASURED against agy 1.3.1 (project agents are listed only for a
	// directory passed as --add-dir) but not agy's git-root lookup from a
	// subdirectory, so a test must pass the project directory itself.
	ProjectDir    string
	ProjectAgents []string

	// Usage is the quota the fake reports for `agy --output-format json -p /usage`,
	// one group per entry in the envelope's command.data.groups array. An empty
	// Usage yields a well-formed envelope with an empty (non-null) groups array.
	Usage []FakeQuotaGroup

	// UsageRaw, when non-empty, is served verbatim for the /usage invocation
	// instead of the envelope rendered from Usage. It lets a test serve a shape
	// the renderer cannot produce, such as the model-turn envelope agy prints when
	// /usage is not expanded as a command.
	UsageRaw string

	// InvocationLog, when non-empty, is a file the run invocation overwrites with
	// the script's physical working directory (pwd -P) on the first line and then
	// one line per argument. Listings and `--version` answer in the preamble before
	// the write, so they never touch it. Mutually exclusive with IgnoreSIGTERM,
	// whose script never records anything.
	InvocationLog string

	// EnvLog, when non-empty, is a file the run invocation overwrites with the
	// environment the script was started with, one NAME=value line per variable
	// (`env`). Like InvocationLog it is written only by the run invocation, never
	// by listings or `--version`. Mutually exclusive with IgnoreSIGTERM.
	EnvLog string
}

// FakeQuotaGroup is one quota group the fake reports for /usage.
type FakeQuotaGroup struct {
	Name        string
	Description string
	Buckets     []FakeQuotaBucket
}

// FakeQuotaBucket is one quota bucket the fake reports for /usage. ResetTime is
// an RFC3339 string, passed through as given.
type FakeQuotaBucket struct {
	ID                string
	Name              string
	Window            string
	RemainingFraction float64
	ResetTime         string
}

// listingStatusSuccess is the status agy stamps on a successful JSON envelope,
// mirrored from manager.listingEnvelopeStatusOK.
const listingStatusSuccess = "SUCCESS"

// FakeModel is one {id,label} entry the fake reports for the models listing.
type FakeModel struct {
	ID    string
	Label string
}

// version returns the version this fake reports, defaulting to the minimum the
// manager accepts so an ordinary fake just works.
func (cfg FakeAgy) version() string {
	if cfg.Version == "" {
		return agyver.Required.String()
	}
	return cfg.Version
}

// subcommandPreamble makes the script answer the non-print invocations before
// falling through to the print-mode event stream, mirroring the real binary:
//
//   - `agy --version`, which the manager probes once before it will run
//     anything. Without this every manager-level test would fail in the version
//     gate rather than exercising its actual subject.
//   - `agy --output-format json models`, the invocation ListModels makes: agy's
//     global --output-format flag precedes the `models` subcommand, so the match
//     is on all three of $1=--output-format, $2=json, $3=models, matching the
//     exact invocation rather than any --output-format value (real agy accepts
//     only json here). modelsPath holds the JSON envelope rendered from Models,
//     and the configured Stderr and Exit apply so a failing listing can be
//     exercised too. The real binary prints its progress banner on stderr, which
//     is why ListModels reads stdout alone. A run invocation never matches: it
//     leads with --dangerously-skip-permissions, not --output-format.
//   - `agy --output-format json [--add-dir <dir>]... agents`, the invocation
//     ListAgents makes: `--output-format json`, zero or more --add-dir pairs, then
//     exactly one final `agents` token (agy rejects a flag after the subcommand,
//     so a trailing flag falls through to the run stream and fails the decoder).
//     Served from projectAgentsPath when ProjectDir is set and some --add-dir
//     value equals it, else from agentsPath. agy's agents listing carries plain
//     name strings, not the {id,label} objects models does, which is why the two
//     envelopes are rendered apart.
//   - `agy --output-format json -p /usage`, the invocation the quota probe makes.
//     All four tokens must match ($1=--output-format $2=json $3=-p $4=/usage), so
//     a probe that adds any flag (notably --disable-slash-commands, which turns
//     /usage into a model prompt) falls through to the run stream and fails the
//     decoder, which pins the probe's argv end to end. Served from usagePath, with
//     the configured Stderr and Exit like the listings.
func (cfg FakeAgy) subcommandPreamble(modelsPath, agentsPath, projectAgentsPath, usagePath, errPath string) string {
	// fake_agents works on its own positional parameters (the script's argv is
	// untouched) and returns, falling through to the next check, for any shape other
	// than the one described in the doc above.
	fakeAgents := fmt.Sprintf(`fake_agents() {
  [ "$1" = "--output-format" ] && [ "$2" = "json" ] || return 1
  shift 2
  local project=0
  while [ "$1" = "--add-dir" ]; do
    [ $# -ge 2 ] || return 1
    if [ -n %q ] && [ "$2" = %q ]; then project=1; fi
    shift 2
  done
  [ $# -eq 1 ] && [ "$1" = "agents" ] || return 1
  if [ "$project" = 1 ]; then cat %q; else cat %q; fi
  cat %q 1>&2
  exit %d
}
fake_agents "$@"
`, cfg.ProjectDir, cfg.ProjectDir, projectAgentsPath, agentsPath, errPath, cfg.Exit)
	return fmt.Sprintf("if [ \"$1\" = \"--version\" ]; then printf '%%s\\n' %q; exit 0; fi\n", cfg.version()) +
		fmt.Sprintf("if [ \"$1\" = \"--output-format\" ] && [ \"$2\" = \"json\" ] && [ \"$3\" = \"models\" ]; then cat %q; cat %q 1>&2; exit %d; fi\n", modelsPath, errPath, cfg.Exit) +
		fakeAgents +
		fmt.Sprintf("if [ \"$1\" = \"--output-format\" ] && [ \"$2\" = \"json\" ] && [ \"$3\" = \"-p\" ] && [ \"$4\" = \"/usage\" ]; then cat %q; cat %q 1>&2; exit %d; fi\n", usagePath, errPath, cfg.Exit)
}

// usageEnvelopeJSON renders the JSON envelope agy prints for
// `agy --output-format json -p /usage`: a SUCCESS envelope with no conversation
// and zero turns whose command is `usage`, carrying command.data.groups
// (MEASURED against agy 1.2.16). The groups slice is always non-nil so an empty
// quota marshals as "groups":[] rather than null. UsageRaw wins when set.
func (cfg FakeAgy) usageEnvelopeJSON(t *testing.T) string {
	t.Helper()
	if cfg.UsageRaw != "" {
		return cfg.UsageRaw
	}
	type bucketObj struct {
		ID                string  `json:"id"`
		Name              string  `json:"name"`
		Window            string  `json:"window"`
		RemainingFraction float64 `json:"remaining_fraction"`
		ResetTime         string  `json:"reset_time"`
	}
	type groupObj struct {
		Name        string      `json:"name"`
		Description string      `json:"description"`
		Buckets     []bucketObj `json:"buckets"`
	}
	groups := make([]groupObj, 0, len(cfg.Usage))
	for _, g := range cfg.Usage {
		buckets := make([]bucketObj, 0, len(g.Buckets))
		for _, b := range g.Buckets {
			buckets = append(buckets, bucketObj(b))
		}
		groups = append(groups, groupObj{Name: g.Name, Description: g.Description, Buckets: buckets})
	}
	var env struct {
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
		NumTurns       int    `json:"num_turns"`
		Command        struct {
			Name string `json:"name"`
			Data struct {
				Groups []groupObj `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	env.Status = listingStatusSuccess
	env.Command.Name = "usage"
	env.Command.Data.Groups = groups
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal fake agy usage envelope: %v", err)
	}
	return string(b)
}

// modelsEnvelopeJSON renders the JSON envelope agy 1.1.12+ prints for
// `agy --output-format json models`: a SUCCESS `models` command whose
// command.data.models carries one {id,label} object per configured model. The
// inner slice is always non-nil so an empty catalog marshals as "models":[]
// rather than "models":null, matching what the real binary emits.
func (cfg FakeAgy) modelsEnvelopeJSON(t *testing.T) string {
	t.Helper()
	type modelObj struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	}
	models := make([]modelObj, 0, len(cfg.Models))
	for _, mo := range cfg.Models {
		models = append(models, modelObj(mo))
	}
	var env struct {
		Status  string `json:"status"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Models []modelObj `json:"models"`
			} `json:"data"`
		} `json:"command"`
	}
	env.Status = listingStatusSuccess
	env.Command.Name = "models"
	env.Command.Data.Models = models
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal fake agy models envelope: %v", err)
	}
	return string(b)
}

// agentsEnvelopeJSON renders the JSON envelope agy prints for
// `agy --output-format json agents`: a SUCCESS `agents` command whose
// command.data.agents carries one plain name string per configured agent
// (measured against agy 1.1.24). The inner slice is always non-nil so an empty
// catalog marshals as "agents":[] rather than "agents":null, matching what the
// real binary emits.
func (cfg FakeAgy) agentsEnvelopeJSON(t *testing.T, names []string) string {
	t.Helper()
	agents := make([]string, 0, len(names))
	agents = append(agents, names...)
	var env struct {
		Status  string `json:"status"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Agents []string `json:"agents"`
			} `json:"data"`
		} `json:"command"`
	}
	env.Status = listingStatusSuccess
	env.Command.Name = "agents"
	env.Command.Data.Agents = agents
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal fake agy agents envelope: %v", err)
	}
	return string(b)
}

// ConvID returns the conversation id this fake reports, applying the same
// defaulting the emitted stream does. Tests use it to assert without repeating
// the default.
func (cfg FakeAgy) ConvID() string {
	switch {
	case cfg.NoConversationID:
		return ""
	case cfg.ConversationID != "":
		return cfg.ConversationID
	}
	return defaultFakeConversationID
}

// result renders the terminal result this run produces, applying the status
// defaulting that the stream's result event and result.json share. streamLines
// embeds it in the result event and ResultJSON marshals it directly, so routing
// both through here keeps them from drifting: fakesupervisor.go stages ResultJSON
// as the payload the real supervisor would derive from streamLines' result event,
// and nothing else enforces that the two agree.
func (cfg FakeAgy) result() streamjson.Result {
	status := cfg.Status
	if status == "" {
		status = streamjson.StatusSuccess
	}
	return streamjson.Result{
		ConversationID: cfg.ConvID(),
		Status:         status,
		Response:       cfg.Stdout,
		Error:          cfg.ResultError,
		DeniedActions:  cfg.DeniedActions,
		NumTurns:       1,
		Usage:          &streamjson.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
	}
}

// splitChunks divides text into n roughly equal pieces for StreamChunks. It
// splits on rune boundaries so a piece is never invalid UTF-8, and always
// returns at least one piece (the whole text) so the caller emits the same
// single DONE delta it always did for n of 0 or 1. n larger than the rune count
// is clamped to the rune count (one piece per rune) rather than producing empty
// pieces: unclamped, the last piece would be empty, so streamLines would emit a
// DONE tail carrying no text, a shape real agy never produces. The second n <= 1
// check after the clamp is load-bearing: it returns early on empty text, whose
// rune count clamps n to 0 and would otherwise divide by zero at len(runes) / n.
func splitChunks(text string, n int) []string {
	if n <= 1 {
		return []string{text}
	}
	runes := []rune(text)
	if n > len(runes) {
		n = len(runes)
	}
	if n <= 1 {
		return []string{text}
	}
	out := make([]string, 0, n)
	per := len(runes) / n
	rem := len(runes) % n
	start := 0
	for i := range n {
		// Spread the remainder over the first rem pieces, so the pieces differ by
		// at most one rune and none is empty.
		size := per
		if i < rem {
			size++
		}
		out = append(out, string(runes[start:start+size]))
		start += size
	}
	return out
}

// streamLines renders the configured run as agy's stream-json output, which
// WriteFakeAgy stages as the script's stdout payload. It is unexported because the
// only consumer is in this file. One candidate does exist if anyone wants it back:
// supervisor_windows_test.go hand-rolls an equivalent three-event stream.
func (cfg FakeAgy) streamLines(t *testing.T) string {
	t.Helper()
	convID := cfg.ConvID()

	events := []streamjson.Event{{
		Kind:           streamjson.EventInit,
		ConversationID: convID,
		Init:           &streamjson.Init{Cwd: ".", PermissionMode: "request-review"},
	}}
	// One step, one or more deltas. Every chunk but the last is ACTIVE; the last
	// is the DONE tail, so a single-chunk run is byte-identical to the single
	// DONE event this fake emitted before StreamChunks existed.
	chunks := splitChunks(cfg.Stdout, cfg.StreamChunks)
	for i, chunk := range chunks {
		state := streamjson.StateActive
		if i == len(chunks)-1 {
			state = streamjson.StateDone
		}
		events = append(events, streamjson.Event{
			Kind: streamjson.EventStepUpdate,
			StepUpdate: &streamjson.StepUpdate{
				ConversationID: convID,
				StepIndex:      0,
				State:          state,
				StepType:       streamjson.StepTypeAgentResponse,
				TextDelta:      chunk,
			},
		})
	}
	if !cfg.OmitResult {
		res := cfg.result()
		events = append(events, streamjson.Event{Kind: streamjson.EventResult, Result: &res})
	}

	var sb strings.Builder
	for _, ev := range events {
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatalf("marshal fake agy event: %v", err)
		}
		sb.Write(b)
		sb.WriteString("\n")
	}
	return sb.String()
}

// ResultJSON renders the terminal result payload the real supervisor would
// derive from this run's stream and write to the job's result.json.
func (cfg FakeAgy) ResultJSON(t *testing.T) string {
	t.Helper()
	b, err := json.Marshal(cfg.result())
	if err != nil {
		t.Fatalf("marshal fake agy result: %v", err)
	}
	return string(b)
}

// ProgressJSON renders the progress file the real supervisor would have written
// by the time this run's stream reached its agent_response step.
func (cfg FakeAgy) ProgressJSON(t *testing.T) string {
	t.Helper()
	b, err := json.Marshal(jobstore.Progress{
		ConversationID: cfg.ConvID(),
		StepType:       streamjson.StepTypeAgentResponse,
		UpdatedAt:      time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("marshal fake agy progress: %v", err)
	}
	return string(b)
}

// WriteFakeAgy writes an executable shell script that mimics agy's stream-json
// print mode and returns its path. The script is created under t.TempDir(). The
// rendered stdout and the configured stderr are written to sibling payload files
// and reproduced faithfully via cat, so arbitrary byte content (newlines, shell
// metacharacters) survives intact.
func WriteFakeAgy(t *testing.T, cfg FakeAgy) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fake-agy")

	if cfg.IgnoreSIGTERM {
		// IgnoreSIGTERM loops forever before ever reaching the print-mode output, so
		// the output fields have no effect. The struct doc says they are mutually
		// exclusive; enforce it here (as WriteFakeSupervisor does for its own
		// combinations) so a test that sets both fails loudly rather than passing
		// while silently exercising none of the output it staged.
		if cfg.Stdout != "" || cfg.Stderr != "" || cfg.Status != "" || cfg.ResultError != "" || len(cfg.DeniedActions) != 0 ||
			cfg.OmitResult || cfg.StreamChunks != 0 || len(cfg.Models) != 0 || len(cfg.Agents) != 0 || cfg.ProjectDir != "" || len(cfg.ProjectAgents) != 0 || len(cfg.Usage) != 0 || cfg.UsageRaw != "" || cfg.InvocationLog != "" || cfg.EnvLog != "" {
			t.Fatal("FakeAgy.IgnoreSIGTERM is mutually exclusive with the output fields (Stdout, Stderr, Status, ResultError, DeniedActions, OmitResult, StreamChunks, Models, Agents, ProjectDir, ProjectAgents, Usage, UsageRaw, InvocationLog, EnvLog): the hang-forever script never reaches them")
		}
		// Trap and ignore SIGTERM, then loop forever. The inner sleep is killed by
		// the supervisor's group SIGTERM, but bash ignores it and restarts the
		// loop, so the process survives until the supervisor escalates to SIGKILL.
		// The version probe still has to answer, or the job never starts. There is
		// no listing or stderr to serve in this mode, so point those at paths that
		// do not exist: `agy models` and `agy agents` are never called on a
		// hang-forever fake.
		script := "#!/usr/bin/env bash\n" +
			cfg.subcommandPreamble(filepath.Join(dir, "no-models"), filepath.Join(dir, "no-agents"), filepath.Join(dir, "no-project-agents"), filepath.Join(dir, "no-usage"), filepath.Join(dir, "no-stderr")) +
			"trap '' TERM\nwhile :; do sleep 1; done\n"
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake agy: %v", err)
		}
		return path
	}

	outPath := filepath.Join(dir, "fake-agy.out")
	errPath := filepath.Join(dir, "fake-agy.err")
	modelsPath := filepath.Join(dir, "fake-agy.models")
	agentsPath := filepath.Join(dir, "fake-agy.agents")
	if err := os.WriteFile(outPath, []byte(cfg.streamLines(t)), 0o644); err != nil {
		t.Fatalf("write fake agy stdout: %v", err)
	}
	if err := os.WriteFile(errPath, []byte(cfg.Stderr), 0o644); err != nil {
		t.Fatalf("write fake agy stderr: %v", err)
	}
	if err := os.WriteFile(modelsPath, []byte(cfg.modelsEnvelopeJSON(t)), 0o644); err != nil {
		t.Fatalf("write fake agy models envelope: %v", err)
	}
	if err := os.WriteFile(agentsPath, []byte(cfg.agentsEnvelopeJSON(t, cfg.Agents)), 0o644); err != nil {
		t.Fatalf("write fake agy agents envelope: %v", err)
	}
	projectAgentsPath := filepath.Join(dir, "fake-agy.agents-project")
	withProject := append(slices.Clone(cfg.Agents), cfg.ProjectAgents...)
	if err := os.WriteFile(projectAgentsPath, []byte(cfg.agentsEnvelopeJSON(t, withProject)), 0o644); err != nil {
		t.Fatalf("write fake agy project agents envelope: %v", err)
	}
	usagePath := filepath.Join(dir, "fake-agy.usage")
	if err := os.WriteFile(usagePath, []byte(cfg.usageEnvelopeJSON(t)), 0o644); err != nil {
		t.Fatalf("write fake agy usage envelope: %v", err)
	}
	record := ""
	if cfg.InvocationLog != "" {
		// The guard keeps a zero-argument call from logging one empty line.
		record = fmt.Sprintf("{ pwd -P; [ $# -eq 0 ] || printf '%%s\\n' \"$@\"; } > %q\n", cfg.InvocationLog)
	}
	if cfg.EnvLog != "" {
		record += fmt.Sprintf("env > %q\n", cfg.EnvLog)
	}
	script := fmt.Sprintf(`#!/usr/bin/env bash
%s%ssleep %.3f
cat %q
cat %q 1>&2
exit %d
`, cfg.subcommandPreamble(modelsPath, agentsPath, projectAgentsPath, usagePath, errPath), record, cfg.Sleep.Seconds(), outPath, errPath, cfg.Exit)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}
	return path
}

// FakeVersion returns a stand-in for the manager's `agy --version` probe,
// reporting v for any binary path. It lets a manager test exercise the version
// gate (and satisfy it) without a real agy on disk.
func FakeVersion(v string) func(context.Context, string) (string, error) {
	return func(context.Context, string) (string, error) { return v, nil }
}
