package mcptools

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

// TestStatusOutputStepProgress pins the wire shape of the progress fields: step
// 0 is reported (a plain int with omitempty would drop it), the time is RFC3339
// UTC without sub-second digits, and neither key appears before agy reports.
func TestStatusOutputStepProgress(t *testing.T) {
	marshal := func(st manager.Status) string {
		t.Helper()
		b, err := json.Marshal(toStatusOutput(st))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	got := marshal(manager.Status{
		State:             manager.StateRunning,
		StepIndex:         new(0),
		ReportedWait:      manager.WaitBackgroundTasks,
		ProgressUpdatedAt: time.Date(2026, 12, 15, 10, 0, 0, 500_000_000, time.UTC),
	})
	for _, want := range []string{`"step_index":0`, `"progress_updated_at":"2026-12-15T10:00:00Z"`, `"reported_wait":"background_tasks"`} {
		if !strings.Contains(got, want) {
			t.Errorf("output %s lacks %s", got, want)
		}
	}

	got = marshal(manager.Status{State: manager.StateRunning})
	for _, key := range []string{`"step_index"`, `"progress_updated_at"`, `"reported_wait"`} {
		if strings.Contains(got, key) {
			t.Errorf("output %s carries %s before agy reported anything", got, key)
		}
	}
}

func TestProgressMessage(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		st   manager.Status
		want string
	}{
		{
			// The supervisor stamps progress.json at start, before agy reports
			// anything (internal/supervisor/supervisor.go:145), so the stamp alone
			// must not add the age.
			name: "no step yet, start stamp present",
			st:   manager.Status{Elapsed: 5 * time.Second, ProgressUpdatedAt: now.Add(-5 * time.Second)},
			want: "job j running (5s)",
		},
		{
			name: "step type and index",
			st: manager.Status{
				Elapsed:           65 * time.Second,
				StepType:          "agent_response",
				StepIndex:         new(52),
				ProgressUpdatedAt: now.Add(-7 * time.Second),
			},
			want: "job j running (1m5s): agent_response, step 52, progress updated 7s ago",
		},
		{
			name: "reported wait",
			st: manager.Status{
				Elapsed:           4 * time.Minute,
				StepType:          "tool",
				StepIndex:         new(2),
				ProgressUpdatedAt: now.Add(-232 * time.Second),
				ReportedWait:      manager.WaitBackgroundTasks,
			},
			want: "job j running (4m0s): tool, step 2, progress updated 3m52s ago, agy reported waiting for background tasks",
		},
		{
			name: "step type only",
			st: manager.Status{
				Elapsed:           10 * time.Second,
				StepType:          "tool",
				ProgressUpdatedAt: now.Add(-2 * time.Second),
			},
			want: "job j running (10s): tool, progress updated 2s ago",
		},
		{
			name: "step index only",
			st: manager.Status{
				Elapsed:           10 * time.Second,
				StepIndex:         new(7),
				ProgressUpdatedAt: now.Add(-2 * time.Second),
			},
			want: "job j running (10s): step 7, progress updated 2s ago",
		},
		{
			// A progress.json without updated_at decodes to a zero time; no age is
			// printed rather than one measured from year 1.
			name: "step but no stamp",
			st:   manager.Status{Elapsed: 10 * time.Second, StepType: "tool"},
			want: "job j running (10s): tool",
		},
		{
			// A wall clock stepped back makes the stamp later than now; the age is
			// clamped to zero rather than printed negative.
			name: "stamp after now",
			st: manager.Status{
				Elapsed:           10 * time.Second,
				StepType:          "tool",
				ProgressUpdatedAt: now.Add(3 * time.Second),
			},
			want: "job j running (10s): tool, progress updated 0s ago",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := progressMessage("j", tt.st, now); got != tt.want {
				t.Errorf("message = %q, want %q", got, tt.want)
			}
		})
	}
}
