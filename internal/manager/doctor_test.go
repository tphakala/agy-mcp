package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/agyver"
	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// TestDoctorReportsMissingAgy: with no agy resolvable, the binary check fails and
// the whole report is not OK, so the command exits non-zero. Other checks still
// run (the report names every problem at once), which is why this asserts on the
// binary check specifically rather than just report.OK().
func TestDoctorReportsMissingAgy(t *testing.T) {
	noAgyOnPath(t)
	m := newManager(t, managerOpts{})

	report := m.Doctor(t.Context())
	if report.OK() {
		t.Fatal("Doctor reported OK with no agy resolvable")
	}
	bin := findCheck(t, report, checkAgyBinaryName)
	if bin.Status != CheckFail {
		t.Errorf("agy binary check = %v, want FAIL when agy cannot be resolved", bin.Status)
	}
}

// TestDoctorConfigNamesSourcesWithoutSecret: the config check must name where the
// HTTP token came from without ever printing its value.
func TestDoctorConfigNamesSourcesWithoutSecret(t *testing.T) {
	const secret = "super-secret-token-value"
	m := New(config.Config{
		AgyPath:      "/nonexistent/agy",
		StateDir:     testutil.StateDir(t),
		HTTPToken:    secret,
		DefaultModel: "gemini-3.1-pro-high",
	})
	got := m.checkConfigSources()
	if got.Status != CheckPass {
		t.Fatalf("config check status = %v, want PASS", got.Status)
	}
	if strings.Contains(got.Detail, secret) {
		t.Fatalf("config detail leaked the token value:\n%s", got.Detail)
	}
	// It must still report that a token IS set, so a reader can tell auth is on.
	// Assert on the source label AGY_MCP_HTTP_TOKEN, which the set branch emits and
	// the unset branch does not: a bare "set" would also match the "agy default
	// (unset)" line this same output carries, so it could not tell set from unset.
	if !strings.Contains(got.Detail, "http token") || !strings.Contains(got.Detail, "AGY_MCP_HTTP_TOKEN") {
		t.Fatalf("config detail should report the token as set via its source label (without the value):\n%s", got.Detail)
	}
}

// TestDoctorStaleJobsWarn: a job whose supervisor is gone and that recorded no
// exit code is an orphan a prior crash left; the jobs check must WARN and name
// it, while a cleanly finished job (an exit code present) is not counted.
func TestDoctorStaleJobsWarn(t *testing.T) {
	m := newManager(t, managerOpts{})
	// A dead supervisor: PID that is not this process, under a boot id that cannot
	// match, and no exit code written, so processAlive is false and ExitCode absent.
	if _, err := m.store.Create(jobstore.Meta{ID: "orphan", StartedAt: time.Now(), PID: 999999, BootID: "old-boot"}); err != nil {
		t.Fatal(err)
	}
	// A finished job: same shape but with an exit code, so it is NOT stale.
	if _, err := m.store.Create(jobstore.Meta{ID: "done", StartedAt: time.Now(), PID: 999999, BootID: "old-boot"}); err != nil {
		t.Fatal(err)
	}
	if err := m.store.WriteExitCode("done", 0); err != nil {
		t.Fatal(err)
	}

	got := m.checkStaleJobs()
	if got.Status != CheckWarn {
		t.Fatalf("jobs check = %v (%s), want WARN", got.Status, got.Detail)
	}
	if !strings.Contains(got.Detail, "orphan") {
		t.Errorf("jobs detail should name the orphan id, got: %s", got.Detail)
	}
	if strings.Contains(got.Detail, "done") {
		t.Errorf("jobs detail must not list the cleanly finished job, got: %s", got.Detail)
	}
}

// TestDoctorStaleJobsPassWhenClean: a store with only finished jobs (or none) is
// healthy, so the check passes and cannot flip the exit code. A WARN does not
// fail the report, but a PASS is what a fresh install should see.
func TestDoctorStaleJobsPassWhenClean(t *testing.T) {
	m := newManager(t, managerOpts{})
	got := m.checkStaleJobs()
	if got.Status != CheckPass {
		t.Fatalf("jobs check on an empty store = %v (%s), want PASS", got.Status, got.Detail)
	}
}

