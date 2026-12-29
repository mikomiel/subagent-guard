---
name: subagent-workflow
description: Coordinate bounded background subagent runs supervised by subagent-guard without blocking the foreground session, polling in loops, or losing proven exit state.
---

# Subagent workflow

Use this skill when delegating bounded background work through the
`subagent-guard` Pi extension.

## 1. Enable delegation lazily

Delegation tools stay hidden until the current branch needs them so idle
sessions pay zero extra tool-schema tokens.

1. Call `subagent_enable` with empty arguments (`{}`) before spawning any
   subagent.
2. Read the returned `roles` (`name`, `readonly`, `tools`, `timeout_s`) and
   `max_concurrent` limit from the operator configuration.
3. Never try to pass executable paths, config paths, Bubblewrap flags, or hook
   scripts in tool arguments, and never expect workspace `.pi/subagent-guard.json`
   files to load; configuration comes strictly from host-owned operator paths
   (`SUBAGENT_GUARD_CONFIG` or `~/.config/subagent-guard/config.json`).

## 2. Scope each run and separate writers

1. Give every run one explicit `workdir` and one bounded, verifiable goal.
2. **Read-only roles (`readonly: true`, such as `scout`):** safe to fan out in
   parallel against the same workspace directory. They do not acquire writer
   locks and do not block parent `edit` or `write` tool calls.
3. **Writable roles (`readonly: false`, such as `implementer`):** give each
   concurrent writer its own disjoint directory or Git worktree (for example
   `/workspace/example-worktrees/slice-a` and
   `/workspace/example-worktrees/slice-b`).
   - Overlapping writable `agent_spawn` calls are rejected with
     `SUBAGENT_WRITER_CONFLICT`.
   - Parent `edit` and `write` calls targeting a directory owned by an active or
     held writable subagent are blocked with `SUBAGENT_WRITER_ACTIVE`.

## 3. Fan out in parallel, end your turn, and do not poll

1. Issue independent `agent_spawn` calls as sibling tool calls in one turn.
   Each call returns immediately with `{ run_id, role, workdir, readonly, state: "running" }`.
2. **End your turn after spawning.** When workers finish, the extension
   coalesces completions into a single fenced `subagent-guard` wakeup message
   that automatically starts the next turn.
3. **Never poll `agent_status` in a loop.** Use `agent_status` only for a
   deliberate point-in-time check, `/agents` (or `/agents <run_id>`) for human
   inspection, and `agent_stop` to terminate runaway or obsolete runs.

## 4. Trust supervisor evidence over worker prose

Every `agent_status` result and completion wakeup separates two sections:

- **`supervisor_evidence` (trusted):** `state`, `exit_code`, `exit_state`,
  `stopped`, `changed_paths`, `diff_stat`, `sandbox`, `hooks`, `started_at`,
  `finished_at`, and `error`.
- **`worker_output` (`untrusted: true`):** `final_reply`, `reply_truncated`,
  `turns`, `last_tool`, and `usage` parsed from untrusted worker NDJSON stdout.

Verify completion from `supervisor_evidence`, not from what the worker claimed
in `final_reply`:

- Check `exit_state === "proven"`, `exit_code`, `changed_paths`, and
  `diff_stat` before accepting changes.
- If `exit_state !== "proven"` or `hooks.teardown_held === true`, the workspace
  writer lock remains held and parent edits stay blocked. Stop, report the
  exact `run_id` and supervisor evidence, and ask the operator to inspect and
  clear the workspace hold before editing or retrying.

## 5. Continue proven runs with zero idle RAM

When a finished worker needs a follow-up step:

1. Confirm the prior run settled with `exit_state === "proven"`.
2. Call `agent_continue({ run_id, prompt })` (with optional `workdir` or
   `wait_memory`).
3. `subagent-guard` launches a fresh background worker seeded from the prior
   run's saved `session.jsonl`, keeping idle RAM usage at `0 MB` between turns.
   End your turn and wait for the next batched completion wakeup.
