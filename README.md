# subagent-guard

[![CI](https://github.com/mikomiel/subagent-guard/actions/workflows/ci.yml/badge.svg)](https://github.com/mikomiel/subagent-guard/actions/workflows/ci.yml)
[![License](https://img.shields.io/github/license/mikomiel/subagent-guard)](LICENSE)

`subagent-guard` is a low-RAM Go worker supervisor for coding-agent background delegation. It is designed to supervise background worker processes with:

- `/proc/meminfo` `MemAvailable` admission guards and explicit heap caps for Node workers.
- POSIX process-group reaping and proven-exit accounting so background trees do not outlive their run.
- Constant-memory NDJSON stream reduction for bounded status and summary output.
- Fail-closed Bubblewrap (`bwrap`) confinement with an allowlisted filesystem layout and single-writer directory locking.
- Generic `pre_start` and `post_exit` JSON-stdin lifecycle hooks for host-specific admission and auditing.
- A zero-dependency Pi package extension (`integrations/pi/`) for fenced background wakeups.
- A stdio MCP server entrypoint alongside the supervisor CLI.

> **Status:** The core worker runner (`internal/config`, `internal/memguard`, `internal/procgroup`, `internal/runner`), fail-closed Bubblewrap confinement with optional `allowed_workdir_roots` and durable unproven-exit `.held.json` writer locks (`internal/sandbox`), generic `pre_start`/`post_exit` hooks (`internal/hooks`), the stdio MCP server (`internal/mcpserver`), the optional pure-Go read-only `scout` backend (`internal/scout`), and CLI subcommands (`run`, `continue`, `status`, `unlock`, `mcp`, `version`, `--help`) are implemented. Live Bubblewrap tests stay skipped by default (`SUBAGENT_GUARD_LIVE_BWRAP_TESTS=1` opts in on an isolated Linux VM). The Pi extension lives in `integrations/pi/`.

## Install

### From source (Go 1.27.5+)

```sh
go install github.com/mikomiel/subagent-guard/cmd/subagent-guard@latest
```

### From GitHub Releases

Download the platform binary archive (`subagent-guard_<version>_<os>_<arch>.tar.gz`), the Pi package archive (`subagent-guard-pi-<version>.tgz`), and `SHA256SUMS` from the [GitHub Releases](https://github.com/mikomiel/subagent-guard/releases) page.

Verify checksums and GitHub build provenance attestations before running or installing downloaded archives:

```sh
sha256sum --check --ignore-missing SHA256SUMS
gh attestation verify subagent-guard_<version>_<os>_<arch>.tar.gz --repo mikomiel/subagent-guard
gh attestation verify subagent-guard-pi-<version>.tgz --repo mikomiel/subagent-guard
```

### Container image

A hardened non-root image is published for Linux `amd64` and `arm64` at
`ghcr.io/mikomiel/subagent-guard` with immutable version tags and build
provenance attestations, and the MCP registry entry lives in `server.json`. See
[Container image](docs/container.md) for stdio invocation, mounts, verification,
and limitations for `command` and `pi` roles.

## Quickstart

Check the installed binary version (single-line JSON on `stdout`):

```sh
subagent-guard --version
```

Then run the [quickstart](docs/quickstart.md) to check a configuration and
complete one worker run end to end, or run the repository demo:

```sh
SUBAGENT_GUARD_BIN=/path/to/subagent-guard examples/demo/run.sh
```

Print CLI usage with `subagent-guard --help`.

## Documentation and policies

- [Preflight and diagnostics](docs/preflight.md) — offline `check`, live `doctor`, and `status --all` diagnostics.
- [Configuration reference](docs/configuration.md) — every config field, default, and validation rule.
- [CLI reference](docs/cli.md) — subcommands, JSON output, and exit codes.
- [Troubleshooting](docs/troubleshooting.md) — Bubblewrap, memory, lock, hook, and MCP failures.
- [Container image](docs/container.md) — hardened image, attestation verification, and MCP registry entry.
- [Architecture](docs/architecture.md) — component design, confinement model, hooks, MCP server, and Pi integration.
- [Pure-Go scout backend](docs/scout.md) — optional `backend: "scout"` read-only Go runner, `os.Root` confinement, HTTP hardening, and benchmark.
- [MCP server](docs/mcp.md) — `subagent-guard mcp` stdio server, tool contracts, `unlock` CLI, and MCP Tasks evaluation.
- [Client setup](docs/clients.md) — copy-paste MCP configuration for Claude Code, Claude Desktop, Cursor, VS Code, Codex CLI, and OpenCode.
- [Claude Code plugin](docs/claude-code-plugin.md) — plugin install, configuration, update, and removal.
- [Pi integration](integrations/pi/README.md) — zero-dependency Pi extension and skill package.
- [Contributing](CONTRIBUTING.md) — local checks, review policy, fork-PR CI workflow, and release flow.
- [Security](SECURITY.md) — supported versions, private vulnerability reporting, and trust boundaries.
- [Agent-assisted setup](docs/agent-setup.md) — pinned prompts that guide a coding agent through installation, configuration, preflight, and a first run.
- [When to use subagent-guard](docs/comparison.md) — good fit, non-goals, and comparison with simpler delegation options.
- [Benchmarks](docs/benchmarks.md) — how to run the scout benchmark and measure live memory without fabricated numbers.
- [Code of conduct](CODE_OF_CONDUCT.md) — participation standards.
- [License](LICENSE) — Apache-2.0.
