// Package agyver parses and compares agy CLI versions, so agy-mcp can refuse a
// binary too old for the output format it depends on.
package agyver

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Required is the oldest agy that agy-mcp can drive. The floor is 1.1.15 because
// that release fixed streamed text corrupting non-ASCII characters into U+FFFD
// replacement characters in the --output-format stream-json text deltas. Those
// deltas are the text agy-mcp reconstructs: the supervisor concatenates every
// agent_response text_delta into the job's out file (internal/supervisor/stream.go),
// and agy-mcp falls back to that streamed text as the job result whenever agy's
// terminal result payload is absent or carried an empty response
// (internal/manager/status.go): a run cut short before agy's result event, or one
// it ends with no response. A still-running job is not
// affected; it reports no result text until it is terminal. On an older agy that
// reconstructed text is lossy for any non-ASCII content (another language, emoji,
// box drawing, unicode in code), and agy-mcp cannot repair bytes it never received
// intact, so the binary is refused rather than driven into silent corruption.
// Whether agy's terminal result response field carried the same corruption is not
// asserted here: the 1.1.15 line names the text deltas (and the interactive
// display), not that response field.
//
// Earlier releases set earlier, lower floors that this one subsumes. They are kept
// here so a maintainer who ever lowers the floor knows what each step below 1.1.15
// gives up:
//   - 1.1.8 added --output-format (text, json, stream-json) to print mode, and the
//     whole job pipeline reads the stream-json event stream, so an older agy cannot
//     be used at all rather than degraded.
//   - 1.1.10 is the first release where the run-shaping flags agy-mcp forwards in
//     headless -p (--model and --effort) actually take effect; on 1.1.8/1.1.9 they
//     were silently ignored, so a lower floor would let a passing gate hide a
//     no-op flag.
//   - 1.1.12 added the machine-readable `models` envelope
//     (`agy --output-format json models` -> command.data.models, a list of
//     {id,label} objects) that list_models decodes instead of tab-splitting text.
//     decodeModelsEnvelope refuses an envelope whose status is not SUCCESS, whose
//     command is not `models`, or that omits the models array, so a shape change
//     fails loudly rather than reading as an empty catalog; an agy without the
//     envelope at all is simply too old to read. 1.1.12 also fixed --mode (which
//     agy-mcp forwards) being silently ignored in headless -p.
//   - 1.1.14 made a failed language server exit non-zero instead of exiting
//     silently as success, so agy-mcp's exit-code-driven state reports that
//     failure as failed rather than an empty done.
//
// Two later releases (above this floor) hardened behaviors agy-mcp already
// guards against itself, so neither raises the floor. They are noted so a
// maintainer knows the guards are now belt-and-suspenders, not the only defense:
//   - 1.1.23 fixed subcommands (such as `models`) hanging on an inherited,
//     unclosed stdin pipe. agy-mcp never triggered this: the supervised run
//     opens os.DevNull as stdin, and the --version/models probes leave cmd.Stdin
//     unset so exec wires the child to the null device.
//   - 1.1.24 set FD_CLOEXEC on agy's preserved stdout/stderr so descendants no
//     longer keep the caller's pipes open on exit. That is the exact hang the
//     version and models probes work around with WaitDelay (see probeCmd in
//     internal/manager); the WaitDelay guard stays because the floor is 1.1.15,
//     which predates the fix.
//
// A further pair of releases hardens the durability of agy's on-disk
// conversation store rather than the output format, so they do not raise the
// floor either. Unlike the pair above, this is not a guard agy-mcp duplicates:
// it is a data-integrity fix agy-mcp cannot substitute for.
//   - 1.1.26 checkpoints the SQLite WAL on CLI exit, flushing a run's trailing
//     session metadata to disk before shutdown.
//   - 1.1.27 stops print mode (-p) exiting before the session has finished
//     shutting down, which could drop the run's trailing conversation history
//     before it reached disk.
//
// Both matter only for continuation, a later run passing --conversation <id>:
// agy-mcp writes each job's result from the stream-json it captures itself, so a
// job's own answer is unaffected, but on an agy below 1.1.27 a follow-up turn
// could resume a conversation missing its last exchange. Fully durable
// continuation therefore wants 1.1.27; the floor stays at 1.1.15 because a
// single run still reads back intact and nothing agy-mcp does can flush agy's
// store on its behalf.
//
// Later releases change how a headless run ends. None raises the floor,
// because agy-mcp classifies the run on both sides of each change:
//   - 1.1.27 made headless -p runs whose tool actions were refused end with a
//     notice and report denied_actions in JSON output (changelog). MEASURED
//     against agy 1.5.16 in request-review mode: exit 0, status SUCCESS, empty
//     response, denied_actions: [{"action": "command", "display_name": "Bash"}],
//     and a stderr line starting "jetski: no output produced". agy-mcp decodes
//     denied_actions and fails such runs as agy_error, preserving any text as
//     partial (issue #244).
//   - 1.1.28 made an expired --print-timeout return the partial output and exit
//     0 instead of failing. Below 1.1.28 the expiry is an in-band ERROR (exit 1,
//     error "timeout waiting for response", MEASURED against agy 1.1.15 and
//     1.1.27), reported as a timeout when the job ran its full timeout
//     (markLegacyPrintTimeout in internal/manager). From 1.1.28 to 1.4.x status
//     derivation reads agy's stderr notice (and a SUCCESS payload's
//     finished_reason, a field agy added in 1.4.11 per its changelog; MEASURED
//     against agy 1.4.11 and 1.4.12, an expiry exits 0 with an empty SUCCESS
//     payload carrying it, the stderr notice and no AGY_ERROR line) and reports a timeout
//     (markPrintTimeout in internal/manager).
//     agy-mcp passes the job timeout as --print-timeout and its supervisor arms
//     the same deadline, so the two race; the hard kill won the one run MEASURED
//     against agy 1.2.9.
//   - 1.2.6 changed the default timeout for headless (-p) runs from 5 minutes
//     to unlimited, per its changelog; `agy --help` on 1.2.16 shows "(default
//     0s)" (MEASURED). agy-mcp is unaffected: buildAgyArgs always passes
//     --print-timeout with the job timeout, and normalizeRequest never leaves
//     that at zero.
//   - 1.2.9 made headless runs wait for outstanding background tasks until the
//     --print-timeout deadline, capped at 30 minutes, instead of cancelling them
//     about 5s after the agent goes idle. A task still running at the end is
//     killed, and the run is reported as background_aborted, or as a timeout
//     when agy-mcp's own hard kill fires first.
//   - 1.5.0 made an expired --print-timeout exit 3 with an ERROR payload whose
//     finished_reason is print_timeout (the field arrived in 1.4.11), plus an
//     `[agy] print timeout ...` stderr line and an AGY_ERROR line with retryable
//     false. MEASURED against agy 1.5.3 for a turn in progress and for a
//     background-task wait, which still prints the two background-abort
//     markers. Status derivation reads finished_reason and reports a timeout,
//     or background_aborted for the background wait (markFinishedPrintTimeout
//     in internal/manager). The supervisor's hard kill won the one run through
//     agy-mcp MEASURED against agy 1.5.3 (exit 124). The same release made a run
//     without --print-timeout wait for background tasks without limit; agy-mcp
//     always passes one (see 1.2.6).
//
// 1.2.9 also fixed a conversation-database corruption risk in which checking the
// file for write access could drop file locks held by concurrent CLI processes.
// Like 1.1.26 and 1.1.27 above this is a durability fix agy-mcp cannot
// substitute for, and agy-mcp runs concurrent agy processes, so users running
// parallel jobs benefit from it. Whether those jobs actually share a database
// file is not measured, and the floor stays put on the same reasoning.
//
// Later releases up to 1.5.16 were read against the flags and output agy-mcp
// consumes. For 1.5.17 to 1.6.0 the changelog was searched for entries on them,
// and agy 1.6.0 was run on Linux through the stream, timeout, cancel, isolated,
// json_schema and quota shapes (issue #285). None raises the floor. These touch
// behaviour a caller can see:
//   - 1.3.4 made an unknown --agent fail the run before any model call (exit 1,
//     an ERROR result naming the available agents; MEASURED against agy 1.4.6).
//     Below 1.3.4 agy runs its default agent instead (changelog), which agy-mcp
//     cannot tell from a real run, so list_agents is how a caller checks a name
//     there.
//   - 1.3.4 also let --model take a base name without --effort. agy-mcp forwards
//     both flags as given and does not couple them.
//   - 1.3.2 stopped --dangerously-skip-permissions auto-approving the plan in
//     /plan mode (changelog). MEASURED against agy 1.1.15, 1.1.27, 1.4.6 and
//     1.4.8 (issues #219, #221): --mode
//     plan has no effect while --disable-slash-commands is set, so agy-mcp
//     refuses plan (see internal/mcptools).
//   - 1.3.5 added --mode auto (Windows support from 1.4.4); agy-mcp does not
//     accept it, see the comment on the mode constants in internal/mcptools.
//     1.5.7 made it the default (below).
//   - 1.4.7 fixed skills, rules, custom agents, plugins, plugin MCP servers
//     and hooks not loading under Application Default Credentials sign-in
//     (AGY_ADC_AUTH); doc/setup.md (Sign-in) carries the caveat (issue #222),
//     and `agy-mcp doctor` warns when AGY_ADC_AUTH is set on an older agy
//     (issue #224).
//   - 1.4.8 passes a failed tool call back to the agent as an error instead of
//     an ordinary result. State stays exit-code-driven (see 1.1.14 above), and
//     MEASURED against agy 1.4.8 a shell command that exits non-zero still ends
//     the run with exit 0 and status SUCCESS.
//   - 1.4.11 added finished_reason to json and stream-json results (changelog:
//     print_timeout, interrupted, or error; omitted when the turn finishes
//     normally). agy-mcp reads print_timeout (see 1.5.0 above) and treats any
//     value as marking the result partial. MEASURED against agy 1.4.11 and 1.4.12:
//     print_timeout on an expiry that exits 0 with status SUCCESS. MEASURED
//     against agy 1.5.3: interrupted
//     on a SIGTERM during a run, and error on an unrecognized --model.
//   - 1.5.2 changed `-p --dangerously-skip-permissions` to deny terminal
//     commands or file access outside the workspace that a Gemini Enterprise
//     administrator requires to be reviewed, and to block commands on the system
//     command denylist (changelog; NOT MEASURED, no such account here; whether
//     either policy path emits denied_actions under `-p --dangerously-skip-permissions`
//     is also NOT MEASURED). Outside
//     such a policy the flag does not confine a run to cwd and dirs: MEASURED
//     against agy 1.5.16 on a consumer account, a run created a new file by
//     absolute path outside its workspace, in a plain directory and in a git
//     repository. Overwriting an existing file there was not measured. A deny
//     rule in the user's agy settings still applies under the flag (MEASURED
//     against agy 1.5.16: the command fails with a tool error, and the run
//     exits 0 with status SUCCESS).
//   - 1.5.3 rewords the Vertex model-not-found message (changelog). agy-mcp
//     matches the AGY_ERROR status prefix, not that text; MEASURED against
//     agy 1.5.3, a model the region does not serve exits 3 with finished_reason
//     error and an AGY_ERROR line whose short_error keeps its
//     `NOT_FOUND (code 404):` prefix (keys short_error, retryable false and
//     error_id, no status key), while the payload's error is a different wording. An
//     unrecognized model name is a different, local failure (MEASURED against agy
//     1.5.3: exit 1, an ERROR payload with finished_reason error and no AGY_ERROR
//     line).
//   - 1.5.5 made a headless -p run finish shutting down within 30 seconds after
//     printing its result when a background task such as title generation got
//     stuck (changelog). agy-mcp's hard timeout bounds such a run either way.
//   - 1.5.7 made Auto the default agent mode for sessions with no saved mode,
//     headless -p runs included, wherever Auto mode is available (changelog).
//     Auto runs commands in agy's terminal sandbox (changelog, 1.5.4), which
//     from 1.5.10 blocks reading ~/.config (changelog). MEASURED against agy
//     1.5.16 on a Linux host where the terminal sandbox cannot run: --mode auto
//     warns that Auto is not available and continues in the default mode, and
//     under --dangerously-skip-permissions the init event reports
//     permission_mode always-proceed with no --mode, with --mode accept-edits or
//     auto, with --sandbox, and with --settings '{"toolPermission":"strict"}'.
//     With no --mode, with accept-edits and with --sandbox, a shell command read
//     a file under ~/.config and reached the network. MEASURED against agy 1.6.1
//     on a Linux host where the sandbox can run (issue #221): under
//     --dangerously-skip-permissions neither the Auto default nor --mode auto
//     sandboxes the run's commands; see the mode comment in internal/mcptools.
//   - 1.5.10 waits and retries when the model API asks for a retry delay of up
//     to 4 minutes, where it used to stop the turn on a delay over 30 seconds,
//     and stops at once on spend-cap, prepaid-balance and weekly quota errors.
//     Until 1.5.26 it also waits up to 10 minutes, not 5, on a silent model
//     response before treating it as stalled (changelog).
//     agy-mcp has no idle watchdog of its own, so such a wait counts against the
//     job's timeout like any other time the run takes.
//   - 1.5.11 makes /usage exit 2 in -p runs under a GEMINI_API_KEY sign-in,
//     which has no account quota (changelog). usageNoQuotaText in internal/manager
//     recognizes that answer and records its MEASURED shape.
//   - 1.5.13 fixed json and stream-json results reporting ERROR, with a failed
//     attempt's error, for runs that succeeded after agy retried a model request
//     (changelog). agy-mcp fails a job whose payload status is ERROR whatever
//     the exit code (applyResult in internal/manager), so on an older agy such a
//     run is reported as failed.
//   - 1.5.15 stopped pruning saved conversations beyond the 500 most recent
//     (changelog), so an older conversation_id no longer drops out of agy's
//     store. list_sessions and continue_latest read agy's
//     last_conversations.json cache, not that store.
//   - 1.5.16 added -r and --resume as aliases for --conversation (changelog);
//     agy-mcp keeps passing --conversation, which agy 1.5.16 still accepts.
//   - 1.5.20 made a headless run with an unknown --conversation id fail instead of
//     starting a new conversation (changelog). isUnknownConversation in
//     internal/manager matches that error and records its MEASURED shape.
//   - 1.5.26 restored the 5 minute wait on a silent model response (changelog).
//   - 1.6.0 added `agy server` (changelog), a shared server that can resume
//     interrupted headless runs; doc/runs.md (Conversations) records what was
//     MEASURED.
//
// The facts about agy releases are from agy's own changelog (run
// `agy changelog`), except where a line is marked MEASURED; the 1.1.15 line
// reads "Fixed streamed text corrupting non-ASCII characters into replacement
// characters, in both the interactive display and --output-format stream-json
// text deltas."
var Required = Version{Major: 1, Minor: 1, Patch: 15}

