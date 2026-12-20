# Upgrading

## From v2.13 and earlier v2 releases

Restart the agy-mcp server after replacing the binary, so clients pick up the new tool descriptions. Running and finished jobs from the older version are still read.

- **The state directory must be private (POSIX).** The server refuses to start, and no job is started, when the state directory or its `jobs/` or `locks/` is writable by group or others, has another owner, or when `jobs/` or `locks/` is a symbolic link. The default directory passes. If you set `AGY_MCP_STATE_DIR` to a directory you created yourself, run `agy-mcp doctor` to check it; the error names the fix, usually `chmod 700 <dir>`. See [State directory](setup.md#state-directory).
- **agy no longer sees `AGY_MCP_*` variables.** Hooks, MCP servers and wrapper scripts that agy starts cannot read them. Every other variable is still passed on.
- **An agy that starts and then exits 127 is reported as `agy_error`.** `spawn_failed` now means only that agy could not be started.
- **`..` after a symbolic link in `cwd` is resolved as the OS does.** A path such as `link/..` now means the parent of the link's target.
- **A server in stdio mode exits 0, not 1, on SIGINT or SIGTERM.**

## From v2.1 and earlier v2 releases

`list_models` used to return each `agy models` row whole in `models`, as a tab-joined `id<TAB>label` string that agy does not accept as a model ([#135](https://github.com/tphakala/agy-mcp/issues/135)). It now returns the id alone and pairs each id with its display label in the new `model_details` field.

No type on the wire changed, only the values. A client that renders `models` to a human now shows a slug and should read `model_details[].label` instead, and one that split each entry on the tab will find nothing to split. A stored old value passed back as `model` still works: the server reduces a whole row to its id before running it.

## From v1

v2 requires agy 1.1.15 and drives it through `--output-format stream-json`. The upgrade is safe to do in place, but stop the server first.

### Stop the server before replacing the binary

The supervisor is the same `agy-mcp` binary re-executed as `agy-mcp run-job <dir>`, so replacing it under a live v1 server pairs an old manager with a new supervisor. The supervisor detects that case and asks agy for the event stream anyway, so no result is lost. But a v1 manager and a v2 process sharing one `AGY_MCP_STATE_DIR` briefly disagree about cross-process locking, and a v1 run's conversation id can be misattributed in that window.

### Existing jobs keep working

A job directory written by v1 loads cleanly (the two removed `meta.json` fields are simply ignored) and its result is still reported in full. Until those jobs age out of the 24h TTL, a v1 fresh run may report no `conversation_id`: v1 recovered it by diffing agy's conversation cache, and v2 has no such path. Recover the thread with `list_sessions` if you need it. Cancelled and interrupted v1 jobs behave as before; only the id is affected.

### Behavior changes to check your client against

- `agy_run` blocks up to 2s waiting for agy to name the conversation, instead of returning instantly.
- Fresh runs in the same directory no longer conflict. Anything that relied on that conflict error as a mutex now gets real concurrency, and concurrent runs edit one working tree.
- `list_models` is refused on an agy older than 1.1.15, even though `agy models` itself would work there.
