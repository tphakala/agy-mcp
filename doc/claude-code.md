# Completion wake for Claude Code

Claude Code does not surface MCP server notifications to the model: progress notifications are UI-only, and no server-initiated push can wake the model when a job finishes. Without help, the model has to poll `agy_status` or block in `agy_wait` after `agy_run`.

agy-mcp ships a hook that turns job completion into a real wake. It builds on Claude Code's `asyncRewake` hook mechanism: a background PostToolUse hook that exits with code 2 wakes the model with the hook's stderr as a system reminder.

## Setup

Add to your Claude Code `settings.json`:

```json
{
  "hooks": {
    "PostToolUse": [
      {
        "matcher": "mcp__agy__agy_run(_sync)?",
        "hooks": [
          { "type": "command", "command": "agy-mcp hook-wait", "asyncRewake": true, "timeout": 3700 }
        ]
      }
    ]
  }
}
```

Three settings have to match your installation:

- **Server name.** The `agy` in `mcp__agy__agy_run(_sync)?` is the name you passed to `claude mcp add agy`. If you registered the server under a different name, change that segment of the matcher too.
- **State directory.** Claude Code runs hooks with your shell environment, not the MCP server entry's own env block. If the server is registered with a custom `AGY_MCP_STATE_DIR`, export the same value in the shell or pass it inline in the hook command. Otherwise hook-wait silently looks in the wrong state directory and never wakes.
- **Timeout.** The hook-level `timeout` (3700 above) must exceed hook-wait's own `-timeout` (1h by default) by more than the one-second marker grace plus a poll interval (a quarter of a second), because a job that finishes on the last poll spends both after the timeout. The 100 seconds of margin above is ample. If the outer `timeout` is equal or lower, Claude Code kills the hook first and the wake is lost.

## Behavior

After every `agy_run`, the hook waits in the background, off the session's critical path, for the job to finish. It then wakes Claude with a one-line message naming the `job_id` and final state, prompting the model to call `agy_status`. An `agy_run_sync` call that returned its result inline produces no wake; one that returned while the job was still running (its wait cap passed, or the server began shutting down) gets the same wake as `agy_run`.

### Jobs that do not wake

A finished job produces no wake when a tool has already returned its outcome to the session:

- `agy_wait` and `agy_status` record a `collected` marker in the job directory when they return a terminal state, and hook-wait exits 0 silently if it is present. The marker is written as the tool returns, so hook-wait allows up to one second for it to appear before waking. A call the client had already cancelled when the outcome was read does not record it. Otherwise it records that the tool returned the outcome, not that the client received it, so a call cancelled or lost after that point can still leave a finished job without a wake.
- `agy_cancel` records a separate `dismissed` marker when it asks a job to stop, and hook-wait honours it only if the job then ends `cancelled`. A job that finishes on its own before the stop lands still wakes. One narrow case follows: a job that had already produced its complete answer and then exits non-zero under the cancel signal still reads as `cancelled` (with that answer kept, see [`partial`](results.md#partial-results)), so it gets no wake either. Read a job you cancelled with `agy_status` before re-running it.

Every other finished job wakes, including a job nobody collected, a job cancelled without an `agy_cancel` request, and one whose wait overran while it was still running. The marker is per job, not per session, so a job collected by one session (or subagent) is not woken for in another.

### Subagents

When the PostToolUse payload names the calling subagent (`agent_type`), the wake message says the job was started by that subagent, so a parent session can tell it is not its own. Per Claude Code's hooks documentation the field is present only inside a subagent call. MEASURED against Claude Code 2.1.289: absent from a main-thread payload, `general-purpose` in a foreground or background subagent's payload, for both a Bash and an `mcp__agy__` tool call.

### Timeouts, interrupts and errors

- On timeout (default 1h, `-timeout` to change) the hook still wakes Claude, reporting the job as still running, so a long job is never silently lost.
- An externally interrupted wait (a SIGINT or SIGTERM delivered to hook-wait) also wakes, with a distinct "wait interrupted" message pointing at `agy_wait` and `agy_status`.
- On any internal error the hook exits 0 silently; it can never disrupt the tool call it observes.

## The wait subcommands

- `agy-mcp wait-job [-timeout 1h] <job_id>` blocks until the job is terminal and prints the final state word (`done`, `failed` or `cancelled`) to stdout. Exit codes: 0 terminal, 1 error, 2 usage, 3 timeout, 130 interrupted. It needs only the job state directory, not the agy binary, so it works in minimal environments and outside Claude Code.
- `agy-mcp hook-wait [-timeout 1h]` is the hook entrypoint described above. It reads the PostToolUse payload from stdin, so it is not useful to invoke by hand. It is a single self-contained binary call, with no shell wrapper or jq required, and works on Linux, macOS and Windows. The file-based wake is exercised by tests on all three platforms; the signal-interrupt wake (SIGINT/SIGTERM) is a POSIX behavior and is tested there.

### Interrupting a wait

On POSIX, both subcommands install their SIGINT/SIGTERM handler only after parsing flags, resolving the job state directory and building the wait manager (and hook-wait also reads its payload from stdin first). A signal sent immediately after launch can land before the handler exists and kill the process outright, losing the interrupt exit code.

A parent that intends to interrupt a wait can close that window by setting `AGY_MCP_WAIT_READY_FILE`. The subcommand creates that file the moment the handler is in place, so waiting for it to appear makes the signal deliverable. Leave it unset and nothing is written. Existence is the entire signal, so:

- The path must be absolute. A relative one resolves against each process's own working directory, and hook-wait runs from the session cwd.
- The path must be fresh and unique per invocation. A file left from an earlier run satisfies the wait immediately and hands back the race. An existing file is refused rather than overwritten, which protects the file, not the handshake.
- The parent still needs its own timeout, since both subcommands have exit paths that return before any handler is armed.
