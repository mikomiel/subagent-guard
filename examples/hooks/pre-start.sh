#!/bin/sh
# Example pre_start hook for subagent-guard.
# Reads PreStartEvent JSON from stdin (event, run_id, role, backend, workdir,
# readonly, tools) and exits 0 to allow launch, or non-zero to deny (fail closed).
set -eu

payload="$(cat)"
if [ -z "$payload" ]; then
  echo "pre-start: empty hook payload" >&2
  exit 1
fi

if command -v jq >/dev/null 2>&1; then
  event="$(printf '%s' "$payload" | jq -er '.event // empty')"
  role="$(printf '%s' "$payload" | jq -er '.role // empty')"
  workdir="$(printf '%s' "$payload" | jq -er '.workdir // empty')"
  readonly_flag="$(printf '%s' "$payload" | jq -r '.readonly')"
  if [ "$event" != "pre_start" ] || [ -z "$role" ] || [ -z "$workdir" ]; then
    echo "pre-start: invalid hook event payload" >&2
    exit 1
  fi
  # Add host-specific admission policy checks here using $role, $workdir,
  # and $readonly_flag (for example against /workspace/example).
  # Do not log secrets from stdin.
  : "$readonly_flag"
fi

exit 0
