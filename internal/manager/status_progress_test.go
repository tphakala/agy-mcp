package manager

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
)

// TestStatusReportsStepProgress pins how Status surfaces progress.json's step
// index and update time: the index only once a step has been recorded (step 0
// stays distinct from "no step yet"), the time whenever the file is readable,
// and both kept on a terminal job like StepType.
func TestStatusReportsStepProgress(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t0.Add(2 * time.Minute)

	tests := []struct {
		name      string
		progress  jobstore.Progress
		terminal  bool
		wantState string
		wantIndex *int
		wantStamp time.Time
	}{
		{
			name:      "running before the first step",
			progress:  jobstore.Progress{UpdatedAt: t0},
			wantState: StateRunning,
			wantIndex: nil,
			wantStamp: t0,
		},
		{
			name:      "running at step 0",
			progress:  jobstore.Progress{ConversationID: "c", StepIndex: 0, StepType: "user_input", UpdatedAt: t1},
			wantState: StateRunning,
			wantIndex: new(0),
			wantStamp: t1,
		},
		{
			// step_type is omitempty, so a step can be recorded with a non-zero index
			// and no type.
			name:      "running at an index with no step type",
			progress:  jobstore.Progress{StepIndex: 7, UpdatedAt: t1},
			wantState: StateRunning,
			wantIndex: new(7),
			wantStamp: t1,
		},
		{
			name:      "terminal keeps the last step",
			progress:  jobstore.Progress{StepIndex: 52, StepType: "tool", UpdatedAt: t2},
			terminal:  true,
			wantState: StateDone,
			wantIndex: new(52),
			wantStamp: t2,
		},
		{
			// agy named the conversation and ended before its first step (issue #300).
			name:      "terminal with a conversation and no step",
			progress:  jobstore.Progress{ConversationID: "c", UpdatedAt: t1},
			terminal:  true,
			wantState: StateDone,
			wantIndex: nil,
			wantStamp: t1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newManager(t, managerOpts{})
			meta := jobstore.Meta{ID: "j", StartedAt: time.Now()}
			if tt.terminal {
				// Dead supervisor from an earlier boot, as TestStatusInterruptedNoOutput.
				meta.PID, meta.BootID = 999999, "old-boot"
			} else {
				markSelfAlive(t, &meta)
			}
			dir, err := m.store.Create(meta)
			if err != nil {
				t.Fatal(err)
			}
			if err := jobstore.WriteProgressDir(dir, tt.progress); err != nil {
				t.Fatal(err)
			}
			if tt.terminal {
				writeResultPayload(t, dir, streamjson.Result{Status: streamjson.StatusSuccess, Response: "x"})
				if err := m.store.WriteExitCode("j", 0); err != nil {
					t.Fatal(err)
				}
			}

			st, err := m.Status("j")
			if err != nil {
				t.Fatal(err)
			}
			if st.State != tt.wantState {
				t.Fatalf("state = %q, want %q", st.State, tt.wantState)
			}
			switch {
			case tt.wantIndex == nil && st.StepIndex != nil:
				t.Errorf("StepIndex = %d, want nil", *st.StepIndex)
			case tt.wantIndex != nil && st.StepIndex == nil:
				t.Errorf("StepIndex = nil, want %d", *tt.wantIndex)
			case tt.wantIndex != nil && *st.StepIndex != *tt.wantIndex:
				t.Errorf("StepIndex = %d, want %d", *st.StepIndex, *tt.wantIndex)
			}
			if !st.ProgressUpdatedAt.Equal(tt.wantStamp) {
				t.Errorf("ProgressUpdatedAt = %v, want %v", st.ProgressUpdatedAt, tt.wantStamp)
			}
		})
	}
}

// lateStepStore finishes a run from inside Status: on ExitCode call number at it
// records step 0 and then the exit code, in the supervisor's order, and answers from
// the real store.
type lateStepStore struct {
	jobStore
	finish func()
	at     int
	calls  int
}

func (s *lateStepStore) ExitCode(id string) (int, bool) {
	s.calls++
	if s.calls == s.at {
		s.finish()
	}
	return s.jobStore.ExitCode(id)
}

