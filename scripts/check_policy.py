"""Offline consumer contract for the pinned ExactMerge checkout."""

import re
import subprocess
import sys
from dataclasses import replace
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / ".policy-engine"))
from exactmerge import policy
from exactmerge.cli import read_policy

rules = read_policy(".github/exactmerge.toml")
assert rules.repository == "mikomiel/subagent-guard" and rules.base_branch == "main"
assert rules.reviewer_id == 351676210
assert rules.reviewer_login == "ecomwizards-gandalf[bot]"
assert rules.reviewer_type == "Bot"
assert (
    rules.require_app_approval
    and rules.require_reviewed_head
    and rules.allow_clean_refresh
    and rules.human_approval_below == "write"
    and not rules.carry_unchanged_diff
)
assert rules.gate_context == "review" and not rules.dependency_update_exemption
assert rules.required_checks == ("checks", "public-content", "dependency-review")
assert rules.review_workflow == "exactmerge-review.yml"
assert rules.merge_workflow == "exactmerge-merge.yml"

expected_ordinary = {
    "README.md",
    "CHANGELOG.md",
    "docs/*.md",
    "examples/*.json",
    "integrations/pi/README.md",
    "integrations/pi/skills/subagent-workflow/SKILL.md",
}
assert set(rules.ordinary_paths) == expected_ordinary

for path in (
    "README.md",
    "CHANGELOG.md",
    "docs/architecture.md",
    "examples/subagent-guard.json",
    "integrations/pi/README.md",
    "integrations/pi/skills/subagent-workflow/SKILL.md",
):
    assert policy.ordinary(path, rules), path

for path in (
    "cmd/subagent-guard/main.go",
    "cmd/subagent-guard/main_test.go",
    "internal/buildinfo/version.go",
    "internal/buildinfo/version_test.go",
    "internal/config/config.go",
    "internal/hooks/hooks.go",
    "internal/memguard/memguard.go",
    "internal/procgroup/procgroup_unix.go",
    "internal/runner/runner.go",
    "internal/sandbox/lock.go",
    "internal/sandbox/sandbox.go",
    "internal/scout/client.go",
    "internal/scout/scout.go",
    "internal/scout/tools.go",
    "internal/supervisor/supervisor.go",
    "integrations/pi/extensions/index.js",
    "integrations/pi/package.json",
    "integrations/pi/test/package.test.mjs",
    "examples/hooks/pre-start.sh",
    "scripts/check_policy.py",
    "scripts/check_public.py",
    "scripts/pack_pi.py",
    ".github/exactmerge.toml",
    ".github/dependabot.yml",
    ".github/PULL_REQUEST_TEMPLATE.md",
    ".github/workflows/ci.yml",
    ".github/workflows/release.yml",
    ".github/workflows/release-archives.yml",
    ".github/workflows/release-please.yml",
    ".github/workflows/exactmerge-review.yml",
    ".github/workflows/exactmerge-merge.yml",
    ".github/workflows/exactmerge-advance.yml",
    ".github/workflows/review-relay.yml",
    ".github/workflows/fork-scan.yml",
    "go.mod",
    "go.sum",
    "AGENTS.md",
    "CONTRIBUTING.md",
    "SECURITY.md",
    "CODE_OF_CONDUCT.md",
    "LICENSE",
    "release-please-config.json",
    ".release-please-manifest.json",
    "docs/nested/architecture.md",
    "examples/hooks/extra.json",
    "unknown",
):
    assert not policy.ordinary(path, rules), path

workflows = Path(".github/workflows")
relay = (workflows / "review-relay.yml").read_text()
gate = (workflows / rules.review_workflow).read_text()
merger = (workflows / rules.merge_workflow).read_text()

assert (
    "  pull_request:\n"
    "    branches: [main]\n"
    "    types: [opened, reopened, synchronize, ready_for_review, converted_to_draft, closed, edited]"
) in relay
assert "  pull_request_review:\n    types: [submitted, edited, dismissed]" in relay
assert (
    "    if: github.event_name != 'pull_request' || github.event.action != 'edited'"
    " || github.event.changes.base\n"
) in relay
assert "permissions: {}" in relay and relay.count("permissions:") == 1
assert "uses:" not in relay and "$" not in relay and relay.count("run:") == 1
assert relay.rstrip().endswith('- run: echo "Pull request or review event received"')

