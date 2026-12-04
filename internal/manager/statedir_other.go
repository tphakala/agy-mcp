//go:build !unix

package manager

// checkPrivateDir is a no-op: Windows access control is not mode bits, so there
// is no owner or permission rule to check.
func checkPrivateDir(string, bool) error { return nil }
