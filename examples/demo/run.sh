#!/bin/sh
# Run one command-backend worker through subagent-guard using only synthetic
# paths. No model provider, network, or Pi installation is needed.
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
binary=${SUBAGENT_GUARD_BIN:-subagent-guard}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM

mkdir -p "$tmp/work"
cat > "$tmp/config.json" <<EOF
{
  "max_concurrent": 1,
  "min_available_mb": 64,
  "state_dir": "$tmp/state",
  "roles": {
    "demo": {
      "backend": "command",
      "command": ["/bin/sh", "$root/worker.sh"],
      "readonly": true,
      "max_heap_mb": 64,
      "timeout_s": 30
    }
  }
}
EOF

"$binary" run --config "$tmp/config.json" --role demo --workdir "$tmp/work" --prompt "demo"
