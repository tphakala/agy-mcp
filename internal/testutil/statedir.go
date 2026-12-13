package testutil

import (
	"os"
	"testing"
)

// StateDir returns a new tb.TempDir() with mode 0700, for a test to use as an
// agy-mcp state root: config.Config.StateDir, AGY_MCP_STATE_DIR, or the root a
// run-job test passes to jobstore.New. TempDir creates its directory with
// mode 0777 minus the umask, so under a umask such as 0002 it is group-writable,
// and the state directory checks in internal/manager refuse it on POSIX systems
// (issue #263). On Windows the chmod only clears the read-only attribute, and the
// state directory is not checked there.
func StateDir(tb testing.TB) string {
	tb.Helper()
	dir := tb.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		tb.Fatalf("chmod state dir %s: %v", dir, err)
	}
	return dir
}
