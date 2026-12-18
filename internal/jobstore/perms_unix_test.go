//go:build unix

package jobstore

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// clearUmask sets the process umask to 0 for the duration of the test and
// restores it afterward, so a permission assertion isolates the explicit mode
// the code requests from the ambient umask. Without it a regression that drops
// the explicit mode (e.g. back to os.Create's 0666) could still pass under a
// tight umask that happens to mask the extra bits away. Tests run sequentially
// within a package, so toggling the process-global umask here is safe.
func clearUmask(t *testing.T) {
	t.Helper()
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })
}

func TestCreateAndWriteExitCodeUsePrivatePerms(t *testing.T) {
	// Job dirs and files hold prompts and full agy output, which often embed
	// source code. On a multi-user host with a traversable home, 0755/0644 would
	// let other users read them; 0700 dirs and 0600 files keep them private.
	clearUmask(t)
	s := New(t.TempDir())
	dir, err := s.Create(Meta{ID: "j"})
	if err != nil {
		t.Fatal(err)
	}
	if di, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	} else if got := di.Mode().Perm(); got != 0o700 {
		t.Errorf("job dir perm = %o, want 700", got)
	}
	if ri, err := os.Stat(s.root); err != nil {
		t.Fatal(err)
	} else if got := ri.Mode().Perm(); got != 0o700 {
		t.Errorf("store root perm = %o, want 700", got)
	}
	if mi, err := os.Stat(filepath.Join(dir, "meta.json")); err != nil {
		t.Fatal(err)
	} else if got := mi.Mode().Perm(); got != 0o600 {
		t.Errorf("meta.json perm = %o, want 600", got)
	}
	if err := s.WriteExitCode("j", 0); err != nil {
		t.Fatal(err)
	}
	if ei, err := os.Stat(filepath.Join(dir, "exit_code")); err != nil {
		t.Fatal(err)
	} else if got := ei.Mode().Perm(); got != 0o600 {
		t.Errorf("exit_code perm = %o, want 600", got)
	}
	// The cancel sentinel holds nothing sensitive, but it is a job-dir file and
	// the contract is uniform: every writer goes through writeFileAtomic, so a
	// change that loosened the mode there would have to loosen this too.
	if err := WriteCancelDir(dir); err != nil {
		t.Fatal(err)
	}
	if ci, err := os.Stat(filepath.Join(dir, "cancel")); err != nil {
		t.Fatal(err)
	} else if got := ci.Mode().Perm(); got != 0o600 {
		t.Errorf("cancel perm = %o, want 600", got)
	}
}

// TestNewDirParentsAreFsynced pins that the entry of every directory Create and
// MkdirAllDurable make is flushed in its parent (issues #118, #119). An fsync has no
// visible effect, so each case makes it fail: a parent that can be written but not
// read allows the mkdir and refuses the open the fsync needs, which is logged.
func TestNewDirParentsAreFsynced(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a directory whatever its mode")
	}
	for _, tc := range []struct {
		name string
		// make creates directories below base, which is writable but not readable, and
		// returns the ones whose parent cannot be read either.
		make func(base string) ([]string, error)
	}{
		{"Create makes the job directory", func(base string) ([]string, error) {
			dir, err := (&Store{root: base}).Create(Meta{ID: "j"})
			return []string{dir}, err
		}},
		{"Create makes a missing store root", func(base string) ([]string, error) {
			s := New(base)
			_, err := s.Create(Meta{ID: "j"})
			return []string{s.root}, err
		}},
		{"MkdirAllDurable makes two levels", func(base string) ([]string, error) {
			outer := filepath.Join(base, "outer")
			inner := filepath.Join(outer, "inner")
			return []string{outer, inner}, MkdirAllDurable(inner, 0o300)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := filepath.Join(t.TempDir(), "base")
			if err := os.Mkdir(base, 0o300); err != nil {
				t.Fatal(err)
			}
			var made []string
			var err error
			logged := captureLog(func() { made, err = tc.make(base) })
			// TempDir's cleanup has to read what it removes.
			for _, dir := range append([]string{base}, made...) {
				if err := os.Chmod(dir, 0o700); err != nil {
					t.Error(err)
				}
			}
			if err != nil {
				t.Fatalf("err = %v, want a failed parent fsync to be logged only", err)
			}
			for _, dir := range made {
				if want := fmt.Sprintf("creation of %q is not crash-durable", dir); !strings.Contains(logged, want) {
					t.Errorf("log = %q, want it to contain %q", logged, want)
				}
			}
		})
	}
}

// TestDurableWritesFsyncTheJobDir pins that meta.json, result.json and exit_code
// each get a directory fsync, with the same technique as TestNewDirParentsAreFsynced:
// the directory can be written but not read.
func TestDurableWritesFsyncTheJobDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a directory whatever its mode")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	var err error
	logged := captureLog(func() {
		err = errors.Join(writeMetaAtomic(dir, Meta{ID: "j"}), WriteResultDir(dir, []byte("{}")), WriteExitCodeDir(dir, 0))
	})
	// TempDir's cleanup has to read what it removes.
	if cerr := os.Chmod(dir, 0o700); cerr != nil {
		t.Error(cerr)
	}
	if err != nil {
		t.Fatalf("err = %v, want a failed directory fsync to be logged only", err)
	}
	for _, name := range []string{MetaFile, ResultFile, ExitCodeFile} {
		if want := name + " is atomic but not crash-durable"; !strings.Contains(logged, want) {
			t.Errorf("log = %q, want it to contain %q", logged, want)
		}
	}
}

// captureLog returns what fn logs. It swaps the process-wide log output, so a test
// that uses it must not run in parallel.
func captureLog(fn func()) string {
	var logged bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logged)
	fn()
	return logged.String()
}

func TestUpdateMetaPreservesPrivatePerms(t *testing.T) {
	// A rewrite via the temp+rename path must not loosen meta.json back to 0644.
	clearUmask(t)
	s := New(t.TempDir())
	if _, err := s.Create(Meta{ID: "j"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateMeta(Meta{ID: "j", PID: 7}); err != nil {
		t.Fatal(err)
	}
	mi, err := os.Stat(filepath.Join(s.jobDir("j"), "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := mi.Mode().Perm(); got != 0o600 {
		t.Errorf("meta.json perm after UpdateMeta = %o, want 600", got)
	}
}
