# subagent-guard

[![CI](https://github.com/mikomiel/subagent-guard/actions/workflows/ci.yml/badge.svg)](https://github.com/mikomiel/subagent-guard/actions/workflows/ci.yml)
[![License](https://img.shields.io/github/license/mikomiel/subagent-guard)](LICENSE)

Run background workers for coding agents on Linux, with memory checks and process cleanup.

A coding agent that starts background workers can fill the memory of a small
machine and leave processes behind. `subagent-guard` checks free memory before
it starts a worker. When the run ends, it kills what is left in the process
group of the worker, and it tells you if it could not prove that the group is
gone. Use it as an [MCP](https://modelcontextprotocol.io) server or from the
command line.

Workers run on Linux only. A
[Bubblewrap](https://github.com/containers/bubblewrap) sandbox is available, but
it is off until you add a `sandbox` block to the configuration. It is not a
boundary for untrusted code.

## What you get

- **A memory check before each start.** A worker is refused when available
  memory is below your limit plus the memory reserved for the new worker and for
  the active workers of the same server. Separate `run` commands do not count
  each other.
- **Process cleanup with a clear result.** `exit_state` is `proven` or
  `unproven`. After an unproven exit of a worker that may write, its directory
  stays locked for other such workers until you clear it.
- **Settings that the caller cannot change.** Executables, hooks and sandbox
  settings come only from your configuration file. An MCP client picks a role,
  a directory and a prompt.
- **Short results.** The client gets a bounded summary. Over MCP, facts seen by
  the supervisor are kept apart from untrusted worker output.

## Try it

You need Linux with `curl`, `tar`, `git` and `sha256sum`. You do not need a
model, an API key or root access.

```sh
VERSION=$(curl -fsSLI -o /dev/null -w '%{url_effective}' \
  https://github.com/mikomiel/subagent-guard/releases/latest | sed 's|.*/v||')
ARCH=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
NAME="subagent-guard_${VERSION}_linux_${ARCH}"
URL="https://github.com/mikomiel/subagent-guard/releases/download/v${VERSION}"

curl -fsSLO "$URL/$NAME.tar.gz" && curl -fsSLO "$URL/SHA256SUMS" &&
  sha256sum --check --ignore-missing SHA256SUMS && tar -xzf "$NAME.tar.gz" &&
  install -D -m 755 "$NAME/subagent-guard" ~/.local/bin/subagent-guard &&
  git clone --depth 1 https://github.com/mikomiel/subagent-guard &&
  SUBAGENT_GUARD_BIN=~/.local/bin/subagent-guard subagent-guard/examples/demo/run.sh
```

The demo prints one JSON object. Some of its fields:

```json
{
  "state": "completed",
  "exit_state": "proven",
  "final_reply": "demo reply",
  "available_mb": 13255,
  "reserved_mb": 64
}
```

The demo worker leaves a `sleep` process behind on purpose. `"exit_state":
"proven"` means that no live process was left in its group. The demo runs
without the sandbox.

Put `~/.local/bin` on your `PATH`, then follow the
[quickstart](docs/quickstart.md) to run a worker with your own configuration.

### Other ways to install

- **Go 1.27.5 or later:**
  `go install github.com/mikomiel/subagent-guard/cmd/subagent-guard@latest`.
  Your Go `bin` directory must be on `PATH`.
- **Container image:** `ghcr.io/mikomiel/subagent-guard` for Linux `amd64` and
  `arm64`. See [Container image](docs/container.md), also for its limits.
- **macOS archives** are on the
  [releases page](https://github.com/mikomiel/subagent-guard/releases). They can
  start the server, but workers do not run there.

Optional: check where an archive was built. This needs a recent
[GitHub CLI](https://cli.github.com) and `gh auth login`.

```sh
gh attestation verify "$NAME.tar.gz" --repo mikomiel/subagent-guard
```

The same command works for the Pi package, `subagent-guard-pi-<version>.tgz`.

## Use it from your coding agent

You need the binary and a configuration file first. Start from
[examples/subagent-guard.json](examples/subagent-guard.json). It uses `pi` roles
with the sandbox on and the network off. Change the example provider and model
names. If the model is remote, set `allow_network` to `true` and add the name of
your API key variable to `env_allowlist`. Then run
`subagent-guard doctor --config <path>`. It does not test the connection to the
model. A coding agent can do these steps with you: see
[Agent-assisted setup](docs/agent-setup.md).

- **Claude Code:** the plugin adds the MCP server and a skill. It does not
  install the binary. Then
  [give it your configuration file](docs/claude-code-plugin.md#configure).

  ```sh
  claude plugin marketplace add mikomiel/subagent-guard
  claude plugin install subagent-guard@subagent-guard
  ```

- **Cursor, VS Code, Codex CLI, OpenCode, Claude Desktop:** copy the
  configuration from [Client setup](docs/clients.md).
- **Pi:** use the [Pi extension](docs/pi-extension.md).
- **MCP Registry:** the name is `io.github.mikomiel/subagent-guard`.

## What can a worker be?

| Backend | What runs | Confinement |
| --- | --- | --- |
| `scout` | A read-only file explorer inside the Go process. It calls an OpenAI-compatible or Anthropic-compatible API. | Path checks in the process, no Bubblewrap |
| `pi` | The [Pi](https://pi.dev) coding agent, which you install. | Bubblewrap, if you turn it on |
| `command` | A fixed command from your configuration that prints JSON events. It does not receive the prompt. | Bubblewrap, if you turn it on |

Claude Code, Codex and other MCP clients can start these workers. They are not
worker types. See [Choosing a backend](docs/comparison.md#choosing-a-backend).

## Do you need it?

Yes, if:

- a coding agent starts workers on a Linux machine with limited memory
- you want one configuration file to decide what workers may run
- you need to know whether a worker really exited

No, if:

- the subagents built into your coding agent are enough
- you need to isolate untrusted code: use a virtual machine
- you need a queue, a daemon or more than one machine

See also [Compared with simpler options](docs/comparison.md#compared-with-simpler-options).

## Limits

- It manages only the workers that it starts. It does not find or stop
  processes left by other tools.
- `proven` covers the process group of the worker. Without Bubblewrap, a process
  that moves to its own session can escape it.
- The memory check is not a hard limit on a running worker. `cgroup_memory_max`
  adds one for `pi` and `command` workers, and needs `systemd-run`.
- Bubblewrap is not a virtual machine or a kernel boundary. See the
  [security policy](SECURITY.md).

## Documentation

- [Quickstart](docs/quickstart.md): one worker run from start to end
- [Configuration](docs/configuration.md): every field, default and rule
- [CLI](docs/cli.md): commands, JSON output and exit codes
- [Troubleshooting](docs/troubleshooting.md): sandbox, memory, lock, hook and MCP failures
- [Architecture](docs/architecture.md): design, sandbox model and hooks
- [All documentation](docs)

Questions and bugs: [open an issue](https://github.com/mikomiel/subagent-guard/issues/new/choose).
To change the code, read [Contributing](CONTRIBUTING.md) and the
[code of conduct](CODE_OF_CONDUCT.md). Report a vulnerability in private, as the
[security policy](SECURITY.md) says.

## License

[Apache-2.0](LICENSE)
