<p align="center">
  <img src="assets/agy-mcp.svg" alt="agy-mcp Banner" width="100%">
</p>

<p align="center">
  <a href="https://github.com/tphakala/agy-mcp/actions/workflows/ci.yml"><img src="https://github.com/tphakala/agy-mcp/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/tphakala/agy-mcp/actions/workflows/codeql.yml"><img src="https://github.com/tphakala/agy-mcp/actions/workflows/codeql.yml/badge.svg" alt="CodeQL"></a>
  <a href="https://github.com/tphakala/agy-mcp/tags"><img src="https://img.shields.io/github/v/tag/tphakala/agy-mcp?label=version&sort=semver" alt="Version"></a>
  <a href="https://pkg.go.dev/github.com/tphakala/agy-mcp/v2"><img src="https://pkg.go.dev/badge/github.com/tphakala/agy-mcp/v2.svg" alt="Go Reference"></a>
  <a href="https://codecov.io/gh/tphakala/agy-mcp"><img src="https://codecov.io/gh/tphakala/agy-mcp/branch/main/graph/badge.svg" alt="Coverage"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/tphakala/agy-mcp" alt="License: MIT"></a>
  <a href="https://modelcontextprotocol.io"><img src="https://img.shields.io/badge/MCP-Protocol-00ADD8" alt="MCP Spec"></a>
  <a href="https://github.com/sponsors/tphakala"><img src="https://img.shields.io/github/sponsors/tphakala?logo=githubsponsors&color=ea4aaa&label=Sponsor" alt="Sponsor"></a>
</p>

An MCP (Model Context Protocol) server that wraps the [Antigravity CLI](https://antigravity.google) (`agy`), so any MCP client (Claude Code, Cursor, Cline and others) can hand work to `agy` and collect the result: peer reviews, second opinions, research, or a self-contained task running in the background.

## Why

Driving `agy` from a shell for automation has two recurring problems. `agy -p` reads stdin even when the prompt is on the command line, so it blocks forever on a pipe that never closes. And a review can run for many minutes, which outlives a client's tool-call timeout and leaves nothing to recover.

agy-mcp runs each prompt as a managed background job instead:

- **Results are not lost.** Output is captured to disk, so a run survives a client disconnect, a server restart or a crash. A run that fails still returns whatever text could be recovered.
- **No blocked calls.** Start a job and collect it later, or wait inline for a bounded time and pick it up again if it takes longer.
- **Threads continue.** Pass a `conversation_id` to follow up without restating the context.
- **Failures are machine-readable.** A quota wall, a timeout and an agy error each have their own stable reason.
- **Quota-aware.** See the remaining quota, and let optional work be skipped when it runs low.
- **Structured output.** Constrain a result to a JSON Schema.

## Install

```bash
brew install tphakala/tap/agy-mcp                 # macOS, Linux
go install github.com/tphakala/agy-mcp/v2@latest  # Linux, macOS, Windows; needs Go 1.27 or newer
```

Prebuilt binaries for Linux, macOS and Windows are on the [releases page](https://github.com/tphakala/agy-mcp/releases).

You also need **agy 1.1.15 or newer** on `PATH`, signed in. agy-mcp uses agy's own sign-in; for hosts without a browser see [Sign-in](doc/setup.md#sign-in). Run `agy-mcp doctor` to check the setup.

## Use

In Claude Code:

```bash
claude mcp add agy -- agy-mcp
```

In any other MCP client:

```json
{
  "mcpServers": {
    "agy": { "command": "agy-mcp" }
  }
}
```

Then ask for what you want ("have agy review this branch"), or call a tool directly:

```
agy_run_sync(
  prompt: "Review the changes on this branch against main for bugs. Do not modify any files.",
  cwd: "/path/to/repo"
)
```

> **A run can modify your files.** agy is started with `--dangerously-skip-permissions`, so asking it not to edit is a request, not a limit. It also loads the project's `AGENTS.md` and agy hooks; [`isolated`](doc/runs.md#project-rules-and-hooks) keeps those out.

## Documentation

- [Tools](doc/tools.md): starting, waiting for and cancelling runs, checking quota, listing models, agents and sessions, and every parameter
- [How runs behave](doc/runs.md): writing prompts that return an answer, project rules and isolation, conversations and concurrency
- [Results and failures](doc/results.md): partial results, failure reasons and how to recover
- [Setup and configuration](doc/setup.md): agy versions, platforms, environment variables, sign-in, HTTP mode, verifying a download
- [Completion wake for Claude Code](doc/claude-code.md): a hook that wakes Claude when a job finishes, so it does not have to poll
- [Upgrading](doc/upgrading.md): from v1 and from early v2 releases
- [AGENTS.md](AGENTS.md): building, testing and contributing

## Sponsor

agy-mcp is maintained in my own time. If it is useful to you or your project, you can support continued maintenance through GitHub Sponsors; sponsorship is entirely optional and never gates any feature.

[![Sponsor on GitHub](https://img.shields.io/github/sponsors/tphakala?logo=githubsponsors&color=ea4aaa&label=Sponsor%20%40tphakala)](https://github.com/sponsors/tphakala)

## License

MIT. See [LICENSE](LICENSE).
