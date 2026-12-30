import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";

const MAX_SYMLINK_HOPS = 40;
const MAX_HELD_MARKER_BYTES = 64 * 1024;
const HELD_SUFFIX = ".held.json";

export function resolveCanonicalPath(targetPath, baseCwd = process.cwd(), depth = 0) {
  if (depth > MAX_SYMLINK_HOPS) {
    const err = new Error("Too many symbolic links while resolving target path");
    err.code = "ELOOP";
    throw err;
  }

  const abs = path.resolve(baseCwd, targetPath);
  const missingParts = [];
  let probe = abs;

  while (true) {
    try {
      const real = fs.realpathSync(probe);
      return missingParts.length > 0 ? path.join(real, ...missingParts.reverse()) : real;
    } catch (err) {
      if (err?.code !== "ENOENT" && err?.code !== "ENOTDIR") {
        throw err;
      }

      // Check for a dangling symlink at probe before stepping up to its parent,
      // so a dangling link targeting inside a locked workdir cannot bypass the guard.
      try {
        const lstat = fs.lstatSync(probe);
        if (lstat.isSymbolicLink()) {
          const linkTarget = fs.readlinkSync(probe);
          const resolvedLink = path.resolve(path.dirname(probe), linkTarget);
          const nextTarget =
            missingParts.length > 0
              ? path.join(resolvedLink, ...missingParts.reverse())
              : resolvedLink;
          return resolveCanonicalPath(nextTarget, baseCwd, depth + 1);
        }
      } catch {
        // Not a symlink (truly missing path segment); walk to parent.
      }

      const parent = path.dirname(probe);
      if (parent === probe) {
        return abs;
      }
      missingParts.push(path.basename(probe));
      probe = parent;
    }
  }
}

export function isWithinDir(candidate, rootDir) {
  const rel = path.relative(rootDir, candidate);
  return (
    rel === "" ||
    (rel !== ".." && !rel.startsWith(`..${path.sep}`) && !path.isAbsolute(rel))
  );
}

export function pathsOverlap(pathA, pathB) {
  return isWithinDir(pathA, pathB) || isWithinDir(pathB, pathA);
}

export function isWriterBlocking(run) {
  if (!run || run.readonly === true) {
    return false;
  }
  if (run.state === "running") {
    return true;
  }
  if (run.exitState !== "proven") {
    return true;
  }
  if (run.hooks?.teardown_held === true) {
    return true;
  }
  return false;
}

export function findBlockingWriter(canonicalTarget, runs) {
  for (const run of runs) {
    if (!isWriterBlocking(run)) continue;
    if (pathsOverlap(canonicalTarget, run.workdir)) {
      return run;
    }
  }
  return null;
}

function sha256Hex(value) {
  return crypto.createHash("sha256").update(value).digest("hex");
}

function ancestorHashes(canonicalPath) {
  const hashes = new Set();
  let probe = path.normalize(canonicalPath);
  while (true) {
    hashes.add(sha256Hex(probe));
    const parent = path.dirname(probe);
    if (parent === probe) {
      break;
    }
    probe = parent;
  }
  return hashes;
}

function stripTrailingSeparators(dirPath) {
  const normalized = path.normalize(dirPath);
  const root = path.parse(normalized).root;
  let trimmed = normalized;
  while (trimmed.length > root.length && (trimmed.endsWith(path.sep) || trimmed.endsWith("/"))) {
    trimmed = trimmed.slice(0, -1);
  }
  return trimmed;
}

function checkPrivateDir(dirPath, label) {
  const targetPath = stripTrailingSeparators(dirPath);
  let stat;
  try {
    stat = fs.lstatSync(targetPath);
  } catch (err) {
    if (err?.code === "ENOENT") {
      return { exists: false, error: null };
    }
    return { exists: false, error: err };
  }
  if (stat.isSymbolicLink()) {
    return { exists: true, error: new Error(`${label} must not be a symlink`) };
  }
  if (!stat.isDirectory()) {
    return { exists: true, error: new Error(`${label} must be a directory`) };
  }
  if (typeof process.getuid === "function" && stat.uid !== process.getuid()) {
    return { exists: true, error: new Error(`${label} owned by unexpected uid ${stat.uid}`) };
  }
  if ((stat.mode & 0o077) !== 0) {
    return {
      exists: true,
      error: new Error(`${label} has unsafe permissions ${(stat.mode & 0o777).toString(8)}`),
    };
  }
  return { exists: true, error: null };
}

