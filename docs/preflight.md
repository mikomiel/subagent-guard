# Preflight and diagnostics

`subagent-guard check`, `subagent-guard doctor`, and `subagent-guard status`
help operators verify a configuration and host before delegating work. All
three write one JSON document to `stdout` and keep diagnostics on `stderr`.

## Offline configuration check

```sh
subagent-guard check --config /etc/subagent-guard/subagent-guard.json
```

`check` parses and validates the configuration, then verifies local
prerequisites without starting a worker or using the network:

| Check name | What it verifies |
| --- | --- |
| `config` | The JSON file exists, is within the size limit, and passes strict validation. |
| `roles` | Lists the configured role names in sorted order. |
| `state_dir` | The state directory is an absolute non-root path, any existing `state_dir`, `runs/`, or `locks/` is a non-symlink directory owned by the effective user with no group or other permission bits, and `state_dir` (or its nearest existing parent) accepts a temporary directory probe. |
| `hooks.pre_start`, `hooks.post_exit` | Each configured hook exists, is a regular file, and is executable. |
| `sandbox.read_only_binds` | Each configured bind path exists. |
| `sandbox.allowed_workdir_roots` | Each configured root exists and is a directory. |
| `role.<name>` | The role backend is usable: the `pi` binary or `command` executable is present and executable, `scout` has effective network access, and a configured `api_key_env` is set and non-empty. |

Only env variable presence is reported; values are never printed.

## Live host preflight

```sh
subagent-guard doctor --config /etc/subagent-guard/subagent-guard.json
```

`doctor` runs every `check` and adds live host checks:

| Check name | What it verifies |
| --- | --- |
| `platform` | Reports `GOOS/GOARCH`; fails when Bubblewrap confinement is enabled for a non-`scout` role on a non-Linux host. |
| `meminfo` | Reads `/proc/meminfo` and compares `MemAvailable` with `min_available_mb`. |
| `bwrap` | Resolves `sandbox.bwrap_path` or `bwrap` in `PATH` and runs `bwrap --version`. Reports `not required` when no enabled role needs Bubblewrap. |
| `bwrap.userns` | Runs a minimal `bwrap --unshare-all --cap-drop ALL --ro-bind / / -- true` probe so a missing or restricted unprivileged user namespace is reported before a worker fails closed. |

`doctor` does not launch a worker, start the MCP server, write into a workspace,
or print secret values.

## JSON report

Both commands print one object:

```json
{
  "mode": "doctor",
  "config_path": "/etc/subagent-guard/subagent-guard.json",
  "ok": true,
  "roles": ["implementer", "scout"],
  "checks": [
    {"name": "config", "required": true, "ok": true, "detail": "valid"},
    {"name": "meminfo", "required": true, "ok": true, "detail": "available 8192 MiB, min_available_mb 1024"},
    {"name": "bwrap", "required": true, "ok": true, "detail": "/usr/bin/bwrap (bubblewrap 0.12.0)"}
  ]
}
```

`ok` is `true` only when every check passed. If the configuration file cannot
be loaded, the report still contains a failed `config` check.

## Exit codes

| Code | Meaning |
| --- | --- |
| `0` | Every check passed, or help was requested. |
| `1` | At least one check failed, or JSON output could not be written. |
| `2` | Invalid flags, unexpected arguments, or missing `--config` / `SUBAGENT_GUARD_CONFIG`. |

`--config` falls back to `SUBAGENT_GUARD_CONFIG` when omitted, matching
`subagent-guard mcp`.

## Listing runs without a run ID

```sh
subagent-guard status --config /etc/subagent-guard/subagent-guard.json --all
```

`status` accepts either `--run-id ID` (one run snapshot, the existing behavior)
or no run ID / `--all` (every active and persisted run plus configured role
summaries, matching the `subagent_status` MCP tool when `run_id` is omitted).
The list shape is:

```json
{
  "runs": [],
  "roles": [
    {"name": "scout", "backend": "scout", "readonly": true, "tools": ["read", "grep", "find", "ls"], "max_heap_mb": 64, "timeout_s": 180}
  ]
}
```
