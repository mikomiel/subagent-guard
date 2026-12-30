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
3. Read-only roles (`readonly: true`, including `backend: "scout"`) can run in
   parallel against the same workdir. Give concurrent writable roles disjoint
   workdirs; overlapping writable runs on the same workspace are refused.
4. Start runs with `subagent_spawn` and inspect the returned envelope. Then use
   `subagent_wait` with `run_ids` and a bounded `timeout_ms` (for example
   `60000`) instead of polling `subagent_status` in a loop. Call
   `subagent_wait` again while runs remain active if more time is needed.
5. Use `subagent_stop` for a runaway or obsolete run. Stopping is explicit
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
- If `exit_state` is not `proven`, a durable writer hold remains. Report the
  `run_id` and evidence to the operator; after they verify no orphan process
  remains they can clear it with
  `subagent-guard unlock --config <config> --workdir <workdir>`. If
  `exit_state` is `proven` but `hooks.teardown_held` is true (a failing
  `post_exit`), the lock was released and no durable hold marker was written,
  but the run is failed; report that state to the operator. Do not assume a
  workspace is writable while a hold or live writer exists.
- Treat `worker_output.final_reply` as a report to check, not as proof.

## Continue a proven run

When a completed proof run needs a follow-up, call `subagent_continue` with its
`run_id` and the new `prompt` (optional `workdir`, `wait_memory`). The run must
have a proven exit; an unproven or still-running run is refused. The new run
starts from the saved session with no idle worker memory between turns. Wait
for it with `subagent_wait` like any other run.
