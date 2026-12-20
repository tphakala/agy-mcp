# Results and failures

`agy_run_sync`, `agy_wait` and `agy_status` report a job with the same fields.

| Field | Meaning |
|---|---|
| `state` | `running`, `done`, `failed` or `cancelled`. |
| `elapsed` | Wall-clock time the job has run, frozen once it finishes. |
| `result` | The agent's output. Also set on `failed` and `cancelled` jobs when any text could be recovered. |
| `partial` | True when `result` is not the verified final answer. See [Partial results](#partial-results). |
| `error` | Why the job failed. |
| `failure_reason` | The cause as a stable category. See [Failure reasons](#failure-reasons). |
| `recovery` | What to do about a run that ended with no text. See [Recovery notes](#recovery-notes). |
| `retryable`, `error_id` | agy's own verdict on the failure. See [agy's error verdict](#agys-error-verdict). |
| `conversation_id` | Pass it back to continue the thread. |
| `model` | The model id agy-mcp resolved for the run (the one you passed, or `AGY_MCP_DEFAULT_MODEL`, reduced to its id). Absent when no model was pinned and agy ran on its own default. |
| `agy_version` | The agy version agy-mcp checked when it started the job (major.minor.patch). Read at job start, not when agy runs, so an agy replaced in that moment is not reflected. Absent for jobs started by an older agy-mcp. |
| `num_turns`, `usage` | agy's turn count (one per prompt, however many steps the run takes) and token accounting (`input_tokens`, `output_tokens`, `thinking_tokens`, `cache_read_tokens`, `total_tokens`), present once a run reports a terminal result. agy reports them for the whole conversation, so a run that continues a conversation includes the earlier turns (measured for `num_turns`, `input_tokens` and `total_tokens` against agy 1.5.31). |
| `step_type` | The type of the last step agy reported; read it as progress only while `state` is `running`. agy reports no step after a background command until that command ends (MEASURED against agy 1.6.0), so `step_type` and `step_index` can stay on the command while the agent works on something else. |
| `step_index` | agy's index for the last step it reported, absent until agy reports its first step. It is agy's numbering, not a count. A value that changes between polls shows the run moved on; like `step_type`, read it as progress only while `state` is `running`. |
| `progress_updated_at` | When agy-mcp last recorded a change in the run's progress (RFC3339 UTC): agy naming the conversation, or the step index or type changing. Before agy reports anything it is the time the run started. It stays the same for as long as one step lasts, so an unchanged value alone does not mean the run is stuck. Kept on a finished job. |
| `reported_wait` | What agy reported that it is waiting for, when the run has recorded no new step since that report. Present only while `state` is `running`. See [A reported wait](#a-reported-wait). |
| `quota` | The last quota reading per group. See [Quota](tools.md#quota). |
| `note` | Set when the inline wait ended before the job did (the wait ran out, or the server began shutting down), with how to collect it. |

## A reported wait

`reported_wait` is `background_tasks` when agy reported, on its stderr, that its agent was idle and that it was waiting for background tasks (the notice's wording is MEASURED against agy 1.6.0). Treat a value you do not recognize as some other wait.

It says what agy last reported, not that something is wrong:

- A healthy run that waits for a build reports the same (MEASURED against agy 1.6.0 with a command that ended on its own). A command stuck at a prompt looks no different, so compare `progress_updated_at` with how long the command should take.
- The agent may have resumed since, to work on the result of one of several background tasks, without agy showing it (see `step_type` above).
- Absent does not mean that nothing is being waited for. A second wait in the same run was not reported (MEASURED against agy 1.6.0), and neither is any wait of a job whose supervisor predates this field.

## Partial results

A run that ends badly still hands back whatever text could be recovered, so read `result` on `failed` and `cancelled` jobs too rather than discarding it. `partial` says whether to trust it as the final answer. It follows from where the text came from, and from agy's stderr notices and payload signals, rather than from the state.

`partial` is true when:

- The text was reconstructed from the streamed events. This happens when agy never reported a terminal result (a clean exit whose final event never arrived, a cancel, a timeout, a supervisor that died mid-stream), and when agy did report one but the authoritative result channel was empty.
- agy reported a terminal result that was not a success. The text is only what the run had produced by the time it stopped.
- agy marked the result a success, but its stderr shows it ended the run early: its own `--print-timeout` expired mid-turn, or it killed outstanding background tasks. A response agy wrote when its `--print-timeout` expired is flagged even after a hard kill.
- The payload carries a `finished_reason` (agy 1.4.11 and newer, its own statement that the turn ended early, for example `print_timeout`) or non-empty `denied_actions` (tool actions refused under its permission policy).

Otherwise the authoritative channel of a successful result is complete: `response` for an ordinary run, and only `structured_output` for a `json_schema` run. When a `json_schema` run is missing its structured result, a retained `response` is diagnostic and partial.

An authoritative result stays non-partial even if the process is then cancelled or killed, with two exceptions: a timed-out run whose stderr shows agy's own `--print-timeout` had already expired, and a job recovered from its result after its supervisor died whose stderr shows agy ended the run early.

## Failure reasons

`failure_reason` classifies a `failed` job into one stable, machine-readable category, so a caller can branch on the cause without scraping `error`. It is present only when `state` is `failed`. The set is closed, so treat any value you do not recognize as `unknown`.

| Reason | Meaning |
|---|---|
| `quota_exhausted` | agy hit a provider quota, rate-limit or AI credits wall. Transient unless agy reports it with `retryable` false: wait for the reset, then retry. |
| `timeout` | The run outlived its timeout: agy-mcp killed it, or agy's own `--print-timeout` expired mid-turn and agy returned only what it had, possibly nothing. |
| `spawn_failed` | agy could not be started. `error` says why, for example a `cwd` that does not exist, or a prompt too long to pass as one command-line argument (128 KiB or more on Linux with 4 KiB pages). |
| `agy_error` | agy itself reported an error, exited non-zero, refused a tool action under its permission policy, or returned an indeterminate result. |
| `interrupted` | The job process vanished without writing a result. |
| `background_aborted` | agy ended the run itself and its output shows it went idle with outstanding background shell tasks and killed them, so the response is only progress narration. Re-run with any verification [in the foreground](runs.md#run-verification-in-the-foreground). |
| `unknown` | A failure fitting none of the above, for example its output could not be read. |

For `background_aborted`, agy ending the run itself means a clean exit, a job recovered from its result after its supervisor died, or, from agy 1.5.0, its own `--print-timeout` expiring while it waited on the tasks.

For `quota_exhausted`, `error` keeps agy's message, including the reset window when agy gives one. agy-mcp does not parse it out; `agy_usage` reports quota reset times.

## Recovery notes

When a `failed` or `cancelled` run produced no text at all but still named a conversation, `recovery` usually carries a short note on continuing that conversation instead of restating the task. The exceptions:

| Failure | `recovery` |
|---|---|
| `background_aborted` | None. Carrying on with the same task would launch the same background command again; `error` says to re-run with the verification in the foreground. |
| Refused tool actions (`denied_actions`) | None. `error` names the refused actions and advises adjusting the prompt or permission policy. |
| `quota_exhausted` | Wait for the reset and then retry, reusing `conversation_id` when one was named. Given even without a conversation. |
| agy is not signed in, or its sign-in expired | A person must [sign agy in](setup.md#sign-in) on the host running agy-mcp. Given even without a conversation; `failure_reason` stays `agy_error`. |
| `spawn_failed` | Fix the cause named in `error` first, then send the prompt again in a fresh run with `conversation_id`, since agy never received it. |
| agy [does not have the conversation](runs.md#when-agy-does-not-have-the-conversation) | Start a fresh run with neither `conversation_id` nor `continue_latest`, and restate the context. Given once agy has reported it, whatever the `failure_reason`, also for a cancelled run. |

When `retryable` is `false`, the note instead says to fix the cause rather than continue the conversation, except that:

- a sign-in note and an unknown-conversation note keep their own advice
- any other `timeout` keeps the `conversation_id` advice
- a `quota_exhausted` note keeps its wait-for-reset advice without `conversation_id`, and adds that the cause may need fixing first when `error` names no reset time

When no step was recorded for the run (`step_index` is absent), the conversation may not hold the prompt. A note that would continue the conversation, the transient `quota_exhausted` and sign-in ones included, then says to deal with the cause and send the prompt again with `conversation_id`. MEASURED against agy 1.6.1 on Linux: in every run measured, the conversation held the prompt exactly when agy had reported a step. Runs with an unrecognized model, an unknown agent, a refused `json_schema` or no sign-in, and runs stopped right after agy named the conversation, ended without one. A quota wall was not measured.

## agy's error verdict

`retryable` and `error_id` come from the structured `AGY_ERROR:` line agy writes to stderr when it fails a request (MEASURED against agy 1.2.9, 1.3.1 and 1.5.3 for a model not available in the account's region: exit 3, `retryable: false`; [#183](https://github.com/tphakala/agy-mcp/issues/183)). They are present only on `failed` jobs whose stderr carried a well-formed line. Absent means agy gave no verdict, not that the failure is permanent.

- An expired `--print-timeout` also carries `retryable: false` (MEASURED against agy 1.5.3: exit 3). It is reported as `failure_reason: timeout`, whose `recovery` keeps the `conversation_id` advice, or as `background_aborted` when it cut a background-task wait short.
- An unrecognized model name is a local error with no `AGY_ERROR:` line (MEASURED against agy 1.5.3: exit 1), so it gets no `retryable`.
- When the line's canonical status is `RESOURCE_EXHAUSTED`, the job is reported as `quota_exhausted`, even if the message wording is not recognized and even when agy's `finished_reason` names its own print timeout. The canonical status is the status word that heads the line's `short_error` as `STATUS (code N):`, or else its own `status` key. This follows agy's status naming and has not been checked against a captured quota error.

agy's raw `short_error` text carries the cloud project and region, so it is not copied into these fields. `error` falls back to the stderr tail on a non-zero exit whose payload gave no message, and a `spawn_failed` error ends with the same tail, where agy-mcp records why agy did not start. In that tail:

- each line that starts with `AGY_ERROR:` is reduced to the status word that heads its `short_error`, for example `AGY_ERROR: NOT_FOUND (code 404)`, or left out when there is none or it cannot be read
- any sign-in OAuth URL line following agy's `Authentication required. Please visit the URL to log in:` prompt is omitted

`failure_reason` is still classified from the unreduced text.
