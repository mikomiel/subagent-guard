import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const testDir = path.dirname(fileURLToPath(import.meta.url));
const pkgDir = path.resolve(testDir, "..");
const repoRoot = path.resolve(pkgDir, "..", "..");

test("package.json declares expected Pi package baseline", () => {
  const manifest = JSON.parse(
    fs.readFileSync(path.join(pkgDir, "package.json"), "utf8"),
  );
  assert.equal(manifest.name, "subagent-guard-pi");
  assert.equal(manifest.private, true);
  assert.equal(manifest.license, "Apache-2.0");
  assert.equal(manifest.type, "module");
  assert.deepEqual(manifest.keywords, ["pi-package", "subagent-guard"]);
  assert.deepEqual(manifest.pi, {
    extensions: ["./extensions"],
    skills: ["./skills"],
  });
  assert.deepEqual(manifest.files, [
    "extensions/",
    "lib/",
    "skills/",
    "README.md",
    "LICENSE",
  ]);
  assert.deepEqual(manifest.engines, { node: ">=20" });
  assert.equal(manifest.dependencies, undefined);
  assert.equal(manifest.devDependencies, undefined);
});

test("ESM extension entrypoint loads cleanly", async () => {
  const mod = await import("../extensions/index.js");
  assert.equal(typeof mod.default, "function");
  assert.doesNotThrow(() => mod.default({}));
});

test("scripts/pack_pi.py produces verified tarball without tests", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "sg-pi-pack-"));
  try {
    const version = "0.0.1";
    const packScript = path.join(repoRoot, "scripts", "pack_pi.py");
    execFileSync("python3", ["-I", packScript, "--version", version, "--output", tmpDir], {
      cwd: repoRoot,
      stdio: "pipe",
    });

    const tarball = path.join(tmpDir, `subagent-guard-pi-${version}.tgz`);
    assert.equal(fs.existsSync(tarball), true, "expected packed tarball");

    const entries = execFileSync("tar", ["-tzf", tarball], {
      encoding: "utf8",
    })
      .split("\n")
      .filter(Boolean);

    for (const required of [
      "package/package.json",
      "package/LICENSE",
      "package/README.md",
      "package/extensions/index.js",
      "package/lib/config.js",
      "package/lib/runner.js",
      "package/lib/delivery.js",
      "package/lib/guard.js",
      "package/lib/ui.js",
      "package/skills/subagent-workflow/SKILL.md",
    ]) {
      assert.equal(entries.includes(required), true, `missing ${required}`);
    }

    assert.equal(
      entries.some((entry) => entry.startsWith("package/test/") || entry.includes("/test/")),
      false,
      "tarball must not include test files",
    );

    const packedPkg = JSON.parse(
      execFileSync("tar", ["-xOzf", tarball, "package/package.json"], {
        encoding: "utf8",
      }),
    );
    assert.equal(packedPkg.name, "subagent-guard-pi");
    assert.equal(packedPkg.version, version);
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("scripts/pack_pi.py rejects source symlinks before packing", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "sg-pi-symlink-"));
  try {
    const fakeRepo = path.join(tmpDir, "repo");
    const outDir = path.join(tmpDir, "out");
    fs.mkdirSync(path.join(fakeRepo, "scripts"), { recursive: true });
    fs.mkdirSync(path.join(fakeRepo, "integrations", "pi"), { recursive: true });
    fs.copyFileSync(
      path.join(repoRoot, "scripts", "pack_pi.py"),
      path.join(fakeRepo, "scripts", "pack_pi.py"),
    );
    fs.copyFileSync(path.join(repoRoot, "LICENSE"), path.join(fakeRepo, "LICENSE"));
    for (const file of ["package.json", "README.md"]) {
      fs.copyFileSync(path.join(pkgDir, file), path.join(fakeRepo, "integrations", "pi", file));
    }
    for (const dir of ["extensions", "lib", "skills"]) {
      fs.cpSync(path.join(pkgDir, dir), path.join(fakeRepo, "integrations", "pi", dir), {
        recursive: true,
      });
    }

    // Plant a symlink inside integrations/pi/lib/.
    const libLink = path.join(fakeRepo, "integrations", "pi", "lib", "leaked.js");
    fs.symlinkSync(path.join(fakeRepo, "LICENSE"), libLink);

    assert.throws(
      () =>
        execFileSync(
          "python3",
          [
            "-I",
            path.join(fakeRepo, "scripts", "pack_pi.py"),
            "--version",
            "0.0.1",
            "--output",
            outDir,
          ],
          { cwd: fakeRepo, stdio: "pipe" },
        ),
      (err) => {
        const stderr = err?.stderr ? err.stderr.toString("utf8") : "";
        assert.match(stderr, /symlink/i);
        return true;
      },
    );
    assert.equal(fs.existsSync(path.join(outDir, "subagent-guard-pi-0.0.1.tgz")), false);

    // Remove lib symlink and replace README.md with a symlink to verify top-level files are checked too.
    fs.unlinkSync(libLink);
    const readmePath = path.join(fakeRepo, "integrations", "pi", "README.md");
    fs.unlinkSync(readmePath);
    fs.symlinkSync(path.join(fakeRepo, "LICENSE"), readmePath);

    assert.throws(
      () =>
        execFileSync(
          "python3",
          [
            "-I",
            path.join(fakeRepo, "scripts", "pack_pi.py"),
            "--version",
            "0.0.1",
            "--output",
            outDir,
          ],
          { cwd: fakeRepo, stdio: "pipe" },
        ),
      (err) => {
        const stderr = err?.stderr ? err.stderr.toString("utf8") : "";
        assert.match(stderr, /symlink/i);
        return true;
      },
    );
    assert.equal(fs.existsSync(path.join(outDir, "subagent-guard-pi-0.0.1.tgz")), false);
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});
