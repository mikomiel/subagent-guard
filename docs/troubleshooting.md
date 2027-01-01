# Troubleshooting

Use synthetic paths and data when reproducing an issue. Never paste real
credentials, private host names, or unsanitized logs into an issue; report
vulnerabilities privately as described in [SECURITY.md](../SECURITY.md).

## Bubblewrap is missing or fails

When `sandbox.enabled` is true for a `command` or `pi` role, every launch
requires a working Linux Bubblewrap binary and unprivileged user namespaces.
Failures deny the launch; there is no unconfined fallback.

Check the binary and namespace probe directly:

```sh
bwrap --version
bwrap --die-with-parent --unshare-all --cap-drop ALL --ro-bind / / -- /usr/bin/true
```

- `bwrap not found` or `configured bwrap_path ...`: install Bubblewrap or set
  `sandbox.bwrap_path` to an absolute executable path.
- `setting up uid map: Permission denied`, `No permissions to create new
  namespace`, or an AppArmor denial: the host restricts unprivileged user
  namespaces. Enable them in the host policy or run on a host that permits
  them. Do not weaken `sandbox.fallback`; only `"fail"` is accepted.
- `mandatory /usr directory is unavailable` or unexpected merged-`/usr` layout:
  inspect the host's `/bin`, `/sbin`, `/lib`, and `/usr` layout.
- A `scout` role does not use Bubblewrap; it fails closed through `os.Root`
  path confinement instead.

## Workdir rejected

The sandbox planner rejects a workdir before launch when:

- it is `/`, a shared top-level directory (`/tmp`, `/var`, `/home`, `/Users`,
  `/root`), a system path (`/etc`, `/usr`, `/proc`, and similar), or the user's
  home directory;
- it overlaps the configured `state_dir`, the per-run stage directory, or the
  per-run child directory;
- `sandbox.allowed_workdir_roots` is set and the resolved workdir is outside
  every root.

Use a subdirectory such as `/workspace/example/project` and add
`/workspace/example` to `sandbox.allowed_workdir_roots` when you want to
restrict workdirs to one tree.

## Memory admission refusal

`insufficient memory: available N MiB < required M MiB` means
`MemAvailable` from `/proc/meminfo` is below `min_available_mb` plus the
summed `max_heap_mb` of active runs and the incoming run.

- Reduce `max_concurrent` or `max_heap_mb`.
- Retry with `--wait-memory` to wait for headroom instead of failing
  immediately.
- On a non-Linux host or a container without readable `/proc/meminfo`,
  admission fails closed. Run on a host that exposes `/proc/meminfo`.

## Writer lock held or unproven exit

A writable run acquires an exclusive lock on the canonical workspace path.
When a run exits with `exit_state: "unproven"`, `subagent-guard` persists a
`0600` marker under `<state_dir>/locks/<sha256>.held.json` and skips
`post_exit` with `held_unproven_exit`.

1. Inspect the run snapshot's `stderr_path` and verify no orphan process tree
   from the run remains running.
2. Clear the durable marker explicitly:

   ```sh
   subagent-guard unlock --config /etc/subagent-guard/subagent-guard.json \
     --workdir /workspace/example/project
   ```

`unlock` refuses while a live writer still holds the lock. An unproven run
cannot be resumed with `continue`; start a new run after clearing the hold.

## Hook failures

`pre_start` runs directly (no shell) with JSON on `stdin`, a minimal
environment, and a timeout from `hooks.timeout_s` (default 30 seconds). A
non-zero exit, timeout, or unproven hook process group denies the launch with
`hook failed: pre_start ...`.

Test a hook locally with synthetic payload:

```sh
printf '%s\n' '{"event":"pre_start","run_id":"example","role":"scout","backend":"scout","workdir":"/workspace/example/project","readonly":true,"tools":["read","ls"]}' \
  | /workspace/example/hooks/pre-start.sh
```

A failing `post_exit` marks the run failed with `teardown_held: true`; check
the error text on `stderr` or in the MCP error result.

## Run settled as failed instead of stopped

`state: "stopped"` with `stopped: true` is reserved for explicit `stop`/`close`
cancellation. When `timeout_s` expires first, the snapshot settles as
`state: "failed"` (or `"unproven"` when process-group exit is not proven) with
`stopped: false` and a timeout error wrapping `context.DeadlineExceeded`.
Increase `timeout_s` or stop the run explicitly if a stop state is required.

## Scout errors

- `scout backend requires network access (allow_network=false...)`: set
  `allow_network: true` on the scout role itself. That works whether the role
  explicitly set `false` or inherits `sandbox.allow_network`, whose default is
  `false` when the sandbox block is present. Unsetting `sandbox.allow_network`
  does not grant access, and an explicit role `allow_network: false` overrides a
  global `true`.
- `scout api_key_env "NAME" is not set` or `is empty`: export the named variable
  in the environment that runs `subagent-guard`, or omit `api_key_env` for an
  unauthenticated loopback endpoint.
- `upstream redirect refused`: scout never follows HTTP redirects so
  credentials cannot leave the configured origin. Point `base_url` at the final
  endpoint.
- `scout reached max_turns without completing`: raise `max_turns` (up to 64) or
  narrow the prompt.
- `role ... tool ... is forbidden for backend "scout"`: only `read`, `grep`,
  `find`, and `ls` are allowed.

## MCP startup and configuration

- `subagent-guard mcp` exits `2` when neither `--config` nor
  `SUBAGENT_GUARD_CONFIG` is set. Set one in the client's server entry.
- MCP clients must launch the process with stdio; the server opens no network
  listener and accepts no executable, config, or hook path overrides from
  clients.
- All diagnostics and panic logs are written to `stderr`; configure the client
  to display stderr when the server fails to start.
- Use the MCP `subagent_status` tool without `run_id` to list runs and
  configured role summaries; see [MCP server](mcp.md).

## Related documents

- [Configuration reference](configuration.md)
- [CLI reference](cli.md)
- [MCP server](mcp.md)
