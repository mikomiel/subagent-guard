# Security

Only the latest release and the `main` branch receive security fixes. Report
vulnerabilities in `subagent-guard` or its repository automation through
[private vulnerability reporting](https://github.com/mikomiel/subagent-guard/security/advisories/new).
Do not open a public issue or pull request for security reports. Include the
version or commit SHA, impact, and a minimal reproduction using synthetic data.
Never send live credentials, private host names, or unsanitized logs.

## Trust boundaries

- **Bubblewrap host prerequisites:** Bubblewrap (`bwrap`) confinement relies on
  Linux user and mount namespaces. Hosts that disable unprivileged user
  namespaces or restrict `bwrap` must fail closed rather than falling back to
  unconfined execution.
- **Fail-closed confinement:** Omitting the `sandbox` configuration block
  defaults `sandbox.enabled` to `false` (unconfined for `command` and `pi`
  backends). When the `sandbox` block is present, `sandbox.enabled` defaults to
  `true` and Bubblewrap confinement fails closed: worker commands must run only
  inside the configured allowlisted mount and environment boundary, and missing
  binaries, invalid workspace locks, unreadable `/proc/meminfo`, or hook
  failures deny execution instead of running degraded or unconfined.
- **Generic hook trust model:** Configured `pre_start` and `post_exit` hooks
  must be absolute non-root paths to regular files (never relative or resolved
  via `PATH`), and execute on the supervisor host with the supervisor account's
  privileges. `state_dir`, `runs/`, and `locks/` must be absolute non-root,
  non-symlink directories owned by the effective user with no group/other
  permission bits. Only point hook settings at operator-reviewed executables,
  treat JSON on `stdin` as untrusted run metadata where it derives from client
  input, and do not accept hook paths from MCP or CLI clients.
- **Process isolation limits:** `subagent-guard` is not a replacement for a VM
  or kernel hardening boundary. Processes running outside Bubblewrap under the
  same OS account can inspect or modify supervisor state.
- **Protocol separation:** Keep client input separate from executable paths,
  shell commands, credentials, and permission changes. Keep structured output
  on `stdout` and diagnostics on `stderr`.
- **Synthetic reports:** Use synthetic paths (such as `/workspace/example`),
  domains (such as `example.test`), and fabricated payloads in all issues,
  pull requests, and tests.