// TestDoctorStateDirFreshInstallPasses: a state dir that does not exist yet but
// sits under a real writable directory is healthy, because the server creates it
// on first use. This is the fresh-install path, and it is the one that exercises
// the os.IsNotExist arm and nearestExistingDir (walking up past the missing
// intermediate segments to the writable temp root).
func TestDoctorStateDirFreshInstallPasses(t *testing.T) {
	// Two missing segments so nearestExistingDir actually has to walk up, not just
	// stat the immediate parent.
	missing := filepath.Join(t.TempDir(), "not-yet", "jobs")
	m := New(config.Config{AgyPath: "/nonexistent/agy", StateDir: missing})
	got := m.checkStateDir()
	if got.Status != CheckPass {
		t.Fatalf("state dir check = %v (%s), want PASS for a not-yet-created dir under a writable parent", got.Status, got.Detail)
	}
	if !strings.Contains(got.Detail, "will be created") {
		t.Errorf("detail should say the dir will be created on first run, got: %s", got.Detail)
	}
}

// TestDoctorStateDirNotADirectory: a state path that is a regular file FAILs and
// names AGY_MCP_STATE_DIR as the way out. It runs on every platform, since os.Stat
// of a regular file succeeds with IsDir false on Windows too.
func TestDoctorStateDirNotADirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := New(config.Config{AgyPath: "/nonexistent/agy", StateDir: file})
	got := m.checkStateDir()
	if got.Status != CheckFail {
		t.Fatalf("state dir check = %v (%s), want FAIL for a regular file", got.Status, got.Detail)
	}
	if !strings.Contains(got.Detail, "exists but is not a directory") || !strings.Contains(got.Detail, config.EnvStateDir) {
		t.Errorf("detail should report the non-directory and name %s, got: %s", config.EnvStateDir, got.Detail)
	}
}

// TestDoctorStateDirUnresolvableParent: on Windows a state dir below a regular
// file reads as missing, so the fresh-install arm walks up, meets the file, and
// FAILs naming AGY_MCP_STATE_DIR.
func TestDoctorStateDirUnresolvableParent(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("on POSIX a path below a regular file fails os.Stat with ENOTDIR and reaches the cannot-stat arm (TestDoctorStateDirStatError); this arm is reachable there only through a race")
	}
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := New(config.Config{AgyPath: "/nonexistent/agy", StateDir: filepath.Join(file, "agy-mcp", "jobs")})
	got := m.checkStateDir()
	if got.Status != CheckFail {
		t.Fatalf("state dir check = %v (%s), want FAIL when an ancestor is a regular file", got.Status, got.Detail)
	}
	if !strings.Contains(got.Detail, "cannot resolve a parent") || !strings.Contains(got.Detail, config.EnvStateDir) {
		t.Errorf("detail should come from the unresolvable-parent arm and name %s, got: %s", config.EnvStateDir, got.Detail)
	}
}

// TestDoctorStateDirDanglingSymlink: a state dir that is, or sits below, a
// symbolic link whose target does not exist FAILs, because os.Stat reads the
// link as missing while the server's os.MkdirAll finds it and fails with "file
// exists". Doctor would otherwise report the fresh-install PASS for a layout
// startup refuses. A symlink needs a privilege on Windows that a developer shell
// may lack, so the test skips when one cannot be created.
func TestDoctorStateDirDanglingSymlink(t *testing.T) {
	tests := []struct {
		name  string
		below string // path under the link used as the state dir, "" for the link itself
	}{
		{name: "state dir is the link"},
		{name: "state dir below the link", below: filepath.Join("agy-mcp", "state")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			link := filepath.Join(base, "link")
			if err := os.Symlink(filepath.Join(base, "missing-target"), link); err != nil {
				t.Skipf("cannot create a symlink here: %v", err)
			}
			m := New(config.Config{AgyPath: "/nonexistent/agy", StateDir: filepath.Join(link, tt.below)})
			got := m.checkStateDir()
			if got.Status != CheckFail {
				t.Fatalf("state dir check = %v (%s), want FAIL for a dangling symbolic link", got.Status, got.Detail)
			}
			for _, want := range []string{link, "symbolic link whose target does not exist", config.EnvStateDir} {
				if !strings.Contains(got.Detail, want) {
					t.Errorf("detail should contain %q, got: %s", want, got.Detail)
				}
			}
		})
	}
}

