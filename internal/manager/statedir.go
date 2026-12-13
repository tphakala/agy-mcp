package manager

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
)

// Job directories hold prompts and agy's output, and the supervisor executes the
// agy path recorded in each job's meta.json. On POSIX systems the state root,
// its jobs/ and locks/ subdirectories, and a job directory must therefore be
// owned by the current user and not writable by group or others. jobs/ and
// locks/ must also be real directories rather than symbolic links. The state
// root itself may be a link (its target is checked). The directories above the
// state root are not checked: a custom AGY_MCP_STATE_DIR must sit under
// directories other users cannot write, as the default location under the
// user's home directory normally does. Windows access control is not expressed
// in mode bits, so owner and mode are not checked there; that each entry is a
// directory is checked on every platform (see VerifyStateDir).

// stateDirHint ends a state-directory error that does not otherwise say how to
// get past it. Shared by startup (EnsurePrivateStateDir, checkPrivateDir) and
// doctor so the wording cannot drift.
const stateDirHint = " (to use another location, set " + config.EnvStateDir + ")"

// VerifyStateDir checks the state root, jobs/ and locks/ under it. A directory
// that does not exist yet passes, so a fresh install and a read-only observer are
// not refused; EnsurePrivateStateDir creates them before the server relies on
// them. On every platform, a path that exists but is not a directory is refused,
// so a regular file named jobs or locks is reported with the fix instead of
// failing later in a mkdir under it. The error names the offending path and how
// to fix it.
func VerifyStateDir(stateDir string) error {
	if err := checkStateEntry(stateDir, true); err != nil {
		return err
	}
	for _, sub := range []string{jobstore.JobsDir, locksDir} {
		if err := checkStateEntry(filepath.Join(stateDir, sub), false); err != nil {
			return err
		}
	}
	return nil
}

// checkStateEntry applies checkPrivateDir's owner and mode rule (POSIX only) and
// then refuses an existing path that is not a directory. The type check follows a
// link, so it adds no refusal for a link to a directory; checkPrivateDir decides
// whether a link is allowed there. A path that cannot be stat'd is left to
// checkPrivateDir and to the mkdir that follows.
func checkStateEntry(path string, followSymlink bool) error {
	if err := checkPrivateDir(path, followSymlink); err != nil {
		return err
	}
	if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
		return fmt.Errorf("%s is not a directory; agy-mcp creates it as a directory: remove it, or set %s to another directory", path, config.EnvStateDir)
	}
	return nil
}

// EnsurePrivateStateDir creates the state root, jobs/ and locks/ with mode 0700
// when they are missing, then verifies the whole layout with VerifyStateDir.
// Creating first means an absent root cannot be created by someone else between
// the check and the first job. The server calls it once at startup.
func EnsurePrivateStateDir(stateDir string) error {
	// Creating jobs/ and locks/ creates the root too, at the same mode.
	for _, dir := range []string{
		filepath.Join(stateDir, jobstore.JobsDir),
		filepath.Join(stateDir, locksDir),
	} {
		if err := jobstore.MkdirAllDurable(dir, 0o700); err != nil {
			return fmt.Errorf("create state directory %s: %w%s", dir, err, stateDirHint)
		}
	}
	return VerifyStateDir(stateDir)
}

// VerifyJobDir checks a job directory, the jobs/ directory above it and the state
// root above that, before a supervisor runs the agy path in the job's meta.json.
// It exists for the run-job subcommand, which does not start a Manager.
func VerifyJobDir(jobDir string) error {
	// Absolute, so a relative job dir still names its real parents. If the working
	// directory cannot be read the path is checked as given.
	if abs, err := filepath.Abs(jobDir); err == nil {
		jobDir = abs
	}
	jobsPath := filepath.Dir(jobDir)
	if err := checkPrivateDir(jobDir, false); err != nil {
		return err
	}
	if err := checkPrivateDir(jobsPath, false); err != nil {
		return err
	}
	return checkPrivateDir(filepath.Dir(jobsPath), true)
}
