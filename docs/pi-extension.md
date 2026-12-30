# Pi Extension (`subagent-guard-pi`)

`integrations/pi` packages a zero-dependency Node.js (`>=20`, ESM) Pi extension
and `subagent-workflow` skill that connect Pi sessions to the `subagent-guard`
Go supervisor.

## Architecture and trust boundary

The extension stays intentionally thin:

- **Supervisor ownership:** Process-group reaping, `/proc/meminfo` memory
  admission, Bubblewrap confinement, Git workspace diffing, durable writer
  locks, and `pre_start`/`post_exit` hooks all run inside the `subagent-guard`
  Go binary.
- **Operator-only configuration:** The extension reads operator configuration
  strictly from host-owned locations and refuses privileged override parameters
  (`config_path`, `binary_path`, `command`, `bwrap_path`, `hooks`, `state_dir`,
  `env_allowlist`, `pi_models_path`, etc.) in every tool call.
- **Evidence separation:** Every status snapshot and completion wakeup separates
  strictly supervisor-observed OS/filesystem evidence (`state`, `exit_code`,
  `exit_state`, `stopped`, `changed_paths`, `diff_stat`, `sandbox`, `hooks`,
  `started_at`, `finished_at`, `error`) from untrusted worker NDJSON stdout
  fields (`worker_output`: `final_reply`, `reply_truncated`, `turns`,
  `last_tool`, `usage`, `untrusted: true`).
- **Single-entrypoint packaging:** `extensions/index.js` is the only file under
  `extensions/` so Pi's `./extensions` directory loader never treats helper
  modules under `lib/` as standalone extensions.

## Installation and configuration

Install the `subagent-guard` binary and place `subagent-guard-pi-<version>.tgz`
(or `integrations/pi/`) in your Pi package configuration.

### Binary discovery

1. `options.binaryPath` (programmatic/test override; must be absolute when set)
2. `SUBAGENT_GUARD_BIN` environment variable (must be absolute when set)
3. `"subagent-guard"` resolved via `PATH` (default only when both overrides are unset)

### Config discovery

Configuration is loaded strictly from host-owned locations outside the target
workspace:

1. `options.configPath` (programmatic/test override; must be absolute when set)
2. `SUBAGENT_GUARD_CONFIG` environment variable (must be absolute when set)
3. `~/.config/subagent-guard/config.json`

Explicit config paths and `state_dir` must be absolute non-root paths and are
never resolved against session `cwd`.

Workspace-local files such as `<cwd>/.pi/subagent-guard.json` are intentionally
**never** auto-loaded, so untrusted repository contents or parent write tools
cannot inject `roles.*.command`, `sandbox`, or `hooks` settings.

Example setup:

```sh
export SUBAGENT_GUARD_BIN="/usr/local/bin/subagent-guard"
export SUBAGENT_GUARD_CONFIG="$HOME/.config/subagent-guard/config.json"
```

The extension reads the operator JSON file read-only (capped at `1 MiB`) to
discover configured role names, each role's `readonly` flag, `tools`,
`timeout_s`, global `max_concurrent` (default `3`), and `state_dir` (default
`<tmpdir>/subagent-guard-<uid>`). Sensitive role fields such as `command` or
host hook paths are never returned to the model.

## Lazy activation (zero idle schema tokens)

To avoid spending context tokens on delegation tool schemas in sessions that do
not spawn workers:

- **`setActiveTools` runtimes (standard Pi):** All five tools are registered
  during extension init so Pi binds them, and `session_start` / `session_tree`
  remove `agent_spawn`, `agent_status`, `agent_stop`, and `agent_continue` via
  `pi.setActiveTools(...)` unless the current branch carries a
  `subagent-guard-enabled` custom entry.
- **Minimal runtimes without `setActiveTools`:** Only `subagent_enable` is
  registered at init; the four delegation tools are registered lazily inside
  `subagent_enable`.
- **Fail-closed execution guard:** Calling any delegation tool before
  `subagent_enable` fails immediately with `SUBAGENT_NOT_ENABLED`.

Calling `subagent_enable({})`:

1. Runs `subagent-guard --version` directly via `execFile` (no shell) and
   validates the JSON version payload.
2. Reads and validates the operator config JSON.
3. Appends a branch-local `subagent-guard-enabled` entry via `pi.appendEntry`.
4. Activates the four delegation tools and returns `max_concurrent` plus safe
   role summaries (`name`, `readonly`, `tools`, `timeout_s`).

