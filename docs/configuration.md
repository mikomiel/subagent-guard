# Configuration reference

`subagent-guard` reads one JSON configuration file (maximum 1 MiB). Parsing is
strict: unknown keys, duplicate keys, explicit `null` values, and negative
numbers are rejected. Integer fields treat `0` as "use the default"; other
lower or upper bounds fail validation. Examples use synthetic paths such as
`/workspace/example`.

The file is passed with `--config`. `mcp`, `check`, and `doctor` also fall back
to `SUBAGENT_GUARD_CONFIG`; `run`, `continue`, `status`, and `unlock` require
`--config`:

```sh
subagent-guard run --config /etc/subagent-guard/subagent-guard.json \
  --role scout --workdir /workspace/example/project --prompt "Inspect the tree"
```

## Top-level fields

| Field | Type | Default | Validation and meaning |
| --- | --- | --- | --- |
| `max_concurrent` | integer | `3` | `1..64`. Maximum active runs per supervisor manager, including runs admitted but not yet started. Each process has its own manager, so independent CLI processes that share a `state_dir` do not share this count. |
| `min_available_mb` | integer | `1024` | `>= 64`. `MemAvailable` from `/proc/meminfo` must be at least this plus the summed `max_heap_mb` reserve of the active and incoming runs of one supervisor manager. Reservations of other processes are not counted, even with the same `state_dir`. |
| `max_output_bytes` | integer | `65536` | `1024..16777216`. Cap on reduced worker output kept in memory for the run summary. |
| `grace_period_ms` | integer | `3000` | `50..60000`. Grace window between `SIGTERM` and `SIGKILL` for process groups and hooks. |
| `max_retained_runs` | integer | `200` | `1..10000`. Maximum finished runs kept on disk (in-memory cache retains at most `min(max_retained_runs, 64)` finished entries; older entries load from `meta.json` on demand). Active, `state: "running"`, unproven, `teardown_held`, pinned `continue` parent, and `.held.json`-referenced runs are never pruned. |
| `run_retention_hours` | integer | `168` | `1..8760`. Maximum age in hours for finished proven runs on disk before best-effort pruning removes them. Protected runs are never pruned. |
| `state_dir` | string | `<os.TempDir()>/subagent-guard-<uid>` | Absolute non-root path, non-whitespace, no NUL bytes. Stores per-run directories, logs, metadata, and writer lock files. Missing directories are created `0700` and files `0600`; pre-existing `state_dir`, `runs/`, and `locks/` entries must be non-symlink directories owned by the effective user with no group or other permission bits, or runs and preflight fail closed. |
| `cgroup_memory_max` | boolean | `false` | When true, wraps `pi` and `command` worker commands with `systemd-run --user --scope -p MemoryMax=<max_heap_mb + 64>M` outside Bubblewrap. `scout` runs in-process and is not wrapped. |
| `sandbox` | object | omitted: disabled | Omitting the whole block sets `sandbox.enabled` to `false` (unconfined for `command` and `pi` roles). A present block defaults `sandbox.enabled` to `true` and fails closed. `null` is rejected. |
| `hooks` | object | disabled, `timeout_s: 30` | Optional `pre_start` and `post_exit` executables. `null` is rejected. |
| `roles` | object | required | Non-empty map of role name to role object. Names match `^[a-z0-9][a-z0-9_-]{0,63}$`. |

## `sandbox`

