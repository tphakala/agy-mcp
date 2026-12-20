# How runs behave

Every run is a job: agy-mcp starts a detached supervisor, which runs `agy -p --output-format stream-json` and writes its output to the job directory. The supervisor decodes the event stream as it arrives, and that is where the conversation id, the response text, the failure message and the token accounting all come from, so agy-mcp never has to infer any of them. A completed run's result and metadata are `fsync`'d, so they survive a client disconnect, a server restart or a crash. A run still in progress survives the server process exiting, but not a service manager stopping the server's whole process tree or control group, or its Job Object when that job forbids breakaway; see [Stopping the server](setup.md#stopping-the-server). Finished jobs are kept for 24 hours by default.

## A run can modify your files

agy is launched with `--dangerously-skip-permissions`, so the agent can read *and write* anywhere under `cwd` and under every directory passed in `dirs`, without prompting. Its shell commands are not confined to those directories: they also read `~/.config`, wrote outside `cwd` and reached the network, and [`sandbox: true`](tools.md#sandbox) stopped only some of that (MEASURED against agy 1.6.1 on Linux). For a review that must not touch the repository, say so explicitly in the prompt; this is a request to the agent, not a limit agy-mcp enforces.

## Writing a prompt that returns an answer

### Run verification in the foreground

A run should not launch a long background shell command (a build, a test suite, a typecheck) and then wait for it. In headless `-p` mode agy has no interactive loop to await one: after its agent goes idle it waits a bounded time for outstanding background tasks, then terminates any still running and exits. A command that outlives that wait never returns its output to the agent, and the run's answer is only progress narration. Have the agent run such verification in the foreground, or pass the results in the prompt.

How long agy waits depends on its version:

- Before agy 1.2.9 the wait was about 5 seconds.
- From 1.2.9 it lasts until the run's `--print-timeout` deadline (agy-mcp passes the job `timeout`), capped at 30 minutes per agy's changelog. A short background command now completes, but one that outlives the job's budget is still cut off. The flip side is that a background command that never exits on its own, such as one waiting on an interactive prompt, holds the whole job open for as long as that wait lasts (MEASURED against agy 1.6.0: a command stuck at a `y/n` prompt held the run until its deadline). A running job can then show [`reported_wait`](results.md#a-reported-wait).
- From 1.2.16, per agy's changelog, the agent also gets to respond to a background command that finishes after its first turn, where a headless run sometimes exited first, and a background command that crashes or is killed (out of memory, for example) reaches the agent with its exit code, such as 137, instead of stalling it.

agy-mcp reports such a run as `failed` with `failure_reason: background_aborted`, carrying the narration as a partial result, so a caller does not mistake it for a real answer. It detects the abort from agy's stderr, and on agy 1.5.0 and later also from the wording of its `ERROR` payload, because agy's own exit does not always show it:

- agy can still exit 0 cleanly after aborting a run this way (with a `SUCCESS` payload in the run MEASURED against agy 1.2.7).
- From agy 1.5.0 a background task still running at the `--print-timeout` deadline instead ends the run with exit 3 and an `ERROR` payload (MEASURED against agy 1.5.3). agy's own message, naming the terminated tasks, is then appended to `error`.

If agy-mcp's own hard kill lands before agy gets there, the run is reported with `failure_reason: timeout` instead.

A command that agy runs as a daemon task is not waited on: agy terminates it when the run ends, printing only `terminating N daemon task(s) on exit` (changelog, 1.2.9; MEASURED against agy 1.5.3: exit 0 with a `SUCCESS` payload). agy-mcp reports such a run as `done`, since agy cut no wait short, so the same foreground advice applies.

### Keep commands from waiting for input

Nobody can answer a prompt that a command shows during a run. agy gives its shell commands a terminal as standard input (MEASURED against agy 1.6.1), so a tool that asks only when it has a terminal does ask, and the run then waits as described above.

Many tools skip their prompts when `CI` is set. agy's shell commands inherit the environment agy-mcp passes on (MEASURED against agy 1.6.1), so setting it once in the MCP server's own environment covers every run:

```json
{
  "mcpServers": {
    "agy": {
      "command": "agy-mcp",
      "env": { "CI": "1" }
    }
  }
}
```

With npm 11.20.0, `npm exec` of a package that is not installed stops at `Ok to proceed? (y)` in a terminal, and with `CI=1` it installs the package and goes on. `npm_config_yes=true` does the same for npm alone.

agy-mcp does not set `CI` itself, because tools change more than their prompts under it: some refuse to update a lockfile or turn warnings into errors, for example. To avoid that, leave it unset and name the non-interactive flag in the prompt (`npx --yes`, `apt-get -y`), and give a run that may start such a command a short `timeout`.

### Keep the work in the parent run

A run should likewise avoid spawning an internal subagent to do the real work and then waiting for it. The subagent's output is not streamed on the parent run's stdout, so agy can finish and report a `SUCCESS` payload whose response is only the parent's progress narration ("waiting for the reviewer subagent to complete") while the actual result is lost.

Unlike the background-shell abort above, this leaves no distinguishing signal in agy's output. The parent's own token accounting counts the subagent's generation as ordinary output tokens, which is indistinguishable from a normal tool-heavy run that ends in a short answer, so agy-mcp cannot reclassify it without also downgrading genuine short answers.

Instruct the agent to write its findings directly rather than delegate, or continue the same `conversation_id` with that instruction to recover the answer on the next turn.

## Project rules and hooks

### Loaded by default

agy-mcp passes the run's `cwd` as an `--add-dir`, which makes it an agy workspace, so the project's `AGENTS.md` applies to the run, including one at the repository root when `cwd` is a subdirectory ([#188](https://github.com/tphakala/agy-mcp/issues/188)). The workspace's `.agents/hooks.json` hooks run too.

Each directory in `dirs` is passed as given and is a workspace in its own right, so a repository passed only in `dirs` also has its rules applied and its hooks run (MEASURED against agy 1.4.8).

### `project_rules: false` does not isolate a run

It only omits the implicit `--add-dir`, and whether that flag is needed depends on the agy version:

- MEASURED against agy 1.2.9 ([#188](https://github.com/tphakala/agy-mcp/issues/188)): in print mode, running agy inside `cwd` did not make it a workspace. No rules loaded without `--add-dir`, and agy's `/hooks` listing showed the hooks in the workspace's `.agents/hooks.json` as enabled only with it.
- MEASURED against agy 1.2.16 and 1.4.8: `cwd` is a workspace without `--add-dir`. Its `AGENTS.md` (including the repository root's, from a subdirectory) is applied and its hooks run, with or without the flag. Neither version has a flag that turns them off.
- MEASURED against agy 1.5.18 on macOS: with `cwd` in the repository, its rules and hooks loaded with and without `--add-dir`.

Which release changed this is not measured. Listing `cwd` in `dirs` makes it a workspace even with `project_rules: false`. Do not rely on this parameter to isolate a run from a repository you do not trust.

### `isolated: true` keeps them out

agy-mcp then runs agy in a fresh empty directory inside the job's own directory, with no `--add-dir`. The agent works from that directory and reads the repository's files by the absolute paths you name in the prompt.

- `cwd`, `dirs`, `project_rules` and `continue_latest` are refused together with `isolated`, and so is a `json_schema` given as a relative path: agy reads it from the directory it runs in, which here is always empty. Pass the schema inline or by absolute path.
- The repository's project agents are not available to the run.
- The directory is deleted with the job (24h by default), so a continuation starts in a new empty one. Continue the conversation by `conversation_id`.
- An empty directory inside a git work tree gets that repository's rules and hooks (MEASURED against agy 1.5.18 on macOS), so agy-mcp refuses an isolated run when its state directory is inside one. Point `AGY_MCP_STATE_DIR` outside any git work tree. `agy-mcp doctor` warns about this.

MEASURED against agy 1.5.18 on macOS, one run per shape: the repository's `AGENTS.md` and `.agents/hooks.json` hooks did not load, a file in the repository read by absolute path worked, and `conversation_id` continued a conversation from a different empty directory. MEASURED against agy 1.5.16: creating a new file in the repository by absolute path from an empty directory worked (overwriting an existing file outside the workspace was not measured). MEASURED against agy 1.5.31 on macOS: `SessionStart` and `PreInvocation` hooks in the `.agents/hooks.json` of a non-git parent or grandparent of the empty directory did not run, while the same hooks in the directory itself did, and agy reads a relative `json_schema` path from the directory it runs in. Other platforms and older agy were not measured in this shape.

## Conversations

Continuation uses agy's own durable conversation store (`--conversation <id>`), so threads survive across calls without keeping a process warm. A follow-up turn returns only the new turn's response and echoes the same conversation id, with `num_turns` incremented (verified against agy 1.1.10).

### When the id is known

agy names the conversation in the `init` event of its stream, about a second after the process starts. `agy_run` waits briefly (up to 2s) for it, so a fresh run normally returns a real `conversation_id`. If the wait expires, or the server begins shutting down during it, the field comes back empty and `agy_status` supplies it moments later; either way the thread can be continued.

`agy_run_sync` does not add that wait, which keeps its `wait` cap honest: it takes the id from the status it is already polling. A `wait` shorter than agy's init latency therefore returns an empty `conversation_id`, which `agy_status` supplies.

### When agy does not have the conversation

From agy 1.5.20 a run that asks for a conversation agy does not have fails; an older agy starts a new conversation instead (agy changelog). MEASURED against agy 1.6.0 on Linux, it exits 1 with `conversation "<id>" not found`. agy-mcp reports `failure_reason: agy_error`, and `recovery` says to start a fresh run with neither `conversation_id` nor `continue_latest` and to restate the context.

`continue_latest` can fail the same way, because it takes the id from agy's cache of the latest conversation per directory. `agy conversations clean <id>` deletes a conversation but leaves its id in that cache, so `continue_latest` in that directory fails until one fresh run there replaces the entry (MEASURED against agy 1.6.0 on Linux). `list_sessions` reads the same cache, so it can list the deleted id until then.

### Concurrency

**Fresh runs are not serialized.** Any number of them can run in one directory at the same time, bounded only by the global concurrency cap. They share one working tree, so concurrent runs that edit files edit the same ones.

**A conversation is serialized.** Two runs continuing the same `conversation_id` cannot overlap, because concurrent agy sessions on one conversation trigger a known session-lock hang in agy itself. The second is refused with a conflict error rather than queued. The gate is rebuilt at startup from jobs whose supervisor outlived a server restart, so it holds across restarts.

This also holds across separate agy-mcp processes, which matters in stdio mode, where each MCP client session spawns its own process sharing one `AGY_MCP_STATE_DIR`. A per-conversation advisory lock on a file under `<state-dir>/locks/` (`flock` on Linux and macOS, `LockFileEx` on Windows) stops two sibling sessions from continuing the same conversation at once. Lock files are left in place by design (unlinking a locked file races), so `locks/` keeps one empty file per conversation ever locked.

The global concurrency cap, by contrast, is enforced per process: with N client sessions each capped at the configured limit, up to N times that many runs can be in flight.

Two caveats apply to continuations only. Fresh runs take no lock and are unaffected.

- On Linux and macOS, `AGY_MCP_STATE_DIR` must live on a local filesystem that supports `flock` (not NFS, where `flock` may be a no-op or fail). A continuation is refused rather than started if the lock cannot be taken, so cross-process exclusion can never silently lapse.
- While the server process is down for a restart, there is a brief window before it re-takes the locks for jobs whose supervisor outlived it. A sibling process that continues the same conversation in that window is not blocked. The in-process gate is always restored at startup, so the gap is limited to the restart window itself.

### agy's shared server can resume a stopped run

`agy_cancel` and a timeout end the agy process, but the conversation stays in agy's store. agy 1.6.0 added a shared server, off by default (agy changelog), which resumes interrupted conversations when it starts. MEASURED against agy 1.6.0 on Linux: `agy server start`, and `agy agentview`, which starts that server itself, resumed interrupted headless runs and ran their shell commands again. That covered runs stopped by `agy_cancel`, by agy-mcp's timeout, by agy's own `--print-timeout` and by `SIGKILL`. The server keeps running after `agentview` exits, until `agy server stop`.

agy-mcp has no control over this: the resumed work runs outside the job, whose state stays `cancelled` or `failed`.

To make sure a stopped run stays stopped, delete its conversation on the host with `agy conversations clean <conversation_id>`; no conversation deleted that way was resumed in those measurements. The price is the thread: the conversation [can no longer be continued](#when-agy-does-not-have-the-conversation), so do this only for work you do not want to carry on.

## Slow startup

Every job spawns a fresh agy process, which launches whatever MCP servers are configured in agy's own `mcp_config.json`. Peer-review and automation runs usually do not need those servers, and a slow or hanging one adds latency to every job. agy 1.0.7 and newer bound this with a per-server launch `timeout` (set `-1` to disable it). If startup is slow, give the unneeded servers a `timeout` there, or point agy at a trimmed config.