// Version is a parsed agy version.
type Version struct {
	Major int
	Minor int
	Patch int
}

func (v Version) String() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}

// AtLeast reports whether v is o or newer.
func (v Version) AtLeast(o Version) bool {
	if v.Major != o.Major {
		return v.Major > o.Major
	}
	if v.Minor != o.Minor {
		return v.Minor > o.Minor
	}
	return v.Patch >= o.Patch
}

// tier ranks how strongly a dotted triple's surroundings say it is the version.
// It is deliberately coarse: one level for "ruled out", one for "could be", and
// one for the single framing agy actually uses. Every finer distinction tried
// here has turned out to be an accept-too-much bug in one direction or the
// other.
//
// Parse and classify have between them been reworked repeatedly, and regressed
// each time. The record lives here, on the type the reworks kept redefining,
// because it is the argument for the shape they finally settled on:
//
//  1. "the first dotted triple anywhere" accepted dates, paths and addresses
//     printed before the version.
//  2. "a triple anchored to the START of a line" made a real mid-line version
//     ineligible while still matching a log line that merely begins with a
//     triple, so a date won outright.
//  3. "a triple that is the WHOLE line" fixed 2 and introduced the mirror: a
//     DECORATED version line is not a whole-line match either, so an unrelated
//     triple appearing earlier won.
//  4. Ranking a triple higher when an "agy" or "version" word preceded it fixed
//     3, and broke on the most ordinary thing a CLI prints: an upgrade notice.
//     "upgrade to agy 9.9.9" is marked by that rule and names a version HIGHER
//     than the binary printing it, so it outranked the real one.
//  5. Preferring the LOWEST reading among equals fixed 4 and broke the opposite
//     way: "agy 1.1.8 (built with 0.9.1 toolchain)" resolved to 0.9.1 and
//     REFUSED a working binary, which is worse than any bypass (see Parse).
//
// Every one of those came from trying to identify THE version by how it is
// written or by which number it is. Neither works: "agy 1.0.5" and "agy 9.9.9"
// are the same shape whether the line reports the version or advertises a newer
// one, and a sub-component version can be either higher or lower than agy's own.
// So a tier now answers only the question the text really can answer, which is
// whether a triple is part of something that is not a version at all.
type tier int

