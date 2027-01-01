# Stdio MCP Server

`subagent-guard mcp` exposes background worker supervision over standard
input/output using `github.com/modelcontextprotocol/go-sdk v1.9.1`. It registers
no network listener, accepts no executable or configuration overrides from MCP
clients, and writes all diagnostic and panic logs strictly to `stderr`.

## Start the server

```sh
subagent-guard mcp --config /etc/subagent-guard/subagent-guard.json
```

If `--config` is omitted, `subagent-guard mcp` reads `SUBAGENT_GUARD_CONFIG`.
If neither is set, it exits with code `2`. See
[examples/mcp-client.json](../examples/mcp-client.json) for a client snippet.

Keep the operator configuration file outside every worker workspace. A worker
that can write the file can change what the supervisor runs on the next start.
In that file, set an explicit workspace allowlist in the top-level `sandbox`
block:

```json
{
  "sandbox": {
    "allowed_workdir_roots": ["/workspace/example/project"]
  }
}
```

A present `sandbox` block enables Bubblewrap by default for `command` and `pi`
roles. `scout` roles run in the supervisor process and never use Bubblewrap. If
you set `sandbox.enabled` to `false`, only `scout` roles check the allowlist.
With the sandbox enabled, workers have no network unless `sandbox.allow_network`
or the `allow_network` field of the role is `true`. `scout` roles need it.

## Exposed tools

Every tool rejects unknown fields, malformed JSON, and invalid parameter types:

| Tool | Parameters | Purpose |
| --- | --- | --- |
| `subagent_spawn` | `role`, `workdir`, `prompt?`, `wait_memory?` | Start a background worker immediately and return its run envelope. |
| `subagent_status` | `run_id?` | Inspect one run envelope, or list all known runs and configured role summaries. |
| `subagent_wait` | `run_id?`, `run_ids?`, `mode?` (`any` \| `all`), `timeout_ms?` (`10..3600000`, default `120000`) | Block without busy-polling until `any` or `all` runs finish or `timeout_ms` elapses (`timed_out: true`, `isError: false`). |
| `subagent_stop` | `run_id` | Stop an active run's process group and return its settled run envelope. |
| `subagent_continue` | `run_id`, `prompt`, `workdir?`, `wait_memory?` | Resume a proven completed run's saved `session.jsonl` in a new background run (zero idle RAM between runs). |

No tool accepts `config`, `config_path`, `command`, `bwrap_path`, or hook paths.

## Supervisor evidence vs. untrusted worker output

Every run envelope separates facts observed by the supervisor from prose emitted
by the worker:

- `supervisor_evidence`: OS- and supervisor-observed facts only (`exit_code`,
  `exit_state`, `stopped`, `error`, `started_at`, `finished_at`, `git_repo`,
  `changed_paths`, `diff_stat`, `observation_error`, `sandbox`, `hooks`,
  `available_mb`, `reserved_mb`, and `stream_stats`).
- `worker_output`: untrusted output and counters parsed from worker stdout
  (`final_reply`, `reply_truncated`, `turns`, `last_tool`, `usage`, and
  `untrusted: true`).

Clients should treat all fields under `worker_output` as untrusted data and
rely on `supervisor_evidence` for exit provenance and file changes.
`state: "stopped"` and `stopped: true` are reserved for explicit `subagent_stop`
(`Stop` / `Close`) cancellation. When `timeout_s` expires first, `command`,
`pi`, and `scout` runs settle as `state: "failed"` (or `"unproven"` if exit is
unproven) with `stopped: false` and a timeout error wrapping
`context.DeadlineExceeded`.

## Clearing durable unproven-exit holds

When a worker exits with `exit_state: "unproven"`, `subagent-guard` persists a
`0600` `.held.json` writer-lock marker. After verifying no orphan process
remains, clear the hold explicitly from the CLI:

```sh
subagent-guard unlock --config /etc/subagent-guard/subagent-guard.json --workdir /workspace/example/project
```

## MCP Tasks evaluation

`github.com/modelcontextprotocol/go-sdk v1.9.1` does not yet implement the
experimental MCP Tasks API (`CreateTaskResult`, `tasks/get`, `tasks/cancel`).
Using `subagent_spawn` together with bounded `subagent_wait` (`any` or `all`)
and `subagent_stop` delivers portable asynchronous supervision across all
standard MCP clients today without relying on unstandardized protocol fields.