assert "pull_request_target" not in gate and "github.event.pull_request" not in gate
assert 'workflows: ["CI", "review relay"]' in gate and "types: [completed]" in gate
assert "  schedule:" in gate and "ref: ${{ github.event.repository.default_branch }}" in gate
assert gate.count("persist-credentials: false") == 2 and "mode: review" in gate

assert "pull_request_target" not in merger and "github.event.pull_request" not in merger
assert 'workflows: ["exactmerge review"]' in merger and "types: [completed]" in merger
assert "  schedule:" in merger and "ref: ${{ github.event.repository.default_branch }}" in merger
assert merger.count("persist-credentials: false") == 2 and "mode: merge" in merger

advance = (workflows / "exactmerge-advance.yml").read_text()
assert 'workflows: ["exactmerge merge"]' in advance and "types: [completed]" in advance
assert "pull_request" not in advance and "ref: ${{ github.event.repository.default_branch }}" in advance
assert advance.count("persist-credentials: false") == 2 and "mode: advance" in advance
# The key is in an environment that only `main` can use; the token of the job only reads.
assert "      name: exactmerge-advance\n" in advance
assert "permissions:\n  contents: read\n\n" in advance and advance.count("permissions:") == 1

engine_head = Path(".policy-engine/.git/HEAD").read_text().strip()
assert re.fullmatch(r"[0-9a-f]{40}", engine_head), engine_head
revision = re.compile(r"mikomiel/merge-guard(?:/(?:actions|\.github/workflows)/[\w.-]+)?@(\S+)")
for name in ("ci.yml", "release.yml", "release-archives.yml", "fork-scan.yml"):
    found = set(revision.findall((workflows / name).read_text()))
    assert found == {engine_head}, (name, found, engine_head)
# GitHub does not redirect `uses:` after a repository rename, but it redirects a checkout. So the gate checks out
# the engine, and it works before and after the rename of the product repository.
engine = re.compile(
    r"          repository: mikomiel/merge-guard\n          ref: (\S+)  # \S+\n          path: \.exactmerge\n"
    r"          persist-credentials: false\n      - (?:id: \w+\n        )?uses: \./\.exactmerge\n"
)
for name in (rules.review_workflow, rules.merge_workflow, "exactmerge-advance.yml"):
    text = (workflows / name).read_text()
    assert engine.findall(text) == [engine_head] and text.count("./.exactmerge") == 1, name

head = "1" * 40
bot = {"type": "Bot", "id": 351676210, "login": "ecomwizards-gandalf[bot]"}
human = {"type": "User", "id": 7, "login": "maintainer"}


def reviews(user, sha=head, edited=None):
    return [{
        "user": user,
        "id": 1,
        "state": "APPROVED",
        "commit_id": sha,
        "submitted_at": "2025-01-02T00:00:00Z",
        "edit_state": {"body": "Reviewed-Head: " + sha, "last_edited_at": edited},
    }]


def approved(user, sha=head, edited=None, policy_rules=rules):
    rows = reviews(user, sha, edited)
    state, _ = policy.review_verdict(rows, head, "author", {7}, policy_rules, "2025-01-01T00:00:00Z")
    return state == "success"


assert approved(bot) and not approved(human)
assert not approved(bot, "2" * 40) and not approved(bot, edited="2025-01-03T00:00:00Z")
assert not approved(dict(bot, id=8)) and not approved(bot, policy_rules=replace(rules, reviewer_id=8))
assert approved(human, policy_rules=replace(rules, require_app_approval=False))

