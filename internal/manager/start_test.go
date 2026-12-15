package manager

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// TestBuildAgyArgs pins the agy command line: the fixed flags (ending in
// --disable-slash-commands so prompts stay literal), then --model, --effort,
// --mode, --agent, --sandbox, repeated --add-dir (cwd first), --conversation,
// --json-schema, and finally -p with the prompt, with the optional flags omitted
// when their fields are empty (and --sandbox omitted when false).
func TestBuildAgyArgs(t *testing.T) {
	got := buildAgyArgs(StartRequest{
		Prompt:         "review this",
		Model:          "gemini-3.1-pro-high",
		Effort:         "high",
		Mode:           "accept-edits",
		Agent:          "reviewer",
		Sandbox:        true,
		Dirs:           []string{"/a", "/b"},
		Cwd:            "/work",
		ConversationID: "cid-123",
		JSONSchema:     `{"type":"object"}`,
		Timeout:        20 * time.Minute,
	})
	want := []string{
		"--dangerously-skip-permissions",
		"--print-timeout", "20m0s",
		"--output-format", "stream-json",
		"--disable-slash-commands",
		"--model", "gemini-3.1-pro-high",
		"--effort", "high",
		"--mode", "accept-edits",
		"--agent", "reviewer",
		"--sandbox",
		"--add-dir", "/work", "--add-dir", "/a", "--add-dir", "/b",
		"--conversation", "cid-123",
		"--json-schema", `{"type":"object"}`,
		"-p", "review this",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("buildAgyArgs full =\n  %q\nwant\n  %q", got, want)
	}

	// Minimal request: no model, dirs, or conversation -> only the fixed flags and
	// the prompt. --output-format is fixed, not optional: the whole job pipeline
	// decodes the stream-json events, so it is never omitted.
	got = buildAgyArgs(StartRequest{Prompt: "hi", Timeout: time.Minute})
	want = []string{
		"--dangerously-skip-permissions",
		"--print-timeout", "1m0s",
		"--output-format", "stream-json",
		"--disable-slash-commands",
		"-p", "hi",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("buildAgyArgs minimal =\n  %q\nwant\n  %q", got, want)
	}

	// A model value carrying spaces must survive as ONE argument, immediately after
	// --model. A bare display label is still a supported input (StartJob's modelID
	// forwards one unchanged, and agy accepts it when no --effort accompanies it),
	// and every other model fixture in this test is a space-free slug: a builder
	// that truncated the value at whitespace satisfies every other assertion here
	// and fails only this one.
	const spaced = "Gemini 3.1 Pro (High)"
	got = buildAgyArgs(StartRequest{Prompt: "hi", Model: spaced, Timeout: time.Minute})
	if i := slices.Index(got, "--model"); i < 0 || i+1 >= len(got) || got[i+1] != spaced {
		t.Fatalf("buildAgyArgs must pass a spaced model as one argument after --model, got %q", got)
	}
}