const (
	tierNone      tier = iota // no candidate at all; Parse reports an error
	tierEmbedded              // part of a path or a longer dotted chain: not a version
	tierCredible              // could be a version
	tierWholeLine             // the line holds nothing else: this is what agy itself prints
)

// wholeLineRE matches a line that IS a version: the triple alone, after nothing
// more than an optional "agy" and/or "version" word and an optional "v", with
// an optional build suffix. agy 1.1.8 prints a bare "1.1.8", but --version is
// not listed in --help, so its exact framing is not a contract; tolerating a
// future "agy version 1.2.0" or "1.2.0-preview.3" keeps a cosmetic change from
// becoming a hard refusal to run.
//
// A match earns tierWholeLine, the top tier, because this is the framing agy
// itself uses and a line holding nothing else is the strongest evidence the
// output can offer. It also stops the build suffix being rescanned:
// "1.2.0-preview.2.3.4" is one version, not two.
// The line must start at column 0. Leading whitespace was tolerated here and
// handed the top tier to the INDENTED continuation of an upgrade notice:
//
//	agy 1.0.5 (linux/amd64)
//	A new release of agy is available:
//	  9.9.9
//
// resolved to 9.9.9 and cleared the floor. agy prints its own version flush
// left, so indentation is evidence the line is a sub-item of something else,
// not the version. An indented triple is still read, just as an ordinary
// candidate rather than the strongest one in the output.
var wholeLineRE = regexp.MustCompile(`^(?:agy\s+)?(?:version\s+)?v?(\d+)\.(\d+)\.(\d+)(?:[-+][0-9A-Za-z.-]*)?\s*$`)