| Field | Type | Default | Validation and meaning |
| --- | --- | --- | --- |
| `enabled` | boolean | `true` when the `sandbox` block is present | When false, `command` and `pi` workers are not wrapped in Bubblewrap. `scout` always uses its in-process `os.Root` confinement. |
| `bwrap_path` | string | `bwrap` from `PATH` | Absolute path, not `/`. Used instead of `PATH` lookup. |
| `fallback` | string | `"fail"` | Only `"fail"` is accepted; there is no unconfined fallback. |
| `allow_network` | boolean | `false` | Adds `--share-net` and mounts `/etc/resolv.conf` and `/etc/hosts` when readable. A role-level `allow_network` overrides this value. |
| `read_only_binds` | string array | empty | Absolute paths. Every path must exist, must not be `/`, and must not overlap `state_dir`, the per-run stage directory, or the per-run child directory. A non-readonly role cannot bind a path that equals or contains its writable workdir. Paths inside the workdir are mounted read-only after the workdir bind. |
| `allowed_workdir_roots` | string array | empty (any safe workdir) | Absolute directory roots. A requested workdir must resolve inside one root. Each root is rejected if it is a shared/system location such as `/`, `/tmp`, `/var`, `/home`, `/root`, `/etc`, `/usr`, or a system prefix. |
| `env_allowlist` | string array | empty | Environment variable names matching `[A-Za-z_][A-Za-z0-9_]{0,127}` forwarded from the supervisor environment into the sandboxed worker. |
| `pi_models_path` | string | empty | Absolute path, not `/`, no CR/LF. For `backend: "pi"` roles with `sandbox.enabled: true`, the path must be an existing regular non-symlink file containing a JSON object of at most 1 MiB; a validated copy is staged as a read-only `models.json` overlay inside the ephemeral tmpfs `$PI_CODING_AGENT_DIR` mount. Malformed or unreadable files fail the launch closed. |

The Bubblewrap command always includes `--die-with-parent --new-session
--unshare-all --cap-drop ALL` and launches with a filtered `cmd.Env` containing
only fixed container defaults (`PATH`, `HOME`, `TMPDIR`, `PI_CODING_AGENT_DIR`,
and `NODE_OPTIONS`) plus explicitly allowlisted variables so allowlisted
credentials never appear in Bubblewrap argv. Only the fixed non-secret container
constants (`HOME`, `TMPDIR`, `PI_CODING_AGENT_DIR`, and `NODE_OPTIONS`) are
also passed via `--setenv`, and the Node.js heap cap is passed through
`NODE_OPTIONS=--max-old-space-size=<max_heap_mb>`. It limits only the old-space
memory of Node.js processes, not of other programs. It is not the optional
cgroup memory limit (`cgroup_memory_max`). Missing `bwrap`, missing
`/usr`, invalid `.git` pointers, inaccessible mounts, or any planner error
denies the launch.

## `hooks`

Hooks run as direct executables, without a shell or arguments, with a minimal
environment (`PATH`, `TMPDIR`, `LC_ALL=C`) and JSON on `stdin`. Output on
`stdout` and `stderr` is bounded to 16 KiB and sanitized to UTF-8.

| Field | Type | Default | Validation and meaning |
| --- | --- | --- | --- |
| `pre_start` | string | empty | Absolute non-root executable path; missing, non-regular, or non-executable files fail the launch. Receives `{event, run_id, role, backend, workdir, readonly, tools}`. Exit `0` allows launch; anything else denies it. |
| `post_exit` | string | empty | Absolute non-root executable path. Receives run outcome fields including `state`, `exit_code`, `exit_state`, `stopped`, `teardown_held`, `changed_paths`, and `diff_stat`. A non-zero exit or timeout marks the run failed with `teardown_held: true`. |
| `timeout_s` | integer | `30` | `1..600`. Per-hook timeout. |

On a proven exit, writer locks release and staged files are removed before
`post_exit` runs. On an unproven exit, `post_exit` is skipped with
`"held_unproven_exit"` and the durable writer hold stays in place.

## `roles.<name>`

Every role requires a `backend`: `pi`, `command`, or `scout`.

