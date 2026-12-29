import fs from "node:fs";
import path from "node:path";

const MAX_SYMLINK_HOPS = 40;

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
  return rel === "" || (!rel.startsWith("..") && !path.isAbsolute(rel));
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

export function checkParentMutationGuard(event, ctx, getRuns) {
  const toolName = event?.toolName;
  if (toolName !== "edit" && toolName !== "write") {
    return undefined;
  }

  const runs = typeof getRuns === "function" ? getRuns() : [];
  const blockingCandidates = runs.filter(isWriterBlocking);
  if (blockingCandidates.length === 0) {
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
    if (!blocker) {
      continue;
    }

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
  return undefined;
}