// tripleRE matches a dotted triple wherever it appears. On its own it accepts
// far too much (a path like ~/.agy/1.0.0/config, a date rendered 2026.07.29, an
// address such as 127.0.0.1), which is why every match is classified by its
// context rather than taken at face value.
var tripleRE = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// implausibleMajor is the value at or above which a first component is read as
// a year rather than an agy major, and the candidate is discarded.
//
// 2026.07.29 parses as major 2026 and clears every conceivable floor, so
// accepting it is always the unsafe direction. Refusing is loud rather than
// silent: with no candidate left the caller reports a parse failure and
// declines to run, instead of proceeding against a binary it could not
// identify. A future agy on calendar versioning would be refused this way, and
// that is the intended trade: a number this code cannot tell apart from a
// timestamp must not be the thing that clears the floor.
//
// It is compared by VALUE, not by digit count. Counting digits refused a
// zero-padded "0001.1.8", which is an ordinary version written oddly.
//
// A triple inside a longer dotted chain (127.0.0.1, or a four-component version
// string) is NOT discarded this way, and the asymmetry is deliberate. A
// four-digit first component cannot be an agy major, but a chain fragment can
// genuinely be the leading three components of a longer version string, so
// discarding it would turn a cosmetic version-format change into a refusal to
// run. It is demoted to tierEmbedded instead, where anything better beats it
// and it is only ever the answer of last resort.
const implausibleMajor = 1000