// TestDoctorStateDirNotConfigured: an empty state dir FAILs naming
// AGY_MCP_STATE_DIR. It calls checkStateDir directly, since Doctor would also
// walk for a git work tree from the package directory.
func TestDoctorStateDirNotConfigured(t *testing.T) {
	got := New(config.Config{AgyPath: "/nonexistent/agy"}).checkStateDir()
	if got.Status != CheckFail || !strings.Contains(got.Detail, config.EnvStateDir) {
		t.Fatalf("state dir check = %v (%s), want FAIL naming %s", got.Status, got.Detail, config.EnvStateDir)
	}
}

// The other FAIL branches of checkStateDir (an unwritable dir or parent, and a
// stat error under a regular file on the catch-all arm) depend on Unix
// filesystem semantics that Windows does not share, so they live in
// doctor_posix_test.go.

// TestDoctorIsolatedRunsWarnsUnderGitWorkTree: a state dir inside a git work tree
// is reported as a WARN naming the repository and AGY_MCP_STATE_DIR, since every
// isolated run would be refused there (issue #250). Going through Doctor pins
// the check's place in the report as well as its verdict.
func TestDoctorIsolatedRunsWarnsUnderGitWorkTree(t *testing.T) {
	// The state root is the work tree's top level: a private root from
	// testutil.StateDir with a .git entry in it.
	state := testutil.StateDir(t)
	mkdirAll(t, filepath.Join(state, ".git"))
	noAgyOnPath(t)
	m := newManager(t, managerOpts{stateDir: state})

	got := findCheck(t, m.Doctor(t.Context()), checkIsolatedRunsName)
	if got.Status != CheckWarn {
		t.Fatalf("isolated runs check = %v (%s), want WARN under a git work tree", got.Status, got.Detail)
	}
	if !strings.Contains(got.Detail, "git work tree "+state) || !strings.Contains(got.Detail, config.EnvStateDir) {
		t.Errorf("detail should name the work tree %s and %s, got: %s", state, config.EnvStateDir, got.Detail)
	}
}

// TestDoctorIsolatedRunsWarnsThroughSymlinkedStateDir: a state dir reached
// through a link into a repository is reported, because the walk also climbs the
// symlink-resolved form. The link's parent is outside any repository, so only
// the resolved walk can find the root the detail must name.
func TestDoctorIsolatedRunsWarnsThroughSymlinkedStateDir(t *testing.T) {
	// The state dir has to sit below the repository root while the link's parent
	// is outside it, so it cannot be a fresh testutil.StateDir; mkdirAll creates
	// it with mode 0700, which keeps it private under any umask.
	repo := t.TempDir()
	mkdirAll(t, filepath.Join(repo, ".git"))
	mkdirAll(t, filepath.Join(repo, "state"))
	clean := t.TempDir()
	testutil.SkipIfInGitWorkTree(t, clean)
	link := filepath.Join(clean, "state")
	if err := os.Symlink(filepath.Join(repo, "state"), link); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	wantRoot, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	got := New(config.Config{AgyPath: "/nonexistent/agy", StateDir: link}).checkIsolatedRuns()
	if got.Status != CheckWarn || !strings.Contains(got.Detail, "git work tree "+wantRoot) {
		t.Fatalf("isolated runs check = %v (%s), want WARN naming the work tree %s", got.Status, got.Detail, wantRoot)
	}
}

