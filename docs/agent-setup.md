# Agent-assisted setup

Paste one of these prompts into a coding agent that can read the repository and
run local commands. The prompts are written for a pinned release tag so the
agent reads documentation and examples that match a version. Replace the tag
with a release that contains this guide and the documents it references, or use
a local clone at the matching commit; older tags predate some referenced
documents. Replace the paths with your own.

Each prompt tells the agent to ask before using `sudo` or changing global
configuration, never to ask you to paste credentials into chat, and never to
disable TLS verification or weaken sandbox settings.

## Read-only scout setup

Use this when you want a low-memory read-only background role backed by an
OpenAI-compatible or Anthropic-compatible endpoint.

```text
Read README.md, SECURITY.md, docs/configuration.md, docs/preflight.md,
docs/clients.md, and docs/scout.md from
https://github.com/mikomiel/subagent-guard at the pinned tag vX.Y.Z (or a local
clone at that tag), and help me set up a read-only subagent-guard scout role.

Ask me first:
1. My OS and architecture, and which MCP client or harness I use.
2. The absolute config path and workspace directory I want to use.
3. The API family (openai or anthropic), base URL, model name, and the name of
   the environment variable that holds my API key. Do not ask me to paste the
   key value.
4. Whether the endpoint is loopback or remote.

Then:
- Check that subagent-guard is installed and print `subagent-guard --version`.
  If it is missing, give me the exact install command for the pinned tag and
  wait for me to run it.
- Create the configuration with a read-only scout role, `allow_network` set
  only as required for my endpoint, `api_key_env` set to my variable name, and
  `allowed_workdir_roots` set to the selected workspace directory itself (not
  its parent). Ask me before allowing any broader or additional root. Use no
  real credentials and do not print environment values.
- Run `subagent-guard check --config <path>` and
  `subagent-guard doctor --config <path>` with the same environment my client
  uses, and explain any failed check without weakening fail-closed defaults.
- Add the client configuration using docs/clients.md, and tell me to restart
  my client. Do not edit global client configuration without asking.
- Run a short read-only scout prompt only if I confirm the API endpoint is
  reachable and I am ready for a request.
- Ask me before using sudo or editing global configuration, and never disable
  TLS verification or weaken sandbox settings.
```

## Confined writer setup with Bubblewrap

Use this on Linux when a `command` or `pi` role needs writes, hooks, or
Bubblewrap confinement.

```text
Read README.md, SECURITY.md, docs/configuration.md, docs/preflight.md,
docs/cli.md, and docs/troubleshooting.md from
https://github.com/mikomiel/subagent-guard at the pinned tag vX.Y.Z (or a local
clone at that tag), and help me configure one confined writer role.

Ask me first:
1. My Linux distribution and whether Bubblewrap is installed.
2. The absolute config path, workspace project path, and state directory.
3. Whether the role should use `backend: "command"` or `backend: "pi"` and the
   absolute executable path if it is not on PATH.
4. Whether a pre_start or post_exit hook is needed and its reviewed executable
   path.

Then:
- Verify prerequisites with `bwrap --version` and the namespace probe in
  docs/troubleshooting.md. Do not disable sandboxing or change system settings
  without asking me first.
- Write the config with `sandbox.enabled: true`, `fallback: "fail"`,
  `allow_network` only if the role needs it, `allowed_workdir_roots` set to the
  selected workspace directory itself (not its parent), and an explicit
  `max_heap_mb` and `timeout_s`. Ask me before allowing any broader or
  additional root.
- If I ask for a hook, create or review a small executable that reads the
  documented JSON event on stdin, fails closed, and never logs secrets. Do this before
  `check` and `doctor`, or run both again after you create the hook.
- Run `subagent-guard check --config <path>` and
  `subagent-guard doctor --config <path>`. Explain failures such as missing
  Bubblewrap, restricted user namespaces, or rejected workdirs.
- Never ask me to paste credentials into chat.
- Show the first run command and explain how to read its result rather than
  trusting worker prose. The CLI prints a flat snapshot with top-level
  `exit_state`, `changed_paths`, and `hooks`. MCP tools return these fields
  under `supervisor_evidence`.
- Ask me before using sudo or editing global configuration, and never disable
  TLS verification or weaken sandbox settings.
```

## MCP client and Claude Code plugin setup

```text
Read README.md, SECURITY.md, docs/configuration.md, docs/clients.md,
docs/claude-code-plugin.md, and docs/mcp.md from
https://github.com/mikomiel/subagent-guard at the pinned tag vX.Y.Z (or a local
clone at that tag), and help me connect my MCP client to subagent-guard.

Ask me first which client I use (Claude Code, Claude Desktop, Cursor, VS Code,
Codex CLI, OpenCode, or Pi), my OS, and the absolute path to my operator JSON
configuration.

Then give me the exact client entry from docs/clients.md, using the full
binary path if `subagent-guard` is not on my PATH. For Claude Code, offer the
plugin route from docs/claude-code-plugin.md as an alternative. Remind me that
the server is stdio-only, that configuration cannot be overridden over MCP,
that hooks and sandboxed workers run with my account's privileges, and that
provider environment variables must be present in the environment that starts
the client. Never ask me to paste API keys into chat. Ask me before using
sudo or editing global configuration, and never disable TLS verification or
weaken sandbox settings.
```

## Related documents

- [Security policy](../SECURITY.md)
- [Configuration reference](configuration.md)
- [Preflight and diagnostics](preflight.md)
- [Client setup](clients.md)
- [Troubleshooting](troubleshooting.md)
