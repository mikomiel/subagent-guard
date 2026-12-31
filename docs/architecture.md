# Architecture

`subagent-guard` is a low-RAM Go supervisor for background coding-agent workers.
It separates protocol handling, admission control, process supervision, and
filesystem confinement so constrained hosts can run delegated tasks without
unbounded memory growth or orphaned process trees.

> **Status:** The core worker runner (`internal/config`, `internal/memguard`,
> `internal/procgroup`, `internal/runner`), fail-closed Bubblewrap confinement,
> ephemeral role staging, single-writer exclusion locks (`internal/sandbox`),
> generic lifecycle hooks (`internal/hooks`), the stdio MCP server
> (`internal/mcpserver`), the optional pure-Go read-only `scout` backend
> (`internal/scout`), and CLI subcommands (`run`, `continue`, `status`,
> `unlock`, `mcp`, `version`) are implemented. The Pi extension lives in
> `integrations/pi/`.

## Entrypoints

- **CLI (`cmd/subagent-guard`)**: Thin `main()` delegating to a testable
  `run(ctx, args, stdout, stderr) int` function using `flag.NewFlagSet` and
  `signal.NotifyContext` for `SIGINT`/`SIGTERM`. Writes machine-readable JSON
  to `stdout` and human diagnostics to `stderr`.
  - `run --config <path> --role <name> --workdir <dir> --prompt <text> [--wait-memory]`
  - `continue --config <path> --run-id <id> --prompt <text> [--workdir <dir>] [--wait-memory]`
  - `status --config <path> --run-id <id>`
  - `unlock --config <path> --workdir <dir>`
  - `mcp [--config <path>]` (falls back to `SUBAGENT_GUARD_CONFIG`)
  - `version` / `--version` / `-version` and `--help` / `-h`
- **Stdio MCP server (`internal/mcpserver`)**: Serves 5 curated tools
  (`subagent_spawn`, `subagent_status`, `subagent_wait`, `subagent_stop`,
  `subagent_continue`) over standard input/output via
  `github.com/modelcontextprotocol/go-sdk v1.9.1` with strict input validation,
  panic recovery logged strictly to `stderr`, no network listener, and
  separated `supervisor_evidence` vs `worker_output` (`untrusted: true`)
  envelopes. See [docs/mcp.md](mcp.md).

## Configuration (`internal/config`)

`config.LoadFile` and `config.Parse` read bounded JSON (`<= 1 MiB`) using Go
1.27's `encoding/json/v2` with `RejectUnknownMembers(true)` and duplicate-key
rejection. Negative integer values and explicit `null` values are rejected
before defaults apply for `0`. `state_dir`, `hooks.pre_start`, and
`hooks.post_exit` must be absolute non-root paths. Role executables come
strictly from operator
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

`runner.Manager` enforces `max_concurrent` slots, acquires writer exclusion
locks unconditionally for non-readonly roles, allocates `0700` per-run
directories (`child/session.jsonl`, ephemeral `stage/role.json`, optional
`stage/models.json`, `output.ndjson`, bounded `stderr.log`, atomic `meta.json`
at `0600`), builds an explicit minimal environment (`PATH`, `HOME`, `TMPDIR`,
`LANG`, `NODE_OPTIONS`, plus configured `env_allowlist` variables consistently
whether `sandbox.enabled` is true or false), and persists run state so `status`
and `continue` work across separate CLI invocations with zero idle RAM between
runs. When `sandbox.enabled` is true,
Bubblewrap wraps the worker command first and `cgroup_memory_max` wraps the
outer command. `WrapCommand` remains available for custom outer wrapping.

`state: "stopped"` and `stopped: true` are reserved for explicit `Stop` or
`Close` cancellation. When `timeout_s` expires first, `runner.Manager` settles
`command`, `pi`, and `scout` runs as `state: "failed"` (or `"unproven"` if exit
is unproven) with `stopped: false` and a timeout error wrapping
`context.DeadlineExceeded`, even if a child traps `SIGTERM` and exits `0`.

`runner.Manager` bounds finished run retention with `max_retained_runs`
(default `200`, range `1..10000`) and `run_retention_hours` (default `168`,
range `1..8760`). In-memory `runs` retains at most
`min(max_retained_runs, 64)` finished entries (older entries load from
`meta.json` on demand). Disk pruning runs best-effort after a run finishes and
persists `meta.json`, removing only expired or excess non-symlink run
directories whose exit is `proven`, while never pruning active runs,
`state: "running"` directories, `teardown_held` runs, runs referenced by
`<stateDir>/locks/*.held.json`, or symlinks and unrelated files; `state_dir`,
`runs/`, and `locks/` are verified as private non-symlink directories before
disk pruning, and non-`ENOENT` errors reading `<stateDir>/locks/` skip disk
pruning fail-safely. `Continue` holds a shared cross-process lock on
`<stateDir>/locks/retention.lock` when validating parent metadata and again
while streaming `session.jsonl` after slot/memory admission (failing closed
with `ErrRunNotFound` if the parent directory disappears before session copy),
and disk pruning skips best-effort if it cannot acquire the exclusive lock
non-blockingly.

`runner.ObserveWorkspace` runs bounded read-only `git status --porcelain=v1 -z -uall`
and `git diff --shortstat` commands before and after each run to record
supervisor-observed `changed_paths` without trusting worker self-reports.

`runner.BuildPiArgv` builds an isolated headless Pi command (`--mode json -p
--no-extensions --no-mcp --no-skills --no-prompt-templates --no-context-files
--no-approve`), using optional `roles.<name>.binary` (default `"pi"`) when the
raw executable is outside `PATH` or shadowed by a wrapper (with
`sandbox.enabled: true`, the binary and its resolved symlink target must lie
inside a read-only sandbox mount such as `/usr`, `/usr/local`, or
`sandbox.read_only_binds`), and inserts `--` before prompts starting with `-`.