// candidate is one dotted triple found in the output, with the tier its
// surroundings earned it.
type candidate struct {
	tier tier
	m    []string // the triple's submatches, indexed as regexp returns them: full, major, minor, patch
}

// version converts a candidate, reporting ok=false for one that cannot be an
// agy version: an implausibly large major (see implausibleMajor), or a run of
// digits so long it overflows. Skipping such a candidate rather than failing
// the whole parse matters, because one unusable triple must not refuse a
// perfectly readable version printed on the next line.
func (c candidate) version() (Version, bool) {
	major, err := strconv.Atoi(c.m[1])
	if err != nil || major >= implausibleMajor {
		return Version{}, false
	}
	minor, err := strconv.Atoi(c.m[2])
	if err != nil {
		return Version{}, false
	}
	patch, err := strconv.Atoi(c.m[3])
	if err != nil {
		return Version{}, false
	}
	return Version{Major: major, Minor: minor, Patch: patch}, true
}

// Parse extracts a version from raw `agy --version` output.
//
// Every dotted triple is collected, those that cannot be a version are dropped,
// and of the rest the first at the best tier present wins.
//
// The tiers do the real work, and the top one is why: agy prints its version
// alone on a line, so a line holding nothing else is the strongest evidence the
// output can offer and it outranks any bare triple elsewhere. That is what
// keeps a diagnostic printed ABOVE the version from displacing it.
//
// Within a tier, FIRST, not lowest or highest, and that choice is the one place
// a maintainer should not "improve" without reading this. The two ways of being
// wrong are not symmetric, but not in the direction that looks obvious. Reading
// too HIGH bypasses the floor, and a bypass degrades LOUDLY: agy is a Go flag
// CLI, so a pre-1.1.8 binary handed an unknown --output-format exits 2 with
// usage text and the job reports failed with that text attached. Reading too
// LOW refuses a working binary, and the caller then declines to start any job
// at all. So the expensive failure is the false refusal, and a rule that
// resolves ambiguity by taking the smallest number manufactures exactly that:
// "agy 1.1.8 (built with 0.9.1 toolchain)" is an ordinary thing for a CLI to
// print, and reading it as 0.9.1 takes the whole server down. Sub-component
// versions are usually 0.x, so "prefer the smaller" and "prefer the later" both
// point the wrong way for them.
//
// Taking the first also happens to disarm the upgrade notice that broke an
// earlier rework, since such a line follows the version it is about.
//
// What remains unresolvable is a bare triple sharing the top tier with the real
// version and printed before it, on output where agy does NOT put its version
// on a line of its own. No rule tried here has separated those without breaking
// a case that matters more.
//
// It reports an error only when no usable triple appears at all, which includes
// output whose only triples are date-shaped.
func Parse(raw string) (Version, error) {
	var best Version
	bestTier := tierNone
	for line := range strings.Lines(raw) {
		for _, c := range candidates(line) {
			v, ok := c.version()
			// Strictly greater, so the first candidate at a given tier keeps it.
			if !ok || c.tier <= bestTier {
				continue
			}
			best, bestTier = v, c.tier
		}
	}
	if bestTier == tierNone {
		return Version{}, errors.New("no version number found")
	}
	return best, nil
}