// TestBuildAgyArgsProjectRules pins the implicit --add-dir <cwd> that makes cwd
// an agy workspace so the project's rule files load (#188): present by default,
// placed before the caller's dirs, passed once when a caller dir already names
// cwd under a trailing-separator, relative or symlinked spelling (or in other
// letter case, where the filesystem makes that the same directory), kept when a
// caller dir is cwd only lexically, and absent when opted out or when there is
// no cwd.
func TestBuildAgyArgsProjectRules(t *testing.T) {
	// A letter in the last component gives the case-variant row something to flip.
	repo := filepath.Join(t.TempDir(), "Repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	cwd, err := normalizeCwd(repo)
	if err != nil {
		t.Fatalf("normalizeCwd: %v", err)
	}
	other := filepath.Join(t.TempDir(), "other") // absolute on every OS, unlike "/a" on Windows
	// caseVariant names cwd in other letter case. On a case-insensitive volume it
	// is the same directory, so it replaces the implicit cwd; on a case-sensitive
	// one it names nothing, so cwd is kept.
	caseVariant := filepath.Join(filepath.Dir(cwd), "rEPO")
	wantCase := []string{cwd, caseVariant}
	if _, err := os.Stat(caseVariant); err == nil {
		wantCase = []string{caseVariant}
	}
	// "link/.." is cwd lexically, but a POSIX kernel resolves it from the link's
	// target, which is somewhere else, so it must not stand in for cwd.
	elsewhere := filepath.Join(t.TempDir(), "elsewhere", "target")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	linkErr := os.Symlink(elsewhere, filepath.Join(cwd, "link"))
	dotdot := "link" + string(filepath.Separator) + ".."
	// "back/in/.." is not cwd lexically (it is cwd/back), but a POSIX kernel
	// resolves ".." from the link's target, cwd/inner, so it is cwd's own
	// directory.
	if err := os.Mkdir(filepath.Join(cwd, "back"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(cwd, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	backErr := os.Symlink(filepath.Join(cwd, "inner"), filepath.Join(cwd, "back", "in"))
	backDotdot := "back" + string(filepath.Separator) + "in" + string(filepath.Separator) + ".."
	// A symlink needs a privilege on Windows that a developer shell may lack, so
	// the rows that depend on one skip rather than failing the table.
	alias := filepath.Join(t.TempDir(), "alias")
	symlinkErr := os.Symlink(cwd, alias)
	sep := string(filepath.Separator)
	for _, tc := range []struct {
		name        string
		req         StartRequest
		want        []string // the --add-dir values, in order
		windowsOnly bool
	}{
		{name: "default adds cwd", req: StartRequest{Cwd: cwd}, want: []string{cwd}},
		{name: "cwd precedes caller dirs", req: StartRequest{Cwd: cwd, Dirs: []string{other}}, want: []string{cwd, other}},
		{name: "cwd already in dirs", req: StartRequest{Cwd: cwd, Dirs: []string{other, cwd}}, want: []string{other, cwd}},
		{name: "trailing separator spelling", req: StartRequest{Cwd: cwd, Dirs: []string{cwd + sep}}, want: []string{cwd + sep}},
		{name: "relative spelling", req: StartRequest{Cwd: cwd, Dirs: []string{"."}}, want: []string{"."}},
		{name: "relative non-match", req: StartRequest{Cwd: cwd, Dirs: []string{"sub"}}, want: []string{cwd, "sub"}},
		{name: "empty entry names no dir", req: StartRequest{Cwd: cwd, Dirs: []string{""}}, want: []string{cwd, ""}},
		{name: "symlinked alias", req: StartRequest{Cwd: cwd, Dirs: []string{alias}}, want: []string{alias}},
		{name: "dot-dot after a symlink names its target's parent", req: StartRequest{Cwd: cwd, Dirs: []string{dotdot}}, want: []string{cwd, dotdot}},
		{name: "dot-dot after a symlink that leads back to cwd", req: StartRequest{Cwd: cwd, Dirs: []string{backDotdot}}, want: []string{backDotdot}},
		{name: "letter-case variant", req: StartRequest{Cwd: cwd, Dirs: []string{caseVariant}}, want: wantCase},
		{name: "opted out", req: StartRequest{Cwd: cwd, SkipProjectRules: true}, want: nil},
		{name: "opted out keeps caller dirs", req: StartRequest{Cwd: cwd, SkipProjectRules: true, Dirs: []string{cwd}}, want: []string{cwd}},
		{name: "no cwd", req: StartRequest{}, want: nil},
		// Windows-only spellings (issue #192): agy would resolve them against a
		// drive root or a drive's current directory, which is not measured, so
		// they never stand in for cwd. On POSIX they are ordinary names.
		{name: "root-relative names the drive root", windowsOnly: true, req: StartRequest{Cwd: cwd, Dirs: []string{sep}}, want: []string{cwd, sep}},
		{name: "root-relative dot-dot", windowsOnly: true, req: StartRequest{Cwd: cwd, Dirs: []string{sep + "a" + sep + ".."}}, want: []string{cwd, sep + "a" + sep + ".."}},
		{name: "drive-relative dot-dot", windowsOnly: true, req: StartRequest{Cwd: cwd, Dirs: []string{filepath.VolumeName(cwd) + "x" + sep + ".."}}, want: []string{cwd, filepath.VolumeName(cwd) + "x" + sep + ".."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.windowsOnly && runtime.GOOS != "windows" {
				t.Skip("rooted and volume-relative spellings are Windows-only")
			}
			if slices.Contains(tc.req.Dirs, alias) && symlinkErr != nil {
				t.Skipf("cannot create a symlink here: %v", symlinkErr)
			}
			if slices.Contains(tc.req.Dirs, dotdot) {
				if linkErr != nil {
					t.Skipf("cannot create a symlink here: %v", linkErr)
				}
				if runtime.GOOS == "windows" {
					// Win32 path normalization removes a ".." with the segment
					// before it (Microsoft, "File path formats on Windows
					// systems"); if that happens before the link is resolved,
					// link/.. is cwd there. Not measured on Windows here.
					t.Skip("the POSIX resolution of .. after a symlink is not verified on Windows")
				}
			}
			if slices.Contains(tc.req.Dirs, backDotdot) {
				if backErr != nil {
					t.Skipf("cannot create a symlink here: %v", backErr)
				}
				if runtime.GOOS == "windows" {
					// Same Win32 normalization as above: back/in/.. may read as back.
					t.Skip("the POSIX resolution of .. after a symlink is not verified on Windows")
				}
			}
			tc.req.Prompt, tc.req.Timeout = "hi", time.Minute
			args := buildAgyArgs(tc.req)
			if got := addDirValues(args); !slices.Equal(got, tc.want) {
				t.Fatalf("--add-dir values = %q, want %q (args %q)", got, tc.want, args)
			}
		})
	}
}

// TestStartJobRejectsConversationIDWithContinueLatest: supplying both an
// explicit conversation_id and continue_latest is ambiguous (continue_latest
// resolves to an id that would silently overwrite the explicit one, and the
// precedence flips depending on whether the cache resolves). StartJob must
// reject the combination outright rather than pick a confusing winner. The
// check runs before the platform gate, so it is exercised on every OS.
func TestStartJobRejectsConversationIDWithContinueLatest(t *testing.T) {
	m := New(config.Config{StateDir: testutil.StateDir(t), MaxConcurrency: 4})

	_, err := m.StartJob(StartRequest{
		Prompt:         "hi",
		Cwd:            t.TempDir(),
		ConversationID: "abc",
		ContinueLatest: true,
	})
	if err == nil {
		t.Fatal("StartJob must reject conversation_id + continue_latest together")
	}
	if !strings.Contains(err.Error(), "continue_latest") || !strings.Contains(err.Error(), "conversation_id") {
		t.Fatalf("error = %v, want it to name both conflicting fields", err)
	}
}

// TestStartJobRejectsIsolatedConflicts: an isolated run uses a directory
// agy-mcp creates and has no workspace, so each input that names one, or that
// resolves against one, is refused with a message naming both fields. The check
// runs before the platform gate, so it is exercised on every OS.
func TestStartJobRejectsIsolatedConflicts(t *testing.T) {
	m := New(config.Config{StateDir: testutil.StateDir(t), MaxConcurrency: 4})
	for _, tc := range []struct {
		name  string
		req   StartRequest
		field string
	}{
		{"cwd", StartRequest{Cwd: t.TempDir()}, "cwd"},
		{"dirs", StartRequest{Dirs: []string{t.TempDir()}}, "dirs"},
		{"continue_latest", StartRequest{ContinueLatest: true}, "continue_latest"},
		{"project rules skipped", StartRequest{SkipProjectRules: true}, "project_rules"},
		{"relative json_schema path", StartRequest{JSONSchema: "schema.json"}, "json_schema"},
		{"relative json_schema path with dot-dot", StartRequest{JSONSchema: "../schema.json"}, "json_schema"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Prompt, tc.req.Isolated = "hi", true
			_, err := m.StartJob(tc.req)
			if err == nil {
				t.Fatalf("StartJob must reject isolated together with %s", tc.field)
			}
			if !strings.Contains(err.Error(), tc.field) || !strings.Contains(err.Error(), "isolated") {
				t.Fatalf("error = %v, want it to name both %s and isolated", err, tc.field)
			}
		})
	}
}

// TestValidateStartRequestIsolatedSchemaForms: an isolated run accepts a schema
// agy reads without its working directory, inline (leading blanks included) or
// by absolute path, and a non-isolated run keeps a relative path, which agy reads
// from its cwd.
func TestValidateStartRequestIsolatedSchemaForms(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "schema.json")
	for _, tc := range []struct {
		name string
		req  StartRequest
	}{
		{"inline", StartRequest{Isolated: true, JSONSchema: `{"type":"object"}`}},
		{"inline after blanks", StartRequest{Isolated: true, JSONSchema: " \n\t{\"type\":\"object\"}"}},
		{"absolute path", StartRequest{Isolated: true, JSONSchema: abs}},
		{"no schema", StartRequest{Isolated: true}},
		{"relative path without isolated", StartRequest{JSONSchema: "schema.json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateStartRequest(tc.req); err != nil {
				t.Fatalf("validateStartRequest(%+v) = %v, want nil", tc.req, err)
			}
		})
	}
}

// TestNormalizeRequestCanonicalCwdIsTheImplicitWorkspace pins, on every OS, that
// a trailing-separator cwd reaches the args as its canonical form, once, and that
// a caller dir naming it still replaces the implicit one.
func TestNormalizeRequestCanonicalCwdIsTheImplicitWorkspace(t *testing.T) {
	dir := t.TempDir()
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	m := newManager(t, managerOpts{defaultTimeout: time.Minute})
	for _, tc := range []struct {
		name string
		dirs []string
		want []string
	}{
		{name: "implicit", want: []string{canonical}},
		{name: "relative dir names cwd", dirs: []string{"."}, want: []string{"."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nreq, err := m.normalizeRequest(StartRequest{Prompt: "hi", Cwd: dir + string(filepath.Separator), Dirs: tc.dirs})
			if err != nil {
				t.Fatalf("normalizeRequest: %v", err)
			}
			args := buildAgyArgs(nreq)
			if got := addDirValues(args); !slices.Equal(got, tc.want) {
				t.Fatalf("--add-dir values = %q, want %q (args %q)", got, tc.want, args)
			}
		})
	}
}

// addDirValues returns the --add-dir values in args, in order.
func addDirValues(args []string) []string {
	var got []string
	for i, a := range args {
		if a == addDirFlag && i+1 < len(args) {
			got = append(got, args[i+1])
		}
	}
	return got
}

// TestWorkspaceDirs pins the workspace set shared by buildAgyArgs and the
// list_agents listing (issue #203): cwd first unless project rules are skipped,
// cwd is empty, or a caller dir already names it, then the caller dirs in order.
func TestWorkspaceDirs(t *testing.T) {
	// cwd must be in normalized form, as dirsInclude requires; t.TempDir is not on
	// macOS, where /var is a symlink.
	c, err := normalizeCwd(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	for _, tc := range []struct {
		name string
		req  StartRequest
		want []string
	}{
		{"cwd alone", StartRequest{Cwd: c}, []string{c}},
		{"project rules skipped", StartRequest{Cwd: c, SkipProjectRules: true}, nil},
		{"dir already names cwd", StartRequest{Cwd: c, Dirs: []string{c}}, []string{c}},
		{"cwd then dirs", StartRequest{Cwd: c, Dirs: []string{other}}, []string{c, other}},
		{"empty request", StartRequest{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workspaceDirs(tc.req); !slices.Equal(got, tc.want) {
				t.Errorf("workspaceDirs(%+v) = %v, want %v", tc.req, got, tc.want)
			}
		})
	}
}
