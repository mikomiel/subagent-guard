# When to use subagent-guard

`subagent-guard` supervises bounded background worker runs with memory
admission, process-group reaping, proven-exit accounting, optional Bubblewrap
confinement, lifecycle hooks, and a stdio MCP server.

## Good fit

- A coding agent on a constrained Linux host needs background delegation
  without spawning unbounded Node.js processes or leaving orphan process trees.
- You want an operator-owned JSON configuration to decide which roles, tools,
  executables, sandbox mounts, network access, and hooks exist.
- You need a machine-readable distinction between supervisor-observed facts
  (`exit_state`, `changed_paths`, `hooks`, `sandbox`) and untrusted worker
  output.
- You want read-only code exploration with the in-process Go `scout` backend at
  low memory cost, or confined writer runs under Bubblewrap.
- Your client speaks MCP over stdio, or you use the Pi package extension.

## Not a good fit

- **Untrusted code isolation against a hostile OS user.** Bubblewrap
  confinement is not a VM or kernel boundary; processes outside the sandbox
  under the same account can inspect or modify supervisor state. Use a VM or
  container boundary for untrusted code.
- **A general cluster scheduler or queue.** There is one local supervisor per
  invocation, no distributed workers, no daemon, and no retry queue.
- **A model gateway or credential broker.** `subagent-guard` passes a configured
  environment variable to the worker or scout client; it does not store,
  rotate, or broker provider credentials.
- **A source of arbitrary commands.** Executables, hooks, Bubblewrap paths, and
  sandbox settings come only from the operator configuration file; MCP callers
  choose only configured role names, workdirs, prompts, and bounded wait/stop
  controls.
- **macOS or Windows workers.** Every backend, `scout` too, needs a readable
  `/proc/meminfo` for the memory check. Without it, no worker starts.

## Compared with simpler options

| Option | What it gives you | What it does not give you |
| --- | --- | --- |
| Shell `&` / `nohup` | Starts a process in the background. | No memory admission, no process-group proof of exit, no writer lock, no bounded output summary, no MCP envelope. |
| Harness-native subagents | Convenient delegation inside one coding-agent harness. | Lifecycle, memory and sandbox rules depend on the harness. No shared operator policy across harnesses, and no durable writer hold after an unproven exit. |
| `systemd-run --scope` | cgroup memory limits and process isolation. | No Bubblewrap filesystem allowlist, no per-run writer lock, no NDJSON reduction, no MCP server. (`cgroup_memory_max` wraps the worker command, outside Bubblewrap when both are enabled, with `systemd-run --user --scope` and `MemoryMax`.) |
| Container or VM | Strong isolation boundary. | Still needs an in-container supervisor for admission, process-group cleanup, hooks, and bounded result summaries; inside a typical container Bubblewrap also needs unprivileged user namespaces. |
| `subagent-guard` | Low-memory supervisor with admission guards, proven exits, optional Bubblewrap confinement, hooks, locking, and MCP/Pi integrations. | Not a VM/kernel boundary, not a distributed scheduler, not a secret broker. |

Some harnesses can also run whole sessions in the background, for example
[Claude Code agent view](https://code.claude.com/docs/en/agent-view). Check what
yours offers first.

## Choosing a backend

| Backend | Use for | Confinement |
| --- | --- | --- |
| `scout` | Read-only exploration with an OpenAI-compatible or Anthropic-compatible endpoint. | In-process `os.Root` path confinement and tool allowlist; no Bubblewrap. |
| `command` | Any operator-reviewed executable that emits NDJSON events. | Bubblewrap when `sandbox.enabled` is true. |
| `pi` | Headless Pi worker with Node heap caps and optional staged models config. | Bubblewrap when `sandbox.enabled` is true. |

See [Scout backend](scout.md), [Configuration reference](configuration.md), and
[Security policy](../SECURITY.md).
