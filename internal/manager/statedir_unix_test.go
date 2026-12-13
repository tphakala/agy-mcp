//go:build unix

package manager

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/proc"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// TestVerifyStateDirAndJobDir drives the owner, mode and symlink rules through
// both entry points on a layout EnsurePrivateStateDir built. Modes are set with
// os.Chmod so the umask cannot change what a row means.
func TestVerifyStateDirAndJobDir(t *testing.T) {
	type outcome struct {
		stateErr, jobErr bool   // whether VerifyStateDir / VerifyJobDir must fail
		wantIn           string // substring both errors must carry besides the path
		pathOf           func(root string) string
	}
	rootPath := func(root string) string { return root }
	jobsPath := func(root string) string { return filepath.Join(root, jobstore.JobsDir) }
	locksPath := func(root string) string { return filepath.Join(root, locksDir) }
	jobPath := func(root string) string { return filepath.Join(root, jobstore.JobsDir, "j") }

	tests := []struct {
		name   string
		mutate func(t *testing.T, root string) (checkRoot string)
		want   outcome
	}{
		{
			name: "default layout passes",
			mutate: func(t *testing.T, root string) string {
				t.Helper()
				return root
			},
		},
		{
			name: "root readable by others passes",
			mutate: func(t *testing.T, root string) string {
				t.Helper()
				mustChmod(t, root, 0o755)
				return root
			},
		},
		{
			name: "root writable by group",
			mutate: func(t *testing.T, root string) string {
				t.Helper()
				mustChmod(t, root, 0o770)
				return root
			},
			want: outcome{stateErr: true, jobErr: true, wantIn: "chmod 700", pathOf: rootPath},
		},
		{
			name: "jobs writable by others",
			mutate: func(t *testing.T, root string) string {
				t.Helper()
				mustChmod(t, jobsPath(root), 0o707)
				return root
			},
			want: outcome{stateErr: true, jobErr: true, wantIn: "chmod 700", pathOf: jobsPath},
		},
		{
			name: "locks writable by group",
			mutate: func(t *testing.T, root string) string {
				t.Helper()
				mustChmod(t, locksPath(root), 0o770)
				return root
			},
			// VerifyJobDir looks only at the job dir, jobs/ and the root.
			want: outcome{stateErr: true, wantIn: "chmod 700", pathOf: locksPath},
		},
		{
			name: "jobs is a symbolic link",
			mutate: func(t *testing.T, root string) string {
				t.Helper()
				elsewhere := t.TempDir()
				if err := os.Rename(jobsPath(root), jobsPath(root)+".real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(elsewhere, jobsPath(root)); err != nil {
					t.Fatal(err)
				}
				return root
			},
			want: outcome{stateErr: true, jobErr: true, wantIn: "symbolic link", pathOf: jobsPath},
		},
		{
			name: "root reached through a symbolic link passes",
			mutate: func(t *testing.T, root string) string {
				t.Helper()
				link := filepath.Join(t.TempDir(), "state-link")
				if err := os.Symlink(root, link); err != nil {
					t.Fatal(err)
				}
				return link
			},
		},
		{
			name: "job dir writable by others",
			mutate: func(t *testing.T, root string) string {
				t.Helper()
				mustChmod(t, jobPath(root), 0o777)
				return root
			},
			want: outcome{stateErr: false, jobErr: true, wantIn: "chmod 700", pathOf: jobPath},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "state")
			if err := EnsurePrivateStateDir(root); err != nil {
				t.Fatalf("EnsurePrivateStateDir: %v", err)
			}
			for _, dir := range []string{root, jobsPath(root), locksPath(root)} {
				if fi, err := os.Stat(dir); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
					t.Fatalf("EnsurePrivateStateDir left %s as %v, want a 0700 directory (err %v)", dir, fi, err)
				}
			}
			if _, err := jobstore.New(root).Create(jobstore.Meta{ID: "j"}); err != nil {
				t.Fatal(err)
			}
			checkRoot := tt.mutate(t, root)
			// The job dir is always addressed through the real root, as run-job is.
			check := func(label string, err error, wantErr bool) {
				t.Helper()
				if !wantErr {
					if err != nil {
						t.Errorf("%s: unexpected error: %v", label, err)
					}
					return
				}
				if err == nil {
					t.Errorf("%s: want an error", label)
					return
				}
				if p := tt.want.pathOf(root); !strings.Contains(err.Error(), p) {
					t.Errorf("%s: error %q does not name %s", label, err, p)
				}
				if !strings.Contains(err.Error(), tt.want.wantIn) {
					t.Errorf("%s: error %q does not contain %q", label, err, tt.want.wantIn)
				}
			}
			check("VerifyStateDir", VerifyStateDir(checkRoot), tt.want.stateErr)
			check("VerifyJobDir", VerifyJobDir(jobPath(root)), tt.want.jobErr)
		})
	}
}

