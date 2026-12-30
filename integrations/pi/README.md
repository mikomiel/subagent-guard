# subagent-guard-pi

Zero-dependency Pi package for integrating the `subagent-guard` Go supervisor
with Pi coding-agent sessions.

## Overview

`subagent-guard-pi` provides a thin ES module extension and an on-demand
workflow skill while delegating memory admission, Bubblewrap confinement,
POSIX process-group reaping, workspace writer locking, and lifecycle hooks to
the `subagent-guard` binary.

Package layout:

- `extensions/index.js` — single thin Pi extension entrypoint (`export default function subagentGuard(pi, options = {})`).
- `lib/config.js` — operator-owned binary and JSON config discovery, validation, and strict tool-argument rejection of privileged overrides.
- `lib/runner.js` — background `subagent-guard` subprocess supervision (`run` / `continue`), live incremental `output.ndjson` tailing (zero timers when idle), and structured status envelopes.
- `lib/delivery.js` — session- and branch-fenced coalesced completion wakeups.
- `lib/guard.js` — symlink-safe parent `edit`/`write` guard for active and held writable subagents.
- `lib/ui.js` — sanitized below-editor progress widget and `/agents` command formatting.
- `skills/subagent-workflow/SKILL.md` — on-demand workflow instructions for bounded background delegation.

## Prerequisites

1. Install the `subagent-guard` binary on `PATH` (or set `SUBAGENT_GUARD_BIN`
   to an absolute path).
2. Create an operator-owned JSON configuration file outside the workspace (see
   `examples/subagent-guard.json` in the repository root). The extension
   resolves config strictly from host-owned locations in this order (workspace
   `.pi/subagent-guard.json` files are never auto-loaded):
   1. `options.configPath` (programmatic/test injection)
   2. `SUBAGENT_GUARD_CONFIG` environment variable
   3. `~/.config/subagent-guard/config.json`

## Key Capabilities

- **Lazy zero-schema-token activation:** Only `subagent_enable` is active by
  default. Calling `subagent_enable` verifies `subagent-guard --version` and
  the operator config, persists a branch-local `subagent-guard-enabled` entry,
  and exposes `agent_spawn`, `agent_status`, `agent_stop`, and
  `agent_continue`.
- **Fenced batched wakeups:** Completions arriving within `150ms` coalesce into
  one `subagent-guard` steer message separating supervisor-observed evidence
  (`state`, `exit_code`, `exit_state`, `stopped`, `changed_paths`, `diff_stat`,
  `sandbox`, `hooks`, `started_at`, `finished_at`, `error`) from untrusted
  worker NDJSON output (`final_reply`, `reply_truncated`, `turns`, `last_tool`,
  `usage`, `untrusted: true`). Wakeups pause across `session_before_*` and
  compaction, drop abandoned `/tree` branches, and terminate stale runs on
  session switch or shutdown.
- **Parent `edit`/`write` guard:** Intercepts `edit` and `write` calls targeting
  canonical paths (including symlinks, dangling symlinks, `"..*"` filenames,
  and non-existent nested files) inside any active, terminating, or
  unproven/teardown-held writable subagent workdir, as well as durable
  `<stateDir>/locks/*.held.json` markers across session switches and Pi
  restarts (even before `subagent_enable`). Read-only roles never block parent
  edits.
- **Below-editor widget & `/agents` command:** Shows active run count, role,
  elapsed time, and live `last_tool`, clearing itself when idle. `/agents`
  lists session runs and `/agents <run_id>` prints detailed supervisor evidence.

See [docs/pi-extension.md](../../docs/pi-extension.md) for the full operator and
tool reference.

## Release artifact

GitHub Releases attach `subagent-guard-pi-<version>.tgz`, built by
`scripts/pack_pi.py` with the release version and root Apache-2.0 `LICENSE`
staged into a clean temporary directory (including `extensions/`, `lib/`, and
`skills/`, and excluding `test/` and `node_modules/`).

## Local checks

```sh
npm --prefix integrations/pi test
python3 -I scripts/pack_pi.py --version 0.0.1 --output /tmp/sg-pack-test
rm -rf /tmp/sg-pack-test
```
