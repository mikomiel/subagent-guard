# Changelog

## [0.3.1](https://github.com/mikomiel/subagent-guard/compare/v0.3.0...v0.3.1) (2026-12-29)


### Bug Fixes

* **sandbox:** support explicit pi binary and staged models.json ([#16](https://github.com/mikomiel/subagent-guard/issues/16)) ([d39b096](https://github.com/mikomiel/subagent-guard/commit/d39b0963c9ebeda33ecfbefbd6294ae7164abf03))

## [0.3.0](https://github.com/mikomiel/subagent-guard/compare/v0.2.0...v0.3.0) (2026-12-29)


### Features

* **backend:** add pure-Go os.Root read-only scout backend ([#15](https://github.com/mikomiel/subagent-guard/issues/15)) ([4ca75ed](https://github.com/mikomiel/subagent-guard/commit/4ca75edb9846f03d976ab7afb0984c70cccf1316)), refs [#6](https://github.com/mikomiel/subagent-guard/issues/6)
* **mcp:** add stdio MCP server mode and unlock CLI command ([#13](https://github.com/mikomiel/subagent-guard/issues/13)) ([b627f3e](https://github.com/mikomiel/subagent-guard/commit/b627f3e3e3c1da7c7c51d6afa5bba960599f8f0a)), refs [#5](https://github.com/mikomiel/subagent-guard/issues/5)
* **pi:** thin zero-dep Pi extension, fenced wakeups, write guard, and skill ([#14](https://github.com/mikomiel/subagent-guard/issues/14)) ([83f5e2e](https://github.com/mikomiel/subagent-guard/commit/83f5e2ed7dba9747c51f63a7dc6b9c196304e689)), refs [#4](https://github.com/mikomiel/subagent-guard/issues/4)
* **sandbox:** add fail-closed Bubblewrap confinement, writer locks, and lifecycle hooks ([673675b](https://github.com/mikomiel/subagent-guard/commit/673675bcb708fc93f411d39417b99f0c11136968)), refs [#3](https://github.com/mikomiel/subagent-guard/issues/3)
* **sandbox:** fail-closed Bubblewrap confinement, writer locks, and lifecycle hooks ([98a58ab](https://github.com/mikomiel/subagent-guard/commit/98a58abc483b583db7b463159f6290f735431f3c))


### Bug Fixes

* **sandbox:** harden git pointer validation, workdir bounds, and durable holds ([d670dac](https://github.com/mikomiel/subagent-guard/commit/d670dac32ce3ae7a937f3410758c018492cf55f2)), refs [#3](https://github.com/mikomiel/subagent-guard/issues/3)

## [0.2.0](https://github.com/mikomiel/subagent-guard/compare/v0.1.0...v0.2.0) (2026-12-29)


### Features

* **core:** add low-RAM worker runner, MemAvailable guard, procgroup reaper, and NDJSON reducer ([168cc24](https://github.com/mikomiel/subagent-guard/commit/168cc24bb8be69aa7fe0e62a30d744f99a16b1d3)), refs [#2](https://github.com/mikomiel/subagent-guard/issues/2)


### Bug Fixes

* **runner:** harden read-only git flags, sanitize UTF-8, and surface meta write errors ([322ad5d](https://github.com/mikomiel/subagent-guard/commit/322ad5dcc6f7a34ae91a9cccf5d4ece50c0c9bc7)), refs [#2](https://github.com/mikomiel/subagent-guard/issues/2)

## 0.1.0 (2026-12-29)


### Features

* bootstrap Apache-2.0 OSS baseline, CI, merge-guard, and release pipeline ([032a09a](https://github.com/mikomiel/subagent-guard/commit/032a09a0ccb84c801b07a311e90e12e35efdf121)), refs [#1](https://github.com/mikomiel/subagent-guard/issues/1)