// TestVerifyStateDirMissingPasses: a state directory that does not exist yet is
// not an error, so a fresh install and a read-only observer are not refused.
func TestVerifyStateDirMissingPasses(t *testing.T) {
	if err := VerifyStateDir(filepath.Join(t.TempDir(), "absent")); err != nil {
		t.Fatalf("VerifyStateDir on a missing directory: %v", err)
	}
}

// TestVerifyStateDirRefusesOtherOwner: a directory the current user does not own
// is refused even though its mode has no group or other write bit. "/" is owned
// by root on every unix this runs on.
func TestVerifyStateDirRefusesOtherOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root owns /")
	}
	err := VerifyStateDir("/")
	if err == nil || !strings.Contains(err.Error(), "owned by") {
		t.Fatalf("VerifyStateDir(/) = %v, want an ownership error", err)
	}
}

func mustChmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// TestEnsurePrivateStateDirReportsCreateFailure: a state directory that cannot be
// created is an error naming the path, not a silent pass.
func TestEnsurePrivateStateDirReportsCreateFailure(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(blocker, "state")
	err := EnsurePrivateStateDir(dir)
	if err == nil || !strings.Contains(err.Error(), "create state directory "+dir) {
		t.Fatalf("EnsurePrivateStateDir = %v, want a create error naming %s", err, dir)
	}
	if !strings.Contains(err.Error(), config.EnvStateDir) {
		t.Errorf("create error %q does not name %s as the way to use another location", err, config.EnvStateDir)
	}
}

// TestVerifyStateDirReportsStatFailure: a path that cannot be stat'ed for a reason
// other than not existing (here a regular file in the middle of the path) is an
// error that names the path and how to use another location.
func TestVerifyStateDirReportsStatFailure(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(blocker, "state")
	err := VerifyStateDir(dir)
	if err == nil || !strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), config.EnvStateDir) {
		t.Fatalf("VerifyStateDir = %v, want an error naming %s and %s", err, dir, config.EnvStateDir)
	}
}

// TestStartJobRefusesUnsafeStateDir: a state root that became group-writable
// after startup makes StartJob fail with an error naming the path and the fix,
// and nothing is written under it (issue #262). The conversation id and
// idempotency key are what make the claim and admission steps take lock files in
// locks/, so the empty-directory assertion also catches the check moving after
// them or after Create.
func TestStartJobRefusesUnsafeStateDir(t *testing.T) {
	if !proc.Supported {
		t.Skip("StartJob refuses on platforms without job supervision before it reaches the state directory")
	}
	stateDir := testutil.StateDir(t)
	m := newManager(t, managerOpts{stateDir: stateDir, agyPath: "/usr/bin/agy"})
	mustChmod(t, stateDir, 0o770)

	_, err := m.StartJob(StartRequest{Prompt: "x", ConversationID: "c1", IdempotencyKey: "k1"})
	if err == nil || !strings.Contains(err.Error(), stateDir) || !strings.Contains(err.Error(), "chmod 700") {
		t.Fatalf("StartJob = %v, want an error naming %s and the chmod 700 fix", err, stateDir)
	}
	entries, rerr := os.ReadDir(stateDir)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(entries) != 0 {
		t.Errorf("state dir holds %v, want nothing written into a layout that fails the check", entries)
	}
}
