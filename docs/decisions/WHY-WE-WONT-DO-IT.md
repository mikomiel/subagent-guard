# Why we will not do it

This file records things that this project does not do, on purpose. An agent
proposes an entry and the maintainer decides. An entry is never rewritten; a
new entry supersedes it.

## WONT-001: Callers cannot supply executables or sandbox settings

- **Status:** active, 2026-12-29
- **Decision:** Executables, hooks, Bubblewrap paths and sandbox settings come
  only from the configuration file of the person who runs the tool. MCP
  callers choose configured roles, workdirs, prompts and wait or stop
  controls.
- **Why:** Client input stays separate from executable paths, shell commands,
  credentials and permission changes.
- **Rejected:** Accepting commands or hook paths from MCP or CLI clients.
- **Evidence:** [docs/comparison.md](../../docs/comparison.md) and
  [SECURITY.md](../../SECURITY.md).
- **Revisit when:** not recorded

## WONT-002: No promise of isolation for untrusted code

- **Status:** active, 2026-12-29
- **Decision:** subagent-guard does not claim to isolate untrusted code from a
  hostile OS user. Use a VM or container boundary for that.
- **Why:** Bubblewrap is not a VM or kernel boundary. Processes outside the
  sandbox under the same account can inspect or modify supervisor state.
- **Rejected:** not recorded
- **Evidence:** [SECURITY.md](../../SECURITY.md) and
  [docs/comparison.md](../../docs/comparison.md).
- **Revisit when:** not recorded

## WONT-003: No cluster scheduler, daemon or queue

- **Status:** active, 2026-12-30
- **Decision:** Each invocation has one local supervisor. There are no
  distributed workers, daemon or retry queue.
- **Why:** One local process is enough. A daemon adds state and failures.
- **Rejected:** A general cluster scheduler or queue.
- **Evidence:** [docs/comparison.md](../../docs/comparison.md).
- **Revisit when:** not recorded
