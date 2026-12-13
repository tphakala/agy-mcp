//go:build unix

package testutil

import (
	"os"
	"syscall"
	"testing"
)

// TestStateDirIsPrivateUnderGroupWritableUmask: under umask 0002 a bare
// t.TempDir() is 0775, which the state directory checks refuse; StateDir must
// still return 0700 (issue #263). No test in this package runs in parallel, so
// changing the process-wide umask here is safe.
func TestStateDirIsPrivateUnderGroupWritableUmask(t *testing.T) {
	old := syscall.Umask(0o002)
	t.Cleanup(func() { syscall.Umask(old) })
	fi, err := os.Stat(StateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Fatalf("StateDir mode = %04o, want 0700", got)
	}
}
