# Changelog

## [0.4.2](https://github.com/mikomiel/subagent-guard/compare/v0.4.1...v0.4.2) (2027-01-02)


### Bug Fixes

* **procgroup:** reap and verify all process groups in worker session ([#80](https://github.com/mikomiel/subagent-guard/issues/80)) ([25e8d6a](https://github.com/mikomiel/subagent-guard/commit/25e8d6ad57ed04e4e33a531fbfbf134fe791c3b7))
* **runner:** fail pi runs on assistant error stopReason ([#79](https://github.com/mikomiel/subagent-guard/issues/79)) ([e6ad7e1](https://github.com/mikomiel/subagent-guard/commit/e6ad7e1e1f79aed82e1e82c275ea6a382a41b8bf))

## [0.4.1](https://github.com/mikomiel/subagent-guard/compare/v0.4.0...v0.4.1) (2026-12-31)


### Bug Fixes

* **sandbox:** mount tmpfs Pi agent dir with read-only staged files ([#64](https://github.com/mikomiel/subagent-guard/issues/64)) ([79ef498](https://github.com/mikomiel/subagent-guard/commit/79ef4987dfac938064336de2e98980aca783ac34))

## [0.4.0](https://github.com/mikomiel/subagent-guard/compare/v0.3.1...v0.4.0) (2026-12-30)


### Features

* **cli:** add preflight check, doctor, and status --all ([#42](https://github.com/mikomiel/subagent-guard/issues/42)) ([7cf612a](https://github.com/mikomiel/subagent-guard/commit/7cf612a92a06e7f9f91510ee577f8bfe379f2806))


### Bug Fixes

* **pi:** retry completion wakeups when sendMessage fails ([#25](https://github.com/mikomiel/subagent-guard/issues/25)) ([39e84bd](https://github.com/mikomiel/subagent-guard/commit/39e84bd8c1cd6a0f0ec2b2bcc9c637f8ffd3390b)), refs [#20](https://github.com/mikomiel/subagent-guard/issues/20)
* **runner:** bound in-memory, disk, and Pi session run retention ([#34](https://github.com/mikomiel/subagent-guard/issues/34)) ([7b322d1](https://github.com/mikomiel/subagent-guard/commit/7b322d18177e76632caf7cc4231b57c1e2c81676))
* **runner:** detect further edits to already-dirty files in changed_paths ([#28](https://github.com/mikomiel/subagent-guard/issues/28)) ([c73dfcf](https://github.com/mikomiel/subagent-guard/commit/c73dfcf8416e0b9df5705b752b57a46d7fd098e5)), refs [#22](https://github.com/mikomiel/subagent-guard/issues/22)
* **runner:** report worker timeouts consistently as failed, not stopped ([#26](https://github.com/mikomiel/subagent-guard/issues/26)) ([36d7567](https://github.com/mikomiel/subagent-guard/commit/36d7567d9109d9297b1308c8beccb9c6ba781a45)), refs [#21](https://github.com/mikomiel/subagent-guard/issues/21)
* **sandbox:** pass allowlisted env via filtered cmd.Env instead of bwrap argv ([#52](https://github.com/mikomiel/subagent-guard/issues/52)) ([afbd5ae](https://github.com/mikomiel/subagent-guard/commit/afbd5ae7bff459f286a5e5811a49c1ca60474518))
* **scout:** bound find traversal at max_results and honor ctx in readBoundedLine ([#30](https://github.com/mikomiel/subagent-guard/issues/30)) ([e8bdee7](https://github.com/mikomiel/subagent-guard/commit/e8bdee7d860cefd7b2e8130e12d8c4d97a504885)), refs [#29](https://github.com/mikomiel/subagent-guard/issues/29)
* **scout:** persist and repair consistent transcripts on interruption ([#27](https://github.com/mikomiel/subagent-guard/issues/27)) ([dbadaea](https://github.com/mikomiel/subagent-guard/commit/dbadaea21e206ad09ccdc5cb37b88adc7a45c9d0)), refs [#19](https://github.com/mikomiel/subagent-guard/issues/19)
* **scout:** preserve reasoning_content across OpenAI tool loops ([#54](https://github.com/mikomiel/subagent-guard/issues/54)) ([d434f9c](https://github.com/mikomiel/subagent-guard/commit/d434f9c4c34b504824d696714b3c045910a5a977))
* **security:** require absolute host paths and private state directories ([#33](https://github.com/mikomiel/subagent-guard/issues/33)) ([957e919](https://github.com/mikomiel/subagent-guard/commit/957e9195825bb4d8b60ae6e17b0c692f33a6d9f5))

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
