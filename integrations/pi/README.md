# subagent-guard-pi

Zero-dependency Pi package for integrating `subagent-guard` background worker
supervision with Pi coding-agent sessions.

## Status

This package is at its initial bootstrap baseline:

- `extensions/index.js` exports the default extension entrypoint stub.
- `skills/subagent-workflow/SKILL.md` provides initial background delegation
  workflow guidance.

## Release artifact

GitHub Releases attach `subagent-guard-pi-<version>.tgz`, built by
`scripts/pack_pi.py` with the release version and root Apache-2.0 `LICENSE`
staged into a clean temporary directory (excluding `test/` files).

## Local checks

```sh
npm --prefix integrations/pi test
python3 -I scripts/pack_pi.py --version 0.0.1 --output /tmp/sg-pack-test
```
