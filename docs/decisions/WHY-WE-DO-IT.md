# Why we do it

This file records choices that this project keeps. An agent proposes an entry
and the maintainer decides. An entry is never rewritten; a new entry
supersedes it.

## WHY-001: A configured sandbox fails closed

- **Status:** active, 2026-12-29
- **Decision:** A present `sandbox` block enables Bubblewrap by default for
  `command` and `pi` workers, which are refused rather than run unconfined on
  failure. Without the block, they run unconfined.
- **Why:** A failure must not end in work without limits. Missing binaries,
  invalid locks, unreadable memory information or hook failures deny
  execution.
- **Rejected:** Falling back to unconfined execution.
- **Evidence:** [SECURITY.md](../../SECURITY.md), "Trust boundaries", and
  [internal/config/config.go](../../internal/config/config.go).
- **Revisit when:** not recorded

## WHY-002: Read-only scouting runs inside the Go process

- **Status:** active, 2026-12-29
- **Decision:** The optional read-only `scout` backend runs inside the Go
  supervisor, not as a Node-backed subprocess. Writes and shell work use other
  backends.
- **Why:** It keeps read-only code exploration fast and light on memory.
- **Rejected:** A Node-backed subprocess for read-only exploration. The `pi`
  backend remains available.
- **Evidence:** [docs/scout.md](../../docs/scout.md), commit 4ca75ed.
- **Revisit when:** not recorded