// TestStatusKeepsStepRecordedBeforeSentinel: a run that records its first step and ends
// while Status is looking at it still reports the step, whichever look at the sentinel
// finds it. Without the step the recovery note asks for the prompt again (issue #300).
func TestStatusKeepsStepRecordedBeforeSentinel(t *testing.T) {
	for name, at := range map[string]int{"first look": 1, "second look": 2} {
		t.Run(name, func(t *testing.T) {
			m := newManager(t, managerOpts{})
			// Dead supervisor from an earlier boot, so a first look that finds no
			// sentinel is followed by a second.
			dir, err := m.store.Create(jobstore.Meta{ID: "j", StartedAt: time.Now(), PID: 999999, BootID: "old-boot"})
			if err != nil {
				t.Fatal(err)
			}
			if err := jobstore.WriteProgressDir(dir, jobstore.Progress{ConversationID: "c"}); err != nil {
				t.Fatal(err)
			}
			inner := m.store
			m.store = &lateStepStore{jobStore: inner, at: at, finish: func() {
				if err := jobstore.WriteProgressDir(dir, jobstore.Progress{ConversationID: "c", StepType: "user_input"}); err != nil {
					t.Error(err)
				}
				if err := inner.WriteExitCode("j", 1); err != nil {
					t.Error(err)
				}
			}}

			st, err := m.Status("j")
			if err != nil {
				t.Fatal(err)
			}
			if st.State != StateFailed || st.FailureReason != ReasonAgyError {
				t.Fatalf("state = %q, reason = %q, want the run read from its exit code", st.State, st.FailureReason)
			}
			if st.StepIndex == nil || *st.StepIndex != 0 || st.StepType != "user_input" {
				t.Errorf("StepIndex = %v, StepType = %q, want step 0 user_input", st.StepIndex, st.StepType)
			}
		})
	}
}

// markSelfAlive makes the test process stand in for the job's live supervisor.
func markSelfAlive(t *testing.T, meta *jobstore.Meta) {
	t.Helper()
	ticks, ok := readStartTimeTicks(os.Getpid())
	if !ok {
		t.Fatal("readStartTimeTicks(self) failed")
	}
	meta.PID, meta.BootID, meta.StartTimeTicks = os.Getpid(), readBootID(), ticks
}

// TestStatusReportsWait follows one run: agy's idle notice is reported only while it
// is on stderr after the last recorded step and the job is still running. The rows run
// in order on one job directory.
func TestStatusReportsWait(t *testing.T) {
	const (
		// Each line lacks one phrase of the notice; together they hold all three.
		before = "root agent idle; 1 background task left\n" +
			"subagent idle; waiting for 1 background task\n" +
			"root agent idle; waiting for input\n"
		// MEASURED against agy 1.6.0.
		notice = "root agent idle; waiting up to 4m0s for 1 background task(s)\n"
		after  = "warning: something during the wait\n"
	)
	m := newManager(t, managerOpts{})
	meta := jobstore.Meta{ID: "j", StartedAt: time.Now()}
	markSelfAlive(t, &meta)
	dir, err := m.store.Create(meta)
	if err != nil {
		t.Fatal(err)
	}
	// Kept open for writing, as a running agy keeps it.
	errF, err := os.OpenFile(jobstore.ErrPath(dir), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = errF.Close() }()
	toolStep := new(int64(len(before)))
	nextStep := new(int64(len(before + notice + after)))
	for _, step := range []struct {
		name   string
		write  string // what agy appends to stderr first
		offset *int64 // recorded with the last step
		change func() error
		want   string
	}{
		{"other lines about idling and waiting", before, new(int64(0)), nil, ""},
		{"agy prints the notice, then something else", notice + after, toolStep, nil, WaitBackgroundTasks},
		{"a supervisor that records no offset", "", nil, nil, ""},
		{"a new step is recorded", "", nextStep, nil, ""},
		{"much other output, then the notice", strings.Repeat("other output\n", 800) + notice, nextStep, nil, WaitBackgroundTasks},
		{"the supervisor died while agy waited", "", toolStep, func() error {
			meta.PID, meta.BootID = 999999, "old-boot"
			return m.store.UpdateMeta(meta)
		}, ""},
		{"the run was cancelled while agy waited, its supervisor still exiting", "", toolStep, func() error {
			markSelfAlive(t, &meta)
			return errors.Join(m.store.UpdateMeta(meta), m.store.WriteExitCode("j", jobstore.ExitSIGTERM))
		}, ""},
	} {
		if _, err := errF.WriteString(step.write); err != nil {
			t.Fatal(err)
		}
		if err := jobstore.WriteProgressDir(dir, jobstore.Progress{StepIndex: 2, StepType: "tool", StderrOffset: step.offset}); err != nil {
			t.Fatal(err)
		}
		if step.change != nil {
			if err := step.change(); err != nil {
				t.Fatal(err)
			}
		}
		st, err := m.Status("j")
		if err != nil {
			t.Fatal(err)
		}
		if st.ReportedWait != step.want {
			t.Errorf("%s: ReportedWait = %q, want %q", step.name, st.ReportedWait, step.want)
		}
	}
}