| Field | Type | Default | Validation and meaning |
| --- | --- | --- | --- |
| `backend` | string | required | `pi`, `command`, or `scout`. |
| `binary` | string | `"pi"` | `pi` only. Absolute non-root path, no CR/LF. With sandbox enabled, the binary and its resolved symlink target must lie inside a read-only sandbox mount (`/usr`, `/usr/local`, or `sandbox.read_only_binds`). |
| `command` | string array | — | `command` only, required. Executable must be non-empty; no argument may contain NUL bytes. Forbidden for `pi` and `scout`. |
| `provider` | string | empty | Passed to `pi` as `--provider`. For `scout`, `"openai"` or `"anthropic"` infers `api_family`. No NUL bytes. |
| `model` | string | empty | Passed to `pi` as `--model`. For `scout`, required, non-empty, no CR/LF/NUL. |
| `api_family` | string | inferred for `scout` | `scout` only: `openai` or `anthropic`. Required unless `provider` is `openai` or `anthropic`. Forbidden on `pi` and `command`. |
| `base_url` | string | required for `scout` | `scout` only. `https://`, or `http://` only for loopback hosts (`127.0.0.1`, `localhost`, `::1`). No userinfo, whitespace, or NUL bytes. Trailing `/` is trimmed. |
| `api_key_env` | string | empty | `scout` only. Environment variable name matching `[A-Za-z_][A-Za-z0-9_]{0,127}`. When non-empty, the variable must be set and non-empty at run time, or the run fails closed. Omitting it permits unauthenticated endpoints such as local loopback servers. Values are never logged. |
| `max_turns` | integer | `16` | `scout` only: `1..64`. Exhausting turns fails the run with `max_turns` reached. Forbidden on other backends. |
| `effort` | string | empty | `""`, `low`, `medium`, or `high`. Used as `--thinking` for `pi`, and as `reasoning_effort` for `scout` with the `openai` API family. The `anthropic` family does not send it. |
| `readonly` | boolean | `false` for `pi`/`command`; `true` for `scout` | Readonly runs mount the workdir read-only (Bubblewrap), take no writer lock, and skip writer-hold checks. `scout` rejects explicit `false`. |
| `allow_network` | boolean | unset (inherit `sandbox.allow_network`) | Overrides sandbox network access for this role. `scout` fails closed when this is `false`, or when `sandbox.enabled` is true and the effective value is false. |
| `env_allowlist` | string array | empty | Additional environment variable names forwarded for this role. |
| `tools` | string array | `scout`: `read`, `grep`, `find`, `ls`; `pi`: unset | Names match `[a-zA-Z0-9_.-]+`. With `pi`, passed as `--tools`. With `scout`, only `read`, `grep`, `find`, and `ls` are accepted. |
| `max_heap_mb` | integer | `512` for `pi`/`command`; `64` for `scout` | `64..65536`. Reserved in the memory admission check for every backend. For `pi`/`command` it also sets `NODE_OPTIONS=--max-old-space-size`, which limits only Node.js old-space memory, not arbitrary command processes. Separately, when `cgroup_memory_max` is true, `systemd-run` sets a cgroup memory limit of `max_heap_mb + 64` MiB on the worker; `scout` runs in-process and only reserves it during admission. |
| `timeout_s` | integer | `300` | `1..86400`. Per-run timeout. A timeout settles the run as failed (or unproven) with `stopped: false`, not as an explicit stop. |

## State directory layout

Under the effective state directory:

```text
runs/<run_id>/meta.json       atomic 0600 snapshot
runs/<run_id>/output.ndjson   raw worker NDJSON spill (capped)
runs/<run_id>/stderr.log      bounded 64 KiB worker stderr
runs/<run_id>/child/          child mount, session.jsonl, or scout session
runs/<run_id>/stage/          ephemeral role config (removed on teardown)
locks/<sha256>.lock           0600 writer lock file
locks/<sha256>.held.json      durable 0600 unproven-exit marker
locks/retention.lock          0600 cross-process retention lock
```

Run directories are created `0700`. Writer locks are keyed by the canonical
workdir path; readonly roles never acquire a lock.

## Related documents

- [CLI reference](cli.md)
- [Troubleshooting](troubleshooting.md)
- [Scout backend](scout.md)
- [MCP server](mcp.md)
- [Architecture](architecture.md)
