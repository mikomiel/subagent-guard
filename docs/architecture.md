# Architecture

`subagent-guard` is a low-RAM Go supervisor for background coding-agent workers.
It separates protocol handling, admission control, process supervision, and
filesystem confinement so constrained hosts can run delegated tasks without
unbounded memory growth or orphaned process trees.

> **Baseline note:** The initial bootstrap release ships the CLI skeleton
> (`--version`, `version`, `--help`), build metadata helper, Pi package
> baseline, and release/policy automation. The subsystem designs below define
> the architecture implemented across subsequent pull requests.

## Entrypoints

- **CLI (`cmd/subagent-guard`)**: Thin `main()` delegating to a testable
  `run(ctx, args, stdout, stderr) int` function using `flag.NewFlagSet` and
  `signal.NotifyContext` for `SIGINT`/`SIGTERM`. Writes machine-readable JSON
  to `stdout` and human diagnostics to `stderr`.
- **Stdio MCP server**: Planned mode over standard input/output exposing
  bounded lifecycle operations (`start`, `status`, `summary`, `stop`) without
  adding a network listener or accepting arbitrary executable paths from
  clients.

## Memory admission guard

Before admitting a new worker, the supervisor reads `/proc/meminfo` and checks
`MemAvailable` against a configured minimum floor plus a per-worker reserve.
If `/proc/meminfo` is missing, unreadable, or below the floor, admission fails
closed with a structured error.

For Node-based workers, the supervisor injects a bounded `NODE_OPTIONS` heap
cap (`--max-old-space-size=...`) derived from configuration so a single worker
cannot exhaust host memory before the guard reacts.

## POSIX process-group reaping and proven-exit accounting

Each worker runs in its own POSIX process group (`setpgid`). Shutdown and
timeout handling signal the entire group (`SIGTERM`, grace window, then
`SIGKILL`) instead of only the immediate child PID.

Run state records exit only after the supervisor observes process termination
and confirms the process group is empty (proven-exit accounting). A lost
connection or client disconnect does not mark a run finished while descendants
remain alive.

## Constant-memory NDJSON stream reduction

Workers emit line-delimited JSON (NDJSON) events. The supervisor reduces event
streams incrementally in constant memory, keeping only bounded ring buffers and
summary counters (status, last event, byte/line counts, bounded tail lines, and
exit metadata) rather than buffering full transcripts in RAM.

## Fail-closed Bubblewrap confinement and workspace locking

On Linux, workers run under Bubblewrap (`bwrap`) with an explicit allowlist of
read-only system paths, a minimal synthetic environment, unshared namespaces,
and a single bound workspace directory. Missing `bwrap` or failed namespace
setup denies execution; there is no unconfined fallback.

Before launching a writable worker, the supervisor acquires an exclusive
single-writer directory lock on the workspace so concurrent runs cannot
corrupt shared state.

## Generic lifecycle hooks

Two optional, operator-configured hooks run on the supervisor host with JSON
metadata supplied on `stdin`:

- **`pre_start`**: Runs before worker launch. A non-zero exit code denies
  execution with the hook's status recorded as a diagnostic on `stderr`.
- **`post_exit`**: Runs after proven exit for cleanup, notifications, or audit
  logging.

Hook paths come strictly from operator configuration (see
[examples/subagent-guard.json](../examples/subagent-guard.json) and
[examples/hooks/pre-start.sh](../examples/hooks/pre-start.sh)), never from MCP
or CLI client inputs.

## Pi integration (`integrations/pi/`)

`integrations/pi/` provides a zero-dependency ES module Pi package
(`subagent-guard-pi`) containing:

- `extensions/index.js` — extension entrypoint designed to deliver fenced
  background wakeup messages without blocking the foreground session.
- `skills/subagent-workflow/SKILL.md` — concise operator and agent workflow
  guidance for delegating and reconciling background runs.

The package is tested with `node --test` and packed cleanly into
`subagent-guard-pi-<version>.tgz` by `scripts/pack_pi.py`, which injects the
release version and root `LICENSE` in a temporary staging directory while
excluding test files.
