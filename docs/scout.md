# Pure-Go `scout` Backend

`backend: "scout"` is an optional read-only worker backend implemented in pure Go
(`internal/scout`) using only the standard library. It runs inside the
`subagent-guard` supervisor process instead of spawning a Node-backed `pi`
subprocess, keeping read-only codebase exploration fast and light on memory.

## When to use `scout` vs `pi`

| Dimension | `backend: "scout"` | `backend: "pi"` |
|---|---|---|
| Process model | In-process goroutine in `subagent-guard` | External `pi` (Node.js) subprocess |
| Memory footprint | Typical ~15 MB RSS target (no Node/V8 runtime) | Typical ~150 MB+ RSS per Node worker |
| Cold-start overhead | Sub-millisecond tool loop startup (see benchmark) | Node.js + CLI bootstrap per run |
| Mutation / writes | Never (`readonly` must be `true`) | Supports writable roles and full tools |
| Confinement | `os.Root` path confinement + tool allowlist | Bubblewrap (`bwrap`) when `sandbox.enabled` is `true` |
| Lifecycle hooks | `pre_start` and `post_exit` run identically | `pre_start` and `post_exit` run identically |
| Session resume | Atomic JSONL (`<= 8 MiB`, `0600`) for `continue` | Pi `--session` JSONL for `continue` |

Choose `scout` for parallel read-only exploration, code lookup, and constrained
hosts. Choose `pi` or `command` when a task needs writes, shell execution,
Bubblewrap filesystem mounts, or custom CLI features.

## Configuration

Role configuration lives strictly in operator config JSON. `api_key_env` names
an environment variable; secrets are never written into config files or staged
metadata.

### OpenAI-compatible role

```json
{
  "max_concurrent": 3,
  "min_available_mb": 256,
  "sandbox": {
    "enabled": true,
    "allow_network": true,
    "allowed_workdir_roots": ["/workspace/example"]
  },
  "roles": {
    "scout": {
      "backend": "scout",
      "api_family": "openai",
      "base_url": "https://api.example.test/v1",
      "model": "example-model",
      "api_key_env": "EXAMPLE_API_KEY",
      "effort": "medium",
      "readonly": true,
      "tools": ["read", "grep", "find", "ls"],
      "max_heap_mb": 64,
      "max_turns": 16,
      "timeout_s": 180
    }
  }
}
```

### Anthropic-compatible role

```json
{
  "max_concurrent": 3,
  "min_available_mb": 256,
  "sandbox": {
    "enabled": true,
    "allow_network": true,
    "allowed_workdir_roots": ["/workspace/example"]
  },
  "roles": {
    "scout_anthropic": {
      "backend": "scout",
      "api_family": "anthropic",
      "base_url": "https://api.example.test",
      "model": "example-claude-model",
      "api_key_env": "ANTHROPIC_API_KEY",
      "readonly": true,
      "tools": ["read", "grep", "find", "ls"],
      "max_heap_mb": 64,
      "max_turns": 16,
      "timeout_s": 180
    }
  }
}
```

For local inference servers on the same host, loopback `http://127.0.0.1`,
`http://localhost`, and `http://[::1]` URLs are permitted. Non-loopback
`http://` URLs are rejected.

### Validation defaults and rules

- `command` is rejected on `scout` roles.
- `model` is required (without CR, LF, or NUL characters).
- `api_family` is inferred from `provider` when `provider` is `"openai"` or
  `"anthropic"`; otherwise `api_family` must be set explicitly.
- `base_url` requires `https://` except for loopback hosts (`127.0.0.1`,
  `localhost`, `::1`), and rejects userinfo, whitespace, and NUL bytes.
- `readonly` defaults to `true` for `scout` and rejects explicit `false` (both
  in Go `internal/config` and in the Pi extension `integrations/pi/lib/config.js`).
- `tools` defaults to `["read", "grep", "find", "ls"]`; unknown or writable
  tool names are rejected.
- `max_heap_mb` defaults to `64`; `max_turns` defaults to `16` (valid range
  `1..64`).
- `scout`-only fields (`api_family`, `base_url`, `api_key_env`, `max_turns`) are
  rejected on `pi` and `command` roles.
