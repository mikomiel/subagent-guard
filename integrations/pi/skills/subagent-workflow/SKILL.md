---
name: subagent-workflow
description: Coordinate bounded background subagent runs supervised by subagent-guard without blocking the foreground session or losing proven exit state.
---

# Subagent workflow

Use this skill when delegating bounded background work through
`subagent-guard`.

1. Scope each background run to one explicit workspace and one bounded goal.
2. Keep client prompts and task metadata separate from executable paths, hook
   configuration, and sandbox settings.
3. Rely on `subagent-guard` exit accounting and reduced status summaries; do
   not infer completion from a closed stream or lost connection.
4. Inspect concise summary output before starting a follow-up run in the same
   workspace.
