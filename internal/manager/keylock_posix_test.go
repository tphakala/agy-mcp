//go:build linux || darwin

package manager

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// TestCrossLockExcludesAcrossInstances: two crossLock instances rooted at the
// same state dir model two sibling agy-mcp processes that share AGY_MCP_STATE_DIR.
// The second must be refused the key the first holds (the cross-process exclusion
// the in-process gate alone cannot provide), and must succeed once it is released.
func TestCrossLockExcludesAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	a := newCrossLock(dir)
	b := newCrossLock(dir)

	ok, err := a.tryLock("cwd:/w")
	if err != nil {
		t.Fatalf("a.tryLock: unexpected error %v", err)
	}
	if !ok {
		t.Fatal("a.tryLock should acquire a free key")
	}

	// A different instance (a sibling process) must not acquire the held key.
	ok, err = b.tryLock("cwd:/w")
	if err != nil {
		t.Fatalf("b.tryLock: unexpected error %v", err)
	}
	if ok {
		t.Fatal("b.tryLock must be refused while a holds the key")
	}

	// A distinct key is independent and still acquirable by the sibling.
	if ok, err := b.tryLock("cwd:/other"); err != nil || !ok {
		t.Fatalf("b.tryLock on a distinct key = (%v, %v), want (true, nil)", ok, err)
	}

	a.unlock("cwd:/w")

	// Released: the sibling can now take it.
	if ok, err := b.tryLock("cwd:/w"); err != nil || !ok {
		t.Fatalf("b.tryLock after a.unlock = (%v, %v), want (true, nil)", ok, err)
	}
}

// TestCrossLockUnlockUnheldKeyIsNoop: unlocking a key this instance never held
// must not panic or disturb another holder. forceAdmit relies on this when a
// restored job's lock could not be re-acquired (a sibling holds it), so the later
// release must tolerate "no fd stored for this key".
func TestCrossLockUnlockUnheldKeyIsNoop(t *testing.T) {
	dir := t.TempDir()
	a := newCrossLock(dir)
	b := newCrossLock(dir)

	if ok, _ := a.tryLock("conv:x"); !ok {
		t.Fatal("a should acquire conv:x")
	}
	// b never held conv:x; unlocking it must be a harmless no-op (not release a's).
	b.unlock("conv:x")
	if ok, _ := b.tryLock("conv:x"); ok {
		t.Fatal("b must still be refused conv:x: a's hold survives b's no-op unlock")
	}
}

