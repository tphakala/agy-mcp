package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

func jsonMarshalForTest(v any) ([]byte, error) { return json.MarshalIndent(v, "", "  ") }

// builtBin holds the path buildBinary compiled to, so TestMain can remove it
// after the run. It is written inside the buildBinary once-func (which completes
// before any test using the binary returns) and read in TestMain only after
// m.Run, so there is no race.
var builtBin string

// childCoverDirEnv names a directory that, when set, makes the harness build the
// child binary with coverage instrumentation and collect the counters it writes
// there. CI sets it on the coverage run and converts the directory with
// `go tool covdata textfmt` after the tests, so lines that only the child runs
// (serve, wait-job, hook-wait, run-job) reach the coverage upload. Unset, the
// child is a plain build and nothing changes.
//
// The test binary's own profile cannot absorb these counters. MEASURED on go1.27.4:
// the child built with -coverpkg=./... gets a different coverage meta-data hash
// than the test binary, and the testing package merges only counter files whose
// meta file carries the test binary's own hash (ProcessCoverTestDir in
// GOROOT/src/internal/coverage/cfile/testsupport.go), so pointing the child at the
// -test.gocoverdir directory leaves its lines at zero in -coverprofile output.
const childCoverDirEnv = "AGY_MCP_TEST_COVERDIR"

// childBuildArgs returns the `go build` arguments for the child binary.
func childBuildArgs(bin string, instrument bool) []string {
	args := []string{"build"}
	if instrument {
		args = append(args, "-cover", "-covermode=atomic", "-coverpkg=./...")
	}
	return append(args, "-o", bin, ".")
}

// routeChildCoverage sets GOCOVERDIR to dir in this process's environment, which
// every spawn site inherits through os.Environ(), and creates it. An explicit
// value is needed because `go test` with coverage already exports its own
// GOCOVERDIR (cmd/go/internal/test/test.go, go1.27.4), and a coverage-instrumented
// child started without one prints a warning to stderr instead of writing
// counters (MEASURED on go1.27.4).
func routeChildCoverage(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.Setenv("GOCOVERDIR", dir)
}

// buildBinary compiles the agy-mcp binary once for the whole package test run and
// returns its path; the run-job tests share it instead of each rebuilding.
// Lazy (built on first use) so a focused run of the pure tests below pays nothing.
// CreateTemp gives a unique path for this one shared binary; t.TempDir/t.ArtifactDir
// are per-test and unavailable here (this is package-level, with no *testing.T),
// so TestMain owns the cleanup instead.
var buildBinary = sync.OnceValues(func() (string, error) {
	// Windows resolves an executable through PATHEXT, so an extensionless file is
	// not runnable there no matter that it is a valid PE binary: exec.Command
	// reports "executable file not found in %PATH%" for it. CreateTemp substitutes
	// the last "*", so the suffix survives.
	pattern := "agy-mcp-*"
	if runtime.GOOS == "windows" {
		pattern = "agy-mcp-*.exe"
	}
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	bin := f.Name()
	_ = f.Close() // go build -o overwrites the placeholder file with the binary
	builtBin = bin
	coverDir := os.Getenv(childCoverDirEnv)
	if out, err := exec.Command("go", childBuildArgs(bin, coverDir != "")...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("build agy-mcp: %w\n%s", err, out)
	}
	if coverDir != "" {
		if err := routeChildCoverage(coverDir); err != nil {
			return "", fmt.Errorf("child coverage dir: %w", err)
		}
	}
	// Exec the fresh binary once and discard the result, so the operating system
	// pays its first-exec cost here rather than inside a test waiting on the
	// child's startup. On macOS that cost is code-signature validation of a newly
	// written binary, measured at ~360ms cold against ~10ms warm. No test depends
	// on this for correctness any more: the interrupt tests used to race a 300ms
	// timer against the child installing its signal handler, and now block on the
	// readiness handshake instead (see waitReadyFileEnv). What it still buys is
	// keeping that cold-start cost out of every readiness budget in the package.
	//
	// `wait-job` with no arguments is the cheapest complete run available: it
	// prints usage and exits 2 without touching the state dir or execing agy.
	_ = exec.Command(bin, "wait-job").Run()
	return bin, nil
})

func TestMain(m *testing.M) {
	code := m.Run()
	if builtBin != "" {
		_ = os.Remove(builtBin)
	}
	os.Exit(code)
}

