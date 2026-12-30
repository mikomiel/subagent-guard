# Container image

`ghcr.io/mikomiel/subagent-guard` holds the same program as the release
archives and `go install`, for Linux on `amd64` and `arm64`. The image exists
from the first release that contains it; the [GitHub releases](https://github.com/mikomiel/subagent-guard/releases)
list the versions.

A version tag has no `v`, as in `ghcr.io/mikomiel/subagent-guard:X.Y.Z`. It does
not move to another image. Each release publishes immutable version tags; there
is no moving `latest` tag.

The image is built from `gcr.io/distroless/static-debian13:nonroot`. It has no
shell and runs as user `65532`. The program writes no files unless you run
workers (then its state directory needs a writable mount), so run it with
`--read-only --cap-drop=ALL` and a bounded writable `/tmp` when state is needed.

## Run it from an MCP client

Mount the configuration file read-only under a system prefix such as
`/etc/subagent-guard/` and point `SUBAGENT_GUARD_CONFIG` at the path inside the
container. Paths under `/etc` are rejected as worker workdirs, so an MCP caller
cannot select the configuration directory as its workspace. Do not mount the
configuration under a selectable path such as `/config`: a caller could request
that directory as its workdir and ask a Scout role to read the configuration.
For a read-only `scout` role, mount the workspace at the same path read-only:

```json
{
  "mcpServers": {
    "subagent-guard": {
      "command": "docker",
      "args": [
        "run", "-i", "--rm",
        "--read-only", "--cap-drop=ALL",
        "--tmpfs", "/tmp:rw,noexec,nosuid,size=64m",
        "-v", "/workspace/example/subagent-guard.json:/etc/subagent-guard/subagent-guard.json:ro",
        "-v", "/workspace/example/project:/workspace/example/project:ro",
        "-e", "SUBAGENT_GUARD_CONFIG=/etc/subagent-guard/subagent-guard.json",
        "-e", "EXAMPLE_API_KEY",
        "ghcr.io/mikomiel/subagent-guard:X.Y.Z",
        "mcp"
      ],
      "env": {
        "EXAMPLE_API_KEY": "${EXAMPLE_API_KEY}"
      }
    }
  }
}
```

Add a top-level `sandbox` block (not inside a role) so callers cannot select any
container directory other than the mounted workspace as their workdir, and
allow network access for the Scout endpoint:

```json
{
  "sandbox": {
    "enabled": true,
    "allow_network": true,
    "allowed_workdir_roots": ["/workspace/example/project"]
  }
}
```

With the default empty allowlist any otherwise safe directory is selectable;
mounting the configuration under `/etc` keeps it outside selectable workdirs
even before you narrow the allowlist.

Replace `X.Y.Z` with a released version tag; there is no moving `latest`
tag. Keep `-i` so the server receives MCP messages on stdin; do not add `-t`. Pass
provider keys by variable name (`-e NAME`) rather than `-e NAME=value`, which
would expose the value in the process list. Do not add `--network none` for a
`scout` role that must reach its configured `base_url`; apply an egress policy
appropriate to that endpoint instead. Use `--network none` only when no
configured role needs network access (for example a local endpoint that does
not leave the container, or roles that do not use HTTP).

## What works inside the image

- **`backend: "scout"` roles** run in-process in pure Go and need only the CA
  bundle already in the image, the mounted configuration and workspace, and a
  writable state/tmp path. Use a network policy appropriate to the configured
  `base_url`.
- **`backend: "command"` and `backend: "pi"` roles** expect an executable inside
  the container and Bubblewrap in Linux user/mount namespaces. The distroless
  image contains neither a shell nor Node/Pi, and default container runtimes
  restrict unprivileged user namespaces. Use the host binary or a custom image
  that adds the required binaries and namespace support. Per-worker
  fail-closed confinement requires `sandbox.enabled: true` in the configuration
  (a present `sandbox` block defaults it to `true`); omitting the `sandbox`
  block defaults it to `false`, so `command` and `pi` workers run unconfined by
  the supervisor's planner even inside the container. Container isolation alone
  does not enforce per-worker Bubblewrap confinement.
- **Hooks** must be executables mounted into the image and are run with the
  container user's privileges.
- **Workspace Git observation** needs a `git` executable; the distroless image
  does not include Git. Without it, `changed_paths` and `diff_stat` observation
  is empty, so absence of changes is not evidence of a clean workspace.

## Check where an image comes from

Each image has an attestation that names the workflow and the commit that built
it. Read the manifest digest, then verify it with the [GitHub CLI](https://cli.github.com/):

```sh
docker buildx imagetools inspect ghcr.io/mikomiel/subagent-guard:X.Y.Z \
  --format '{{.Manifest.Digest}}'
```

That prints the full digest with the `sha256:` prefix. Use it as `<digest>` in
the next command, without adding a second `sha256:` prefix.

```sh
gh attestation verify oci://ghcr.io/mikomiel/subagent-guard:X.Y.Z@<digest> \
  --repo mikomiel/subagent-guard \
  --bundle-from-oci \
  --signer-workflow mikomiel/subagent-guard/.github/workflows/release.yml \
  --source-ref refs/tags/vX.Y.Z
```

The image label `io.modelcontextprotocol.server.name` matches `server.json`,
the manifest for the official MCP registry. `server.json` uses `@VERSION@` as
the version placeholder, replaced by the release workflow; the registry entry
runs the image with the `mcp` subcommand and requires
`SUBAGENT_GUARD_CONFIG`. A client using that entry must still provide the
read-only configuration mount and any workspace mount described above.

## Registry package visibility

The release workflow publishes the image with its attestation and then submits
`server.json` to the MCP registry. If the registry refuses the image, make the
GHCR package public for this repository and re-run the failed release jobs.
