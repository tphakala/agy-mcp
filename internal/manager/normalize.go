package manager

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// normalizeCwd canonicalizes a working directory so the agy conversation-cache
// lookups, the spawned cmd.Dir, and the persisted meta all agree on one
// spelling. A trailing slash, a relative path, or a symlinked alias would
// otherwise miss a cache entry, so continue_latest would silently start a new
// conversation and a list_sessions directory filter would match nothing.
//
// The gate key is no longer among the consumers: fresh runs stopped being keyed
// by directory once the conversation id started arriving in agy's own stream, so
// keyFor reads only the conversation id.
//
// EvalSymlinks also aligns the key with the physical path agy records: the
// supervisor sets cmd.Dir to this value, so agy's own getcwd returns the
// symlink-resolved path and keys last_conversations.json by that.
//
// cwd is made absolute without cleaning (absUncleaned). Cleaning first would
// drop a ".." after a symlink lexically, while a POSIX kernel resolves it from
// the link's target, so the run would get a directory the caller never named
// (issue #275). resolveAsOpened then picks the reading the OS itself uses.
//
// A path the OS cannot open does not fail normalization. With no ".." element
// it keeps its cleaned absolute form, since cleaning cannot change which
// directory it names. With one it is returned as written, so the run fails on
// that path instead of starting in whatever directory its lexical form names.
func normalizeCwd(cwd string) (string, error) {
	if cwd == "" {
		// filepath.Abs("") resolves to the process working directory, which would
		// turn "no directory" into a confident claim about an unrelated one: a cache
		// lookup against the manager's own cwd, or a cmd.Dir the caller never asked
		// for. An empty cwd has no canonical form, so keep it empty and let each
		// consumer decide what to do with it. ListAgents relies on this: an omitted
		// cwd stays empty, so the listing adds no workspace and keeps the server's
		// working directory.
		return "", nil
	}
	abs, err := absUncleaned(cwd)
	if err != nil {
		return "", err
	}
	if resolved, err := resolveAsOpened(abs); err == nil {
		return resolved, nil
	}
	if hasDotDot(abs) {
		return abs, nil
	}
	return filepath.Clean(abs), nil
}

// resolveAsOpened returns the symlink-resolved form of the directory the OS opens
// for abs, an absolute path that may still hold a ".." after a symbolic link.
// Both the as-written and the cleaned reading are resolved, and the result is the
// one os.Stat agrees is the directory abs opens as written. That covers an OS
// whose path normalization collapses ".." lexically without a platform branch.
// Microsoft documents that Win32 path normalization removes a ".." together with
// the segment before it ("File path formats on Windows systems", Evaluate
// relative components); that page does not say whether this happens before a
// symbolic link is resolved, and it is NOT MEASURED here.
//
// A path the OS cannot open returns os.Stat's error, never the form of some other
// directory.
func resolveAsOpened(abs string) (string, error) {
	candidates := []string{abs}
	if lexical := filepath.Clean(abs); lexical != abs {
		candidates = append(candidates, lexical)
	}
	for _, p := range candidates {
		if resolved, err := filepath.EvalSymlinks(p); err == nil && sameDir(resolved, abs) {
			return resolved, nil
		}
	}
	_, err := os.Stat(abs)
	if err == nil {
		err = fmt.Errorf("cannot resolve the symbolic links in %s to the directory it opens", abs)
	}
	return "", err
}

// hasDotDot reports whether p has a ".." path element. The separator is
// normalized first because a backslash separates elements on Windows only.
func hasDotDot(p string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(p), "/"), "..")
}

// absUncleaned makes dir absolute without the lexical cleaning filepath.Abs and
// filepath.Join apply, so a ".." after a symbolic link survives for
// filepath.EvalSymlinks to resolve. A rooted or drive-relative Windows path
// (rootRelative) needs its volume's working directory, so it goes through
// filepath.Abs and is cleaned like before.
func absUncleaned(dir string) (string, error) {
	if filepath.IsAbs(dir) {
		return dir, nil
	}
	if dir != "" && rootRelative(dir) {
		return filepath.Abs(dir)
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return joinAsWritten(wd, dir), nil
}

// sameDir reports whether a and b both exist and name the same file.
func sameDir(a, b string) bool {
	ai, errA := os.Stat(a)
	bi, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ai, bi)
}

// dirsInclude reports whether any of dirs names cwd, an already normalized
// directory. A relative entry is resolved against cwd, the directory agy runs in,
// without cleaning, and each entry gets normalizeCwd's canonical form, so a
// trailing slash, a symlinked alias or a ".." after a link resolves as the OS
// resolves it. An entry must also be the same directory as cwd when the OS stats
// it as written, which is what lets an entry that differs from cwd only in
// letter case count as cwd, but only where the filesystem itself says they are
// one directory. A rooted or volume-relative entry (see rootRelative) never
// counts. Whenever the checks
// disagree, or cwd cannot be stat'ed, the entry does not count: agy then gets
// cwd as well as the entry, and a duplicate --add-dir was MEASURED harmless on
// agy 1.2.9 and 1.4.8 (macOS; Windows not measured, issue #192), while dropping cwd would lose the project's rule files on
// agy that needs --add-dir to load them.
func dirsInclude(dirs []string, cwd string) bool {
	if cwd == "" {
		return false
	}
	var cwdInfo os.FileInfo // stat'ed on the first entry that passes the canonical-form check
	for _, d := range dirs {
		if d == "" {
			// An empty entry resolves to cwd itself, so it would count as a match
			// and drop the implicit workspace while naming no directory.
			continue
		}
		if rootRelative(d) {
			continue
		}
		asWritten := d
		if !filepath.IsAbs(d) {
			// Joined by hand, not with filepath.Join, so ".." is left for the OS.
			asWritten = joinAsWritten(cwd, d)
		}
		n, err := normalizeCwd(asWritten)
		if err != nil || (n != cwd && !strings.EqualFold(n, cwd)) {
			continue
		}
		if cwdInfo == nil {
			if cwdInfo, err = os.Stat(cwd); err != nil {
				return false
			}
		}
		if info, err := os.Stat(asWritten); err == nil && os.SameFile(info, cwdInfo) {
			return true
		}
	}
	return false
}

// joinAsWritten appends d to cwd with one separator and no cleaning, so ".." is
// left for the OS to resolve. A cwd that already ends in a separator (a
// filesystem root) gets none added, which would give "//dir". cwd must be
// non-empty.
func joinAsWritten(cwd, d string) string {
	if os.IsPathSeparator(cwd[len(cwd)-1]) {
		return cwd + d
	}
	return cwd + string(filepath.Separator) + d
}

// rootRelative reports whether d is neither absolute nor relative to cwd: a
// rooted path without a volume (`\x`) or one with a volume but no root
// (`C:repo`). These are Windows-only shapes; agy would resolve them against a
// drive root or a drive's current directory, which is not measured, so they
// never stand in for cwd (issue #192). On POSIX it is always false. d must be
// non-empty.
func rootRelative(d string) bool {
	return !filepath.IsAbs(d) && (filepath.VolumeName(d) != "" || os.IsPathSeparator(d[0]))
}
