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
		ProgressUpdatedAt: time.Date(2026, 12, 15, 10, 0, 0, 500_000_000, time.UTC),
	})
	for _, want := range []string{`"step_index":0`, `"progress_updated_at":"2026-12-15T10:00:00Z"`} {
		if !strings.Contains(got, want) {
			t.Errorf("output %s lacks %s", got, want)
		}
	}

	got = marshal(manager.Status{State: manager.StateRunning})
	for _, key := range []string{`"step_index"`, `"progress_updated_at"`} {
		if strings.Contains(got, key) {
			t.Errorf("output %s carries %s before agy reported anything", got, key)
		}
	}
}

func TestProgressMessage(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	if got, want := progressMessage("j", manager.Status{Elapsed: 5 * time.Second}, now), "job j running (5s)"; got != want {
		t.Errorf("no step yet: message = %q, want exactly %q", got, want)
	}

	got := progressMessage("j", manager.Status{
		Elapsed:           65 * time.Second,
		StepType:          "agent_response",
		StepIndex:         new(52),
		ProgressUpdatedAt: now.Add(-7 * time.Second),
	}, now)
	if !strings.HasPrefix(got, "job j running (1m5s): ") {
		t.Errorf("step reported: message = %q, want the job and elapsed prefix", got)
	}
	for _, want := range []string{"agent_response", "step 52", "7s ago"} {
		if !strings.Contains(got, want) {
			t.Errorf("step reported: message = %q, want it to contain %q", got, want)
		}
	}
}