// TestDoctorIsolatedRunsPassesOnFreshInstall: before the server has created the
// state dir, the walk starts at its nearest existing ancestor, so a fresh install
// outside any repository passes rather than warning that the path cannot be
// resolved.
func TestDoctorIsolatedRunsPassesOnFreshInstall(t *testing.T) {
	base := t.TempDir()
	testutil.SkipIfInGitWorkTree(t, base)
	state := filepath.Join(base, "not-yet", "state")
	got := New(config.Config{AgyPath: "/nonexistent/agy", StateDir: state}).checkIsolatedRuns()
	if got.Status != CheckPass {
		t.Fatalf("isolated runs check = %v (%s), want PASS for a not-yet-created state dir outside any git work tree", got.Status, got.Detail)
	}
}

// TestCheckStatusString pins the label each status renders, including the
// out-of-range default that guards against a new CheckStatus printed as a bare
// integer in the report.
func TestCheckStatusString(t *testing.T) {
	for _, tc := range []struct {
		s    CheckStatus
		want string
	}{
		{CheckPass, "PASS"},
		{CheckWarn, "WARN"},
		{CheckFail, "FAIL"},
		{CheckStatus(99), "????"},
	} {
		if got := tc.s.String(); got != tc.want {
			t.Errorf("CheckStatus(%d).String() = %q, want %q", tc.s, got, tc.want)
		}
	}
}

// TestDoctorConfigSourcesFromEnv covers the env-override branches of
// checkConfigSources: when the AGY_MCP_* variables are set, each setting's source
// is named by its variable rather than the default label, still without a value
// for the token.
func TestDoctorConfigSourcesFromEnv(t *testing.T) {
	t.Setenv("AGY_MCP_AGY_PATH", "/env/agy")
	t.Setenv("AGY_MCP_STATE_DIR", "/env/state")
	t.Setenv("AGY_MCP_DEFAULT_MODEL", "gemini-x")
	const secret = "s3cr3t-http-value"
	m := New(config.Config{AgyPath: "/env/agy", StateDir: "/env/state", DefaultModel: "gemini-x", HTTPToken: secret})
	got := m.checkConfigSources()
	if got.Status != CheckPass {
		t.Fatalf("status = %v (%s), want PASS", got.Status, got.Detail)
	}
	for _, want := range []string{"AGY_MCP_AGY_PATH", "AGY_MCP_STATE_DIR", "AGY_MCP_DEFAULT_MODEL"} {
		if !strings.Contains(got.Detail, want) {
			t.Errorf("detail should name source %s, got: %s", want, got.Detail)
		}
	}
	if strings.Contains(got.Detail, secret) {
		t.Errorf("detail leaked the token value:\n%s", got.Detail)
	}
}

// TestDoctorVersionCheckFailsBelowFloor: an agy whose version parses cleanly but
// sits below the required floor makes the version check FAIL and drags the whole
// report non-OK, even though the binary itself resolves. Driven through the
// readAgyVersion seam so no real outdated agy is needed. This covers a branch of
// checkAgyVersion that previously had no test.
func TestDoctorVersionCheckFailsBelowFloor(t *testing.T) {
	m := New(config.Config{AgyPath: "/nonexistent/agy", StateDir: testutil.StateDir(t), MaxConcurrency: 4})
	m.readAgyVersion = func(context.Context, string) (string, error) {
		return "1.1.7", nil // well-formed, but below the floor
	}

	report := m.Doctor(t.Context())
	ver := findCheck(t, report, checkAgyVersionName)
	if ver.Status != CheckFail {
		t.Fatalf("version check = %v (%s), want FAIL for an agy below the floor", ver.Status, ver.Detail)
	}
	// The detail must name both the found and required versions so the reader can
	// tell which half of the mismatch to act on.
	if !strings.Contains(ver.Detail, "1.1.7") || !strings.Contains(ver.Detail, agyver.Required.String()) {
		t.Errorf("version detail should name the found and required versions, got: %s", ver.Detail)
	}
	if report.OK() {
		t.Fatal("report is OK despite a below-floor version; the command would wrongly exit zero")
	}
}

