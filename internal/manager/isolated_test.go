package manager

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/proc"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// TestGitAncestor pins the walk that refuses an isolated run under a git work
// tree. The walk starts at base/a/b and each row puts its marker at a
// different level, or none.
// A /.git row is not tested: the loop checks a directory's .git before testing
// whether it is the filesystem root, so the root is covered by construction.
func TestGitAncestor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marker string // path of the .git entry under base; "" for none
		file   bool   // the marker is a regular file instead of a directory
		root   string // the directory under base that must be reported; "" for none
	}{
		{name: "git directory in the parent", marker: filepath.Join("a", ".git"), root: "a"},
		{name: "git directory two levels up", marker: ".git", root: "."},
		{name: "git file, the worktree and submodule shape", marker: ".git", file: true, root: "."},
		{name: "no git entry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			start := filepath.Join(base, "a", "b")
			mkdirAll(t, start)
			switch {
			case tc.marker == "":
				testutil.SkipIfInGitWorkTree(t, base)
			case tc.file:
				if err := os.WriteFile(filepath.Join(base, tc.marker), []byte("gitdir: /elsewhere\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			default:
				mkdirAll(t, filepath.Join(base, tc.marker))
			}
			wantRoot := ""
			if tc.root != "" {
				wantRoot = filepath.Join(base, tc.root)
			}

			root, found, err := gitAncestor(start)
			if err != nil {
				t.Fatalf("gitAncestor: %v", err)
			}
			if found != (wantRoot != "") || root != wantRoot {
				t.Fatalf("gitAncestor = (%q, %v), want (%q, %v)", root, found, wantRoot, wantRoot != "")
			}
		})
	}
}

// TestPrepareWorkDirRefusesExistingDirectory: the work directory is created,
// never reused, so prepareWorkDir refuses a path that already exists, here one
// holding an AGENTS.md.
func TestPrepareWorkDirRefusesExistingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "work")
	mkdirAll(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("rules"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareWorkDir(dir); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("prepareWorkDir(existing %s) = %v, want an error wrapping fs.ErrExist", dir, err)
	}
}

// TestRunDirRejectsInvalidJobID: an isolated run's directory comes from the
// store, so an id the store refuses yields its error, never a path outside the
// store root.
func TestRunDirRejectsInvalidJobID(t *testing.T) {
	m := newManager(t, managerOpts{defaultTimeout: time.Minute})
	if dir, err := m.runDir(StartRequest{Isolated: true}, "../escape"); !errors.Is(err, jobstore.ErrInvalidID) || dir != "" {
		t.Fatalf("runDir(isolated, ../escape) = %q, %v; want an error wrapping jobstore.ErrInvalidID", dir, err)
	}
}

// TestStartJobIsolatedRefusedUnderGitWorkTree: an empty directory inside a git
// work tree gets that repository's rule files and hooks (MEASURED against agy
// 1.5.18 on macOS), so an isolated run whose job directory sits under one must
// be refused. The conversation id and idempotency key are what make the gate and
// claim assertions meaningful: without them no key is held and no claim is taken.
func TestStartJobIsolatedRefusedUnderGitWorkTree(t *testing.T) {
	if !proc.Supported {
		t.Skip("StartJob refuses on platforms without job supervision before it reaches the work directory")
	}
	repo := t.TempDir()
	mkdirAll(t, filepath.Join(repo, ".git"))
	m := newManager(t, managerOpts{stateDir: filepath.Join(repo, "state"), agyPath: "/usr/bin/agy"})

	_, err := m.StartJob(StartRequest{
		Prompt: "x", Isolated: true, ConversationID: "c1", IdempotencyKey: "k1",
	})
	if err == nil {
		t.Fatal("StartJob must refuse an isolated run under a git work tree")
	}
	if !strings.Contains(err.Error(), "git work tree") || !strings.Contains(err.Error(), "AGY_MCP_STATE_DIR") {
		t.Errorf("error = %v, want it to name the git work tree and AGY_MCP_STATE_DIR", err)
	}
	ids, lerr := m.store.List()
	if lerr != nil {
		t.Fatal(lerr)
	}
	if len(ids) != 0 {
		t.Errorf("store holds %v, want no job: the refused job dir must be removed", ids)
	}
	if m.gate.inFlight != 0 {
		t.Errorf("in-flight = %d, want 0", m.gate.inFlight)
	}
	if len(m.gate.keys) != 0 {
		t.Errorf("gate holds %v, want no keys", m.gate.keys)
	}
	if len(m.idemKeys) != 0 {
		t.Errorf("idempotency claims = %v, want none", m.idemKeys)
	}
}

// TestGitWorkTreeAboveRelativeDir: a relative dir is walked from its absolute
// form, so a repository above the working directory is found. A lexical walk of
// "." stops at "." and would never reach repo.
func TestGitWorkTreeAboveRelativeDir(t *testing.T) {
	repo := t.TempDir()
	mkdirAll(t, filepath.Join(repo, ".git"))
	mkdirAll(t, filepath.Join(repo, "a"))
	t.Chdir(filepath.Join(repo, "a"))

	root, found, err := gitWorkTreeAbove(".")
	if err != nil || !found {
		t.Fatalf("gitWorkTreeAbove(.) = %q, %v, %v; want the repository above the working directory", root, found, err)
	}
	gotRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	wantRoot, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if gotRoot != wantRoot {
		t.Errorf("root = %s, want %s", gotRoot, wantRoot)
	}
}

