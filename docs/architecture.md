# Architecture

`subagent-guard` is a low-RAM Go supervisor for background coding-agent workers.
It separates protocol handling, admission control, process supervision, and
filesystem confinement so constrained hosts can run delegated tasks without
unbounded memory growth or orphaned process trees.

> **Status:** The core worker runner (`internal/config`, `internal/memguard`,
> `internal/procgroup`, `internal/runner`) and CLI subcommands (`run`,
> `continue`, `status`, `version`) are implemented. Bubblewrap confinement,
> single-writer workspace locking, lifecycle hooks, the stdio MCP server, and
> the full Pi extension remain planned for subsequent pull requests.

## Entrypoints

- **CLI (`cmd/subagent-guard`)**: Thin `main()` delegating to a testable
  `run(ctx, args, stdout, stderr) int` function using `flag.NewFlagSet` and
  `signal.NotifyContext` for `SIGINT`/`SIGTERM`. Writes machine-readable JSON
  to `stdout` and human diagnostics to `stderr`.
  - `run --config <path> --role <name> --workdir <dir> --prompt <text> [--wait-memory]`
  - `continue --config <path> --run-id <id> --prompt <text> [--workdir <dir>] [--wait-memory]`
  - `status --config <path> --run-id <id>`
  - `version` / `--version` / `-version` and `--help` / `-h`
- **Stdio MCP server**: Planned mode over standard input/output exposing
  bounded lifecycle operations without adding a network listener or accepting
  arbitrary executable paths from clients.

## Configuration (`internal/config`)

`config.LoadFile` and `config.Parse` read bounded JSON (`<= 1 MiB`) using Go
1.27's `encoding/json/v2` with `RejectUnknownMembers(true)` and duplicate-key
rejection. Negative integer values and explicit `null` values are rejected
before defaults apply for `0`. Role executables come strictly from operator
configuration ([examples/subagent-guard.json](../examples/subagent-guard.json)),
never from caller prompts.

## Memory admission guard (`internal/memguard`)

Before admitting a new worker, `memguard.Guard` reads `/proc/meminfo` (bounded
to 64 KiB) and checks `MemAvailable` against `min_available_mb` plus the
summed `max_heap_mb` reserve of active runs and the incoming run. If
`/proc/meminfo` is missing, unreadable, invalid, or below the floor, admission
fails closed (or polls until headroom recovers when `--wait-memory` is set).

For Node-based workers, `memguard.ApplyNodeOptions` strips any existing
`--max-old-space-size` flag from `NODE_OPTIONS` and sets
`--max-old-space-size=<max_heap_mb>`. When `cgroup_memory_max` is enabled,
`memguard.WrapCgroupMemoryMax` prepends a `systemd-run --user --scope` wrapper
with `MemoryMax=<max_heap_mb + 64>M`.

## POSIX process-group reaping and proven-exit accounting (`internal/procgroup`)

Each worker runs in its own POSIX session (`Setsid: true`). Shutdown and
timeout handling signal the entire group (`SIGTERM`, grace window, then
`SIGKILL`). Leftover group members are sent `SIGKILL` even after a normal
leader exit.

`procgroup.Run` marks `ExitState = "proven"` only when `syscall.Kill(-pid, 0)`
confirms `ESRCH` and pipe draining finishes without hitting `exec.ErrWaitDelay`.
Otherwise `ExitState = "unproven"`, preventing `continue` from resuming on an
ambiguous state.

## Constant-memory NDJSON stream reduction (`internal/runner/reducer.go`)

`runner.StreamReducer` implements `io.Writer` with a fixed rolling line buffer
(`64 KiB`, dropping oversized line tails until `\n`), an optional capped raw
spill log (`16 MiB` default), and valid UTF-8 truncation on `FinalReply`. It
incrementally tracks `Turns`, `LastTool`, `Usage`, `Lines`, `Bytes`,
`MalformedLines`, and `OversizedLines` in constant memory.

## Supervisor manager and Git observation (`internal/runner`)

`runner.Manager` enforces `max_concurrent` slots, allocates `0700` per-run
directories (`session.jsonl`, `output.ndjson`, bounded `stderr.log`, atomic
`meta.json` at `0600`), builds an explicit minimal environment (`PATH`, `HOME`,
`TMPDIR`, `LANG`, `NODE_OPTIONS`), and persists run state so `status` and
`continue` work across separate CLI invocations with zero idle RAM between
runs. `WrapCommand` provides the seam for confinement, locking, and hooks.

`runner.ObserveWorkspace` runs bounded read-only `git status --porcelain=v1 -z -uall`
and `git diff --shortstat` commands before and after each run to record
supervisor-observed `changed_paths` without trusting worker self-reports.

`runner.BuildPiArgv` builds an isolated headless Pi command (`--mode json -p
--no-extensions --no-mcp --no-skills --no-prompt-templates --no-context-files
--no-approve`) and inserts `--` before prompts starting with `-`.

## Planned confinement, hooks, and Pi integration

- **Fail-closed Bubblewrap confinement and workspace locking**: Planned Linux
  `bwrap` mount/environment allowlist and exclusive single-writer directory
  locking attached through `Options.WrapCommand`.
- **Generic lifecycle hooks**: Optional operator-configured `pre_start` and
  `post_exit` hooks receiving JSON metadata on `stdin` (see
  [examples/hooks/pre-start.sh](../examples/hooks/pre-start.sh)).
- **Pi integration (`integrations/pi/`)**: Zero-dependency ES module package
  (`subagent-guard-pi`) containing `extensions/index.js` and
  `skills/subagent-workflow/SKILL.md`, tested with `node --test` and packed
  by `scripts/pack_pi.py` into `subagent-guard-pi-<version>.tgz`.
