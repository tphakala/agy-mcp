//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// TestSubcommandsRefuseUnsafeStateDir runs the real binary against a state
// directory every user can write. serve and wait-job must exit 1 naming the
// directory and the fix, and run-job must not start agy.
func TestSubcommandsRefuseUnsafeStateDir(t *testing.T) {
	bin, err := buildBinary()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		// setup runs before the state dir is opened up to every user and returns
		// a check to run on the finished process.
		setup func(t *testing.T, stateDir string) (extraEnv []string, args []string, after func())
	}{
		{
			name: "serve",
			setup: func(t *testing.T, stateDir string) ([]string, []string, func()) {
				t.Helper()
				// Without the check an empty stdin ends the server cleanly with exit 0.
				return []string{"PATH=" + t.TempDir(), "AGY_MCP_AGY_PATH="}, nil, nil
			},
		},
		{
			name: "wait-job",
			setup: func(t *testing.T, stateDir string) ([]string, []string, func()) {
				t.Helper()
				// An unknown job also exits 1, so the message check is what pins this.
				return nil, []string{"wait-job", "-timeout", "1s", "nojob"}, nil
			},
		},
		{
			name: "run-job",
			setup: func(t *testing.T, stateDir string) ([]string, []string, func()) {
				t.Helper()
				agy := testutil.WriteFakeAgy(t, testutil.FakeAgy{Stdout: "OK"})
				dir, err := jobstore.New(stateDir).Create(jobstore.Meta{ID: "j", AgyPath: agy, Args: []string{"-p", "x"}})
				if err != nil {
					t.Fatal(err)
				}
				after := func() {
					if _, err := os.Stat(jobstore.OutPath(dir)); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("run-job started the supervisor in an unsafe state directory (stat of out file: %v)", err)
					}
				}
				return nil, []string{"run-job", dir}, after
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateDir := t.TempDir()
			extraEnv, args, after := tt.setup(t, stateDir)
			if err := os.Chmod(stateDir, 0o777); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, args...)
			home := t.TempDir()
			cmd.Env = append(os.Environ(), "AGY_MCP_STATE_DIR="+stateDir, "HOME="+home, "USERPROFILE="+home)
			cmd.Env = append(cmd.Env, extraEnv...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			err := cmd.Run()
			if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
				t.Fatalf("exit = %v, want exit status 1; stderr:\n%s", err, &stderr)
			}
			for _, want := range []string{stateDir, "chmod 700"} {
				if !bytes.Contains(stderr.Bytes(), []byte(want)) {
					t.Errorf("stderr does not contain %q:\n%s", want, &stderr)
				}
			}
			if after != nil {
				after()
			}
		})
	}
}