## Tool reference

### `subagent_enable`

- Exposure: `model-only`
- Arguments: `{}` (rejects unknown or privileged parameters)
- Returns: `{ enabled, binary_version, max_concurrent, roles }`

### `agent_spawn`

- Arguments:
  - `role` (string, required): configured role name
  - `workdir` (string, required): existing workspace directory (resolved via `realpathSync` against session `cwd`)
  - `prompt` (string, required): non-empty task prompt
  - `wait_memory` (boolean, optional): pass `--wait-memory` to `subagent-guard`
- Behavior:
  - Enforces `max_concurrent` (`SUBAGENT_MAX_CONCURRENT`) and local
    single-writer exclusion across overlapping canonical workdirs for
    `readonly: false` roles (`SUBAGENT_WRITER_CONFLICT`).
  - Launches `subagent-guard run --config <cfg> --role <role> --workdir <canonWorkdir> --prompt <prompt> [--wait-memory]`
    without a shell.
  - Waits up to `startupCheckMs` (default `120ms`) to surface immediate
    admission/config/hook failures (`SUBAGENT_SPAWN_FAILED`) or bind the
    newly created `<stateDir>/runs/<run_id>/meta.json`.
  - Returns `{ run_id, role, workdir, readonly, state: "running" }` immediately.
    Both the early handle ID and discovered supervisor `run_id` are accepted by
    all tools and `/agents`.

### `agent_status`

- Arguments: `{ run_id? }`
- Returns structured status for one run (or `{ active_count, runs }` for all
  session runs), separating supervisor-observed `supervisor_evidence` (`state`,
  `exit_code`, `exit_state`, `stopped`, `changed_paths`, `diff_stat`,
  `sandbox`, `hooks`, `started_at`, `finished_at`, `error`) from untrusted
  `worker_output` (`final_reply`, `reply_truncated`, `turns`, `last_tool`,
  `usage`, `untrusted: true`).

### `agent_stop`

- Arguments: `{ run_id }`
- Sends `SIGTERM` to the active `subagent-guard` child process with a bounded
  `SIGKILL` fallback, waits for it to settle, and returns the settled status
  envelope.

### `agent_continue`

- Arguments: `{ run_id, prompt, workdir?, wait_memory? }`
- Verifies the referenced run is finished and recorded `exit_state === "proven"`
  (otherwise rejects with `SUBAGENT_NOT_RESUMABLE`), then spawns
  `subagent-guard continue --config <cfg> --run-id <go_run_id> --prompt <prompt> [--workdir <dir>] [--wait-memory]`
  in the background. Workers consume `0 MB` idle RAM between turns because
  continuation launches a fresh process seeded from saved `session.jsonl`.

## Fenced batched completion wakeups

Each `agent_spawn` and `agent_continue` captures `{ sessionId, leafId }` at
launch time.

- **Coalescing:** Completions arriving within `coalesceMs` (default `150ms`,
  unref'd timer) batch into one `pi.sendMessage` call with
  `customType: "subagent-guard"`, `display: true`, `deliverAs: "steer"`, and
  `triggerTurn: true`.
- **Delivery retry:** If `pi.sendMessage` is temporarily unavailable or throws,
  pending runs stay queued (without duplicating on re-entrant callbacks) and
  retry on an unref'd exponential-backoff timer (default base `250ms`, cap
  `2000ms`, up to `5` retries). Exhausting retries stops the timer while
  keeping items queued for the next lifecycle trigger; branch switches, session
  switches, and shutdown cancel retries and retire affected runs.
- **Preflight hold and cancelled-dialog recovery:** `session_before_switch`,
  `session_before_fork`, and `session_before_tree` pause wakeup delivery
  without dropping pending runs. Because Pi emits no explicit cancel event if
  a user presses Escape on a `/tree` or switch prompt, held wakeups recover
  deterministically on interactive `input`, `agent_start`, `tool_call`, or an
  unref'd idle check (`preflightRecoveryMs`, default `250ms`) once
  `ctx.isIdle() === true` in the unchanged session.
- **Compaction hold and flush:** `session_before_compact` pauses wakeups;
  `session_compact` and `session_compact_failed` clear the compaction hold and
  flush pending wakeups for the unchanged session and branch.
