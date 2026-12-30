# Client setup

`subagent-guard mcp` is a stdio-only MCP server: the client starts the process
and exchanges MCP messages over stdin and stdout. It opens no network listener
and accepts no executable, configuration, or hook path overrides over MCP, so
each client entry names the operator configuration file explicitly.

All examples use synthetic paths (`/workspace/example`) and a placeholder
configuration path (`/etc/subagent-guard/subagent-guard.json`). Replace them
with your real paths. Keep the operator configuration and hook executables
outside every workspace root granted to a writable role: a workspace worker
could otherwise modify the configuration or a hook and change what the
supervisor runs on the next start. The formats were checked against each
client's documentation in December 2026; examples are not run in the clients.

## Prerequisites

`subagent-guard` admits every worker, including `scout`, through the memory
guard that reads `/proc/meminfo` and fails closed when it is unavailable. Run
the server on a Linux host with readable `/proc/meminfo` that meets the
configured `min_available_mb`; a native macOS or Windows server can start but
every `subagent_spawn` will fail admission.

1. Install the `subagent-guard` binary (release archive or
   `go install github.com/mikomiel/subagent-guard/cmd/subagent-guard@latest`).
2. Create your operator configuration JSON outside your workspaces, such as
   `/etc/subagent-guard/subagent-guard.json`. Set top-level
   `sandbox.allowed_workdir_roots` to the workspace roots you want workers to
   use (for example `["/workspace/example/project"]`), and keep hook
   executables outside those roots. See
   [`examples/subagent-guard.json`](../examples/subagent-guard.json),
   [Configuration](configuration.md), [Scout backend](scout.md), and
   [Architecture](architecture.md) for field meanings and backend rules.
3. Confirm the binary starts the server:

   ```sh
   subagent-guard mcp --config /etc/subagent-guard/subagent-guard.json
   ```

   It waits on stdin for MCP messages; press Ctrl-D to exit. If the client
   cannot find the binary, use the full path from `command -v subagent-guard`
   (PowerShell: `(Get-Command subagent-guard).Source`). In JSON, write each `\`
   of a Windows path as `\\`.

If `--config` is omitted the server reads `SUBAGENT_GUARD_CONFIG`; passing
`--config` in the client entry is less dependent on the client's environment.
For `backend: "scout"` roles with `api_key_env`, the named environment variable
must be present in the environment the client launches the server with. The
server never prints key values.

The server exposes `subagent_spawn`, `subagent_status`, `subagent_wait`,
`subagent_stop`, and `subagent_continue`; see [MCP server](mcp.md). For a
Pi package with fenced background wakeups, see
[Pi integration](../integrations/pi/README.md).

## Claude Code

Add the server with the CLI:

```sh
claude mcp add --transport stdio subagent-guard -- \
  subagent-guard mcp --config /etc/subagent-guard/subagent-guard.json
```

Or add `.mcp.json` at the repository root:

```json
{
  "mcpServers": {
    "subagent-guard": {
      "command": "subagent-guard",
      "args": ["mcp", "--config", "/etc/subagent-guard/subagent-guard.json"]
    }
  }
}
```

The [Claude Code plugin](claude-code-plugin.md) packages the same server entry
together with the workflow skill.

## Claude Desktop

On a Linux host, open the configuration file:

- Linux: `~/.config/Claude/claude_desktop_config.json`

The macOS path (`~/Library/Application Support/Claude/claude_desktop_config.json`)
and Windows path (`%APPDATA%\Claude\claude_desktop_config.json`) can start the
stdio server, but worker admission still needs a Linux host with
`/proc/meminfo`; connect the desktop client to a Linux server process instead.

```json
{
  "mcpServers": {
    "subagent-guard": {
      "command": "/full/path/to/subagent-guard",
      "args": ["mcp", "--config", "/etc/subagent-guard/subagent-guard.json"]
    }
  }
}
```

Restart Claude Desktop after saving. An app started from the Dock or an
application menu may not see environment variables exported in a shell. The
client must pass the variable named by the role's `api_key_env` into the server
process (for example through its `env` block, or by launching the client from
an environment that already sets it).

## Cursor

Add to `.cursor/mcp.json` in the project or `~/.cursor/mcp.json` for every
project:

```json
{
  "mcpServers": {
    "subagent-guard": {
      "type": "stdio",
      "command": "subagent-guard",
      "args": ["mcp", "--config", "/etc/subagent-guard/subagent-guard.json"]
    }
  }
}
```

## VS Code

Add to `.vscode/mcp.json`:

```json
{
  "servers": {
    "subagent-guard": {
      "type": "stdio",
      "command": "subagent-guard",
      "args": ["mcp", "--config", "/etc/subagent-guard/subagent-guard.json"]
    }
  }
}
```

## Codex CLI

Add to `~/.codex/config.toml`:

```toml
[mcp_servers.subagent-guard]
command = "subagent-guard"
args = ["mcp", "--config", "/etc/subagent-guard/subagent-guard.json"]
```

## OpenCode

Add to `opencode.json`:

```json
{
  "mcp": {
    "subagent-guard": {
      "type": "local",
      "command": [
        "subagent-guard",
        "mcp",
        "--config",
        "/etc/subagent-guard/subagent-guard.json"
      ]
    }
  }
}
```

## Client environment notes

- `subagent-guard` reads worker admission and host state from the supervisor
  host: `/proc/meminfo` for every backend, the state directory, the configured
  workdir, and Bubblewrap for `pi`/`command` roles with sandbox enabled. Run the
  client on a Linux host that meets those prerequisites; `scout` roles run
  in-process without Bubblewrap but still require readable `/proc/meminfo`.
- Hooks configured in the JSON run with the privileges of the account that
  launched the MCP server. Point them only at operator-reviewed executables.
- The server writes diagnostics and panic logs only to stderr. Enable stderr
  display in the client when startup fails.
- See [MCP server](mcp.md), [Architecture](architecture.md), and
  [Security policy](../SECURITY.md) for startup contracts, writer-lock recovery
  with `unlock`, and trust boundaries.
