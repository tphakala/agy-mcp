//go:build linux || darwin

package supervisor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// These tests drive Run, which supervises on Linux and macOS (process groups,
// signal forwarding); the file is gated linux || darwin. The pure tests
// (resolveExitCode, effectiveTimeout) stay in supervisor_test.go so they run
// everywhere.

// TestSupervisorEscalatesToSIGKILL: when agy ignores SIGTERM, the supervisor
// must escalate to SIGKILL after the grace window. A tiny injected grace
// exercises the escalation in milliseconds instead of the 10s production wait.
func TestSupervisorEscalatesToSIGKILL(t *testing.T) {
	dir := t.TempDir()
	// A fake agy that traps and ignores SIGTERM, so the hard timeout's SIGTERM
	// cannot stop it; only the SIGKILL escalation can.
	agy := testutil.WriteFakeAgy(t, testutil.FakeAgy{IgnoreSIGTERM: true})
	writeMeta(t, dir, jobstore.Meta{
		ID: "j", AgyPath: agy, Args: []string{"-p", "x"},
		StartedAt: time.Now(), Timeout: 300 * time.Millisecond,
	})

	start := time.Now()
	if err := run(dir, 200*time.Millisecond, drainGrace); err != nil {
		t.Fatalf("run: %v", err)
	}
	// With the injected 200ms grace this ends in well under a second; the 10s
	// default would blow past 5s, so this also proves the injected grace was used.
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Run took %v; the SIGKILL escalation did not fire promptly", elapsed)
	}
	// A SIGTERM-ignoring agy can only have been stopped by the escalation, and the
	// timeout override maps that kill to the timeout sentinel.
	code, _ := os.ReadFile(jobstore.ExitCodePath(dir))
	if got := strings.TrimSpace(string(code)); got != strconv.Itoa(jobstore.ExitTimeout) {
		t.Fatalf("exit_code = %q, want %d (timeout via SIGKILL escalation)", got, jobstore.ExitTimeout)
	}
}

