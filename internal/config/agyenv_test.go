package config

import (
	"runtime"
	"slices"
	"testing"
)

func TestWithoutPrefix(t *testing.T) {
	tests := []struct {
		name     string
		environ  []string
		foldCase bool
		want     []string
	}{
		{
			name:    "own variable dropped, order of the rest kept",
			environ: []string{"HOME=/h", "AGY_MCP_HTTP_TOKEN=t", "PATH=/bin"},
			want:    []string{"HOME=/h", "PATH=/bin"},
		},
		{
			name:    "prefix is anchored and must include the underscore",
			environ: []string{"AGY_MCPX=1", "XAGY_MCP_Y=1", "AGY_MCP=1"},
			want:    []string{"AGY_MCPX=1", "XAGY_MCP_Y=1", "AGY_MCP=1"},
		},
		{
			name:    "lower case kept without folding",
			environ: []string{"agy_mcp_state_dir=x"},
			want:    []string{"agy_mcp_state_dir=x"},
		},
		{
			name:     "lower case dropped with folding",
			environ:  []string{"agy_mcp_state_dir=x", "Path=p"},
			foldCase: true,
			want:     []string{"Path=p"},
		},
		{
			name:    "only own variables leaves an empty slice that is not nil",
			environ: []string{"AGY_MCP_A=1", "AGY_MCP_B=2"},
			want:    []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := withoutPrefix(tt.environ, "AGY_MCP_", tt.foldCase)
			// A nil Env makes exec inherit the whole parent environment, which
			// would undo the filter, so nil is a failure even when empty is wanted.
			if got == nil || !slices.Equal(got, tt.want) {
				t.Fatalf("withoutPrefix = %#v (nil=%v), want %#v", got, got == nil, tt.want)
			}
		})
	}
}

// TestAgyEnvFoldsCaseOnlyOnWindows pins the platform choice AgyEnv makes: Windows
// environment names are case-insensitive, other platforms' are not.
func TestAgyEnvFoldsCaseOnlyOnWindows(t *testing.T) {
	got := AgyEnv([]string{"agy_mcp_x=1"})
	if dropped := len(got) == 0; dropped != (runtime.GOOS == "windows") {
		t.Fatalf("AgyEnv(agy_mcp_x=1) = %v on %s", got, runtime.GOOS)
	}
}
