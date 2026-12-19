package mcptools

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

// recordingUsage is a usageSource that records each maxAge it is asked for.
type recordingUsage struct{ maxAges []time.Duration }

func (r *recordingUsage) Usage(_ context.Context, maxAge time.Duration) (manager.QuotaSnapshot, error) {
	r.maxAges = append(r.maxAges, maxAge)
	return manager.QuotaSnapshot{}, nil
}

func (r *recordingUsage) QuotaLevels(manager.QuotaSnapshot) []manager.GroupQuota { return nil }

// TestAgyUsagePassesMaxAge: agy_usage hands max_age to the manager, and zero, the
// manager's default, when the argument is omitted.
func TestAgyUsagePassesMaxAge(t *testing.T) {
	t.Parallel()
	src := &recordingUsage{}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	registerUsage(srv, src)
	cs := connectServer(t, srv, nil)
	for _, args := range []map[string]any{{"max_age": "10m"}, {}} {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: toolAgyUsage, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("agy_usage %v: err=%v res=%+v", args, err, res)
		}
	}
	if want := []time.Duration{10 * time.Minute, 0}; !slices.Equal(src.maxAges, want) {
		t.Errorf("maxAge passed to Usage = %v, want %v", src.maxAges, want)
	}
}