// Build the binary once and use it as its own supervisor against a fake agy.
func TestRunJobSubcommandEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		// The fake agy is a bash script (testutil.WriteFakeAgy), which the supervisor
		// cannot exec on Windows. The run-job supervisor path is covered on Windows by
		// internal/supervisor's TestRunCapturesOutputAndExit (fake agy via cmd.exe).
		t.Skip("Unix-specific: bash-script fake agy is not executable on Windows")
	}
	bin, err := buildBinary()
	if err != nil {
		t.Fatal(err)
	}
	agy := testutil.WriteFakeAgy(t, testutil.FakeAgy{Stdout: "E2E OK", Exit: 0})

	// A job dir inside a store layout, as the server creates it: run-job verifies
	// the directories above the job dir, and a bare t.TempDir() sits under a
	// shared temp directory on some systems.
	jobDir, err := jobstore.New(testutil.StateDir(t)).Create(jobstore.Meta{ID: "e2e-1", AgyPath: agy, Args: []string{"-p", "x"}})
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "run-job", jobDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run-job: %v\n%s", err, out)
	}
	out, _ := os.ReadFile(jobstore.OutPath(jobDir))
	if strings.TrimSpace(string(out)) != "E2E OK" {
		t.Fatalf("out = %q", out)
	}
}

// End-to-end wire path for denied_actions (issue #244): FakeAgy emits the
// measured agy 1.5.16 request-review terminal event, the real agy-mcp run-job
// supervisor decodes and re-marshals it to result.json, and Manager.Status and
// Manager.State both report failed/agy_error with ActionDenied set.
func TestRunJobDeniedActionsEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix-specific: bash-script fake agy is not executable on Windows")
	}
	bin, err := buildBinary()
	if err != nil {
		t.Fatal(err)
	}
	agy := testutil.WriteFakeAgy(t, testutil.FakeAgy{
		Exit:          0,
		DeniedActions: []streamjson.DeniedAction{{Action: "command", DisplayName: "Bash"}},
		Stderr:        "jetski: no output produced (refused command permission)\n",
	})

	stateDir := testutil.StateDir(t)
	dir, err := jobstore.New(stateDir).Create(jobstore.Meta{
		ID:        "denied-1",
		AgyPath:   agy,
		Args:      []string{"-p", "x"},
		StartedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "run-job", dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run-job: %v\n%s", err, out)
	}

	m := manager.New(config.Config{
		StateDir:              stateDir,
		AgyPath:               agy,
		ConversationCacheFile: filepath.Join(t.TempDir(), "last_conversations.json"),
	})
	st, err := m.Status("denied-1")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != manager.StateFailed || st.FailureReason != manager.ReasonAgyError || !st.ActionDenied || st.Result != "" || st.Partial {
		t.Fatalf("status = %+v, want failed/agy_error action_denied=true result=\"\" partial=false", st)
	}
	if !strings.Contains(st.Error, "Bash (command)") {
		t.Fatalf("error = %q, want it to mention %q", st.Error, "Bash (command)")
	}
	gotState, err := m.State("denied-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotState != manager.StateFailed {
		t.Fatalf("State = %q, want %q", gotState, manager.StateFailed)
	}
}

