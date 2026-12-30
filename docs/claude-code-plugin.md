# Claude Code plugin

The plugin adds two things to Claude Code: the `subagent-guard` MCP server
entry and the skill `subagent-workflow`.

The plugin does not install the `subagent-guard` binary. Install it first from
a release archive or with Go:

```sh
go install github.com/mikomiel/subagent-guard/cmd/subagent-guard@latest
```

The binary must be on the `PATH` of the shell that starts Claude Code on a
Linux host with readable `/proc/meminfo` (every backend, including `scout`,
fails admission otherwise). You also need an operator configuration JSON file,
such as `/etc/subagent-guard/subagent-guard.json`, kept outside every
worker-writable workspace root and hook directory. Set top-level
`sandbox.allowed_workdir_roots` to your workspace roots and keep hook
executables outside them; a writable worker that can modify its configuration
or hooks could change what the supervisor executes on the next start.

## Install

```sh
claude plugin marketplace add mikomiel/subagent-guard
claude plugin install subagent-guard@subagent-guard
```

## Configure

Start `claude` and run:

```text
/plugin configure subagent-guard@subagent-guard
```

| Field | What to enter |
| --- | --- |
| Configuration file | Absolute path to your `subagent-guard` JSON configuration outside writable workspace roots, such as `/etc/subagent-guard/subagent-guard.json` |

Restart Claude Code, then check the server with `/mcp`. The plugin starts
`subagent-guard mcp --config <your path>` over stdio.

`backend: "scout"` roles with `api_key_env` need that environment variable in
the environment Claude Code was started from. The plugin never asks for or
stores provider keys. Hooks and Bubblewrap run on the host with your account's
privileges; review the configuration before installing the plugin.

## Update

```sh
claude plugin marketplace update subagent-guard
claude plugin update subagent-guard@subagent-guard
```

## Remove

```sh
claude plugin uninstall subagent-guard@subagent-guard
claude plugin marketplace remove subagent-guard
```

The plugin manifest lives at
[`.claude-plugin/marketplace.json`](../.claude-plugin/marketplace.json) and the
skill at
[`integrations/claude/skills/subagent-workflow/SKILL.md`](../integrations/claude/skills/subagent-workflow/SKILL.md).
For manual client configuration without the plugin, see [Client setup](clients.md).
