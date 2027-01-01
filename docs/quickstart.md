# Quickstart

This walkthrough takes an installed `subagent-guard` binary through one
background worker run and shows how to read the result. It needs no model
provider, network, or Pi installation.

The worker run requires Linux with a readable `/proc/meminfo` for the memory
check. On another platform no worker starts. The [README](../README.md) shows how
to install the binary.

## 1. Run one worker

The fastest first run uses the `command` backend. It starts an executable that
you configure and that prints NDJSON events on standard output. These commands
create a worker script and a configuration in a new directory:

```sh
Q="$HOME/subagent-guard-quickstart"
mkdir -p "$Q/work"

cat > "$Q/work/worker.sh" <<'SH'
#!/bin/sh
set -eu
printf '%s\n' '{"type":"tool_execution_start","toolName":"read"}'
printf '%s\n' '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"demo reply"}],"usage":{"input":4,"output":2,"totalTokens":6}}}'
SH

cat > "$Q/quickstart.json" <<JSON
{
  "max_concurrent": 1,
  "min_available_mb": 64,
  "state_dir": "$Q/state",
  "roles": {
    "demo": {
      "backend": "command",
      "command": ["/bin/sh", "$Q/work/worker.sh"],
      "readonly": true,
      "max_heap_mb": 64,
      "timeout_s": 30
    }
  }
}
JSON
```

Check the configuration. Expect `"ok": true`. See
[Preflight and diagnostics](preflight.md) for the other fields.

```sh
subagent-guard check --config "$Q/quickstart.json"
```

Run the worker. A `command` worker does not receive the prompt.

```sh
subagent-guard run \
  --config "$Q/quickstart.json" \
  --role demo \
  --workdir "$Q/work" \
  --prompt "demo"
```

## 2. Read the result

The command prints one JSON run snapshot on stdout. The important fields are
the supervisor's own observations, not anything the worker claims:

- `state` and `exit_state`: `completed` and `proven` mean the leader exited
  successfully, no live process-group members remained, and inherited pipes
  drained. They do not prove that a descendant which spawned a separate session
  and closed inherited pipes stayed in that group. This example does not enable
  Bubblewrap; set `sandbox.enabled: true` when you need filesystem confinement.
  The worker script lives inside the workdir so it remains reachable when
  Bubblewrap mounts only the workdir.
- `supervisor_evidence` (in the MCP envelope) and the snapshot's `sandbox`,
  `hooks`, `changed_paths`, and `diff_stat`: observed by the supervisor.
- `final_reply`, `turns`, `last_tool`, and `usage`: parsed from worker output.
  In the MCP envelope these appear under `worker_output` with
  `"untrusted": true`; do not treat them as verified facts.
- `available_mb` and `reserved_mb`: the memory admission decision.
- `stderr_path`, `output_path`, and `session_path`: paths under the state
  directory. `session_path` is a potential artifact: a fresh `command` run does
  not create it, while session-backed roles such as `pi` and `scout` write it.

Inspect the run later by ID with the CLI:

```sh
subagent-guard status --config "$Q/quickstart.json" --run-id <run_id>
```

When you are done, delete `~/subagent-guard-quickstart`.

Over MCP, `subagent_status` without `run_id` lists all known runs and configured
role summaries, and `subagent_stop` stops a running worker; see
[MCP server](mcp.md). To clear a durable unproven-exit writer hold after
confirming no orphan process remains, use
`subagent-guard unlock --config ... --workdir ...`; `unlock` only removes the
held marker and does not stop a running worker.

## 3. Run the repository demo

The repository ships a self-contained demo that wraps the same idea in a
script:

```sh
git clone https://github.com/mikomiel/subagent-guard && cd subagent-guard
go build -o /tmp/subagent-guard ./cmd/subagent-guard
SUBAGENT_GUARD_BIN=/tmp/subagent-guard examples/demo/run.sh
```

For a read-only role backed by the in-process `scout` loop over a local
OpenAI-compatible endpoint, see [scout backend](scout.md). Its end-to-end
offline test runs without any external service:

```sh
go test -run TestScoutDemoEndToEnd -v ./internal/runner
```

The demo workflow in CI runs both the script and this test on every pull
request that touches the example or runner code.