// TestSupervisorRunsAgyInMetaCwd: agy runs in the directory meta.json names, not
// in the supervisor's own working directory. An isolated run depends on this:
// its work directory reaches agy only through meta.Cwd, so an agy started in the
// inherited directory would load whatever repository that directory sits in.
func TestSupervisorRunsAgyInMetaCwd(t *testing.T) {
	dir := t.TempDir()
	cwd := t.TempDir()
	invocation := filepath.Join(t.TempDir(), "invocation")
	agy := testutil.WriteFakeAgy(t, testutil.FakeAgy{Stdout: "OK", InvocationLog: invocation})
	args := []string{"--dangerously-skip-permissions", "-p", "x"}
	writeMeta(t, dir, jobstore.Meta{
		ID: "j", AgyPath: agy, Args: args, Cwd: cwd,
		StartedAt: time.Now(), Timeout: time.Minute,
	})

	if err := Run(dir); err != nil {
		t.Fatalf("Run: %v", err)
	}
	b, err := os.ReadFile(invocation)
	if err != nil {
		t.Fatalf("read invocation log: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	wantCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if lines[0] != wantCwd {
		t.Errorf("agy ran in %q, want meta.Cwd %q", lines[0], wantCwd)
	}
	if want := ensureStreamJSON(args); !slices.Equal(lines[1:], want) {
		t.Errorf("agy argv = %q, want %q", lines[1:], want)
	}
}

// TestSupervisorSpawnFailureWritesSentinel: when agy cannot be exec'd, the
// supervisor writes the spawn-failure sentinel and returns the exec error, so
// Status can report "agy did not start" rather than a bare interruption.
func TestSupervisorSpawnFailureWritesSentinel(t *testing.T) {
	dir := t.TempDir()
	writeMeta(t, dir, jobstore.Meta{
		ID: "j", AgyPath: filepath.Join(dir, "nonexistent-agy"), Args: []string{"-p", "x"},
		StartedAt: time.Now(), Timeout: time.Minute,
	})

	if err := Run(dir); err == nil {
		t.Fatal("Run should return the spawn error when agy cannot be exec'd")
	}
	code, _ := os.ReadFile(jobstore.ExitCodePath(dir))
	if got := strings.TrimSpace(string(code)); got != strconv.Itoa(jobstore.ExitSpawnFail) {
		t.Fatalf("exit_code = %q, want %d (spawn failure)", got, jobstore.ExitSpawnFail)
	}
}

// TestSupervisorSignalDeathIsNotSpawnFailure: Go reports a signal death as exit
// code -1, which is also ExitSpawnFail, so run must map it to 128+signal before
// it writes the sentinel. Without that, an agy the kernel killed would read as
// one that never started.
func TestSupervisorSignalDeathIsNotSpawnFailure(t *testing.T) {
	dir := writeJob(t, writeScript(t, "kill -KILL $$\n"), []string{"-p", "x"})

	if err := Run(dir); err != nil {
		t.Fatalf("Run: %v", err)
	}
	code, _ := os.ReadFile(jobstore.ExitCodePath(dir))
	if got := strings.TrimSpace(string(code)); got != "137" {
		t.Fatalf("exit_code = %q, want 137 (128+SIGKILL)", got)
	}
}

// TestSupervisorRecordsSkippedLinesInErrFile drives a malformed agy stream
// through the real supervisor and asserts that the "skipped N unreadable
// line(s)" note persist emits reaches the job's err file, and that the valid
// result after the malformed line still survives. Everywhere else that note is
// asserted only against an in-memory buffer, so this is the one end-to-end check
// that stream corruption is actually surfaced on disk.
func TestSupervisorRecordsSkippedLinesInErrFile(t *testing.T) {
	dir := t.TempDir()
	// A fake agy that emits one undecodable line followed by a valid terminal
	// result. WriteFakeAgy only renders well-formed streams, so this run is staged
	// by hand: the script ignores its own args and prints a fixed stream, which the
	// supervisor execs and decodes from its stdout.
	agy := filepath.Join(t.TempDir(), "malformed-agy")
	script := "#!/usr/bin/env bash\n" +
		"printf '%s\\n' 'this is not a json event'\n" +
		`printf '%s\n' '{"event":"result","result":{"conversation_id":"c-1","status":"SUCCESS","response":"ok"}}'` + "\n" +
		"exit 0\n"
	if err := os.WriteFile(agy, []byte(script), 0o755); err != nil {
		t.Fatalf("write malformed agy: %v", err)
	}
	writeMeta(t, dir, jobstore.Meta{
		ID: "j", AgyPath: agy, Args: []string{"-p", "x"},
		StartedAt: time.Now(), Timeout: time.Minute,
	})

	if err := run(dir, 200*time.Millisecond, drainGrace); err != nil {
		t.Fatalf("run: %v", err)
	}

	errBytes, rerr := os.ReadFile(jobstore.ErrPath(dir))
	if rerr != nil {
		t.Fatalf("read err file: %v", rerr)
	}
	if !strings.Contains(string(errBytes), "skipped 1 unreadable line") {
		t.Fatalf("err file = %q, want it to report the one skipped line", errBytes)
	}

	// The valid result after the malformed line must still have been decoded and
	// written: corruption early in the stream must not discard the answer.
	res, rerr := jobstore.ReadResultDir(dir)
	if rerr != nil || res == nil {
		t.Fatalf("result payload missing after a malformed line: err=%v", rerr)
	}
	var r streamjson.Result
	if err := json.Unmarshal(res, &r); err != nil {
		t.Fatalf("result payload: %v", err)
	}
	if r.Response != "ok" {
		t.Fatalf("result response = %q, want ok", r.Response)
	}
}

// TestSupervisorFiltersOwnEnvFromAgy: agy starts without agy-mcp's own AGY_MCP_*
// settings but with the rest of the supervisor's environment, which its sign-in
// depends on.
func TestSupervisorFiltersOwnEnvFromAgy(t *testing.T) {
	t.Setenv("AGY_MCP_ENV_TEST", "secret")
	t.Setenv("AGYMCP_ENV_KEEP", "kept")
	dir := t.TempDir()
	envLog := filepath.Join(t.TempDir(), "env")
	agy := testutil.WriteFakeAgy(t, testutil.FakeAgy{Stdout: "OK", EnvLog: envLog})
	writeMeta(t, dir, jobstore.Meta{
		ID: "j", AgyPath: agy, Args: []string{"-p", "x"},
		StartedAt: time.Now(), Timeout: time.Minute,
	})

	if err := Run(dir); err != nil {
		t.Fatalf("Run: %v", err)
	}
	b, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatalf("read env log: %v", err)
	}
	kept := false
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSuffix(line, "\n")
		if strings.HasPrefix(line, "AGY_MCP_") {
			t.Errorf("agy inherited %q", line)
		}
		if line == "AGYMCP_ENV_KEEP=kept" {
			kept = true
		}
	}
	if !kept {
		t.Errorf("agy lost the unrelated variable AGYMCP_ENV_KEEP; env was:\n%s", b)
	}
}
