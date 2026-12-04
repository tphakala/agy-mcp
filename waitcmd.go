package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

// waitJobMain implements "agy-mcp wait-job [-timeout 1h] <job_id>": block
// until the job reaches a terminal state, print that state word to stdout,
// and exit 0. Exit codes: 0 terminal, 1 error, 2 usage, 3 timeout, 130
// interrupted. It is the scriptable face of manager.WaitTerminal for shell
// automation that would otherwise poll agy_status.
func waitJobMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("wait-job", flag.ContinueOnError)
	fs.SetOutput(stderr)
	timeout := fs.Duration("timeout", time.Hour, "max time to wait for the job")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(stderr, "usage: agy-mcp wait-job [-timeout 1h] <job_id>")
		return 2
	}
	id := fs.Arg(0)
	st, terminal, err := waitForJob(id, *timeout)
	if err != nil {
		// signal.NotifyContext cancels the wait's ctx on SIGINT or SIGTERM, which
		// WaitTerminal surfaces as context.Canceled; report that as the POSIX
		// 128+SIGINT interrupt code (130) rather than a generic error, so a script
		// can tell "the user hit Ctrl-C" apart from a real failure. NotifyContext
		// covers SIGTERM too, but one code keeps the contract simple and 130 is the
		// widely understood interrupt exit status.
		if errors.Is(err, context.Canceled) {
			_, _ = fmt.Fprintln(stderr, "wait-job: interrupted")
			return 130
		}
		_, _ = fmt.Fprintf(stderr, "wait-job: %v\n", err)
		return 1
	}
	if !terminal {
		_, _ = fmt.Fprintf(stderr, "wait-job: job %s still running after %s\n", id, *timeout)
		return 3
	}
	_, _ = fmt.Fprintln(stdout, st.State)
	return 0
}

// resolveWaitManager builds the wait-only manager (the lighter ResolveWait
// config plus manager.New) shared by the wait subcommands. Both wait-job and
// hook-wait observe the job store without ever execing agy, so they resolve the
// wait config rather than the full one. The state directory is verified first
// (manager.VerifyStateDir); hook-wait stays quiet on any error from here, as it
// does for every state directory it cannot use.
func resolveWaitManager() (*manager.Manager, error) {
	cfg, err := config.ResolveWait()
	if err != nil {
		return nil, err
	}
	if err := manager.VerifyStateDir(cfg.StateDir); err != nil {
		return nil, fmt.Errorf("state dir: %w", err)
	}
	return manager.New(cfg), nil
}

// waitForJob resolves the wait-only manager and blocks on the job. Shared by
// wait-job and hook-wait so the two subcommands cannot diverge on how a wait
// manager is built. The job itself is never signalled: SIGINT/SIGTERM cancel
// only this observer's wait.
func waitForJob(id string, timeout time.Duration) (manager.Status, bool, error) {
	mgr, err := resolveWaitManager()
	if err != nil {
		return manager.Status{}, false, err
	}
	return waitForJobWith(mgr, id, timeout)
}

// waitForJobWith blocks on the job using an already-resolved manager, so a
// caller that needs the manager for more than the wait (hook-wait reuses it for
// its run_sync short-circuit Status read) resolves it once and reuses it here.
// SIGINT/SIGTERM cancel only this observer's wait, never the job. Its signal
// handler is removed when it returns; see waitForJobSettling for work that must
// stay interruptible after the wait.
func waitForJobWith(mgr *manager.Manager, id string, timeout time.Duration) (manager.Status, bool, error) {
	return waitForJobSettling(mgr, id, timeout, nil)
}

// waitForJobSettling is waitForJobWith plus an optional settle step that runs
// after the wait returns without error, while the signal handler is still
// installed. Work that follows the wait and must stay interruptible belongs
// there: once this function returns the handler is gone and a SIGINT or SIGTERM
// takes the default action. settle receives the wait's final status and whether
// the job was terminal. Its error is returned as the wait's error, so a settle
// that returns ctx.Err() reads as an interrupted wait.
func waitForJobSettling(mgr *manager.Manager, id string, timeout time.Duration, settle func(ctx context.Context, st manager.Status, terminal bool) error) (manager.Status, bool, error) {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	// The handler is installed by the time NotifyContext returns, so from here a
	// SIGINT or SIGTERM cancels this wait instead of killing the process. That is
	// the moment the readiness file announces.
	signalWaitReady()
	st, terminal, err := mgr.WaitTerminal(ctx, id, time.Now().Add(timeout), nil)
	if err != nil || settle == nil {
		return st, terminal, err
	}
	return st, terminal, settle(ctx, st, terminal)
}

// waitReadyFileEnv names an optional file the wait subcommands create once the
// SIGINT/SIGTERM handler above is installed.
//
// A caller that means to interrupt a wait has no other way to know when that
// handler is in place, and the window before it is not negligible: flag parsing,
// config resolution and manager construction all run first, and hook-wait also
// blocks reading its payload from stdin. A signal that lands in that window
// meets the default disposition and kills the process outright, losing the exit
// contract the signal was sent to exercise (130 for wait-job, an exit-2 wake for
// hook-wait). Waiting for this file to appear before signalling closes the
// window; the alternative, sleeping a margin and hoping, is only
// probabilistically safe and was the cause of issue #86. The other answer this
// repo uses, polling for a side effect the child already produces (see
// TestRunJobCancelViaSignal, which waits for the supervisor's out/err files), is
// unavailable here: a wait subcommand only observes the job store and writes
// nothing until it goes terminal.
//
// The contract is narrow and the caller holds up half of it:
//   - The path must be absolute. A relative one resolves against each process's
//     own working directory, and hook-wait runs from the session cwd, so parent
//     and child would silently watch different files.
//   - The path must be fresh, and unique per invocation. Existence is the whole
//     signal, so a file left over from an earlier run satisfies a waiting parent
//     immediately and hands back the very race this exists to close.
//   - The file may never appear. Both subcommands can return before they arm a
//     handler (a malformed payload, an unresolvable state dir, hook-wait's
//     agy_run_sync short-circuit), so a parent needs its own timeout rather than
//     blocking on this file forever.
//
// Unset by default, in which case nothing is written and nothing changes. It is
// primarily a test seam: its in-tree consumers are armWaitReady, in
// waitfixtures_posix_test.go, and the direct test in waitready_test.go.
const waitReadyFileEnv = "AGY_MCP_WAIT_READY_FILE"

// signalWaitReady creates the file named by AGY_MCP_WAIT_READY_FILE, if the
// variable is set. It must remain the first statement after the handler is
// installed: announcing readiness any earlier reopens issue #86, and does so
// invisibly, because an early announcement still produces the file a waiting
// parent is looking for.
//
// O_EXCL is what keeps a caller-named path from becoming a liability. It refuses
// an existing file rather than truncating it, declines to follow a symlink on
// the final component, and cannot block the way an ordinary open for writing
// blocks on a FIFO with no reader. All three are reachable from a variable a
// user exported once for one run and then forgot.
//
// Errors are deliberately swallowed: the file is a courtesy to a parent process
// and must never derail the wait it announces. A caller that never sees the file
// is left with whatever timeout it would have needed anyway.
func signalWaitReady() {
	path := os.Getenv(waitReadyFileEnv)
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return
	}
	_ = f.Close()
}
