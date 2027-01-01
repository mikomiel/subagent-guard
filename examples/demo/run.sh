#!/bin/sh
# Run one command-backend worker through subagent-guard using only synthetic
# paths. No model provider, network, or Pi installation is needed.
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
binary=${SUBAGENT_GUARD_BIN:-subagent-guard}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM

# Escape a path for use inside a JSON string.
json_escape() {
  case $1 in
    *[[:cntrl:]]*)
      echo "run.sh: control characters in paths are not supported" >&2
      return 1
      ;;
  esac
  printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'
}
json_tmp=$(json_escape "$tmp")
json_root=$(json_escape "$root")

mkdir -p "$tmp/work"
cat > "$tmp/config.json" <<EOF
{
  "max_concurrent": 1,
  "min_available_mb": 64,
  "state_dir": "$json_tmp/state",
  "roles": {
    "demo": {
      "backend": "command",
      "command": ["/bin/sh", "$json_root/worker.sh"],
      "readonly": true,
      "max_heap_mb": 64,
      "timeout_s": 30
    }
  }
}
EOF

"$binary" run --config "$tmp/config.json" --role demo --workdir "$tmp/work" --prompt "demo"