function listHeldMarkers(stateDir) {
  if (stateDir === null || stateDir === undefined || stateDir === "") {
    return { locksDir: "", entries: [], error: null };
  }
  if (typeof stateDir !== "string" || !stateDir.trim()) {
    return { locksDir: "", entries: [], error: new Error("state_dir must be a non-empty string") };
  }
  if (stateDir.includes("\0")) {
    return { locksDir: "", entries: [], error: new Error("state_dir must not contain NUL bytes") };
  }
  if (!path.isAbsolute(stateDir)) {
    return { locksDir: "", entries: [], error: new Error("state_dir must be an absolute path") };
  }
  const normalized = stripTrailingSeparators(stateDir);
  if (normalized === path.parse(normalized).root || normalized === "/") {
    return { locksDir: "", entries: [], error: new Error('state_dir must not be "/"') };
  }
  const locksDir = path.join(normalized, "locks");
  const stateCheck = checkPrivateDir(normalized, "state_dir");
  if (stateCheck.error) {
    return { locksDir, entries: [], error: stateCheck.error };
  }
  if (!stateCheck.exists) {
    return { locksDir, entries: [], error: null };
  }
  const locksCheck = checkPrivateDir(locksDir, "locks directory");
  if (locksCheck.error) {
    return { locksDir, entries: [], error: locksCheck.error };
  }
  if (!locksCheck.exists) {
    return { locksDir, entries: [], error: null };
  }
  try {
    const entries = fs.readdirSync(locksDir, { withFileTypes: true });
    return {
      locksDir,
      entries: entries.filter((entry) => entry.name.endsWith(HELD_SUFFIX)),
      error: null,
    };
  } catch (err) {
    if (err?.code === "ENOENT") {
      return { locksDir, entries: [], error: null };
    }
    return { locksDir, entries: [], error: err };
  }
}

export function findDurableHold(canonicalTarget, stateDir) {
  const { locksDir, entries, error } = listHeldMarkers(stateDir);
  if (error) {
    return {
      runId: "unknown",
      workdir: canonicalTarget,
      reason: `unreadable_locks_dir (${error.code || error.message})`,
    };
  }
  if (entries.length === 0) {
    return null;
  }

  const ancestors = ancestorHashes(canonicalTarget);

  for (const entry of entries) {
    const key = entry.name.slice(0, -HELD_SUFFIX.length);
    const matchesAncestor = ancestors.has(key);
    const markerPath = path.join(locksDir, entry.name);

    let stat;
    try {
      stat = fs.lstatSync(markerPath);
    } catch (err) {
      if (matchesAncestor) {
        return {
          runId: "unknown",
          workdir: canonicalTarget,
          reason: `unreadable_hold_marker (${err?.code || err?.message})`,
        };
      }
      continue;
    }

    if (stat.isSymbolicLink() || !stat.isFile() || stat.size === 0 || stat.size > MAX_HELD_MARKER_BYTES) {
      if (matchesAncestor) {
        return {
          runId: "unknown",
          workdir: canonicalTarget,
          reason: "invalid_or_oversized_hold_marker",
        };
      }
      continue;
    }

    let parsed;
    try {
      parsed = JSON.parse(fs.readFileSync(markerPath, "utf8"));
    } catch {
      if (matchesAncestor) {
        return {
          runId: "unknown",
          workdir: canonicalTarget,
          reason: "corrupt_hold_marker",
        };
      }
      continue;
    }

    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
      if (matchesAncestor) {
        return {
          runId: "unknown",
          workdir: canonicalTarget,
          reason: "corrupt_hold_marker",
        };
      }
      continue;
    }

    const rawWorkdir = typeof parsed.workdir === "string" ? parsed.workdir.trim() : "";
    if (!rawWorkdir) {
      if (matchesAncestor) {
        return {
          runId: typeof parsed.run_id === "string" && parsed.run_id ? parsed.run_id : "unknown",
          workdir: canonicalTarget,
          reason: typeof parsed.reason === "string" && parsed.reason ? parsed.reason : "unproven_exit",
        };
      }
      continue;
    }

    let heldWorkdir;
    try {
      heldWorkdir = resolveCanonicalPath(rawWorkdir);
    } catch {
      heldWorkdir = path.resolve(rawWorkdir);
    }

    if (matchesAncestor || pathsOverlap(canonicalTarget, heldWorkdir)) {
      return {
        runId: typeof parsed.run_id === "string" && parsed.run_id ? parsed.run_id : "unknown",
        workdir: heldWorkdir,
        reason: typeof parsed.reason === "string" && parsed.reason ? parsed.reason : "unproven_exit",
      };
    }
  }

  return null;
}

