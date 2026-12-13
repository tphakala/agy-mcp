package manager

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// TestVerifyStateDirRefusesNonDirectory: a regular file where jobs/ or locks/
// belongs is refused on every platform, naming the path and AGY_MCP_STATE_DIR,
// so StartJob and doctor report it instead of a later mkdir under it failing
// with no fix in the message.
func TestVerifyStateDirRefusesNonDirectory(t *testing.T) {
	for _, sub := range []string{jobstore.JobsDir, locksDir} {
		t.Run(sub, func(t *testing.T) {
			state := testutil.StateDir(t)
			path := filepath.Join(state, sub)
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			err := VerifyStateDir(state)
			if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "not a directory") || !strings.Contains(err.Error(), config.EnvStateDir) {
				t.Fatalf("VerifyStateDir = %v, want an error naming %s as not a directory and %s", err, path, config.EnvStateDir)
			}
		})
	}
}

// TestDoctorIsolatedRunsWarnsWhenJobsIsAFile: a regular file at jobs/ makes the
// isolated runs check report that it cannot check, naming the file, on every
// platform. Walking from the file would probe jobs/.git, which Windows reports
// as not existing, so the check passed there while the state dir check failed.
func TestDoctorIsolatedRunsWarnsWhenJobsIsAFile(t *testing.T) {
	state := testutil.StateDir(t)
	jobs := filepath.Join(state, jobstore.JobsDir)
	if err := os.WriteFile(jobs, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := New(config.Config{AgyPath: "/nonexistent/agy", StateDir: state}).checkIsolatedRuns()
	if got.Status != CheckWarn || !strings.Contains(got.Detail, "cannot check") || !strings.Contains(got.Detail, jobs+" is not a directory") {
		t.Fatalf("isolated runs check = %v (%s), want a cannot-check WARN naming %s as not a directory", got.Status, got.Detail, jobs)
	}
}