// TestDoctorReachableFailsWhenListingUnavailable: the version gate passes but the
// model listing (checkAgyReachable) fails because the binary cannot be execed.
// This covers checkAgyReachable's FAIL branch, previously untested. The version
// probe is stubbed to a current version, so the failure can only come from the
// models exec against the unresolvable path, which the detail assertion pins.
// (The single-probe cache hit is TestDoctorProbesAgyVersionOnce's job; this test
// does not pin it, since it fails identically whether checkAgyReachable re-probes
// the version or reuses a primed cache.)
func TestDoctorReachableFailsWhenListingUnavailable(t *testing.T) {
	m := New(config.Config{AgyPath: "/nonexistent/agy", StateDir: testutil.StateDir(t), MaxConcurrency: 4})
	m.readAgyVersion = func(context.Context, string) (string, error) {
		return agyver.Required.String(), nil // version gate passes; the models exec is what fails
	}

	report := m.Doctor(t.Context())
	if ver := findCheck(t, report, checkAgyVersionName); ver.Status != CheckPass {
		t.Fatalf("version check = %v (%s), want PASS (the seam reports a current version)", ver.Status, ver.Detail)
	}
	reach := findCheck(t, report, checkAgyReachableName)
	if reach.Status != CheckFail {
		t.Fatalf("reachable check = %v (%s), want FAIL when agy cannot be listed", reach.Status, reach.Detail)
	}
	// Pin the failure reason to the models exec against the unresolvable binary,
	// not some other reachable failure: the exec error names the path, whereas a
	// decode failure would name the envelope. This keeps the test from passing on
	// a future change that made checkAgyReachable fail for a different reason.
	if !strings.Contains(reach.Detail, "/nonexistent/agy") {
		t.Errorf("reachable detail should name the unresolvable binary, got: %s", reach.Detail)
	}
	if report.OK() {
		t.Fatal("report is OK despite an unreachable agy")
	}
}

// TestCheckADCEnv drives the ADC environment check through an injected getenv so
// the verdicts do not depend on the ambient shell. Each WARN row also pins the
// variables the detail must name and that it links the sign-in documentation.
func TestCheckADCEnv(t *testing.T) {
	v := func(minor, patch int) agyver.Version { return agyver.Version{Major: 1, Minor: minor, Patch: patch} }
	tests := []struct {
		name    string
		env     map[string]string
		ver     agyver.Version
		known   bool
		want    CheckStatus
		mention []string
	}{
		{"nothing set", nil, v(4, 8), true, CheckPass, nil},
		{"USE_ADC without AGY_ADC_AUTH", map[string]string{envUseADC: "1"}, v(4, 8), true, CheckWarn, []string{envUseADC, envADCAuth}},
		{"USE_ADC with AGY_ADC_AUTH=0", map[string]string{envUseADC: "1", envADCAuth: "0"}, v(4, 8), true, CheckWarn, []string{envUseADC}},
		{"USE_ADC with AGY_ADC_AUTH on", map[string]string{envUseADC: "1", envADCAuth: "1"}, v(4, 8), true, CheckPass, nil},
		{"on, below 1.4.7", map[string]string{envADCAuth: "true"}, v(4, 6), true, CheckWarn, []string{envADCAuth, "1.4.6", "1.4.7"}},
		{"on, at 1.4.7", map[string]string{envADCAuth: "1"}, v(4, 7), true, CheckPass, nil},
		// The version is deliberately below 1.4.7: a check that ignores the flag warns.
		{"on, version unknown", map[string]string{envADCAuth: "1"}, v(4, 6), false, CheckPass, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := checkADCEnv(func(k string) string { return tc.env[k] }, tc.ver, tc.known)
			if got.Name != checkADCEnvName {
				t.Errorf("name = %q, want %q", got.Name, checkADCEnvName)
			}
			if got.Status != tc.want {
				t.Fatalf("status = %v (%s), want %v", got.Status, got.Detail, tc.want)
			}
			if tc.want != CheckWarn {
				return
			}
			for _, s := range append(tc.mention, "doc/setup.md#sign-in") {
				if !strings.Contains(got.Detail, s) {
					t.Errorf("warning detail should mention %q, got: %s", s, got.Detail)
				}
			}
		})
	}
}

