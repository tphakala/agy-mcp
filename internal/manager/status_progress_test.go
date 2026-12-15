package manager

import (
	"os"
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newManager(t, managerOpts{})
			meta := jobstore.Meta{ID: "j", StartedAt: time.Now()}
			if tt.terminal {
				// Dead supervisor from an earlier boot, as TestStatusInterruptedNoOutput.
				meta.PID, meta.BootID = 999999, "old-boot"
			} else {
				// The test process stands in for the live supervisor.
				ticks, ok := readStartTimeTicks(os.Getpid())
				if !ok {
					t.Fatal("readStartTimeTicks(self) failed")
				}
				meta.PID, meta.BootID, meta.StartTimeTicks = os.Getpid(), readBootID(), ticks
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