// TestCrossLockTryLockRejectsDuplicateHeldKey: locking a key this instance already
// holds is a contract violation (the gate prevents it in production). The guard must
// fail fast rather than overwrite and leak the prior fd, and the original hold must
// survive intact.
func TestCrossLockTryLockRejectsDuplicateHeldKey(t *testing.T) {
	c := newCrossLock(t.TempDir())
	if ok, err := c.tryLock("conv:x"); err != nil || !ok {
		t.Fatalf("first tryLock = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := c.tryLock("conv:x"); ok || err == nil {
		t.Fatalf("duplicate tryLock = (%v, %v), want (false, error)", ok, err)
	}
	// The original hold is intact: unlock then re-lock succeeds.
	c.unlock("conv:x")
	if ok, err := c.tryLock("conv:x"); err != nil || !ok {
		t.Fatalf("tryLock after unlock = (%v, %v), want (true, nil)", ok, err)
	}
}

// TestCrossLockHashesArbitraryKeys: a gate key embeds a conversation id that
// nothing on the way in validates (see lockPath), so it can contain path
// separators and "..". Hashing the key into the filename must keep the lock file
// inside the locks dir (no path escape) and still serialize siblings, for both
// traversal-laden and very long keys. The keys below are spelled "cwd:" for
// historical reasons; the prefix is immaterial, since what is under test is that
// an arbitrary key cannot escape.
func TestCrossLockHashesArbitraryKeys(t *testing.T) {
	dir := t.TempDir()
	a := newCrossLock(dir)
	b := newCrossLock(dir)

	for _, key := range []string{
		"cwd:/a/b/../../etc/passwd",
		"cwd:" + strings.Repeat("/deep", 300),
	} {
		if got := filepath.Dir(a.lockPath(key)); got != a.dir {
			t.Fatalf("lockPath(%q) escaped the locks dir: got dir %q, want %q", key, got, a.dir)
		}
		if ok, err := a.tryLock(key); err != nil || !ok {
			t.Fatalf("a.tryLock(%q) = (%v, %v), want (true, nil)", key, ok, err)
		}
		if ok, err := b.tryLock(key); err != nil || ok {
			t.Fatalf("b.tryLock(%q) must be refused while a holds it; got (%v, %v)", key, ok, err)
		}
	}
}

// TestCrossLockFailsClosedOnUncreatableDir: when the locks directory cannot be
// created (its parent is a regular file), tryLock returns an error so the caller
// fails closed rather than running unprotected.
func TestCrossLockFailsClosedOnUncreatableDir(t *testing.T) {
	base := t.TempDir()
	// A regular file where the state dir is expected: MkdirAll(base/file/locks) fails.
	fileAsStateDir := filepath.Join(base, "file")
	if err := os.WriteFile(fileAsStateDir, []byte("not a dir"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	c := newCrossLock(fileAsStateDir)
	if ok, err := c.tryLock("cwd:/w"); err == nil || ok {
		t.Fatalf("tryLock on an uncreatable locks dir = (%v, %v), want (false, error)", ok, err)
	}
}

// TestCrossLockTryLockBuildsMissingStateRoot exercises tryLock when the state root
// does not exist yet and is nested a couple of levels deep, so its MkdirAllDurable
// call (issue #119) has to create <root>, <root>/locks and run the durable path
// over more than one new ancestor before the flock. This is functional regression
// coverage for the deeply-missing-root case the cross-lock success tests do not hit
// (they root at an existing t.TempDir()); it asserts only that the lock is
// acquired and its file exists. TestStateSubdirCreationIsFsynced pins that tryLock
// creates its directory with MkdirAllDurable.
func TestCrossLockTryLockBuildsMissingStateRoot(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state", "nested") // does not exist yet
	c := newCrossLock(stateDir)
	ok, err := c.tryLock("conv:x")
	if err != nil || !ok {
		t.Fatalf("tryLock through missing state root = (%v, %v), want (true, nil)", ok, err)
	}
	defer c.unlock("conv:x") // release the held fd, so the test leaves no lock behind
	if _, err := os.Stat(c.lockPath("conv:x")); err != nil {
		t.Fatalf("lock file missing after tryLock: %v", err)
	}
}

// TestStateSubdirCreationIsFsynced pins that the directories tryLock and
// EnsurePrivateStateDir make under the state root are flushed in it (issue #119).
// An fsync has no visible effect, so the state root can be written but not read:
// that allows the mkdir and refuses the open the fsync needs, which is logged.
func TestStateSubdirCreationIsFsynced(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a directory whatever its mode")
	}
	for _, tc := range []struct {
		name string
		make func(root string) error
		want []string // subdirectories whose creation must be flushed
	}{
		{"tryLock", func(root string) error {
			c := newCrossLock(root)
			defer c.unlock("conv:x")
			_, err := c.tryLock("conv:x")
			return err
		}, []string{locksDir}},
		{"EnsurePrivateStateDir", EnsurePrivateStateDir, []string{jobstore.JobsDir, locksDir}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.StateDir(t)
			mustChmod(t, root, 0o300)
			var logged bytes.Buffer
			oldOutput := log.Writer()
			log.SetOutput(&logged)
			err := tc.make(root)
			log.SetOutput(oldOutput)
			mustChmod(t, root, 0o700) // TempDir's cleanup has to read it
			if err != nil {
				t.Fatalf("err = %v, want a failed parent fsync to be logged only", err)
			}
			for _, sub := range tc.want {
				if want := fmt.Sprintf("creation of %q is not crash-durable", filepath.Join(root, sub)); !strings.Contains(logged.String(), want) {
					t.Errorf("log = %q, want it to contain %q", logged.String(), want)
				}
			}
		})
	}
}
