package manager

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGitWorkTreeAboveUnresolvableLink: /proc/self/fd/N opens a directory that has
// been deleted, but its link text names nothing, so no reading resolves to the
// directory the OS opens. gitWorkTreeAbove returns an error for it, not "no
// repository" (issue #283).
func TestGitWorkTreeAboveUnresolvableLink(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone")
	mkdirAll(t, dir)
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	link := fmt.Sprintf("/proc/self/fd/%d", f.Fd())
	if _, err := os.Stat(link); err != nil {
		t.Skipf("cannot open a deleted directory through %s here: %v", link, err)
	}

	root, found, err := gitWorkTreeAbove(link)
	if err == nil || !strings.Contains(err.Error(), "cannot resolve the symbolic links") {
		t.Fatalf("gitWorkTreeAbove(%s) = %q, %v, %v; want an error that its links cannot be resolved", link, root, found, err)
	}
}
