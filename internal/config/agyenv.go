package config

import (
	"runtime"
	"strings"
)

// ownEnvPrefix starts the name of every environment variable agy-mcp reads for
// its own settings (the Env* constants above and the few read beside them).
const ownEnvPrefix = "AGY_MCP_"

// AgyEnv returns environ without agy-mcp's own settings, for use as the
// environment of an agy process. agy and anything it starts (hooks, MCP
// servers, wrappers) must not inherit agy-mcp's configuration, the HTTP bearer
// token included. Everything else passes through unchanged and in order, since
// agy's sign-in depends on the rest of the environment.
//
// The result is never nil, even when empty: a nil exec.Cmd.Env makes the child
// inherit the whole parent environment, which would undo the filter. Windows
// environment names are case-insensitive, so the match folds case there.
func AgyEnv(environ []string) []string {
	return withoutPrefix(environ, ownEnvPrefix, runtime.GOOS == "windows")
}

// withoutPrefix drops every entry whose name starts with prefix. foldCase makes
// the comparison case-insensitive.
func withoutPrefix(environ []string, prefix string, foldCase bool) []string {
	out := make([]string, 0, len(environ))
	for _, e := range environ {
		if len(e) >= len(prefix) {
			head := e[:len(prefix)]
			if (foldCase && strings.EqualFold(head, prefix)) || (!foldCase && head == prefix) {
				continue
			}
		}
		out = append(out, e)
	}
	return out
}
