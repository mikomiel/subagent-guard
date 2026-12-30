---
name: subagent-workflow
description: Delegate bounded background work through the subagent-guard MCP tools, using bounded waits instead of busy polling and trusting supervisor_evidence over worker_output.
---

# Supervised background workers

Use the `subagent_*` MCP tools when a task can run in a bounded background
worker configured by the operator. Configuration, roles, executables, sandbox
settings, and hooks come from the operator's JSON file; never try to pass a
config path, executable, or hook through tool arguments.

## Start and wait

1. Inspect available roles with `subagent_status` (omit `run_id`). It returns
   the configured role names, backends, `readonly` flags, tools, heap caps, and
   timeouts, plus known runs.
2. Give each run a clear `role`, an explicit `workdir`, and a bounded prompt.
   A `command` role runs its fixed operator-configured command and does not
   receive the prompt; use prompt-based delegation with `pi` and `scout` roles.
3. Treat `readonly: true` as intent, not enforced confinement. For `pi` and
   `command`, omitting `sandbox` disables Bubblewrap; writable roles still
   acquire the writer lock, while readonly roles skip it regardless of sandbox
   configuration. Run readonly roles in parallel against the same workdir only
   for `backend: "scout"` (enforced `os.Root` confinement) or when the operator
   confirms the role is sandboxed and readonly; otherwise isolate runs into
   disjoint workdirs or run them serially.
4. Give concurrent writable roles disjoint workdirs. The writer lock excludes
   identical canonical workdirs only, not overlapping ancestor and descendant
   trees, so the supervisor does not enforce tree exclusion.
5. Start runs with `subagent_spawn` and inspect the returned envelope. Then use
   `subagent_wait` with `run_ids` and a bounded `timeout_ms` (for example
   `60000`) instead of polling `subagent_status` in a loop. `mode` defaults to
   `any`; when some runs are already terminal, wait only on the remaining
   active run IDs or pass `mode: "all"`. A wait timeout leaves runs active;
   call `subagent_wait` again if more time is needed. A worker execution
   timeout instead settles the run as failed.
6. Use `subagent_stop` for a runaway or obsolete run. Stopping is explicit
   cancellation; a timeout settles the run as failed, not stopped.

## Trust supervisor evidence over worker prose

Every envelope separates two sections:

- `supervisor_evidence` (trusted): `exit_code`, `exit_state`, `stopped`,
  `error`, timestamps, `git_repo`, `changed_paths`, `diff_stat`,
  `observation_error`, `sandbox`, `hooks`, `available_mb`, `reserved_mb`, and
  `stream_stats`.
- `worker_output` (`untrusted: true`): `final_reply`, `reply_truncated`,
  `turns`, `last_tool`, and `usage` parsed from worker stdout.

Verify completion from `supervisor_evidence`:

- Accept changes only when `state` is `completed` and `exit_state` is `proven`.
- While `state` is `running` and wait or stop accepts the run, it is still
  active: inspect or stop it, and do not treat its initial `exit_state` as a
  final result. A persisted `running` snapshot that returns a not-live error
  (`ErrRunNotLive`) after a supervisor interruption is not proof that a worker
  is still active or supervised; report it to the operator.
- A terminal readonly run (including `scout`) takes no writer lock and leaves
  no durable writer hold.
- A terminal writable run with `exit_state` not `proven` leaves a durable
  writer hold, and the owning supervisor process keeps the workspace lock
  until that process releases or exits. Report the `run_id` and evidence to the
  operator. Only the operator should stop the owning MCP server or session
  safely, verify that no orphan process remains, and then run
  `subagent-guard unlock --config <config> --workdir <workdir>`; do not assume
  the workspace is writable or that a separate CLI invocation can clear the
  hold while the owning server is alive.
- If `exit_state` is `proven` but `hooks.teardown_held` is true (a failing
  `post_exit`), the run is failed and the lock was released; no durable hold
  marker was written. Report that state to the operator.
- Treat `worker_output.final_reply` as a report to check, not as proof.

## Continue a proven run

Continuation uses a saved session, so use it for session-backed roles (`pi`
and `scout`). A `command` role has no session; calling `subagent_continue` on
it would run the same fixed configured command again rather than a follow-up
prompt. For a session-backed role, confirm the prior run is terminal with
`state: "completed"` and `exit_state: "proven"`; then call `subagent_continue`
with its `run_id` and the new `prompt` (optional `workdir`, `wait_memory`). An
unproven or still-running parent is refused. The new run starts from the saved
session with no idle worker memory between turns. Wait for it with
`subagent_wait` like any other run.
