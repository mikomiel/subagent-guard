# Benchmarks and measurement

The repository includes Go benchmarks for the in-process `scout` backend. They
measure the supervisor-side cold-start and tool-loop overhead against a local
loopback HTTP stub. They do not measure model latency, network latency, or the
memory footprint of external `pi`/Node workers.

## Run the scout benchmark

From the repository root with Go 1.27.5 or later:

```sh
GOPROXY=off GOSUMDB=off go test -run '^$' -bench '^BenchmarkScout' \
  -benchmem -benchtime 500ms ./internal/scout
```

The output reports nanoseconds per cold-start-to-tool-loop execution, bytes
allocated per operation, and allocations per operation. Exact numbers depend on
CPU, Go version, and host load, so compare runs on the same host rather than
copying figures between machines. [Scout backend](scout.md#benchmark) records
one example run and what it measures.

## Measure memory of a live run

Memory admission uses `MemAvailable` from `/proc/meminfo` and each role's
`max_heap_mb`. To observe a real worker on Linux:

1. Start a short run with a configured role and keep its `run_id`.
2. While it is active, inspect the supervisor and child processes with your
   usual process tooling (for example `ps -e -o pid,ppid,rss,comm`, which does
   not show prompts or process arguments).
3. After it exits, compare the run snapshot's `available_mb` and
   `reserved_mb` with the measured RSS.

## Measure without external services

The existing offline tests exercise the scout loop, stream reducer, locking,
and hooks against local stubs without a remote provider:

```sh
go test -run 'TestManagerScoutBackendLifecycleAndPolicies|TestStreamReducerMultiMiBAndOversizedLine' -v ./internal/runner
go test -run TestScoutOpenAIMultiTurnAndSessionContinue -v ./internal/scout
```

## Reporting benchmark changes

When a change claims a performance effect, include the exact command, Go
version, OS/architecture, and before/after output from the same host. Do not
publish fabricated numbers or compare unlike hardware. Synthetic paths only in
any committed output.
