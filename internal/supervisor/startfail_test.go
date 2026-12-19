//go:build linux || darwin || windows

package supervisor

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
)

// TestRunRecordsWhyAgyDidNotStart: when agy cannot be started, run writes the
// spawn-failure sentinel, returns the error, and leaves the cause in the err file,
// naming the working directory when that is what is wrong. No fake agy runs, so it
// covers every supported platform; the agy that exists is the test binary itself.
func TestRunRecordsWhyAgyDidNotStart(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// With an extension, Windows reports the missing file itself.
	missingAgy := filepath.Join(dir, "no-agy.exe")
	missingCwd := filepath.Join(dir, "no-cwd")
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, agy, cwd, want string
		prompt               string
		cause                error // nil when want holds the cause
		posixUser            bool  // needs directory permissions that bind the test's user
	}{
		{name: "agy is missing", agy: missingAgy, cwd: dir, want: "no-agy.exe", cause: fs.ErrNotExist},
		{name: "cwd is missing", agy: self, cwd: missingCwd, want: strconv.Quote(missingCwd), cause: fs.ErrNotExist},
		{name: "cwd is a file", agy: self, cwd: file, want: strconv.Quote(file) + ": not a directory"},
		{name: "cwd cannot be entered", agy: self, cwd: locked, want: strconv.Quote(locked), cause: fs.ErrPermission, posixUser: true},
		// 2 MiB is over the argument limit of every supported platform.
		{name: "prompt is too long", agy: self, cwd: dir, prompt: strings.Repeat("x", 2<<20), want: "too long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.posixUser && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("directory permissions do not stop this user")
			}
			jobDir := t.TempDir()
			writeMeta(t, jobDir, jobstore.Meta{
				ID: "j", AgyPath: tc.agy, Args: []string{"-p", "x" + tc.prompt}, Cwd: tc.cwd,
				StartedAt: time.Now(), Timeout: time.Minute,
			})

			runErr := Run(jobDir)
			if runErr == nil {
				t.Fatal("Run returned no error for an agy that did not start")
			}
			if !strings.Contains(runErr.Error(), tc.want) || (tc.cause != nil && !errors.Is(runErr, tc.cause)) {
				t.Errorf("Run error = %v, want it to hold %s and the cause %v", runErr, tc.want, tc.cause)
			}
			if got := readExit(t, jobDir); got != jobstore.ExitSpawnFail {
				t.Errorf("exit_code = %d, want %d", got, jobstore.ExitSpawnFail)
			}
			note, err := os.ReadFile(jobstore.ErrPath(jobDir))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(string(note)); got != runErr.Error() {
				t.Errorf("err file = %q, want the returned error %q", got, runErr)
			}
		})
	}
}

// sentinelChecker is an err file that fails the test when it is written or closed
// after the exit-code sentinel.
type sentinelChecker struct {
	t              *testing.T
	jobDir         string
	writes, closes int
}

func (c *sentinelChecker) wantNoSentinel(op string) {
	c.t.Helper()
	if _, err := os.Stat(jobstore.ExitCodePath(c.jobDir)); !errors.Is(err, fs.ErrNotExist) {
		c.t.Errorf("stat exit_code at %s = %v, want it missing", op, err)
	}
}

func (c *sentinelChecker) Write(p []byte) (int, error) {
	c.writes++
	c.wantNoSentinel("write")
	return len(p), nil
}

func (c *sentinelChecker) Close() error {
	c.closes++
	c.wantNoSentinel("close")
	return nil
}

// The manager takes the sentinel as the end of the job, so a reason written after
// it can be missed. The err file is closed first too, because a process out of file
// descriptors could not write the sentinel otherwise.
func TestFailStartWritesTheReasonBeforeTheSentinel(t *testing.T) {
	jobDir := t.TempDir()
	errF := &sentinelChecker{t: t, jobDir: jobDir}
	_ = failStart(jobDir, errF, errors.New("boom"))
	if errF.writes == 0 || errF.closes == 0 {
		t.Errorf("err file writes = %d, closes = %d, want both before the sentinel", errF.writes, errF.closes)
	}
	if got := readExit(t, jobDir); got != jobstore.ExitSpawnFail {
		t.Errorf("exit_code = %d, want %d", got, jobstore.ExitSpawnFail)
	}
}