// candidates returns every triple on one line, classified.
//
// A line that is nothing but a version yields exactly that one candidate: its
// build suffix ("-preview.2.3.4") would otherwise be rescanned and offer
// triples that are fragments of the same version rather than versions.
func candidates(line string) []candidate {
	if m := wholeLineRE.FindStringSubmatch(line); m != nil {
		return []candidate{{tier: tierWholeLine, m: m}}
	}
	var out []candidate
	for _, loc := range tripleRE.FindAllStringSubmatchIndex(line, -1) {
		out = append(out, candidate{
			tier: classify(line, loc[0], loc[1]),
			m:    submatches(line, loc),
		})
	}
	return out
}

// submatches materializes the full match and its three groups from the index
// pairs FindAllStringSubmatchIndex returns, so a candidate from this path is
// indexed exactly as one from FindStringSubmatch.
func submatches(line string, loc []int) []string {
	m := make([]string, 4)
	for i := range m {
		m[i] = line[loc[2*i]:loc[2*i+1]]
	}
	return m
}

// classify reports whether a triple's surroundings make it part of something
// that is not a version.
//
// There are exactly two such things, and the list is short on purpose. A triple
// spliced onto a word ("agy1.0.5") is deliberately NOT one of them: demoting it
// meant a real version lost to unrelated noise elsewhere in the output, and the
// splice is something this code causes itself, since readAgyVersion merges
// stdout and stderr onto one fd and a concurrent stderr write lands mid-line.
func classify(line string, start, end int) tier {
	before, after := line[:start], line[end:]
	// Part of a longer dotted chain: 127.0.0.1 (an address) or 1.2.3.4, where
	// the triple is a fragment of something larger.
	//
	// The neighbouring character has to be a DIGIT, not merely a dot. Testing
	// for a bare dot read the full stop in "You are running agy 1.0.5." as a
	// chain and demoted the one real version on the line.
	if endsWithDigitDot(before) || startsWithDotDigit(after) {
		return tierEmbedded
	}
	// A path component: /opt/agy/2.0.0/bin, ~/.agy/2.0.0/cfg.toml, or
	// C:\agy\2.0.0\bin. This is the demotion issue #98 turned on, so it is the
	// one worth keeping.
	if inPathToken(trimVPrefix(before)) {
		return tierEmbedded
	}
	return tierCredible
}

