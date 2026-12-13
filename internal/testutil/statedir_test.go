package testutil

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// missingTempDir is a testing.TB whose TempDir names a path that does not
// exist, so StateDir's chmod fails, and whose Fatalf records the failure
// instead of stopping the test.
type missingTempDir struct {
	testing.TB
	dir   string
	fatal []string
}

func (m *missingTempDir) TempDir() string { return m.dir }

func (m *missingTempDir) Fatalf(format string, args ...any) {
	m.fatal = append(m.fatal, fmt.Sprintf(format, args...))
}

// TestStateDirFailsWhenChmodFails: a chmod error fails the test that asked for
// the state dir, naming the directory, rather than handing back a directory
// whose mode the state directory checks may refuse.
func TestStateDirFailsWhenChmodFails(t *testing.T) {
	tb := &missingTempDir{TB: t, dir: filepath.Join(t.TempDir(), "missing")}
	StateDir(tb)
	if len(tb.fatal) != 1 || !strings.Contains(tb.fatal[0], tb.dir) {
		t.Fatalf("Fatalf calls = %q, want one naming %s", tb.fatal, tb.dir)
	}
}
