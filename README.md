# subagent-guard

`subagent-guard` is a low-RAM Go worker supervisor for coding-agent background delegation. It is designed to supervise background worker processes with:

- `/proc/meminfo` `MemAvailable` admission guards and explicit heap caps for Node workers.
- POSIX process-group reaping and proven-exit accounting so background trees do not outlive their run.
- Constant-memory NDJSON stream reduction for bounded status and summary output.
- Fail-closed Bubblewrap (`bwrap`) confinement with an allowlisted filesystem layout and single-writer directory locking.
- Generic `pre_start` and `post_exit` JSON-stdin lifecycle hooks for host-specific admission and auditing.
- A zero-dependency Pi package extension (`integrations/pi/`) for fenced background wakeups.
- A stdio MCP server entrypoint alongside the supervisor CLI.

> **Status:** The core worker runner (`internal/config`, `internal/memguard`, `internal/procgroup`, `internal/runner`), fail-closed Bubblewrap confinement with optional `allowed_workdir_roots` and durable unproven-exit `.held.json` writer locks (`internal/sandbox`), generic `pre_start`/`post_exit` hooks (`internal/hooks`), and CLI subcommands (`run`, `continue`, `status`, `version`, `--help`) are implemented. Live Bubblewrap tests stay skipped by default (`SUBAGENT_GUARD_LIVE_BWRAP_TESTS=1` opts in on an isolated Linux VM). The stdio MCP server and full Pi extension remain planned for subsequent changes.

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

## Quickstart

Check the installed binary version (single-line JSON on `stdout`):

```sh
subagent-guard --version
```

Example output:

```json
{"name":"subagent-guard","version":"0.1.0"}
```

Print CLI usage:

```sh
subagent-guard --help
```

## Documentation and policies

- [Architecture](docs/architecture.md) — planned and baseline component design, confinement model, hooks, and Pi integration.
- [Pi integration](integrations/pi/README.md) — zero-dependency Pi extension and skill package.
- [Contributing](CONTRIBUTING.md) — local checks, review policy, fork-PR CI workflow, and release flow.
- [Security](SECURITY.md) — supported versions, private vulnerability reporting, and trust boundaries.
- [Code of conduct](CODE_OF_CONDUCT.md) — participation standards.
- [License](LICENSE) — Apache-2.0.