// isOpened reports whether path exists and is the file info describes. The test
// below compares with it rather than with sameDir, which is part of the code under
// test.
func isOpened(t *testing.T, info os.FileInfo, path string) bool {
	t.Helper()
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(info, fi)
}

// TestGitWorkTreeAboveDotDotAfterSymlink: for a ".." that follows a symbolic link
// the walk starts at the directory the OS opens, whichever reading it uses
// (issues #271, #283). base/a/link leads to repo/sub, so base/a/link/../b is
// repo/b on a POSIX kernel and base/a/b where path normalization collapses ".."
// before the link is resolved (not measured on Windows here). Each row asks the
// OS which one it is, so the test holds on either: the repository of the
// directory opened is reported, the other reading's is not, and a path the OS
// cannot open is an error rather than a walk of the other reading.
func TestGitWorkTreeAboveDotDotAfterSymlink(t *testing.T) {
	for _, tc := range []struct {
		name      string
		physicalB bool // whether repo/b exists
		lexicalB  bool // whether base/a/b exists, as a repository of its own
		relative  bool // whether dir is passed relative to base/a
	}{
		{name: "absolute, both readings exist", physicalB: true, lexicalB: true},
		{name: "absolute, only the physical reading exists", physicalB: true},
		{name: "absolute, only the lexical reading exists", lexicalB: true},
		{name: "relative, both readings exist", physicalB: true, lexicalB: true, relative: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			repo := filepath.Join(base, "repo")
			lexicalB := filepath.Join(base, "a", "b")
			mkdirAll(t, filepath.Join(repo, ".git"))
			mkdirAll(t, filepath.Join(repo, "sub"))
			mkdirAll(t, filepath.Join(base, "a"))
			if tc.physicalB {
				mkdirAll(t, filepath.Join(repo, "b"))
			}
			if tc.lexicalB {
				mkdirAll(t, filepath.Join(lexicalB, ".git"))
			}
			if err := os.Symlink(filepath.Join(repo, "sub"), filepath.Join(base, "a", "link")); err != nil {
				t.Skipf("cannot create a symbolic link here: %v", err)
			}
			// Concatenated, not joined: filepath.Join would clean the ".." away.
			sep := string(filepath.Separator)
			dir := "link" + sep + ".." + sep + "b"
			if tc.relative {
				t.Chdir(filepath.Join(base, "a"))
			} else {
				dir = filepath.Join(base, "a") + sep + dir
			}

			root, found, err := gitWorkTreeAbove(dir)
			opened, statErr := os.Stat(dir)
			if statErr != nil {
				if err == nil {
					t.Fatalf("the OS cannot open %s, but gitWorkTreeAbove = %q, %v, nil; want an error", dir, root, found)
				}
				return
			}
			if err != nil {
				t.Fatalf("gitWorkTreeAbove(%s): %v", dir, err)
			}
			want := repo
			if isOpened(t, opened, lexicalB) {
				want = lexicalB
			}
			wantInfo, err := os.Stat(want)
			if err != nil {
				t.Fatal(err)
			}
			if !found || !isOpened(t, wantInfo, root) {
				t.Errorf("gitWorkTreeAbove(%s) = %q, %v; want the repository %s of the directory the OS opens", dir, root, found, want)
			}
		})
	}
}

// TestGitWorkTreeAboveThroughLinkInRepository: a directory reached through a
// link that sits inside a repository counts as under that repository, even
// though the link points outside it. Only the walk of the path as written finds
// repo; the symlink-resolved path leads to base/outside, which has no
// repository above it.
func TestGitWorkTreeAboveThroughLinkInRepository(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	mkdirAll(t, filepath.Join(repo, ".git"))
	mkdirAll(t, filepath.Join(base, "outside"))
	state := filepath.Join(repo, "state")
	if err := os.Symlink(filepath.Join(base, "outside"), state); err != nil {
		t.Skipf("cannot create a symbolic link here: %v", err)
	}

	root, found, err := gitWorkTreeAbove(state)
	if err != nil || !found {
		t.Fatalf("gitWorkTreeAbove(%s) = %q, %v, %v; want the repository that holds the link", state, root, found, err)
	}
	gotRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	wantRoot, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if gotRoot != wantRoot {
		t.Errorf("root = %s, want %s", gotRoot, wantRoot)
	}
}

// TestGitWorkTreeAboveMissingDir: a directory that does not exist is reported
// as an error, not as "no repository".
func TestGitWorkTreeAboveMissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	root, found, err := gitWorkTreeAbove(dir)
	if !errors.Is(err, fs.ErrNotExist) || found {
		t.Fatalf("gitWorkTreeAbove(%s) = %q, %v, %v; want a does-not-exist error", dir, root, found, err)
	}
}

func mkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
}
