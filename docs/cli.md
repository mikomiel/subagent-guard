# Command line reference

`subagent-guard` is a single binary with subcommands. For the JSON-emitting
commands below, machine-readable JSON is written to `stdout` as one line and
human diagnostics are written to `stderr`. (`--help` writes usage to `stdout`,
and `mcp` carries MCP protocol traffic on `stdout`.)

```sh
subagent-guard [options] [command]
```

| Global option | Meaning |
| --- | --- |
| `--version`, `-version`, `version` | Print `{"name":"subagent-guard","version":"X.Y.Z"}` to stdout and exit `0`. Extra arguments exit `2`. |
| `--help`, `-h` | Print usage to stdout and exit `0`. |

## Exit codes

Every subcommand follows the same convention:

| Code | Meaning |
| --- | --- |
| `0` | The command completed successfully (including explicit help); a run reached `state: "completed"`. |
| `1` | A run did not complete, a configuration/host check failed, a lock was held, input was rejected at runtime, or output could not be written. Diagnostics are on `stderr` unless the JSON document itself records the failure. |
| `2` | Invalid flags or arguments, unknown command, or missing required option or configuration path. The CLI prints a short diagnostic on `stderr` and writes nothing to `stdout`. |

## `run`

```sh
subagent-guard run --config PATH --role NAME --workdir DIR \
  [--prompt TEXT] [--wait-memory]
```

Starts one worker and blocks until it finishes.

- `--config PATH`: configuration file. Required.
- `--role NAME`: a role from `roles`. Required.
- `--workdir DIR`: workspace directory passed to the worker and checked by the
  sandbox planner. Required.
- `--prompt TEXT`: task prompt. Required for `pi` and `scout` roles; optional for
  `command` roles.
- `--wait-memory`: poll for `MemAvailable` headroom instead of failing
  immediately when the admission guard refuses the run.

On success it prints one run snapshot (JSON, see below) and exits `0` only when
`state` is `"completed"`. If the run fails, times out, is stopped, or is
unproven, the snapshot is still printed when a run ID was allocated and the
exit code is `1`. A runtime error may also print a diagnostic on `stderr`, but
an ordinary worker failure or timeout can be recorded only in the snapshot's
`error`, `state`, and `exit_state` fields, so callers must inspect the JSON
even when `stderr` is empty. Admission refusals before a run ID exists write
`stderr` and exit `1`.

## `continue`

```sh
subagent-guard continue --config PATH --run-id ID --prompt TEXT \
  [--workdir DIR] [--wait-memory]
```

Starts a new run seeded from a settled parent run's saved `session.jsonl`, then
waits for it and prints the new snapshot.

- `--workdir` overrides the parent workdir.
- The parent must exist, not be running, and have `exit_state: "proven"`; a
  proven completed, failed, or stopped parent is accepted. Use a session-backed
  role (`pi` or `scout`) whose saved session is usable; `command` roles run a
  fixed command and do not use the prompt or session.
- Exit code `0` requires the continued run to reach `state: "completed"`.

## `check`

```sh
subagent-guard check [--config PATH]
```

Validates the configuration and local paths offline, then prints one JSON
report and exits `0` when every check passed, `1` when a check failed or output
could not be written, or `2` on usage errors or a missing config. `--config`
falls back to `SUBAGENT_GUARD_CONFIG`. See
[Preflight and diagnostics](preflight.md) for check names and the report shape.

## `doctor`

```sh
subagent-guard doctor [--config PATH]
```

Runs every offline check plus live host checks (platform, `/proc/meminfo`,
Bubblewrap version, and an unprivileged user-namespace probe), prints one JSON
report, and uses the same exit codes and config fallback as `check`. See
[Preflight and diagnostics](preflight.md).

## `status`

```sh
subagent-guard status --config PATH --run-id ID
subagent-guard status --config PATH --all
```

With `--run-id ID`, prints the live or persisted run snapshot for `ID` as JSON
and exits `0`; a missing or invalid run ID exits `1` with the reason on
`stderr`. Without `--run-id` (or with `--all`), prints an object with `runs`
(every active and persisted snapshot) and `roles` (configured role summaries)
and exits `0`, matching the MCP `subagent_status` tool when `run_id` is
omitted. Passing both `--run-id` and `--all` exits `2`.

## `unlock`

```sh
subagent-guard unlock --config PATH --workdir DIR
```

Clears the durable `.held.json` writer-lock marker for `DIR` after an unproven
exit. Prints:

```json
{"workdir":"/workspace/example","cleared":true}
```

It refuses with exit `1` while a live writer still holds the workspace lock or
when the workdir cannot be resolved. Confirm no orphan process remains before
running it; see [Troubleshooting](troubleshooting.md).

## `mcp`

```sh
subagent-guard mcp [--config PATH]
```

Serves the stdio MCP server described in [MCP server](mcp.md).

- `--config` falls back to `SUBAGENT_GUARD_CONFIG`. If neither is set, it exits
  `2`.
- Diagnostics and panic logs go to `stderr`; protocol traffic uses
  `stdin`/`stdout`.
- A clean client EOF or context cancellation exits `0`; server errors exit `1`.

## Run snapshot fields

`run`, `continue`, and `status --run-id` print a `runner.JobSnapshot`:

| Field | Meaning |
| --- | --- |
| `run_id`, `parent_run_id`, `role`, `backend`, `workdir` | Run identity and target workspace. |
| `state` | `running`, `completed`, `failed`, `stopped`, or `unproven`. |
| `exit_code`, `exit_state`, `stopped`, `error` | Process exit facts. `exit_state` is `proven` only when the whole process group is confirmed gone; `stopped` is true only for explicit cancellation. |
| `started_at`, `finished_at` | UTC timestamps. |
| `session_path`, `output_path`, `stderr_path` | Artifact paths under the state directory; `output.ndjson` and `stderr.log`. |
| `turns`, `last_tool`, `usage`, `final_reply`, `reply_truncated` | Worker-derived summary parsed from stdout NDJSON; treat as untrusted. |
| `lines`, `bytes`, `malformed_lines`, `oversized_lines`, `spill_bytes`, `spill_truncated` | Bounded stream-reducer counters. |
| `git_repo`, `changed_paths`, `diff_stat`, `observation_error` | Supervisor-observed workspace Git state. |
| `sandbox` | `enabled`, `confinement` (`bwrap`, `os.Root`, or `none`), `readonly`, `allow_network`. |
| `hooks` | `pre_start`, `post_exit` status values (`none`, `passed`, `failed`, `held_unproven_exit`) and `teardown_held`. |
| `available_mb`, `reserved_mb` | Memory admission measurement and this run's reserve. |

The MCP envelope splits these into `supervisor_evidence` and `worker_output`;
see [MCP server](mcp.md).

## Related documents

- [Configuration reference](configuration.md)
- [Troubleshooting](troubleshooting.md)
