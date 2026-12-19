package supervisor

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
)

func writeMeta(t *testing.T, dir string, m jobstore.Meta) {
	t.Helper()
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(jobstore.MetaPath(dir), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readExit(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(jobstore.ExitCodePath(dir))
	if err != nil {
		t.Fatalf("read exit_code: %v", err)
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("parse exit_code %q: %v", b, err)
	}
	return code
}