// TestDoctorADCEnvUsesVersionCheckVersion: Doctor hands checkADCEnv the process
// environment and the version checkAgyVersion parsed, without a second probe.
// agy 1.4.6 passes the version floor, so the version check primes the cache and
// the model listing does not probe again; the ADC check then warns about 1.4.6
// from the value the version check already parsed.
func TestDoctorADCEnvUsesVersionCheckVersion(t *testing.T) {
	t.Setenv(envADCAuth, "1")
	t.Setenv(envUseADC, "")
	m := New(config.Config{AgyPath: "/nonexistent/agy", StateDir: testutil.StateDir(t), MaxConcurrency: 4})
	var probes atomic.Int32
	m.readAgyVersion = func(context.Context, string) (string, error) {
		probes.Add(1)
		return "1.4.6", nil
	}

	report := m.Doctor(t.Context())

	adc := findCheck(t, report, checkADCEnvName)
	if adc.Status != CheckWarn || !strings.Contains(adc.Detail, "1.4.6") {
		t.Fatalf("ADC check = %v (%s), want a WARN naming 1.4.6", adc.Status, adc.Detail)
	}
	if n := probes.Load(); n != 1 {
		t.Fatalf("agy --version probed %d times in one Doctor run, want 1", n)
	}
	// The cache doctor primed carries the version it parsed, so a job started
	// next records that version, not a zero one (issue #274).
	if _, v, err := m.agyBinaryChecked(t.Context()); err != nil || v.String() != "1.4.6" {
		t.Fatalf("agyBinaryChecked after Doctor = %v, %v, want 1.4.6 from the primed cache", v, err)
	}
	if n := probes.Load(); n != 1 {
		t.Fatalf("agyBinaryChecked probed again after Doctor primed the cache: %d probes, want 1", n)
	}
}

// TestDoctorADCEnvSkipsVersionCaveatWhenVersionCheckFails: whenever the version
// check FAILs (the binary does not resolve, the probe errors, its output has no
// version, or the version is below the floor), the ADC check must not warn about
// 1.4.7 from a zero-value or below-floor version. It still runs and says the
// version is unknown.
func TestDoctorADCEnvSkipsVersionCaveatWhenVersionCheckFails(t *testing.T) {
	tests := []struct {
		name    string
		noAgy   bool
		raw     string
		probeEr error
		branch  string // text only that version-check branch's detail carries, so a row cannot drift onto another branch
	}{
		{"binary not resolved", true, "", nil, "agy binary not resolved"},
		{"probe errors", false, "", errors.New("stub probe error"), "stub probe error"},
		{"output has no version", false, "not a version", nil, "cannot parse version"},
		{"below the floor", false, "1.1.7", nil, "is below the required"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envADCAuth, "1")
			t.Setenv(envUseADC, "")
			cfg := config.Config{AgyPath: "/nonexistent/agy", StateDir: testutil.StateDir(t), MaxConcurrency: 4}
			if tc.noAgy {
				noAgyOnPath(t)
				cfg.AgyPath = ""
			}
			m := New(cfg)
			m.readAgyVersion = func(context.Context, string) (string, error) {
				return tc.raw, tc.probeEr
			}

			report := m.Doctor(t.Context())

			if ver := findCheck(t, report, checkAgyVersionName); ver.Status != CheckFail || !strings.Contains(ver.Detail, tc.branch) {
				t.Fatalf("version check = %v (%s), want FAIL containing %q", ver.Status, ver.Detail, tc.branch)
			}
			adc := findCheck(t, report, checkADCEnvName)
			if adc.Status != CheckPass || !strings.Contains(adc.Detail, "unknown") {
				t.Fatalf("ADC check = %v (%s), want PASS saying the version is unknown", adc.Status, adc.Detail)
			}
		})
	}
}