// Cancel end to end: SIGTERM the supervisor subprocess and confirm it forwards
// the signal to agy and writes the SIGTERM sentinel, which Status maps to
// "cancelled".
func TestRunJobCancelViaSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		// This exercises cancel via SIGTERM, the Linux delivery mechanism; Windows
		// delivers cancel through a sentinel file instead, covered by internal/supervisor's
		// TestRunCancelViaSentinel. It also uses the bash-script fake agy.
		t.Skip("Unix-specific: cancel-via-SIGTERM and bash-script fake agy do not apply on Windows")
	}
	bin, err := buildBinary()
	if err != nil {
		t.Fatal(err)
	}
	// A fake agy that sleeps far longer than the test; with no timeout in meta,
	// only an external cancel signal can stop it.
	agy := testutil.WriteFakeAgy(t, testutil.FakeAgy{Stdout: "x", Sleep: 60 * time.Second})
	// Inside a store layout, for the same reason as TestRunJobSubcommandEndToEnd.
	jobDir, err := jobstore.New(testutil.StateDir(t)).Create(jobstore.Meta{ID: "cancel-1", AgyPath: agy, Args: []string{"-p", "x"}})
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "run-job", jobDir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// On any fatal path below (before the happy-path Wait), tear the supervisor
	// down so neither it nor its 60s fake agy child leaks. SIGTERM lets the
	// supervisor forward the signal to agy and reap it, unlike a bare Kill.
	reaped := false
	t.Cleanup(func() {
		if !reaped {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_ = cmd.Wait()
		}
	})

	// Wait for the supervisor to create the job's out/err files before signalling.
	// The supervisor installs its SIGTERM handler before it creates these files
	// (see supervisor.run), so once they exist the handler is guaranteed to be in
	// place and the SIGTERM cannot land on a handlerless process. Polling for this
	// instead of sleeping a fixed interval also removes the race where, under CI
	// load, the supervisor process has not started yet and the signal would hit a
	// process that is not running (dying without writing the sentinel, leaking the
	// 60s agy and burning the poll below).
	testutil.WaitFor(t, 5*time.Second, func() bool {
		_, oerr := os.Stat(jobstore.OutPath(jobDir))
		_, eerr := os.Stat(jobstore.ErrPath(jobDir))
		return oerr == nil && eerr == nil
	}, "supervisor did not create out/err; cannot safely signal it")
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	reaped = true

	testutil.WaitFor(t, 10*time.Second, func() bool {
		_, err := os.Stat(jobstore.ExitCodePath(jobDir))
		return err == nil
	}, "supervisor did not write exit_code after SIGTERM")
	code, _ := os.ReadFile(jobstore.ExitCodePath(jobDir))
	if strings.TrimSpace(string(code)) != strconv.Itoa(jobstore.ExitSIGTERM) {
		t.Fatalf("exit_code = %q, want %d (SIGTERM cancel)", code, jobstore.ExitSIGTERM)
	}
}

func TestCheckLoopbackAddr(t *testing.T) {
	// Literal IPs and localhost (resolved via the real /etc/hosts) are loopback;
	// hostname resolution corner cases are covered hermetically below.
	for _, addr := range []string{"127.0.0.1:8765", "localhost:8765", "[::1]:8765", "127.0.0.1:0", "[::1]"} {
		if err := checkLoopbackAddr(addr); err != nil {
			t.Errorf("checkLoopbackAddr(%q) = %v, want nil", addr, err)
		}
	}
	for _, addr := range []string{":8765", "0.0.0.0:8765", "192.168.1.10:8765"} {
		if err := checkLoopbackAddr(addr); err == nil {
			t.Errorf("checkLoopbackAddr(%q) = nil, want error", addr)
		}
	}
}

func TestCheckLoopbackAddrResolvesHostnames(t *testing.T) {
	loopback := func(string) ([]string, error) { return []string{"127.0.0.1", "::1"}, nil }
	remapped := func(string) ([]string, error) { return []string{"127.0.0.1", "10.0.0.5"}, nil }
	failing := func(string) ([]string, error) { return nil, errors.New("no such host") }
	empty := func(string) ([]string, error) { return nil, nil }

	if err := checkLoopbackAddrResolved("localhost:8765", loopback); err != nil {
		t.Errorf("localhost resolving to loopback should pass, got %v", err)
	}
	// A hosts-file remap of localhost to a routable IP must be rejected even though
	// one resolved address is still loopback: any non-loopback address exposes it.
	if err := checkLoopbackAddrResolved("localhost:8765", remapped); err == nil {
		t.Error("localhost remapped to a non-loopback address must be rejected")
	}
	if err := checkLoopbackAddrResolved("localhost:8765", failing); err == nil {
		t.Error("a resolve failure must be rejected, not silently allowed")
	}
	if err := checkLoopbackAddrResolved("localhost:8765", empty); err == nil {
		t.Error("a host resolving to no addresses must be rejected")
	}
	// A literal IP needs no resolution and must not call the resolver.
	called := false
	spy := func(string) ([]string, error) { called = true; return nil, nil }
	if err := checkLoopbackAddrResolved("127.0.0.1:8765", spy); err != nil {
		t.Errorf("literal loopback IP should pass, got %v", err)
	}
	if called {
		t.Error("a literal IP must not trigger a hostname lookup")
	}
}
