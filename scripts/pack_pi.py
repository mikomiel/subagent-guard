"""Stage integrations/pi with the release version and root LICENSE, then pack it."""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path

VERSION_RE = re.compile(r"^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$", re.ASCII)
PACKAGE_NAME = "subagent-guard-pi"
IGNORED_TREE_NAMES = frozenset({"node_modules", "__pycache__", ".DS_Store"})
REQUIRED_MEMBERS = frozenset({
    "package/package.json",
    "package/LICENSE",
    "package/README.md",
    "package/extensions/index.js",
    "package/skills/subagent-workflow/SKILL.md",
})


def assert_no_symlinks(path: Path) -> None:
    if path.is_symlink():
        raise ValueError(f"source contains unsupported symlink: {path}")
    if not path.is_dir():
        return
    for dirpath, dirnames, filenames in os.walk(path, followlinks=False):
        base = Path(dirpath)
        kept_dirs: list[str] = []
        for name in dirnames:
            if name in IGNORED_TREE_NAMES:
                continue
            candidate = base / name
            if candidate.is_symlink():
                raise ValueError(f"source contains unsupported symlink: {candidate}")
            kept_dirs.append(name)
        dirnames[:] = kept_dirs
        for name in filenames:
            if name in IGNORED_TREE_NAMES:
                continue
            candidate = base / name
            if candidate.is_symlink():
                raise ValueError(f"source contains unsupported symlink: {candidate}")


def copy_tree_no_junk(src: Path, dst: Path) -> None:
    assert_no_symlinks(src)
    shutil.copytree(
        src,
        dst,
        symlinks=True,
        ignore=shutil.ignore_patterns("node_modules", "__pycache__", ".DS_Store"),
    )
    assert_no_symlinks(dst)


def verify_tarball(archive: Path, expected_version: str) -> None:
    with tarfile.open(archive, mode="r:gz") as tar:
        members = tar.getmembers()
        names: set[str] = set()
        for member in members:
            if member.issym() or member.islnk():
                raise ValueError(f"archive contains unsupported link: {member.name}")
            if not member.name.startswith("package/") or ".." in member.name.split("/"):
                raise ValueError(f"archive contains unexpected path: {member.name}")
            parts = member.name.split("/")
            if "test" in parts or "node_modules" in parts:
                raise ValueError(f"archive must not contain {member.name}")
            names.add(member.name)

        missing = sorted(REQUIRED_MEMBERS - names)
        if missing:
            raise ValueError(f"archive missing required files: {', '.join(missing)}")
        if not any(m.isfile() and m.name.startswith("package/lib/") for m in members):
            raise ValueError("archive missing required package/lib/ modules")

        pkg_file = tar.extractfile("package/package.json")
        if pkg_file is None:
            raise ValueError("package/package.json is not a regular file")
        pkg = json.loads(pkg_file.read().decode("utf-8"))
        if pkg.get("name") != PACKAGE_NAME:
            raise ValueError(f"unexpected package name: {pkg.get('name')!r}")
        if pkg.get("version") != expected_version:
            raise ValueError(
                f"unexpected package version: {pkg.get('version')!r}, want {expected_version!r}"
            )


def pack_pi(repo_root: Path, version: str, output_dir: Path) -> Path:
    if not VERSION_RE.fullmatch(version):
        raise ValueError(f"invalid version {version!r}; expected X.Y.Z")

    pi_dir = repo_root / "integrations" / "pi"
    license_file = repo_root / "LICENSE"
    if pi_dir.is_symlink():
        raise ValueError(f"source contains unsupported symlink: {pi_dir}")
    if not pi_dir.is_dir():
        raise FileNotFoundError(f"missing Pi package directory: {pi_dir}")
    if license_file.is_symlink():
        raise ValueError(f"source contains unsupported symlink: {license_file}")
    if not license_file.is_file():
        raise FileNotFoundError(f"missing root LICENSE: {license_file}")

    output_dir.mkdir(parents=True, exist_ok=True)
    archive = output_dir / f"{PACKAGE_NAME}-{version}.tgz"
    if archive.exists():
        raise FileExistsError(f"output archive already exists: {archive}")

    with tempfile.TemporaryDirectory(prefix="sg-pi-stage-") as temp:
        stage = Path(temp) / "pi"
        stage.mkdir()
        for filename in ("package.json", "README.md"):
            src_file = pi_dir / filename
            if src_file.is_symlink():
                raise ValueError(f"source contains unsupported symlink: {src_file}")
            shutil.copy2(src_file, stage / filename, follow_symlinks=False)
        for dirname in ("extensions", "skills"):
            copy_tree_no_junk(pi_dir / dirname, stage / dirname)
        lib_dir = pi_dir / "lib"
        if lib_dir.is_symlink():
            raise ValueError(f"source contains unsupported symlink: {lib_dir}")
        if lib_dir.is_dir():
            copy_tree_no_junk(lib_dir, stage / "lib")
        shutil.copy2(license_file, stage / "LICENSE", follow_symlinks=False)
        assert_no_symlinks(stage)

        manifest_path = stage / "package.json"
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        manifest["version"] = version
        manifest_path.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")

        npm_cache = Path(temp) / "npm-cache"
        subprocess.run(
            [
                "npm",
                "pack",
                "--cache",
                str(npm_cache),
                "--pack-destination",
                str(output_dir.resolve()),
            ],
            cwd=stage,
            check=True,
        )

    if not archive.is_file():
        raise FileNotFoundError(f"npm pack did not produce expected archive: {archive}")

    try:
        verify_tarball(archive, version)
    except Exception:
        archive.unlink(missing_ok=True)
        raise

    return archive


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True, help="Release version (X.Y.Z)")
    parser.add_argument("--output", required=True, type=Path, help="Output directory")
    args = parser.parse_args(argv)

    repo_root = Path(__file__).resolve().parents[1]
    try:
        archive = pack_pi(repo_root, args.version, args.output)
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        print(f"pack_pi: {exc}", file=sys.stderr)
        return 1

    print(archive)
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
