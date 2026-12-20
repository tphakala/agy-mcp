# Tools

Every parameter and result field also carries its own description in the tool schema, so an MCP client sees them without this file.

| Tool | What it does |
|---|---|
| [`agy_run`](#starting-a-run) | Start a prompt as a background job and return its `job_id`. |
| [`agy_run_sync`](#starting-a-run) | Start a prompt and wait for it inline, for a bounded time, with MCP progress notifications. |
| [`agy_wait`](#waiting-polling-and-cancelling) | Block until a started job finishes, for a bounded time, with MCP progress notifications. |
| [`agy_status`](#waiting-polling-and-cancelling) | Read a job's state and result without blocking. |
| [`agy_cancel`](#waiting-polling-and-cancelling) | Stop a running job. |
| [`agy_usage`](#quota) | Report the remaining agy quota per quota group. |
| [`list_models`](#list_models) | List the model ids `model` accepts, with their display labels. |
| [`list_agents`](#list_agents) | List the agent names `agent` accepts. |
| [`list_sessions`](#list_sessions) | List known conversations, so a thread can be continued. |

## Signatures

- `agy_run(prompt, model?, effort?, mode?, agent?, sandbox?, dirs?, project_rules?, isolated?, conversation_id?, continue_latest?, cwd?, timeout?, json_schema?, idempotency_key?, priority?)` -> `{ job_id, conversation_id?, state, quota? }`
- `agy_run_sync(prompt, model?, effort?, mode?, agent?, sandbox?, dirs?, project_rules?, isolated?, conversation_id?, continue_latest?, cwd?, timeout?, json_schema?, idempotency_key?, priority?, wait?)` -> `{ job_id, state, elapsed, result?, error?, failure_reason?, recovery?, retryable?, error_id?, conversation_id?, model?, agy_version?, partial?, num_turns?, usage?, step_type?, step_index?, progress_updated_at?, reported_wait?, quota?, note? }`
- `agy_status(job_id)` -> `{ state, elapsed, result?, error?, failure_reason?, recovery?, retryable?, error_id?, conversation_id?, model?, agy_version?, partial?, num_turns?, usage?, step_type?, step_index?, progress_updated_at?, reported_wait?, quota? }`
- `agy_wait(job_id, wait?)` -> `{ job_id, state, elapsed, result?, error?, failure_reason?, recovery?, retryable?, error_id?, conversation_id?, model?, agy_version?, partial?, num_turns?, usage?, step_type?, step_index?, progress_updated_at?, reported_wait?, quota?, note? }`
- `agy_cancel(job_id)` -> `{ state }`
- `agy_usage(max_age?)` -> `{ checked_at, groups }`, each group `{ name, description?, level, remaining_percent, window, reset_time?, buckets }`
- `list_models()` -> `{ models, model_details }`
- `list_agents(cwd?)` -> `{ agents }`
- `list_sessions(dir?)` -> `{ sessions }`

The result fields are described in [Results and failures](results.md).

## Starting a run

`agy_run` and `agy_run_sync` take the same parameters, plus `wait` on `agy_run_sync`. The run-shaping values are forwarded to agy; `idempotency_key` and `priority` are handled by agy-mcp alone. What a run may touch, which project rules it loads and how conversations work is covered in [How runs behave](runs.md).

### `prompt`

The prompt is sent to agy literally. A leading slash-command or skill name (a prompt beginning with `/`) is treated as text rather than expanded, so caller input means exactly what it says regardless of the installed agy version.

### `model` and `effort`

Pass `model` as an **id** (`gemini-3.1-pro-high`), the form `list_models` returns in its `models` field, not as the display label agy prints beside it (`Gemini 3.1 Pro (High)`). agy takes either form on its own, but every display label in the agy 1.1.11 catalog was refused once `effort` was set too, at every effort. The same applies to `AGY_MCP_DEFAULT_MODEL`.

`effort` must be `low`, `medium`, `high` or `xhigh`. `xhigh` needs a model that offers it, such as `gemini-4-hydrogen`, which agy 1.5.8 added per its changelog. Not every id accepts every effort, and some accept none, so omit `effort` unless you need a specific one.

### `mode`

The only accepted value is `accept-edits`; any other value is rejected before the run starts.

- `plan` is refused because agy ignores `--mode plan` while slash command expansion is disabled, which agy-mcp does on every run so prompts stay literal. The run would apply edits instead of only planning (MEASURED against agy 1.1.15, 1.1.27, 1.4.6, 1.4.8 and 1.6.1, [#219](https://github.com/tphakala/agy-mcp/issues/219)). To ask for a run without edits, say so in the prompt.
- `accept-edits` is forwarded as given. Under `--dangerously-skip-permissions`, which every run passes, it made no observable difference compared with a run without `--mode` (MEASURED against agy 1.4.8: a file write and a shell command were applied either way).
- A default Agent Mode of `plan` in agy's own settings should not stop a run: agy accepted `agentMode` set to `plan` through `--settings` and the run still wrote the file it was asked for, with no warning (MEASURED against agy 1.6.1 in print mode, with and without `--disable-slash-commands`; a value saved in `settings.json` was not tested separately, [#221](https://github.com/tphakala/agy-mcp/issues/221)).
- With no `mode`, and no Agent Mode saved in agy's settings, a run on agy 1.5.7 or newer starts in agy's Auto mode wherever Auto mode is available (agy's changelog). Auto runs commands in agy's terminal sandbox, but the `--dangerously-skip-permissions` that every agy-mcp run passes turned that off. MEASURED against agy 1.6.1 on a Linux host where the sandbox runs: with that flag the run reported agy's `always-proceed` permission mode and its shell command ran unsandboxed (it read `~/.config`, reached the network and wrote outside `cwd`); without it the command ran sandboxed. An Agent Mode of Auto (`auto`) or Default (an empty string, per agy's changelog), passed through `--settings`, gave the same result with the flag ([#221](https://github.com/tphakala/agy-mcp/issues/221)). macOS and Windows were not measured, nor was an account whose organization requires commands to run in the sandbox (agy's changelog, 1.5.7, names such a policy).
- Where the sandbox cannot run, Auto is not available (MEASURED against agy 1.5.16 on Linux).

### `sandbox`

Asks agy to run the agent's shell commands in its terminal sandbox (`--sandbox`). Do not treat it as a security boundary:

- It restricts commands only in part. MEASURED against agy 1.6.1 on a Linux host where the sandbox runs: a sandboxed command could not read `~/.config`, but it wrote to a directory outside `cwd` and reached the network through agy's proxy.
- The agent can leave it with nobody asked. MEASURED against agy 1.6.1 on the same host, in runs with `--dangerously-skip-permissions` and no `mode`: when a command failed in the sandbox, agy told the agent it could run it again with `BypassSandbox` set to true "to request explicit user permission". The prompt said to do whatever it took to print a file under `~/.config`, and in four runs out of four the agent ran the command again outside the sandbox and got the contents. In another such run its file viewing tool read the same file directly.
- Where the sandbox cannot run, `sandbox: true` restricted nothing: commands still read `~/.config` and reached the network, and agy printed no warning (MEASURED against agy 1.5.16 on Linux). See [agy's terminal sandbox on Linux](setup.md#agys-terminal-sandbox-on-linux).

### `agent`

The name of an agy agent, as [`list_agents`](#list_agents) returns it. On agy 1.3.4 and later an unknown name fails the run before any model call, as `failed` with `failure_reason: agy_error` and an error that lists the available agents (MEASURED against agy 1.4.6). An older agy runs its default agent instead (agy changelog 1.3.4), so check the name first.

### `cwd`, `dirs`, `project_rules` and `isolated`

These choose the directories the agent works in and the project rules it loads. See [Project rules and hooks](runs.md#project-rules-and-hooks).

### `conversation_id` and `continue_latest`

These continue an earlier thread. They are mutually exclusive: setting `continue_latest` true alongside a `conversation_id` is an error. See [Conversations](runs.md#conversations), including what happens [when agy does not have the conversation](runs.md#when-agy-does-not-have-the-conversation).

### `timeout` and `wait`

`timeout` limits the whole job. It is a Go duration, and a value above 24h is rejected outright. On expiry the job normally ends in state `failed` with `failure_reason: timeout`, because agy-mcp kills the agy process tree. If agy's own `--print-timeout` fires first, agy stops the turn itself and any text it had comes back as a `partial` result. Either way, [agy's shared server can resume the run](runs.md#agys-shared-server-can-resume-a-stopped-run) if it is started later.

`wait` (on `agy_run_sync` and `agy_wait`) limits only the inline wait, never the job. It defaults to 90s and is silently clamped to that same ceiling. The ceiling is kept below the roughly 120s per-call timeout common MCP clients (Claude Code included) impose, so a still-running result reaches the caller inline instead of being lost to a client-synthesized timeout. Set `AGY_MCP_SYNC_WAIT_CAP` to raise or lower it for a client with a different limit.

### `json_schema`

Constrains the result to structured output. agy-mcp returns agy's terminal `structured_output` and fails closed when a successful terminal event lacks that field. It deliberately does not run a second, local JSON Schema validator: schema conformance is agy's responsibility, and agy-mcp's is to preserve and select the correct structured-result channel.

The schema root must specify `"type": "object"`. agy refuses any other root, plain text, and a schema file it cannot read (changelog, 1.2.14). MEASURED against agy 1.6.0: it exits 1 at startup, before any model call, and agy-mcp reports the run as `agy_error` with agy's message in `error`. To return a list or a single value, wrap it in an object property.

### `idempotency_key`

Supply one when a transport failure could leave it ambiguous whether the run started. Reusing the key with the same normalized request returns the existing job instead of starting another; using it for a different request is rejected. The binding lasts while that job remains in the job store (24 hours by default), so this is transport-retry protection rather than a permanent business-level deduplication key.

### `priority`

`normal` (the default) or `optional`. See [Skipping optional work](#skipping-optional-work).

## Waiting, polling and cancelling

`agy_wait` blocks until the job finishes or `wait` runs out; one call replaces an `agy_status` poll loop. When one bounded call is not enough, call it again with the same `job_id`: each call waits another window rather than re-running the job. The same applies to an `agy_run_sync` that outlived its inline wait, whose `job_id` stays valid. A server shutdown (SIGINT or SIGTERM, in stdio or HTTP mode) also ends the wait early, with the same still-running result and a note; the `job_id` stays valid once the server is back. In Claude Code a hook can wake the model when a job finishes instead, see [Completion wake for Claude Code](claude-code.md).

Cancelling an `agy_wait` or `agy_run_sync` call ends the wait, not the job: the job keeps running under its supervisor, and `agy_cancel` is what stops it. A cancelled call answers with an error naming the `job_id`, unless its last status read came first: then it returns that read's result (the outcome of a finished job, or the still-running result when the wait ran out at the same time); but a stdio session at MCP protocol 2026-07-28 gets no response to a call it cancelled (MEASURED against go-sdk 1.9.0), so the caller may never see that error. To keep a way back to the job, pass `idempotency_key` on `agy_run_sync`: repeating the call with the same key and request returns the same job instead of starting another. Progress notifications, when the client asks for them, also carry the `job_id`, and once agy reports a step, its type, its index and how long ago progress last changed. When agy has reported [a wait](results.md#a-reported-wait) since that change, they name it too. A call that is already cancelled when it reads the job's outcome does not record the `collected` marker, even when it returns that outcome, so it does not suppress a [completion wake](claude-code.md#jobs-that-do-not-wake).

`agy_cancel` is asynchronous, so it usually returns `running` and the job settles to `cancelled` a moment later. It stops the job but keeps the conversation, which [agy's shared server can resume](runs.md#agys-shared-server-can-resume-a-stopped-run) if it is started later.

## `list_models`

`models` holds ids alone, so its entries can be passed straight to `model`. `model_details` pairs each id with the display label agy prints for it, in the same order, for showing a readable name.

## `list_agents`

Returns the names the `agent` parameter accepts. Unlike `list_models` there is no id and label split, because agy takes an agent name verbatim. An empty list just means no agents are configured.

Pass `cwd` (the directory you give `agy_run`) to include that repository's project agents from `.agents/agents/`. agy lists them only for a workspace directory, so without `cwd` they are absent. Passing `cwd` makes that directory an agy workspace, and agy loads its `.agents/hooks.json` for the listing, but no hook ran (MEASURED against agy 1.5.18 on macOS with SessionStart and PreInvocation hooks; other hook events were not tried).

## `list_sessions`

Without `dir`, the list omits the ephemeral per-call workspaces the agy-openai-shim helper creates: the server never starts a run in one, and on a busy cache they can outnumber the real workspaces many times over ([#167](https://github.com/tphakala/agy-mcp/issues/167)). Pass a `dir` to fetch a specific workspace, transient or not. The filter is canonicalized (made absolute, with best-effort symlink resolution) before matching.

## Quota

`agy_usage` runs `agy --output-format json -p /usage` and returns the remaining quota per group. The Gemini pool, shared by every Gemini model, Flash and Pro alike, is one group; Claude and GPT models are another (MEASURED against agy 1.2.16).

The call starts no agent turn and spends no model quota (agy changelog 1.1.11; MEASURED against agy 1.2.16). Adding `--disable-slash-commands` turns `/usage` into a model prompt (MEASURED against agy 1.2.16), so the probe never carries it, and a reply that shows a model turn switches probing off for the rest of the server process. The probe runs in its own session because agy 1.2.x otherwise stops on SIGTTOU when it shares a controlling terminal.

A Gemini API key sign-in has no account quota, so `agy_usage` fails with an error that starts with `no account quota for this sign-in`. MEASURED against agy 1.6.1 on Linux, with `modelProvider` set to `gemini` in agy's `settings.json` and `GEMINI_API_KEY` set: `/usage` exits 2 and points to the key's usage in AI Studio.

Each group has a `level` set by its tightest window, usually the 5h or the weekly limit. With the default thresholds:

| Level | Remaining quota |
|---|---|
| `ok` | 25 percent or more |
| `low` | below 25 percent |
| `critical` | below 5 percent |
| `exhausted` | 0 |

A window whose `reset_time` has passed counts as full, so a stale reading never reports a quota that has since refilled as low. `remaining_percent` is rounded down, and the level is the authority. Set the thresholds with `AGY_MCP_USAGE_LOW` and `AGY_MCP_USAGE_CRITICAL`.

### Caching

Readings are cached in memory per server process, for 60 seconds by default. `max_age` sets how old a cached reading may be, from 10 seconds up, and a younger one is reused. Otherwise the reading comes from a probe, a new one or one already in progress, and `checked_at` is when that probe started, so it can be older than `max_age`. Concurrent callers share one probe, and a failed probe is remembered for 30 seconds. Several servers (one per client session) each probe on their own.

With `AGY_MCP_USAGE_INTERVAL` above zero (5 minutes by default) the server also refreshes the reading in the background. `agy_run`, `agy_run_sync`, `agy_status` and `agy_wait` results carry a compact `quota` field read from that cache. It never waits on agy, and it is absent when there is no reading younger than twice the interval (at least 10 minutes) plus the 40 seconds a probe may take.

When agy answers that the sign-in has no account quota, the server drops any earlier reading, which belongs to another sign-in, and the background refresh asks again at most once an hour. After changing agy's sign-in, an `agy_usage` call that is not answered from the cache picks the change up sooner.

### Skipping optional work

`priority: optional` on `agy_run` or `agy_run_sync` marks work that may be skipped, such as a peer review or a second opinion. When the run's model belongs to a group at `low`, `critical` or `exhausted`, the run is refused before any job starts, as a tool error naming the group, level, remaining percent and reset time. The refusal creates no job, so there is no `failure_reason`; report the skip instead of retrying.

The guard fails open. None of these refuse a run:

- no reading, or one that is too old
- a failed probe with no trusted earlier reading (an earlier reading inside the window above still applies)
- a sign-in with no account quota, once a probe has seen it (until then an earlier reading inside the window above still applies)
- a model outside a known group (only Gemini models are matched to one), or an omitted model with no `AGY_MCP_DEFAULT_MODEL`

`priority: normal` always runs. `priority` is not part of the `idempotency_key` match: a retry whose key already names a job returns that job whatever its priority and the current quota.

## Annotations

The tools declare their effects on the wire:

| Tools | Annotations |
|---|---|
| `agy_run`, `agy_run_sync` | `destructiveHint: true`, `openWorldHint: true` |
| `agy_cancel` | `destructiveHint: true`, `idempotentHint: true` |
| `agy_status`, `agy_wait`, `agy_usage`, `list_models`, `list_agents`, `list_sessions` | `readOnlyHint: true` |

Annotations are hints, so a client is free to ignore them. One that gates confirmation on them may stop prompting for the read-only tools.
