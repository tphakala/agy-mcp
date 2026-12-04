//go:build unix

package manager

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"github.com/tphakala/agy-mcp/v2/internal/config"
)

// checkPrivateDir applies the owner and mode rule to one directory. With
// followSymlink the path is stat'd, so a link is accepted and its target checked;
// without it the path is lstat'd and a link is refused. A path that does not
// exist passes.
func checkPrivateDir(path string, followSymlink bool) error {
	stat := os.Lstat
	if followSymlink {
		stat = os.Stat
	}
	fi, err := stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check state directory %s: %w (to use another location, set %s)", path, err, config.EnvStateDir)
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symbolic link; agy-mcp creates it as a real directory: remove the link, or set %s to another directory", path, config.EnvStateDir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s is owned by uid %d, not by the current user (uid %d); set %s to a directory you own", path, st.Uid, os.Geteuid(), config.EnvStateDir)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by group or others (mode %04o); run chmod 700 %s, or set %s to a directory only you can write", path, fi.Mode().Perm(), path, config.EnvStateDir)
	}
	return nil
}