base = "2" * 40
stamp = "2025-01-01T00:00:00Z"
pr = {
    "number": 1,
    "title": "docs: clarify architecture",
    "body": "Explain memory guard.",
    "state": "open",
    "draft": False,
    "user": {"login": "author"},
    "base": {"ref": "main", "repo": {"full_name": rules.repository}, "sha": base},
    "head": {"sha": head, "repo": {"full_name": rules.repository}},
    "mergeable": True,
    "mergeable_state": "clean",
    "changed_files": 1,
    "reviews": reviews(bot),
    "head_committed_at": stamp,
    "base_changed_at": None,
    "final_approvers": None,
}
runs = [
    {
        "id": n,
        "name": name,
        "app": {"id": policy.ACTIONS_APP_ID},
        "head_sha": head,
        "status": "completed",
        "conclusion": "success",
    }
    for n, name in enumerate(rules.required_checks, 1)
]
statuses = [{
    "id": 1,
    "context": "review",
    "state": "success",
    "creator": {"login": "github-actions[bot]", "type": "Bot"},
}]
comparison = {
    "base_commit": {"sha": base},
    "merge_base_commit": {"sha": base},
    "status": "ahead",
    "commits": [{"sha": head, "commit": {"committer": {"date": stamp}}}],
    "files": [{"status": "modified", "filename": "docs/architecture.md"}],
}


def decision(pull=pr, checks=runs, diff=comparison):
    return policy.merge_decision(pull, pull["reviews"], checks, statuses, diff, set(), rules)


assert decision() == (True, "eligible")
assert policy.review_plan([dict(pr, reviews=[])], rules)[head][0] == "pending"

veto = dict(pr["reviews"][0], id=2, state="CHANGES_REQUESTED", submitted_at="2025-01-03T00:00:00Z")
for updated in (
    dict(pr, draft=True),
    dict(pr, reviews=[]),
    dict(pr, reviews=[*pr["reviews"], veto]),
    dict(pr, reviews=reviews(bot, "3" * 40)),
    dict(pr, reviews=reviews(bot, edited="2025-01-03T00:00:00Z")),
    dict(pr, reviews=[dict(pr["reviews"][0], state="DISMISSED")]),
):
    assert policy.review_plan([updated], rules)[head][0] != "success"
    assert not decision(updated)[0]

fork = dict(pr, head=dict(pr["head"], repo={"full_name": "someone/subagent-guard"}))
assert decision(fork) == (False, "pull_request_from_fork")

closed = dict(pr, state="closed")
assert not decision(closed)[0] and not policy.same_refs(pr, closed, rules)
assert not decision(dict(closed, state="open", reviews=[]))[0]
assert not policy.same_refs(pr, dict(pr, head={"sha": "3" * 40}), rules)
assert not policy.same_refs(pr, dict(pr, base=dict(pr["base"], sha="4" * 40)), rules)

assert decision(checks=[dict(runs[0], conclusion="failure"), *runs[1:]]) == (
    False,
    "required_check_not_success",
)

renamed = {
    "status": "renamed",
    "previous_filename": "scripts/check_policy.py",
    "filename": "docs/architecture.md",
}
assert decision(diff=dict(comparison, files=[renamed])) == (False, "sensitive_paths")

mixed = [*comparison["files"], {"status": "modified", "filename": ".github/exactmerge.toml"}]
assert decision(dict(pr, changed_files=2), diff=dict(comparison, files=mixed)) == (
    False,
    "sensitive_paths",
)

# Join the samples, so that the scanner does not find them in this file.
for parts, status in (
    (("", "run", "subagent", "home"), 0),
    (("see:", "run", "subagent", "home"), 0),
    (("", "home"), 1),
    (("", "mnt", "c", "home"), 1),
    (("-I", "home"), 1),
    (("", "run", "other", "home"), 1),
    (("", "tmp", "run", "subagent", "home"), 1),
    (("", "RUN", "subagent", "home"), 1),
    (("", "run", "subagent", "opt"), 1),
    (("", "run", "subagent", "Users"), 1),
):
    sample = "/".join((*parts, "example", "file"))
    scan = subprocess.run(
        [sys.executable, "-I", "scripts/check_public.py"],
        input=sample.encode(),
        capture_output=True,
        check=False,
    )
    assert scan.returncode == status, sample

print("Review policy checks passed")
