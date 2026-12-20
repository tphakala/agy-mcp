# Setup and configuration

## agy version

agy-mcp needs **agy 1.1.15 or newer**, on `PATH` or named by `AGY_MCP_AGY_PATH`. This is a hard floor: older builds are refused rather than degraded.

The floor is 1.1.15 because that release fixed streamed text corrupting non-ASCII characters into replacement characters in the `--output-format stream-json` text deltas. Those deltas are the text agy-mcp falls back to for a run cut short before agy's result event, or one agy completes with an empty response. On an older agy that text is lossy for non-ASCII content (another language, emoji, box drawing, unicode in code), and agy-mcp cannot repair bytes it never received intact.

It also includes these earlier changes agy-mcp depends on (all per agy's changelog):

| agy | Change |
|---|---|
| 1.1.8 | Added `--output-format` to print mode; agy-mcp drives every job through the `stream-json` format. |
| 1.1.10 | First release where `--model` and `--effort` are honored in headless `-p` rather than silently ignored. |
| 1.1.12 | Added the machine-readable `models` envelope (`command.data.models`) that `list_models` decodes, and fixed `--mode` being ignored in headless `-p`. |
| 1.1.14 | Made a failed language server exit non-zero instead of reporting success, so agy-mcp records that failure as failed. |

agy 1.2.9 or newer is worth having if you run jobs in parallel. Per its changelog it fixed a conversation-database corruption risk in which checking the database file for write access could drop file locks that concurrent agy processes held on the same file. Whether parallel agy-mcp jobs actually share such a file has not been measured.

The version is checked the first time a tool needs agy, and the verdict is cached until the binary at that path changes (its size or modification time), so an agy that updates itself in place is checked again on the next call. Each job records the version that passed this check as `agy_version` (see [Results](results.md)). A binary that is too old is reported as `agy 1.1.15 or newer is required ...; found 1.1.7 at /usr/local/bin/agy`. A failed check is deliberately not cached, so upgrading agy is picked up without restarting the server.

### When agy is missing

A missing agy does not stop the server from starting. `initialize`, `tools/list` and `list_sessions` never exec it, so the server logs a warning to stderr and serves discovery normally. The tools that do need the binary (`agy_run`, `agy_run_sync`, `agy_usage`, `list_models`, `list_agents`) fail per call with `agy not found on PATH; set AGY_MCP_AGY_PATH`. An agy installed later is picked up without restarting the server.

An explicit `AGY_MCP_AGY_PATH` is treated differently: it is a claim about one specific binary, so a typo or a non-executable target fails at startup.

## Platforms

agy-mcp builds and runs on Linux, macOS and Windows. Serving over stdio and HTTP, `list_models` and `list_sessions` work the same on all three. Job supervision uses process groups, SIGTERM cancel and an advisory `flock` on Linux and macOS, and Job Objects, `OpenProcess` with process creation time, and `LockFileEx` on Windows. Windows behaves the same as Linux with two differences:

- **Cancel and hard timeout are hard kills.** Linux sends agy `SIGTERM` and waits a 10s grace before `SIGKILL`. Windows has no equivalent signal for a detached process, so `TerminateJobObject` ends the whole process tree immediately with no flush window.
- **Cancel is delivered via a sentinel file, not a signal.** The manager writes a `cancel` file into the job directory and the supervisor polls for it (a few hundred ms), since Windows cannot signal an arbitrary process. Liveness uses the process creation time (an absolute wall-clock value) to defend against PID recycling, which subsumes the Linux boot-id check across reboots.

### agy's terminal sandbox on Linux

[`sandbox: true`](tools.md#sandbox) needs agy's terminal sandbox, which AppArmor can keep from running. MEASURED against agy 1.6.1 on Ubuntu 26.04 with `kernel.apparmor_restrict_unprivileged_userns` set to 1: the sandbox did not run, an `agy -p` run with `--mode auto` warned that AppArmor restricts unprivileged user namespaces, and loading an AppArmor profile that grants `userns` to the agy binary made the sandbox run with that setting left at 1. The warning names the reason from agy 1.5.19 on (agy's changelog).

## Installing

Homebrew installs the prebuilt release binary (macOS and Linux, amd64 and arm64) from [tphakala/homebrew-tap](https://github.com/tphakala/homebrew-tap). The formula is regenerated on every release, so `brew upgrade agy-mcp` tracks new versions as they ship.

Building from source needs Go 1.27 or newer. The module path carries a `/v2` suffix, as Go requires for a major version. `go install github.com/tphakala/agy-mcp@latest` still resolves, but to the last v1 release.

### Verify a release download

Release archives published after v2.13.0 carry a GitHub build provenance attestation that ties each archive to the release workflow run that built it. Verify a downloaded archive (a `.tar.gz`, or a `.zip` for Windows) with the GitHub CLI, replacing `<archive>` with its file name:

```bash
gh attestation verify <archive> --repo tphakala/agy-mcp --signer-workflow tphakala/agy-mcp/.github/workflows/release.yml
```

Each release also lists the SHA-256 of every archive in `checksums.txt`.

## Configuration

Settings come from the server's environment.

| Env | Default | Meaning |
|-----|---------|---------|
| `AGY_MCP_AGY_PATH` | `agy` on PATH | path to the agy binary |
| `AGY_MCP_STATE_DIR` | `$XDG_STATE_HOME/agy-mcp` | job state directory; must be private, see [below](#state-directory) |
| `AGY_MCP_DEFAULT_MODEL` | agy default | default model, as an id (`gemini-3.1-pro-high`), not a display label |
| `AGY_MCP_HTTP_TOKEN` | (none) | optional bearer token for HTTP mode; empty = unauthenticated |
| `AGY_MCP_SYNC_WAIT_CAP` | `90s` | inline-wait ceiling for `agy_run_sync` and `agy_wait`: the default when no `wait` is given, and the clamp for a larger one; a Go duration that does not parse as positive is ignored |
| `AGY_MCP_USAGE_INTERVAL` | `5m` | how often the server refreshes its quota reading in the background (a Go duration of at least 1m), or at most once an hour while agy's sign-in has no account quota; `0` disables background probing, leaving only explicit `agy_usage` calls to probe; a bad value fails startup |
| `AGY_MCP_USAGE_LOW` | `25` | remaining quota percent (`25` or `25%`) below which a group reports `low`; a bad value, or `AGY_MCP_USAGE_CRITICAL` above it, fails startup |
| `AGY_MCP_USAGE_CRITICAL` | `5` | remaining quota percent below which a group reports `critical` |
| `AGY_MCP_WAIT_READY_FILE` | (none) | absolute path `wait-job` and `hook-wait` create once their signal handler is installed, see [Interrupting a wait](claude-code.md#interrupting-a-wait); empty = nothing is written |

None of these variables reach agy. agy-mcp removes every variable whose name starts with `AGY_MCP_` (in any letter case on Windows) from the environment of each agy process it starts, so a hook, MCP server or wrapper that agy starts does not inherit them from agy-mcp. If such a program needs one, set it where that program is configured.

Every other variable in the server's environment does reach agy and the commands it runs. Setting `CI=1` there keeps many tools from stopping at a prompt, see [Keep commands from waiting for input](runs.md#keep-commands-from-waiting-for-input).

### State directory

On POSIX systems the state directory and its `jobs/` and `locks/` subdirectories must be owned by the user running agy-mcp and not writable by group or others. `jobs/` and `locks/` must not be symbolic links; the state directory itself may be one, and its target is checked. On every platform, a regular file where one of the three directories belongs also fails the check. agy-mcp creates all three with mode 0700 when the server starts, so a default install passes.

The directories above the state directory are not checked, so point a custom `AGY_MCP_STATE_DIR` at a location under directories other users cannot write, as the default under your home directory normally is.

If a directory fails the check:

- the server and `wait-job` exit with an error naming the directory and the fix
- `agy_run` and `agy_run_sync` refuse to start a job, with an error naming the directory and the fix
- `run-job` refuses to start agy
- `hook-wait` stays silent, as it does for any state directory it cannot use
- `agy-mcp doctor` reports the failure

The fix is `chmod 700 <dir>` for a directory others can write, removing the link for a symbolic link or the file for a regular file, or a directory you own for one with another owner. `AGY_MCP_STATE_DIR` can point to another directory in every case.

## Sign-in

agy-mcp passes its own process environment through to every agy it starts, except its own `AGY_MCP_*` variables, so agy's normal sign-in is used by default.

### Headless hosts

For headless or daemon deployments (HTTP mode, cron) where no browser is available, set `AGY_ADC_AUTH=1` in the server's environment to have agy sign in with Google Application Default Credentials (ADC). agy's changelog names the variable from 1.3.3 on; ADC sign-in itself arrived in 1.1.10. No agy-mcp flag is needed; unset the variable to fall back to the other sign-in methods.

The variable does not create credentials. Set them up with Google's tooling, for example:

- `gcloud auth application-default login` on a host with a browser
- a service-account key named by `GOOGLE_APPLICATION_CREDENTIALS` on one without (agy 1.1.12 made service-account logins work without extra configuration, per its changelog)

Known pitfalls:

- agy does not read `USE_ADC`: setting it changes nothing (MEASURED against agy 1.4.8).
- agy 1.4.7 fixed skills, rules, custom agents, plugins, plugin MCP servers and hooks not loading under ADC sign-in (changelog, 1.4.7). Which earlier releases had that bug is not stated.
- Setting the variable on a host that normally signs agy in another way can make every run fail. MEASURED against agy 1.4.8 on a host that had an ADC credentials file (its validity not checked): `agy -p` exits 1 with `Error: authentication required. Run 'agy' to log in.`, `agy models` with `Please sign in to view available models. Launch the CLI without arguments to sign in.`, and `agy-mcp doctor` fails its auth check. agy's own advice there is to run `agy` interactively to sign in; its first-run setup for ADC shows the Google Cloud Platform Terms of Service (changelog, 1.4.1). Whether one interactive sign-in clears the failure for later headless runs is NOT MEASURED.

### When agy is not signed in

On a host with no stored sign-in at all (empty agy config directory), `agy -p` prints `Authentication required. Please visit the URL to log in:` followed by an OAuth URL, waits 60s for sign-in, and exits 1 with `authentication failed or timed out` (MEASURED against agy 1.4.8 and 1.5.16).

agy-mcp recognizes these failures and adds a `recovery` note saying a person must sign agy in on the host running agy-mcp, or check the ADC credentials when `AGY_ADC_AUTH` is set. The note appears when all of these hold:

- agy failed the run with an ERROR result, or exited non-zero without a SUCCESS result
- the failure is not a quota wall
- the result's error or stderr has either `authentication required` line above, or, per the changelog for 1.3.3, `Authentication expired. Please log back in.`
- the run has no result text

Its `failure_reason` stays `agy_error`, and the OAuth URL line itself is omitted from copied stderr tails. A job `timeout` of `60s` or less fires before agy's 60s wait finishes and reports `timeout` instead.

## Preflight (`agy-mcp doctor`)

`agy-mcp doctor` runs the read-only checks a run depends on and prints a one-line verdict for each, so a broken setup names its own cause instead of surfacing as a downstream tool error. It checks:

- that the agy binary resolves, meets the version floor, and is reachable and authenticated (a model listing)
- that the state directory is writable and, on POSIX systems, private
- whether the state directory is inside a git work tree, where [isolated runs](runs.md#isolated-true-keeps-them-out) are refused (a `WARN`, since other runs are unaffected)
- where each effective setting came from (an environment variable or the default), without printing any secret value
- whether the environment selects ADC sign-in in a way that does not work as intended: `USE_ADC` set without `AGY_ADC_AUTH` on, or `AGY_ADC_AUTH` on with an agy below 1.4.7 (only `1` and `true` count as on, the two spellings MEASURED against agy 1.4.8)
- for stale jobs a prior crash left behind

It never starts a job or mutates job state. It reads its own environment, so run it with the server's environment (the same unit file, container or shell).

The exit code is meant for a setup script or CI: `0` when nothing is broken, `1` when a check failed, `2` on a usage error. A `WARN` line (leftover jobs the periodic GC will reap, an ADC environment caveat, or a state directory inside a git work tree) is information, not a failure, and a fresh install with no jobs passes.

## HTTP mode

By default agy-mcp serves stdio, one process per client. HTTP mode runs the same tools as a long-lived daemon that several clients can share:

```bash
export AGY_MCP_HTTP_TOKEN="$(openssl rand -hex 32)"
agy-mcp -http 127.0.0.1:8765
```

It only accepts a loopback bind address (`localhost`, `127.0.0.1` or `::1`). A non-loopback address (including `:8765`, which binds all interfaces) is refused at startup, so it cannot be accidentally exposed. On top of that:

- **Bearer token (optional).** Set `AGY_MCP_HTTP_TOKEN` to require `Authorization: Bearer <token>` on every request; a missing or wrong token gets `401`. Off by default, so the bare loopback mode is unauthenticated. The `-http-token <token>` flag overrides the env var, but a value on the command line can usually be read by other local users in the process list, so the server logs a warning when the token comes from the flag.
- **Host header check (always on).** A request whose `Host` header is not `localhost` or a loopback IP (`127.0.0.1`, `[::1]`) is rejected with `403`, as protection against DNS rebinding. Another hostname is rejected even if it resolves to a loopback address.
- **Origin/CSRF protection (always on).** A state-changing cross-origin browser request (one carrying a cross-site `Sec-Fetch-Site` or a mismatched `Origin`) is rejected with `403`. Normal non-browser MCP clients (Claude Code, Cursor, the go-sdk client) send no `Origin` header and are unaffected.

When a token is set it is checked first, so a request without valid credentials gets `401` before the Host and Origin checks.

## Stopping the server

On SIGINT or SIGTERM, `agy_wait` and `agy_run_sync` calls blocked at that moment return at once with `state: running` and a note, an `agy_run` still waiting for agy to name its conversation returns its `job_id` at once without the `conversation_id` (`agy_status` reports it later), and the process then exits with status 0. Stopping the server does not cancel the job: collect it with `agy_wait` once the server is back.

- **stdio.** The session stays open for 1s so those results can be written, then closes. A call that has not answered by then gets no response. A client that closes the server's stdin first ends the session at once instead.
- **HTTP.** The server stops accepting connections. Other in-flight calls get up to 5s to finish. A client that holds an idle event stream (the go-sdk client does by default) keeps that window open, so a stop usually takes the full 5s.

In both modes a run started while the server is stopping may never have its `job_id` reach the client; repeating the call with the same `idempotency_key` finds it. A second SIGINT or SIGTERM ends the process at once, without waiting for in-flight calls. A SIGINT that was ignored when the server started (as for a background job of a non-interactive shell) is ignored again after the first one.

A job keeps running when the server process exits. Its supervisor leads its own process group on Linux and macOS, so a signal sent to the server or to the server's process group does not reach it; on Windows it leaves the server's Job Object when that job permits breakaway. A service manager that stops the server's whole process tree or control group stops the jobs too, and so does one that stops the server's Job Object when that job forbids breakaway. systemd does that for a service by default: its documented default, `KillMode=control-group` (see systemd.kill(5)), kills every process left in the unit's control group when the unit stops.