// inPathToken reports whether the text immediately before a triple makes it a
// component of a path rather than a version.
//
// The test is a separator directly before the triple AND another one earlier in
// the same token, and both halves are load bearing:
//
//   - Requiring only the separator directly before swept up the "prog/x.y.z"
//     framing curl, wget and git all print. "agy/1.1.8" is a version with a
//     slash in front of it, not a directory, and demoting it let an unrelated
//     triple further down the output win.
//   - Requiring a separator on both SIDES instead (so that only a middle
//     component counts) looked like the fix and was worse: a versioned
//     directory named at the END of a line has nothing after it, so an ordinary
//     "could not remove ~/.cache/agy/0.9.1" was read as a version and refused a
//     working binary.
//
// A second separator earlier in the token is what actually separates the two:
// a path names at least one directory before the component, where "agy/1.1.8"
// names none.
func inPathToken(before string) bool {
	// Narrow to the token the triple sits in, so a separator in an unrelated
	// earlier word cannot vouch for it.
	if i := strings.LastIndexAny(before, " \t\"'`(<[{,=:"); i >= 0 {
		before = before[i+1:]
	}
	if !endsWithPathSep(before) {
		return false
	}
	return strings.ContainsAny(before[:len(before)-1], `/\`)
}

// endsWithDigitDot and startsWithDotDigit report whether the triple continues a
// dotted number on either side.
func endsWithDigitDot(s string) bool {
	return len(s) >= 2 && s[len(s)-1] == '.' && isDigit(s[len(s)-2])
}

func startsWithDotDigit(s string) bool {
	return len(s) >= 2 && s[0] == '.' && isDigit(s[1])
}

// trimVPrefix drops a "v" immediately preceding the triple, so that the v in a
// path component such as "/opt/agy/v1.0.5/bin" does not hide the separator.
func trimVPrefix(before string) string {
	if before == "" {
		return before
	}
	if last := before[len(before)-1]; last == 'v' || last == 'V' {
		return before[:len(before)-1]
	}
	return before
}

func endsWithPathSep(s string) bool {
	return strings.HasSuffix(s, "/") || strings.HasSuffix(s, `\`)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
