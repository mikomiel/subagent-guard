#!/bin/sh
# Example pre_start hook for subagent-guard.
# Reads JSON run metadata from stdin and exits 0 to allow launch,
# or exits non-zero to deny launch (fail closed).
set -eu

payload="$(cat)"
if [ -z "$payload" ]; then
  echo "pre-start: empty hook payload" >&2
  exit 1
fi

# Add host-specific admission checks here (for example checking a synthetic
# workspace path such as /workspace/example). Do not log secrets from stdin.
exit 0
