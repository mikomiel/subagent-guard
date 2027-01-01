#!/bin/sh
# Self-contained demo worker for subagent-guard.
# Emits NDJSON events compatible with the stream reducer and exits 0.
set -eu
# Leave a background process behind, as a careless worker would.
sleep 300 &
printf '%s\n' '{"type":"tool_execution_start","toolName":"read"}'
printf '%s\n' '{"type":"tool_execution_start","toolName":"final"}'
printf '%s\n' '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"demo reply"}],"usage":{"input":4,"output":2,"totalTokens":6}}}'
