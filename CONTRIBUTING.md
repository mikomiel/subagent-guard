# Contributing to subagent-guard

We welcome reproducible bug reports, documentation fixes, and focused changes
for low-RAM background worker supervision. Start a
[discussion in an issue](https://github.com/mikomiel/subagent-guard/issues/new/choose)
before adding a new dependency or expanding the runtime trust boundary. This is
a volunteer project; review may take time and there is no guaranteed deadline.

## Local checks

Use Go 1.27.5, Python 3.11+, Node.js 20+ (with `npm`), and
[Gitleaks 8.30.1](https://github.com/gitleaks/gitleaks/releases/tag/v8.30.1).
Use a C compiler when running Go's race detector locally (CI always runs
`-race`).

Clone the public policy engine once at the commit pinned in
`.github/workflows/merge-guard-merge.yml` and run the offline consumer policy
checks:

```sh
git clone https://github.com/mikomiel/merge-guard.git .policy-engine
git -C .policy-engine checkout --detach "$(sed -nE 's/.*uses: mikomiel\/merge-guard@([0-9a-f]{40}).*/\1/p' .github/workflows/merge-guard-merge.yml)"
python3 -I scripts/check_policy.py
rm -rf .policy-engine
```

If you keep `.policy-engine` locally between runs, remove it before running
`release-go` so the checkout stays clean.

Run the Go checks, cross-builds, Pi package tests, and packager check:

```sh
gofmt -l .
go mod tidy -diff
go mod verify
go vet ./...
go test -race -shuffle=on -timeout 120s ./...
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
  GOOS="${target%/*}" GOARCH="${target#*/}" CGO_ENABLED=0 go build -trimpath -o /dev/null ./cmd/subagent-guard
done
npm --prefix integrations/pi test
python3 -I scripts/pack_pi.py --version 0.0.1 --output /tmp/sg-pack-test
rm -rf /tmp/sg-pack-test
```

`go test -race -shuffle=on -timeout 120s ./...` skips live Bubblewrap tests by
default so contributors never run `bwrap` unintentionally. In a disposable,
isolated Linux VM with Bubblewrap installed, opt in explicitly with:

```sh
SUBAGENT_GUARD_LIVE_BWRAP_TESTS=1 go test -race -v ./internal/sandbox
```

Scan the tree for secrets and private identifiers before pushing:

```sh
gitleaks dir . --redact=100 --no-banner
git ls-files -z | xargs -0 cat | python3 -I scripts/check_public.py
```

Use only synthetic examples (for example `/workspace/example` and
`example.test`). Automated scanners do not catch every private name, so read
your diff, commit messages, and PR description before pushing.

## Review and merge

Open one focused pull request against `main`:

- Write the PR title as a [Conventional Commit](https://www.conventionalcommits.org/)
  (for example `feat: ...`, `fix: ...`, or `docs: ...`). Release Please derives
  the version bump and changelog from commit titles on `main`.
- Keep local paths, host names, private IP addresses, credentials, and
  unsanitized logs out of the PR title, description, diff, and commit messages.
  You can test a draft description with
  `python3 -I scripts/check_public.py < draft.md`.

For a first pull request from a fork, GitHub pauses workflow runs until a
maintainer approves them. A separate read-only `fork scan` workflow runs
without granting write permissions or executing proposed code. A pending
`review` status means the exact current commit has not yet been approved by the
configured reviewer app.

The required checks are `checks`, `public-content`, `dependency-review`, and
`review`. Each revision requires an exact-head approval from the configured
Gandalf App (`ecomwizards-gandalf[bot]`, ID `351676210`). A human approval does
not substitute for the App approval, and a historical green status cannot
authorize a merge. If `main` moves, update your branch and obtain a fresh
approval.

`review-relay.yml` carries no token permissions and does not check out proposed
code. `merge-guard-review.yml` and `merge-guard-merge.yml` run from the
protected default branch and re-read live GitHub state before setting the
`review` status or merging.

After each merge, `merge-guard-advance.yml` updates one approved pull request of
this repository that is behind `main`, so that its checks run again. It never
merges.

Only paths explicitly listed in [.github/merge-guard.toml](.github/merge-guard.toml)
(`ordinary`) are eligible for automatic merge:

- `README.md`
- `CHANGELOG.md`
- `docs/*.md`
- `examples/*.json`
- `integrations/pi/README.md`
- `integrations/pi/skills/subagent-workflow/SKILL.md`

Everything else requires a human maintainer merge, including `cmd/subagent-guard/**`,
`internal/**`, `integrations/pi/extensions/**`, `integrations/pi/package.json`,
`integrations/pi/test/**`, `examples/hooks/**`, `scripts/**`, `.github/**`,
`go.mod`, `AGENTS.md`, `CONTRIBUTING.md`, `SECURITY.md`, `CODE_OF_CONDUCT.md`,
`LICENSE`, `release-please*`, every release PR, and every PR from a fork.

## Releases

Release Please collects Conventional Commit titles on `main` into one release
pull request that owns the version and `CHANGELOG.md`. Do not edit either by
hand. The maintainer publishes a release by merging that pull request.

Merging the release PR creates a `vX.Y.Z` tag and a draft GitHub Release. The
tag triggers [.github/workflows/release.yml](.github/workflows/release.yml),
which verifies the tag, builds the Go release archives (`linux/amd64`,
`linux/arm64`, `darwin/amd64`, `darwin/arm64`), runs Pi package tests and packs
`subagent-guard-pi-<version>.tgz`, smoke-tests the `linux/amd64` binary
(`subagent-guard --version`), uploads artifacts, generates `SHA256SUMS`,
creates build provenance attestations, and publishes the immutable release.

To resume a failed release run, re-run the failed jobs or dispatch
`release.yml` on the tag (`gh workflow run release.yml --ref vX.Y.Z`). Never
re-run `release-please.yml` if a draft release already exists.

## License

By contributing you agree to the [code of conduct](CODE_OF_CONDUCT.md) and
license your contribution under [Apache-2.0](LICENSE).