- **Tree branch fencing:** `session_tree` checks `sessionManager.getLeafId()`
  (and branch ancestry when available). Navigating to a different branch
  retires pending and late wakeups from the abandoned branch so results never
  wake an unrelated branch.
- **Session switch retirement:** `session_start` with a new `sessionId` sends
  `SIGTERM` to prior-session runs, drops pending wakeups, resets branch
  activation state, and clears the widget.
- **Shutdown cleanup:** `session_shutdown` clears all timers, sends `SIGTERM`
  to live children, and closes delivery.

## Parent `edit`/`write` guard

The `tool_call` hook intercepts parent `edit` and `write` calls (`input.path`
or `input.file_path`) and resolves the effective path using
longest-existing-ancestor `realpathSync` (including dangling symlink targets)
against session `cwd`.

- Blocks with `{ block: true, reason: "SUBAGENT_WRITER_ACTIVE: ..." }` whenever
  the canonical target overlaps any directory owned by:
  - a running or still-terminating writable (`readonly: false`) subagent
    (including one sent `SIGTERM` on a `session_start` switch until it proves
    clean exit),
  - a finished writable subagent whose teardown was held
    (`exit_state !== "proven"` or `hooks.teardown_held === true`), or
  - a durable `<stateDir>/locks/*.held.json` unproven-exit lock marker on disk
    (enforced even across Pi restarts and before `subagent_enable` is called);
    existing `state_dir` and `locks/` directories are verified via `lstatSync`
    to be non-symlink, current-UID-owned directories with no group/other
    permission bits, failing closed as `unreadable_locks_dir` otherwise. An
    unreadable or malformed operator config, or an invalid, relative, or `"/"`
    `state_dir`, also fails closed rather than falling back to the default
    `state_dir`.
- Never blocks when only read-only (`readonly: true`) subagents are active or
  when writable subagents exited with `exit_state === "proven"` and
  `teardown_held === false` and no durable `.held.json` lock remains.

## Live progress widget and `/agents` command

- **Zero idle timers:** While at least one run is active, a single unref'd
  interval incrementally tails each run's `<stateDir>/runs/<run_id>/output.ndjson`
  from its last byte offset to update `last_tool` (`tool_execution_start`) and
  `turns`. When zero runs are active, the interval stops and the widget clears
  to `undefined`.
- **Below-editor widget:** Calls
  `ctx.ui.setWidget("subagent-guard", lines, { placement: "belowEditor" })`
  with control-character-sanitized compact lines showing active count, role,
  elapsed `Ns`/`NmNs`, and `last_tool`.
- **`/agents` command:**
  - `/agents` lists active and retained finished runs in the current session
    (oldest settled non-blocking runs are evicted beyond the session cap).
  - `/agents <run_id>` displays detailed supervisor evidence (`workdir`,
    `state`, `exit_code`, `exit_state`, `sandbox`, `hooks`, `changed_paths`,
    `diff_stat`), untrusted `final_reply`, and a bounded `stderr` tail.

## Troubleshooting

| Error code | Cause and resolution |
| --- | --- |
| `SUBAGENT_NOT_ENABLED` | Call `subagent_enable` on the current branch first. |
| `SUBAGENT_CONFIG_ERROR` | Operator config missing, unreadable, oversized (`> 1 MiB`), or invalid JSON. |
| `SUBAGENT_BINARY_ERROR` | `subagent-guard --version` failed or returned invalid JSON. |
| `SUBAGENT_INVALID_ARGUMENTS` | Missing required fields, unknown keys, invalid workdir, or attempted override of operator-owned fields. |
| `SUBAGENT_MAX_CONCURRENT` | Active runs reached `max_concurrent`; wait for a completion wakeup or stop an unneeded run. |
| `SUBAGENT_WRITER_CONFLICT` | Another active or held writable subagent overlaps the requested `workdir`; use a disjoint worktree. |
| `SUBAGENT_WRITER_ACTIVE` | Parent `edit`/`write` overlaps an active or held writable subagent; wait for proven exit or clear the hold after operator inspection. |
| `SUBAGENT_NOT_RESUMABLE` | Target run is still running or finished without `exit_state: "proven"`. |
| `SUBAGENT_SPAWN_FAILED` | `subagent-guard` failed immediately during startup (admission guard, lock hold, or `pre_start` hook refusal). |
