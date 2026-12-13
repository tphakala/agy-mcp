//go:build !windows

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// fakeAgyOnPath puts an executable named "agy" on PATH and clears the path
// override, so Resolve's PATH lookup succeeds without depending on a real agy.
func fakeAgyOnPath(t *testing.T) {
	t.Helper()
	t.Setenv("AGY_MCP_AGY_PATH", "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// On Windows exec.LookPath resolves via PATHEXT, so a bare "agy" is not found;
	// the extra agy.exe makes the helper work there too and is ignored on Unix.
	if err := os.WriteFile(filepath.Join(dir, "agy.exe"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

// TestResolveStateDirOverride: AGY_MCP_STATE_DIR is used verbatim and takes
// precedence over the XDG fallback (no "/agy-mcp" suffix is appended).
func TestResolveStateDirOverride(t *testing.T) {
	t.Setenv("AGY_MCP_STATE_DIR", "/custom/state")
	t.Setenv("XDG_STATE_HOME", "/should/be/ignored")
	fakeAgyOnPath(t)

	c, err := Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if c.StateDir != "/custom/state" {
		t.Errorf("StateDir = %q, want the AGY_MCP_STATE_DIR override verbatim", c.StateDir)
	}
}

// TestResolveDefaultModelAndJobTTL: AGY_MCP_DEFAULT_MODEL flows into the config,
// and JobTTL defaults to 24h (a regression to 0 would silently disable GC).
func TestResolveDefaultModelAndJobTTL(t *testing.T) {
	// A model id, the form AGY_MCP_DEFAULT_MODEL should be set to: a display label
	// works only until a run also sets effort, which agy then refuses (issue #135).
	// Resolve itself is pass-through, so this pins the value, not a normalization.
	t.Setenv("AGY_MCP_DEFAULT_MODEL", "gemini-3.1-pro-high")
	t.Setenv("AGY_MCP_STATE_DIR", testutil.StateDir(t))
	fakeAgyOnPath(t)

	c, err := Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if c.DefaultModel != "gemini-3.1-pro-high" {
		t.Errorf("DefaultModel = %q, want the AGY_MCP_DEFAULT_MODEL value", c.DefaultModel)
	}
	if c.JobTTL != 24*time.Hour {
		t.Errorf("JobTTL = %v, want the 24h default", c.JobTTL)
	}
}

// TestResolveWaitSkipsAgyLookupWhenPresent pins the seam between the two
// resolvers using the case that still separates them: with agy sitting on PATH,
// Resolve records it and ResolveWait deliberately does not. The wait-only
// subcommands are pure observers of the job store and must never grow a
// dependency on the binary. (The no-agy direction is TestResolveWaitNeedsNoAgy,
// kept untagged so it also covers Windows.)
func TestResolveWaitSkipsAgyLookupWhenPresent(t *testing.T) {
	fakeAgyOnPath(t)
	t.Setenv("AGY_MCP_STATE_DIR", testutil.StateDir(t))

	c, err := Resolve()
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if c.AgyPath == "" {
		t.Fatal("Resolve left AgyPath empty with agy on PATH; the control condition is broken")
	}
	w, err := ResolveWait()
	if err != nil {
		t.Fatalf("ResolveWait: %v", err)
	}
	if w.AgyPath != "" {
		t.Errorf("wait config resolved a binary it must not need: agy=%q", w.AgyPath)
	}
}

func TestResolveDefaults(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/tmp/xdgstate")
	t.Setenv("AGY_MCP_AGY_PATH", "")
	t.Setenv("AGY_MCP_STATE_DIR", "")
	t.Setenv("AGY_MCP_DEFAULT_MODEL", "")
	// Put a fake agy on PATH.
	dir := t.TempDir()
	agy := filepath.Join(dir, "agy")
	if err := os.WriteFile(agy, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	c, err := Resolve()
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if c.AgyPath != agy {
		t.Errorf("AgyPath = %q, want %q", c.AgyPath, agy)
	}
	if c.StateDir != "/tmp/xdgstate/agy-mcp" {
		t.Errorf("StateDir = %q", c.StateDir)
	}
	if c.DefaultTimeout != 30*time.Minute {
		t.Errorf("DefaultTimeout = %v", c.DefaultTimeout)
	}
	if c.MaxConcurrency != 4 {
		t.Errorf("MaxConcurrency = %d", c.MaxConcurrency)
	}
}

func TestResolveAgyPathOverride(t *testing.T) {
	agy := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(agy, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGY_MCP_AGY_PATH", agy)
	c, err := Resolve()
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if c.AgyPath != agy {
		t.Errorf("AgyPath = %q, want %q", c.AgyPath, agy)
	}
}

func TestResolveAgyPathOverrideMissing(t *testing.T) {
	// A typo'd override should fail fast at startup (symmetric with the PATH-lookup
	// branch) rather than only surfacing as an exec error on the first job.
	t.Setenv("AGY_MCP_AGY_PATH", filepath.Join(t.TempDir(), "does-not-exist"))
	if _, err := Resolve(); err == nil {
		t.Fatal("Resolve should fail when AGY_MCP_AGY_PATH points at a missing file")
	}
}

func TestResolveAgyPathOverrideMadeAbsolute(t *testing.T) {
	// agy runs under the supervisor with cmd.Dir set to the job's cwd, so a
	// relative AgyPath would resolve against the wrong directory. A relative
	// override must be made absolute at resolution time.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("AGY_MCP_AGY_PATH", "./agy")
	c, err := Resolve()
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !filepath.IsAbs(c.AgyPath) {
		t.Errorf("AgyPath = %q, want an absolute path", c.AgyPath)
	}
}

func TestResolveAgyPathOverrideNotExecutable(t *testing.T) {
	// An override that exists but is not executable would fail at exec time, so it
	// must be rejected at startup too (existence alone is not enough).
	agy := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(agy, []byte("not a program"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGY_MCP_AGY_PATH", agy)
	if _, err := Resolve(); err == nil {
		t.Fatal("Resolve should fail when AGY_MCP_AGY_PATH is not executable")
	}
}

// TestResolveWithoutAgyOnPathDefers pins the asymmetry between the two lookup
// branches. An explicit AGY_MCP_AGY_PATH is a claim about a specific binary, so
// a bad one fails fast (see TestResolveAgyPathOverrideMissing). A bare PATH miss
// is not: initialize, tools/list, and list_sessions never exec agy, so refusing
// to start would make the server unusable for introspection (and unrunnable in
// a container that has no agy). Defer that lookup to the first exec instead.
func TestResolveWithoutAgyOnPathDefers(t *testing.T) {
	t.Setenv("AGY_MCP_AGY_PATH", "")
	t.Setenv("AGY_MCP_STATE_DIR", testutil.StateDir(t))
	t.Setenv("PATH", t.TempDir()) // an empty dir: no agy anywhere on PATH

	c, err := Resolve()
	if err != nil {
		t.Fatalf("Resolve must succeed without agy on PATH: %v", err)
	}
	if c.AgyPath != "" {
		t.Errorf("AgyPath = %q, want empty so the lookup is retried at exec time", c.AgyPath)
	}
}

func TestAgyBinaryUsesPathResolvedAtStartup(t *testing.T) {
	// A path already resolved by Resolve wins without consulting PATH again: a
	// mid-session PATH change must not silently swap the binary under running jobs.
	t.Setenv("PATH", t.TempDir())
	got, err := Config{AgyPath: "/opt/agy/agy"}.AgyBinary()
	if err != nil {
		t.Fatalf("AgyBinary: %v", err)
	}
	if got != "/opt/agy/agy" {
		t.Errorf("AgyBinary = %q, want the startup-resolved path", got)
	}
}

func TestAgyBinaryLooksUpDeferredPath(t *testing.T) {
	// The deferred case: agy was absent at startup but is present now, so the
	// first job picks it up without needing a server restart.
	dir := t.TempDir()
	agy := filepath.Join(dir, "agy")
	if err := os.WriteFile(agy, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	got, err := Config{}.AgyBinary()
	if err != nil {
		t.Fatalf("AgyBinary: %v", err)
	}
	if got != agy {
		t.Errorf("AgyBinary = %q, want %q", got, agy)
	}
}

func TestAgyBinaryRejectsRelativePathEntry(t *testing.T) {
	// agy runs under the supervisor with cmd.Dir set to the job's cwd, so a
	// binary found via a relative PATH entry would mean a different program per
	// job. Go's LookPath refuses that outright (exec.ErrDot); the point here is
	// that AgyBinary surfaces the refusal instead of execing something
	// cwd-dependent, and explains it as what it is. "not found" would be a lie:
	// agy is right there, it just cannot be addressed safely.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("PATH", ".")

	var c Config
	_, err := c.AgyBinary()
	if err == nil {
		t.Fatal("AgyBinary must refuse an agy found via a relative PATH entry")
	}
	if !strings.Contains(err.Error(), "relative") {
		t.Errorf("error should explain the relative PATH entry, got: %v", err)
	}
	if strings.Contains(err.Error(), "not found on PATH") {
		t.Errorf("agy was found, just not usably; error must not claim otherwise: %v", err)
	}
}

func TestResolveOverrideErrorDoesNotEchoTheFix(t *testing.T) {
	// The override branch must not inherit the PATH branch's guidance. Telling
	// someone who just set AGY_MCP_AGY_PATH to "set AGY_MCP_AGY_PATH" sends them
	// looking in the wrong place; the useful part is which value failed and why.
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	t.Setenv("AGY_MCP_AGY_PATH", missing)

	_, err := Resolve()
	if err == nil {
		t.Fatal("Resolve should fail when AGY_MCP_AGY_PATH points at a missing file")
	}
	if !strings.Contains(err.Error(), missing) {
		t.Errorf("error should name the value that failed, got: %v", err)
	}
	if strings.Contains(err.Error(), "set AGY_MCP_AGY_PATH") {
		t.Errorf("error tells the user to set the variable they already set: %v", err)
	}
}

func TestAgyBinaryMissingNamesTheOverride(t *testing.T) {
	// The deferred lookup carries the startup error's guidance: a user who never
	// saw a startup failure meets this message on their first job instead.
	t.Setenv("PATH", t.TempDir())

	_, err := Config{}.AgyBinary()
	if err == nil {
		t.Fatal("AgyBinary must fail when agy is not on PATH")
	}
	if !strings.Contains(err.Error(), "AGY_MCP_AGY_PATH") {
		t.Errorf("error should point at the override env var, got: %v", err)
	}
}

func TestResolveHTTPToken(t *testing.T) {
	agy := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(agy, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGY_MCP_AGY_PATH", agy) // skip PATH lookup

	t.Run("default empty", func(t *testing.T) {
		t.Setenv("AGY_MCP_HTTP_TOKEN", "")
		c, err := Resolve()
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if c.HTTPToken != "" {
			t.Errorf("HTTPToken = %q, want empty by default", c.HTTPToken)
		}
	})

	t.Run("from env", func(t *testing.T) {
		t.Setenv("AGY_MCP_HTTP_TOKEN", "s3cret")
		c, err := Resolve()
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if c.HTTPToken != "s3cret" {
			t.Errorf("HTTPToken = %q, want %q", c.HTTPToken, "s3cret")
		}
	})
}

// TestResolveUsageSettings: the quota settings default to 5m / 25% / 5%, take
// percent values from the environment, and fail startup on a bad value or on a
// critical threshold above the low one.
func TestResolveUsageSettings(t *testing.T) {
	t.Setenv("AGY_MCP_STATE_DIR", testutil.StateDir(t))
	fakeAgyOnPath(t)

	c, err := Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if c.UsageInterval != 5*time.Minute || c.QuotaLow != 0.25 || c.QuotaCritical != 0.05 {
		t.Errorf("defaults = %s/%v/%v, want 5m/0.25/0.05", c.UsageInterval, c.QuotaLow, c.QuotaCritical)
	}

	t.Setenv("AGY_MCP_USAGE_INTERVAL", "0")
	t.Setenv("AGY_MCP_USAGE_LOW", "40%")
	t.Setenv("AGY_MCP_USAGE_CRITICAL", "10")
	c, err = Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if c.UsageInterval != 0 || c.QuotaLow != 0.4 || c.QuotaCritical != 0.1 {
		t.Errorf("overrides = %s/%v/%v, want 0/0.4/0.1", c.UsageInterval, c.QuotaLow, c.QuotaCritical)
	}
}

func TestResolveUsageRejectsBadValues(t *testing.T) {
	tests := []struct {
		name, key, val string
	}{
		{"interval", "AGY_MCP_USAGE_INTERVAL", "10s"},
		{"low", "AGY_MCP_USAGE_LOW", "lots"},
		{"critical", "AGY_MCP_USAGE_CRITICAL", "150"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AGY_MCP_STATE_DIR", testutil.StateDir(t))
			fakeAgyOnPath(t)
			t.Setenv(tt.key, tt.val)
			if _, err := Resolve(); err == nil || !strings.Contains(err.Error(), tt.key) {
				t.Fatalf("Resolve error = %v, want one naming %s", err, tt.key)
			}
		})
	}
}

func TestResolveUsageCriticalAboveLowFails(t *testing.T) {
	t.Setenv("AGY_MCP_STATE_DIR", testutil.StateDir(t))
	fakeAgyOnPath(t)
	t.Setenv("AGY_MCP_USAGE_LOW", "10")
	t.Setenv("AGY_MCP_USAGE_CRITICAL", "20")
	_, err := Resolve()
	if err == nil || !strings.Contains(err.Error(), "AGY_MCP_USAGE_LOW") || !strings.Contains(err.Error(), "AGY_MCP_USAGE_CRITICAL") {
		t.Fatalf("Resolve error = %v, want one naming both variables", err)
	}
}