- At runtime, `runner.Manager` fails closed if the role sets
  `allow_network: false`, if `sandbox.enabled` is `true` without effective
  `allow_network: true`, or if `api_key_env` is configured (non-empty) and the
  named environment variable is unset or empty. Omitting `api_key_env` permits
  unauthenticated endpoints (such as local loopback servers).
- `api_key_env` is resolved from `Options.BaseEnv` first (an explicit empty
  entry fails closed without falling back to host env), then process env.

## Security and confinement model

Because `scout` runs in-process without Bubblewrap, `systemd-run`, or
`WrapCommand`, confinement is enforced by dedicated Go boundaries:

- **Workspace validation**: `sandbox.Planner.ValidateWorkdir` runs before
  launch and enforces root/system/home rejections, `StateDir`/`stage`/`child`
  non-overlap, and `allowed_workdir_roots`.
- **Filesystem confinement (`os.Root`)**: All four tools (`read`, `grep`,
  `find`, `ls`) operate exclusively through Go's `os.Root` handle opened on the
  canonicalized workdir. Absolute paths, `..` traversal, NUL bytes,
  case-insensitive `.git` path segments (including nested `.git` directories
  and trailing dot/space variants such as `.git.`), and symlinks are blocked or
  skipped during directory walks.
- **Resource and input bounds**: Outputs are truncated to valid UTF-8 within
  32 KiB; `read` caps at 500 lines and refuses binary files (NUL in the first
  8 KiB); `grep` caps RE2 pattern length at 512 bytes, per-file reads at 2 MiB,
  and snippet lines at 300 bytes while skipping binary files.
- **HTTP hardening**: The client refuses HTTP redirects
  (`http.ErrUseLastResponse`) so credentials cannot follow cross-origin hops,
  caps response bodies at 4 MiB, and redacts the resolved API key from error
  messages.
- **Session persistence**: Conversations are stored as atomic `0600` JSONL
  files capped at 8 MiB under `<runDir>/child/session.jsonl`, enabling
  `continue` across supervisor invocations. For OpenAI-compatible thinking
  models, `reasoning_content` is persisted in `session.jsonl` and echoed back
  across multi-turn tool loops and `continue` runs, omitted when empty, and
  never emitted into `message_end` output.
- **Diagnostics**: Completed and active snapshots report
  `sandbox: {"enabled": true, "confinement": "os.Root", "readonly": true, "allow_network": true}`.
- **Cancellation and accounting**: `Stop` and `Close` cancel the run context
  and record `state: "stopped"`, `stopped: true`, `exit_state: "proven"`.
  When `timeout_s` expires first, the run settles as `state: "failed"`,
  `stopped: false`, `exit_state: "proven"` with a timeout error wrapping
  `context.DeadlineExceeded` (`state: "stopped"` / `stopped: true` is
  reserved for explicit `Stop`/`Close` cancellation across `command`, `pi`,
  and `scout`). Exhausting `max_turns` returns `ErrMaxTurnsExceeded`
  (`state: "failed"`, `exit_state: "proven"`). `pre_start` and `post_exit`
  hooks still execute with `"backend": "scout"` and `"readonly": true`.

## Benchmark

Measured on Linux (`amd64`) using a loopback `httptest` OpenAI-compatible
endpoint performing a `read` tool call followed by a final reply:

```sh
GOPROXY=off GOSUMDB=off go test -run '^$' -bench '^BenchmarkScout' -benchmem -benchtime 500ms ./internal/scout
```

Actual output:

```text
goos: linux
goarch: amd64
pkg: github.com/mikomiel/subagent-guard/internal/scout
cpu: AMD Ryzen 9 9950X 16-Core Processor
BenchmarkScoutColdStartAndToolLoop-24    	    1188	    478834 ns/op	   60054 B/op	     394 allocs/op
```

That measures ~0.48 ms per full cold-start-to-tool-loop execution with ~60 KiB
allocated per iteration (excluding real remote API latency). Live RSS scales
with Go runtime heap, concurrent requests, and payload size rather than spawning
a separate ~150 MB Node.js process per scout.