export function checkParentMutationGuard(event, ctx, getRuns, getStateDir = null) {
  const toolName = event?.toolName;
  if (toolName !== "edit" && toolName !== "write") {
    return undefined;
  }

  const runs = typeof getRuns === "function" ? getRuns() : [];
  const blockingCandidates = runs.filter(isWriterBlocking);
  let stateDir = null;
  let stateDirError = null;
  try {
    stateDir = typeof getStateDir === "function" ? getStateDir(ctx) : getStateDir;
  } catch (err) {
    stateDirError = err instanceof Error ? err : new Error(String(err));
  }
  const durableListing = stateDirError
    ? { locksDir: "", entries: [], error: stateDirError }
    : listHeldMarkers(stateDir);
  const hasDurableRisk = durableListing.error !== null || durableListing.entries.length > 0;

  if (blockingCandidates.length === 0 && !hasDurableRisk) {
    return undefined;
  }

  const rawPaths = [];
  for (const candidate of [event?.input?.path, event?.input?.file_path]) {
    if (typeof candidate === "string" && candidate.trim()) {
      rawPaths.push(candidate);
    }
  }
  if (rawPaths.length === 0) {
    return undefined;
  }

  const baseCwd = ctx?.cwd ?? process.cwd();
  for (const rawPath of rawPaths) {
    let canonicalTarget;
    try {
      canonicalTarget = resolveCanonicalPath(rawPath, baseCwd);
    } catch (err) {
      return {
        block: true,
        reason: `SUBAGENT_WRITER_ACTIVE: cannot resolve target path (${err?.code || err?.message}) while a writable subagent holds an active or unproven workspace lock`,
      };
    }

    const blocker = findBlockingWriter(canonicalTarget, blockingCandidates);
    if (blocker) {
      const runId = blocker.goRunId || blocker.handleId;
      const statusDesc =
        blocker.state === "running"
          ? "active writable subagent"
          : `held writable subagent (state=${blocker.state}, exit_state=${blocker.exitState}, teardown_held=${Boolean(blocker.hooks?.teardown_held)})`;

      return {
        block: true,
        reason: `SUBAGENT_WRITER_ACTIVE: ${statusDesc} ${runId} (role=${blocker.role}) owns ${blocker.workdir}; wait for proven completion or resolve the workspace hold before running ${toolName}`,
      };
    }

    if (stateDirError) {
      return {
        block: true,
        reason: `SUBAGENT_WRITER_ACTIVE: cannot resolve guard state_dir (${stateDirError.message}); fix operator config or clear any durable workspace hold before running ${toolName}`,
      };
    }

    const durableHold = findDurableHold(canonicalTarget, stateDir);
    if (durableHold) {
      return {
        block: true,
        reason: `SUBAGENT_WRITER_ACTIVE: durable unproven-exit hold (run=${durableHold.runId}, reason=${durableHold.reason}) locks ${durableHold.workdir}; inspect the workspace and clear the hold before running ${toolName}`,
      };
    }
  }

  return undefined;
}