## Bubblewrap confinement, staging, and locks (`internal/sandbox`)

- **Fail-closed Bubblewrap planner (`sandbox.go`, `gitpaths.go`)**: Requires
  Linux and a resolvable `bwrap` binary (`fallback` accepts only `"fail"`).
  Emits `--die-with-parent --new-session --unshare-all --cap-drop ALL`,
  enables `--share-net` only when effective `allow_network` is true, launches
  Bubblewrap with a filtered `cmd.Env` containing only fixed container defaults
  (`PATH`, `HOME`, `TMPDIR`, `PI_CODING_AGENT_DIR`, `NODE_OPTIONS`) and
  explicitly allowlisted env vars so allowlisted credentials stay out of `bwrap`
  argv, pins only the non-secret fixed container values with `--setenv`,
  handles merged-`/usr`
  symlinks, mounts `stage/` read-only directly for non-`pi` backends (for
  `backend: "pi"`, mounts an ephemeral `--tmpfs` at `$PI_CODING_AGENT_DIR` with
  `role.json` and optional `models.json` overlaid read-only so Pi's `auth.json`
  and `auth.json.lock` work without host writes or cross-worker contention) and
  `child/` read-write, rejects unsafe
  root/system/home workdirs and `StateDir`/`stage`/`child` overlap for all
  roles, supports optional `allowed_workdir_roots`, validates `.git` pointer
  targets for real Git metadata markers and safety bounds, overlays `.git`
  (plus linked-worktree `gitdir`/`commondir` targets, inside or outside
  `workdir`) and nested `read_only_binds` read-only after `--bind` for writable
  roles, verifies that any `roles.<name>.binary` (and its resolved symlink
  target) lies inside a read-only sandbox mount or fails closed with
  `ErrSandboxUnavailable`, and rewrites Pi's `--session` path to
  `/run/subagent/run/session.jsonl`.
  Live `bwrap` tests in `bwrap_integration_test.go` are strictly opt-in via
  `SUBAGENT_GUARD_LIVE_BWRAP_TESTS=1` in an isolated Linux VM.
- **Ephemeral role staging (`stage.go`)**: Writes only the resolved role
  definition to `<runDir>/stage/role.json` (`0700`/`0600`) and, when
  `sandbox.pi_models_path` is set for a `backend: "pi"` role with
  `sandbox.enabled: true`, stages a validated non-symlink JSON copy (`<= 1 MiB`)
  at `<runDir>/stage/models.json` (`0600`, overlaid read-only at
  `$PI_CODING_AGENT_DIR/models.json` over the ephemeral `--tmpfs`). Deletes the
  stage directory during teardown.
- **Single-writer locking (`lock.go`, `lock_unix.go`, `lock_other.go`, `privdir.go`)**:
  `EnsurePrivateDir` validates that `state_dir`, `runs/`, and `locks/` are
  absolute non-root, non-symlink directories owned by the effective user (on
  Unix) with no group/other permission bits, creating missing targets at `0700`
  and failing closed on pre-existing unsafe directories without chmodding them.
  Tracks active canonical workspace paths in-memory, rejects symlinked lock or
  hold files, and locks a `0600` SHA-256
  lockfile with non-blocking `flock` on Unix (fail-closed on non-Unix).
  Readonly roles take no lock. Unproven exits call `Hold(runID)` to persist a
  durable `0600` `<key>.held.json` marker so future supervisor instances keep
  refusing writes after `Manager.Close()` until cleared explicitly via
  `subagent-guard unlock --config <path> --workdir <dir>` (backed by
  `Manager.ClearHeld` / `WriterLocker.ClearHeld`, refusing if a live writable
  run is still active in that directory).

## Generic lifecycle hooks (`internal/hooks`)

Optional operator-configured `pre_start` and `post_exit` executables run
directly via `procgroup.Run` (no shell, empty `argv`, minimal `Env`, bounded
16 KiB UTF-8-sanitized output, configurable `timeout_s` default 30s) with JSON
event payloads on `stdin` (see
[examples/hooks/pre-start.sh](../examples/hooks/pre-start.sh)). On proven exit,
the writer lock releases and staged files are wiped before `post_exit` runs; a
failing `post_exit` forces `state = "failed"` and `teardown_held = true`. On
unproven exit, `post_exit` is skipped with `"held_unproven_exit"` and the
writer lock remains held.

## Pure-Go read-only `scout` backend (`internal/scout`)

Roles configured with `backend: "scout"` run in-process without spawning a
Node.js/Pi subprocess, Bubblewrap, `systemd-run`, or `WrapCommand`. They
validate workdirs with `sandbox.Planner.ValidateWorkdir`, require effective
network access and non-empty `api_key_env` when configured, enforce read-only
access through `os.Root` (`read`, `grep`, `find`, `ls`; blocking traversal,
`.git`, and symlinks), refuse HTTP redirects (`http.ErrUseLastResponse`), emit
NDJSON events directly into `runner.StreamReducer`, persist atomic `0600` JSONL
sessions (`<= 8 MiB`) for `continue`, run `pre_start`/`post_exit` hooks, and
report `sandbox.confinement: "os.Root"`. See [docs/scout.md](scout.md).

## Pi integration

- **Pi integration (`integrations/pi/`)**: Zero-dependency ES module package
  (`subagent-guard-pi`) containing `extensions/index.js`, `lib/*.js`, and
  `skills/subagent-workflow/SKILL.md`, tested with `node --test` and packed
  by `scripts/pack_pi.py` into `subagent-guard-pi-<version>.tgz`.
