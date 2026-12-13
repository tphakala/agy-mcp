package manager

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// TestRequestKeyCoversEveryRequestField walks StartRequest by reflection, so a
// field added later that requestKey forgets to hash fails here instead of
// letting a retry that differs only in that field replay the wrong job.
func TestRequestKeyCoversEveryRequestField(t *testing.T) {
	base := StartRequest{Prompt: "review", Cwd: "/repo", Model: "m", Timeout: time.Minute}
	key := requestKey(base)
	if key == "" {
		t.Fatal("requestKey returned empty")
	}
	// IdempotencyKey is the lookup token itself, not part of the run. Priority is
	// deliberately not identity: it does not change what agy runs, and hashing it
	// would make a retry that flips priority look like a different request.
	exempt := map[string]bool{"IdempotencyKey": true, "Priority": true}
	for f := range reflect.TypeFor[StartRequest]().Fields() {
		r := base
		v := reflect.ValueOf(&r).Elem().FieldByIndex(f.Index)
		switch v.Kind() {
		case reflect.String:
			v.SetString(v.String() + "-changed")
		case reflect.Bool:
			v.SetBool(!v.Bool())
		case reflect.Int64: // time.Duration
			v.SetInt(v.Int() + 1)
		case reflect.Slice:
			v.Set(reflect.ValueOf([]string{"/changed"}))
		default:
			t.Fatalf("field %s has kind %s: teach this test how to change it", f.Name, v.Kind())
		}
		changed := requestKey(r) != key
		if exempt[f.Name] {
			if changed {
				t.Errorf("changing %s changed the key, but it is exempt", f.Name)
			}
			continue
		}
		if !changed {
			t.Errorf("changing %s did not change the key", f.Name)
		}
	}
}