// TestCheckADCEnvDetailNeverEchoesValues: USE_ADC and AGY_ADC_AUTH are read from
// the operator's shell and can hold anything, so no branch's detail may repeat a
// value. One row per branch; AGY_ADC_AUTH is "true" on the branches that need it
// on, a value that those details do not otherwise contain (unlike "1", which
// appears inside version numbers).
func TestCheckADCEnvDetailNeverEchoesValues(t *testing.T) {
	const useADC, authOff = "s3cret-use-adc", "s3cret-auth-off"
	v := func(minor int) agyver.Version { return agyver.Version{Major: 1, Minor: minor, Patch: 0} }
	tests := []struct {
		name   string
		env    map[string]string
		ver    agyver.Version
		known  bool
		branch string // text only that branch's detail carries, so a row cannot drift onto another branch
	}{
		{"USE_ADC without ADC on", map[string]string{envUseADC: useADC, envADCAuth: authOff}, v(4), true, "does not read it"},
		{"ADC off", map[string]string{envADCAuth: authOff}, v(4), true, "normal sign-in"},
		{"on, version unknown", map[string]string{envUseADC: useADC, envADCAuth: "true"}, v(4), false, "version is unknown"},
		{"on, below the fix", map[string]string{envUseADC: useADC, envADCAuth: "true"}, v(4), true, "may not take effect"},
		{"on, with the fix", map[string]string{envUseADC: useADC, envADCAuth: "true"}, v(5), true, "includes the"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := checkADCEnv(func(k string) string { return tc.env[k] }, tc.ver, tc.known)
			if !strings.Contains(got.Detail, tc.branch) {
				t.Fatalf("row reached the wrong branch, detail lacks %q: %s", tc.branch, got.Detail)
			}
			for k, val := range tc.env {
				if strings.Contains(got.Detail, val) {
					t.Errorf("detail repeats the %s value %q: %s", k, val, got.Detail)
				}
			}
		})
	}
}

// findCheck returns the named check or fails the test if the report lacks it.
func findCheck(t *testing.T, r DoctorReport, name string) CheckResult {
	t.Helper()
	for _, c := range r.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("report has no %q check; checks: %v", name, r.Checks)
	return CheckResult{}
}

// TestDoctorVersionCheckRedactsAgyErrorInUnparseableOutput: the doctor check
// quotes unparseable version output, so an AGY_ERROR line in it is reduced and the
// project and region stay out of the report, including the reachable check that
// re-runs the gate when the version check did not prime the cache (issue #211).
func TestDoctorVersionCheckRedactsAgyErrorInUnparseableOutput(t *testing.T) {
	m := New(config.Config{AgyPath: "/nonexistent/agy", StateDir: testutil.StateDir(t), MaxConcurrency: 4})
	m.readAgyVersion = func(context.Context, string) (string, error) {
		return measuredAgyErrorStderr, nil
	}

	report := m.Doctor(t.Context())
	ver := findCheck(t, report, checkAgyVersionName)
	if ver.Status != CheckFail {
		t.Fatalf("version check = %v (%s), want FAIL for unparseable output", ver.Status, ver.Detail)
	}
	if !strings.Contains(ver.Detail, "AGY_ERROR: NOT_FOUND (code 404)") {
		t.Errorf("version detail lacks the reduced line: %s", ver.Detail)
	}
	// The reachable check re-runs the gate, whose parse error carries the same
	// reduced line, so a check that bypassed the gate or failed earlier fails here.
	reach := findCheck(t, report, checkAgyReachableName)
	for _, want := range []string{"parse agy version from", "AGY_ERROR: NOT_FOUND (code 404)"} {
		if !strings.Contains(reach.Detail, want) {
			t.Errorf("reachable detail lacks %q: %s", want, reach.Detail)
		}
	}
	for _, c := range []CheckResult{ver, findCheck(t, report, checkAgyReachableName)} {
		for _, leak := range []string{"example-project", "example-region"} {
			if strings.Contains(c.Detail, leak) {
				t.Errorf("%s detail leaks %q: %s", c.Name, leak, c.Detail)
			}
		}
	}
	if report.OK() {
		t.Fatal("report is OK despite an unreadable version")
	}
}