// TestRequestKeyGolden pins the key's encoding. Keys are persisted in meta.json,
// so a change to the encoded names, the omitempty tags or the hash makes stored
// keys stop matching and refuses retries across the upgrade (issue #189).
// If this fails, make the change deliberately and handle the stored keys.
func TestRequestKeyGolden(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  StartRequest
		want string
	}{
		// A request that leaves isolated false must keep the key it had before the
		// field existed.
		{
			name: "without isolated",
			req: StartRequest{
				Prompt: "review", Cwd: "/repo", Model: "m", Dirs: []string{"/a"},
				ContinueLatest: true, ConversationID: "resolved", Timeout: time.Minute,
			},
			want: "a84f1234f41cc2257b0f15fb0d3ecc0d627f912731a098b2ff9b9d2898a468bb",
		},
		{
			name: "isolated",
			req:  StartRequest{Prompt: "review", Model: "m", Timeout: time.Minute, Isolated: true},
			want: "fbbc3aaf2205faa8ab84b28bfffa4cf8912eef6ecf47cc99ffccdaf5d2da1529",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := requestKey(tc.req); got != tc.want {
				t.Fatalf("requestKey = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestRequestKeyFieldsAreOmitempty pins the rule requestKey documents: every
// field has a JSON name and the omitempty option, so a field added later does not
// change the key of a request that leaves it out.
func TestRequestKeyFieldsAreOmitempty(t *testing.T) {
	for f := range reflect.TypeFor[requestKeyFields]().Fields() {
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			t.Errorf("%s has no JSON name (tag %q)", f.Name, f.Tag.Get("json"))
		}
		if !slices.Contains(strings.Split(opts, ","), "omitempty") {
			t.Errorf("%s json tag %q lacks omitempty", f.Name, f.Tag.Get("json"))
		}
	}
}

func TestRequestKeyNormalizesEquivalentRequests(t *testing.T) {
	base := StartRequest{Prompt: "review", Cwd: "/repo", Timeout: time.Minute}
	withEmptyDirs := base
	withEmptyDirs.Dirs = []string{}
	if requestKey(withEmptyDirs) != requestKey(base) {
		t.Error("empty and nil dirs produced different keys")
	}
	// continue_latest resolves a conversation from agy's cache, which can move
	// between an attempt and its retry; the key must not follow it.
	first, retry := base, base
	first.ContinueLatest, retry.ContinueLatest = true, true
	first.ConversationID, retry.ConversationID = "", "conv-recorded-by-the-first-run"
	if requestKey(first) != requestKey(retry) {
		t.Error("a continue_latest retry that resolved another conversation got a different key")
	}
}

// TestFindIdempotentJobAcrossBuilds: a keyed job is compared by key, so it
// replays even when this build derives different args. A job without a key
// (written by an older build) is compared by cwd and args, accepting the argv a release
// persisted before the implicit --add-dir <cwd> of issue #188, which is the
// retry-across-an-upgrade case of issue #189.
func TestFindIdempotentJobAcrossBuilds(t *testing.T) {
	req := StartRequest{Prompt: "review", Cwd: t.TempDir(), IdempotencyKey: "k", Timeout: time.Minute}
	args := buildAgyArgs(req)
	before := req
	before.SkipProjectRules = true
	preImplicitArgs := buildAgyArgs(before)
	if slices.Equal(args, preImplicitArgs) {
		t.Fatal("test setup: the two builds' args must differ")
	}
	// The argv a v2.8.1 build persisted for this request, spelled out rather than
	// derived, so a later change to buildAgyArgs cannot move both sides at once.
	v281Args := []string{
		"--dangerously-skip-permissions", "--print-timeout", "1m0s", "--output-format", "stream-json",
		"--disable-slash-commands", "-p", "review",
	}
	other := req
	other.Prompt = "something else"
	// No build that wrote keyless metas had isolated, so a keyless job is never
	// the isolated job a retry is looking for, even when its args match.
	isolatedReq := StartRequest{Prompt: "review", IdempotencyKey: "k", Timeout: time.Minute, Isolated: true}
	for _, tc := range []struct {
		name       string
		requestKey string
		args       []string
		cwd        string // the job's persisted cwd; "" means the request's own
		isolated   bool   // retry with isolatedReq instead of req
		wantFound  bool
	}{
		{name: "keyed job replays despite different args", requestKey: requestKey(req), args: preImplicitArgs, wantFound: true},
		{name: "keyed job with another request's key is refused", requestKey: requestKey(other), args: args},
		{name: "keyless job with this build's args replays", args: args, wantFound: true},
		{name: "keyless job from a release before the implicit dir replays", args: preImplicitArgs, wantFound: true},
		{name: "keyless job with v2.8.1's literal argv replays", args: v281Args, wantFound: true},
		{name: "keyless job for another request is refused", args: buildAgyArgs(other)},
		{name: "keyless job from another cwd is refused", args: args, cwd: "/elsewhere"},
		{name: "keyless job is never replayed for an isolated request", args: buildAgyArgs(isolatedReq), isolated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newManager(t, managerOpts{})
			retry := req
			if tc.isolated {
				retry = isolatedReq
			}
			cwd := tc.cwd
			if cwd == "" {
				cwd = retry.Cwd
			}
			if _, err := m.store.Create(jobstore.Meta{
				ID: "j", IdempotencyKey: "k", RequestKey: tc.requestKey, Cwd: cwd, Args: tc.args,
				Prompt: req.Prompt, PID: 999999, BootID: "old-boot", StartedAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			job, found, err := m.findIdempotentJob(retry, buildAgyArgs(retry))
			if tc.wantFound {
				if err != nil || !found || job.ID != "j" {
					t.Fatalf("findIdempotentJob = %+v, %v, %v; want the existing job", job, found, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "different normalized request") {
				t.Fatalf("findIdempotentJob err = %v, want the different-request refusal", err)
			}
		})
	}
}

// TestFindIdempotentJobSkipsUnloadableEntries: a directory that cannot be the
// job bound to a key must not block the lookup, while an unreadable meta that
// still could be that job keeps failing closed until it is old enough that GC
// would already have removed it.
func TestFindIdempotentJobSkipsUnloadableEntries(t *testing.T) {
	req := StartRequest{Prompt: "review", Cwd: t.TempDir(), IdempotencyKey: "k", Timeout: time.Minute}
	for _, tc := range []struct {
		name      string
		dir       string // junk entry under jobs/, sorting before the valid job "j"
		skipOnWin bool   // Windows strips the trailing dot, so the name cannot be staged there
		meta      string // meta.json content; "" means no meta.json
		age       time.Duration
		gcOff     bool // JobTTL 0: nothing ever ends a binding, so no age skips an unreadable meta
		wantFound bool
	}{
		{name: "dir without meta.json", dir: "a-nometa", wantFound: true},
		{name: "name the store never creates", dir: "a-bad.", skipOnWin: true, wantFound: true},
		{name: "corrupt meta, recent dir", dir: "a-corrupt", meta: "{"},
		{name: "corrupt meta, dir just under TTL plus max job timeout", dir: "a-corrupt", meta: "{", age: MaxJobTimeout},
		{name: "corrupt meta, dir older than TTL plus max job timeout", dir: "a-corrupt", meta: "{", age: time.Hour + MaxJobTimeout + time.Hour, wantFound: true},
		{name: "corrupt meta, dir of any age with GC off", dir: "a-corrupt", meta: "{", age: 10 * MaxJobTimeout, gcOff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipOnWin && runtime.GOOS == "windows" {
				t.Skip("Windows strips a trailing dot from a directory name")
			}
			root := testutil.StateDir(t)
			ttl := time.Hour
			if tc.gcOff {
				ttl = 0
			}
			m := newManager(t, managerOpts{stateDir: root, jobTTL: ttl})
			if _, err := m.store.Create(jobstore.Meta{
				ID: "j", IdempotencyKey: "k", RequestKey: requestKey(req), Cwd: req.Cwd, Args: buildAgyArgs(req),
				Prompt: req.Prompt, PID: 999999, BootID: "old-boot", StartedAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			junk := filepath.Join(root, jobstore.JobsDir, tc.dir)
			if err := os.MkdirAll(junk, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.meta != "" {
				if err := os.WriteFile(jobstore.MetaPath(junk), []byte(tc.meta), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.age > 0 {
				old := time.Now().Add(-tc.age)
				if err := os.Chtimes(junk, old, old); err != nil {
					t.Fatal(err)
				}
			}

			job, found, err := m.findIdempotentJob(req, buildAgyArgs(req))
			if tc.wantFound {
				if err != nil || !found || job.ID != "j" {
					t.Fatalf("findIdempotentJob = %+v, %v, %v; want job j", job, found, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "while resolving idempotency_key") {
				t.Fatalf("findIdempotentJob err = %v, want a fail-closed read error", err)
			}
		})
	}
}
