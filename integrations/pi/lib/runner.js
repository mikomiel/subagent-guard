import { spawn } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { findBlockingWriter, isWriterBlocking } from "./guard.js";
import { sanitizeSingleLine } from "./ui.js";

export const DEFAULT_STARTUP_CHECK_MS = 120;
export const DEFAULT_TICK_INTERVAL_MS = 500;
export const DEFAULT_STOP_GRACE_MS = 4000;
export const DEFAULT_MAX_SESSION_RUNS = 200;

const STARTUP_POLL_MS = 15;
const MAX_STDOUT_BYTES = 2 * 1024 * 1024;
const MAX_STDERR_TAIL_BYTES = 16 * 1024;
const MAX_META_BYTES = 1 << 20;
const MAX_TAIL_READ_BYTES = 256 * 1024;
const MAX_NDJSON_LINE_BYTES = 64 * 1024;
const RUN_ID_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/;

function safeRealpath(p) {
  try {
    return fs.realpathSync(p);
  } catch {
    return path.resolve(p);
  }
}

export function canonicalizeWorkdir(workdir, baseCwd = process.cwd()) {
  if (typeof workdir !== "string" || !workdir.trim()) {
    throw new Error("SUBAGENT_INVALID_ARGUMENTS: workdir must be a non-empty string");
  }
  if (workdir.includes("\0")) {
    throw new Error("SUBAGENT_INVALID_ARGUMENTS: workdir must not contain NUL bytes");
  }
  const abs = path.resolve(baseCwd, workdir);
  let real;
  try {
    real = fs.realpathSync(abs);
  } catch (err) {
    throw new Error(`SUBAGENT_INVALID_ARGUMENTS: workdir does not exist or cannot be resolved (${err?.code || err?.message})`);
  }
  let stat;
  try {
    stat = fs.statSync(real);
  } catch (err) {
    throw new Error(`SUBAGENT_INVALID_ARGUMENTS: cannot stat workdir (${err?.code || err?.message})`);
  }
  if (!stat.isDirectory()) {
    throw new Error("SUBAGENT_INVALID_ARGUMENTS: workdir must be a directory");
  }
  return real;
}

function snapshotExistingRunDirs(stateDir) {
  const runsDir = path.join(stateDir, "runs");
  const existing = new Set();
  try {
    for (const entry of fs.readdirSync(runsDir, { withFileTypes: true })) {
      if (entry.isDirectory()) {
        existing.add(entry.name);
      }
    }
  } catch {
    // Runs directory may not exist yet.
  }
  return existing;
}

function readJsonBounded(filePath, maxBytes) {
  let stat;
  try {
    stat = fs.lstatSync(filePath);
  } catch {
    return null;
  }
  if (stat.isSymbolicLink() || !stat.isFile() || stat.size === 0 || stat.size > maxBytes) {
    return null;
  }
  try {
    return JSON.parse(fs.readFileSync(filePath, "utf8"));
  } catch {
    return null;
  }
}

function appendTail(current, chunk, maxBytes) {
  const combined = current + chunk;
  if (Buffer.byteLength(combined, "utf8") <= maxBytes) {
    return combined;
  }
  const buf = Buffer.from(combined, "utf8");
  return buf.subarray(buf.length - maxBytes).toString("utf8");
}

function parseSnapshotStdout(stdoutText) {
  const trimmed = stdoutText.trim();
  if (!trimmed) return null;
  try {
    const parsed = JSON.parse(trimmed);
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      return parsed;
    }
  } catch {
    // Fall back to last JSON object line if extra output appeared.
  }
  const lines = trimmed.split("\n");
  for (let i = lines.length - 1; i >= 0; i--) {
    const line = lines[i].trim();
    if (!line.startsWith("{")) continue;
    try {
      const parsed = JSON.parse(line);
      if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
        return parsed;
      }
    } catch {
      // Continue scanning.
    }
  }
  return null;
}

function defaultUsage() {
  return {
    input: 0,
    output: 0,
    cache_read: 0,
    cache_write: 0,
    total_tokens: 0,
  };
}

function normalizeUsage(raw) {
  if (!raw || typeof raw !== "object") return defaultUsage();
  return {
    input: Number.isFinite(raw.input) ? raw.input : 0,
    output: Number.isFinite(raw.output) ? raw.output : 0,
    cache_read: Number.isFinite(raw.cache_read) ? raw.cache_read : 0,
    cache_write: Number.isFinite(raw.cache_write) ? raw.cache_write : 0,
    total_tokens: Number.isFinite(raw.total_tokens) ? raw.total_tokens : 0,
  };
}

function normalizeHooks(raw) {
  if (!raw || typeof raw !== "object") {
    return { pre_start: "none", post_exit: "none", teardown_held: false };
  }
  return {
    pre_start: typeof raw.pre_start === "string" && raw.pre_start ? raw.pre_start : "none",
    post_exit: typeof raw.post_exit === "string" && raw.post_exit ? raw.post_exit : "none",
    teardown_held: Boolean(raw.teardown_held),
  };
}

function normalizeSandbox(raw, readonly) {
  if (!raw || typeof raw !== "object") {
    return {
      enabled: false,
      confinement: "unknown",
      readonly: Boolean(readonly),
      allow_network: false,
    };
  }
  return {
    enabled: Boolean(raw.enabled),
    confinement: typeof raw.confinement === "string" && raw.confinement ? raw.confinement : "none",
    readonly: raw.readonly !== undefined ? Boolean(raw.readonly) : Boolean(readonly),
    allow_network: Boolean(raw.allow_network),
  };
}

export function formatRunEnvelope(run) {
  const runId = run.goRunId || run.handleId;
  const envelope = {
    run_id: runId,
    ...(run.goRunId && run.goRunId !== run.handleId ? { handle_id: run.handleId } : {}),
    ...(run.parentRunId ? { parent_run_id: run.parentRunId } : {}),
    role: run.role,
    workdir: run.workdir,
    readonly: run.readonly,
    supervisor_evidence: {
      state: run.state,
      exit_code: run.exitCode,
      exit_state: run.exitState,
      stopped: Boolean(run.stopped),
      changed_paths: [...run.changedPaths],
      diff_stat: run.diffStat,
      sandbox: normalizeSandbox(run.sandbox, run.readonly),
      hooks: normalizeHooks(run.hooks),
      started_at: run.startedAt,
      ...(run.finishedAt ? { finished_at: run.finishedAt } : {}),
      ...(run.error ? { error: run.error } : {}),
    },
    worker_output: {
      final_reply: run.finalReply,
      reply_truncated: Boolean(run.replyTruncated),
      ...(run.assistantStopReason ? { assistant_stop_reason: run.assistantStopReason } : {}),
      ...(run.assistantError ? { assistant_error: run.assistantError } : {}),
      turns: run.turns,
      last_tool: run.lastTool,
      usage: normalizeUsage(run.usage),
      untrusted: true,
    },
  };
  return envelope;
}

export function createRunSupervisor(options = {}) {
  const startupCheckMs =
    Number.isFinite(options.startupCheckMs) && options.startupCheckMs >= 0
      ? options.startupCheckMs
      : DEFAULT_STARTUP_CHECK_MS;
  const tickIntervalMs =
    Number.isFinite(options.tickIntervalMs) && options.tickIntervalMs > 0
      ? options.tickIntervalMs
      : DEFAULT_TICK_INTERVAL_MS;
  const stopGraceMs =
    Number.isFinite(options.stopGraceMs) && options.stopGraceMs >= 0
      ? options.stopGraceMs
      : DEFAULT_STOP_GRACE_MS;
  const maxSessionRuns =
    Number.isInteger(options.maxSessionRuns) && options.maxSessionRuns > 0
      ? options.maxSessionRuns
      : DEFAULT_MAX_SESSION_RUNS;
  const nowFn = typeof options.now === "function" ? options.now : () => Date.now();
  const onRunSettled = typeof options.onRunSettled === "function" ? options.onRunSettled : () => {};
  const onWidgetDirty = typeof options.onWidgetDirty === "function" ? options.onWidgetDirty : () => {};

  const runs = [];
  const aliasToRun = new Map();
  const claimedGoRunIds = new Set();
  const retiredActiveRuns = new Set();
  const retainedWriters = new Set();
  let launchQueue = Promise.resolve();
  let ticker = null;

  function enqueueLaunch(fn) {
    const task = launchQueue.then(fn, fn);
    launchQueue = task.then(
      () => {},
      () => {},
    );
    return task;
  }

  function guardRuns() {
    if (retainedWriters.size === 0) {
      return runs;
    }
    return Array.from(new Set([...runs, ...retainedWriters]));
  }

  function hasAmbiguousUnboundPeer(run) {
    return runs.some(
      (other) =>
        other !== run &&
        other.state === "running" &&
        !other.goRunId &&
        other.role === run.role &&
        other.workdir === run.workdir,
    );
  }

  function activeRuns() {
    return runs.filter((run) => run.state === "running");
  }

  function ensureTicker() {
    if (ticker !== null || activeRuns().length === 0) return;
    ticker = setInterval(() => {
      pollActiveRuns();
      onWidgetDirty();
    }, tickIntervalMs);
    ticker.unref?.();
  }

  function stopTickerIfIdle() {
    if (ticker !== null && activeRuns().length === 0) {
      clearInterval(ticker);
      ticker = null;
    }
  }

  function bindGoRunId(run, goRunId, meta = null) {
    if (typeof goRunId !== "string" || !RUN_ID_RE.test(goRunId)) return;
    if (run.goRunId === goRunId) {
      if (meta?.output_path && !run.outputPath) {
        run.outputPath = meta.output_path;
      }
      return;
    }

    if (run.goRunId && aliasToRun.get(run.goRunId) === run) {
      aliasToRun.delete(run.goRunId);
      claimedGoRunIds.delete(run.goRunId);
    }

    run.goRunId = goRunId;
    claimedGoRunIds.add(goRunId);
    aliasToRun.set(goRunId, run);

    const runDir = path.join(run.stateDir, "runs", goRunId);
    run.metaPath = path.join(runDir, "meta.json");
    run.outputPath =
      typeof meta?.output_path === "string" && meta.output_path
        ? meta.output_path
        : path.join(runDir, "output.ndjson");
  }

  function discoverMeta(run) {
    if (run.goRunId || !run.stateDir) return Boolean(run.goRunId);
    if (hasAmbiguousUnboundPeer(run)) {
      return false;
    }
    const runsDir = path.join(run.stateDir, "runs");
    let entries;
    try {
      entries = fs.readdirSync(runsDir, { withFileTypes: true });
    } catch {
      return false;
    }

    const candidates = [];

    for (const entry of entries) {
      if (entry.isSymbolicLink() || !entry.isDirectory() || !RUN_ID_RE.test(entry.name)) continue;
      if (claimedGoRunIds.has(entry.name)) continue;
      if (run.preExistingDirs.has(entry.name)) continue;

      const metaPath = path.join(runsDir, entry.name, "meta.json");
      const meta = readJsonBounded(metaPath, MAX_META_BYTES);
      if (!meta || meta.run_id !== entry.name) continue;
      if (meta.role !== run.role) continue;
      if (typeof meta.workdir !== "string" || safeRealpath(meta.workdir) !== run.workdir) {
        continue;
      }
      if (run.parentRunId) {
        if (meta.parent_run_id !== run.parentRunId) continue;
      } else if (meta.parent_run_id) {
        continue;
      }

      candidates.push({ id: entry.name, meta });
    }

    if (candidates.length === 1) {
      bindGoRunId(run, candidates[0].id, candidates[0].meta);
      return true;
    }
    return false;
  }

  function processNdjsonLine(run, rawLine) {
    const trimmed = rawLine.trim();
    if (!trimmed || !trimmed.startsWith("{")) return;
    let ev;
    try {
      ev = JSON.parse(trimmed);
    } catch {
      return;
    }
    if (!ev || typeof ev !== "object") return;

    switch (ev.type) {
      case "tool_execution_start": {
        const candidate = ev.toolName || ev.name || ev.tool;
        if (typeof candidate === "string" && candidate.trim()) {
          run.lastTool = sanitizeSingleLine(candidate, 64);
        }
        break;
      }
      case "message_end": {
        if (ev.message?.role === "assistant") {
          run.turns += 1;
          run.turnCounted = true;
        }
        break;
      }
      case "turn_end": {
        if (!run.turnCounted) {
          run.turns += 1;
        }
        run.turnCounted = false;
        break;
      }
      default:
        break;
    }
  }

  function tailOutput(run) {
    if (!run.outputPath) return;
    let stat;
    try {
      stat = fs.lstatSync(run.outputPath);
    } catch {
      return;
    }
    if (stat.isSymbolicLink() || !stat.isFile() || stat.size <= run.outputOffset) {
      return;
    }

    const toRead = Math.min(stat.size - run.outputOffset, MAX_TAIL_READ_BYTES);
    if (toRead <= 0) return;

    const buf = Buffer.allocUnsafe(toRead);
    let fd;
    let bytesRead = 0;
    try {
      fd = fs.openSync(run.outputPath, "r");
      bytesRead = fs.readSync(fd, buf, 0, toRead, run.outputOffset);
    } catch {
      return;
    } finally {
      if (fd !== undefined) {
        try {
          fs.closeSync(fd);
        } catch {
          // Ignore close error on read-only tail.
        }
      }
    }

    if (bytesRead <= 0) return;
    run.outputOffset += bytesRead;

    const chunk = buf.subarray(0, bytesRead).toString("utf8");
    let rest = chunk;

    while (rest.length > 0) {
      const nl = rest.indexOf("\n");
      if (run.droppingLine) {
        if (nl < 0) break;
        run.droppingLine = false;
        rest = rest.slice(nl + 1);
        continue;
      }

      const part = nl >= 0 ? rest.slice(0, nl) : rest;
      if (run.partialLine.length + part.length > MAX_NDJSON_LINE_BYTES) {
        run.partialLine = "";
        if (nl >= 0) {
          rest = rest.slice(nl + 1);
          continue;
        }
        run.droppingLine = true;
        break;
      }

      run.partialLine += part;
      if (nl < 0) break;

      const completeLine = run.partialLine.endsWith("\r")
        ? run.partialLine.slice(0, -1)
        : run.partialLine;
      run.partialLine = "";
      processNdjsonLine(run, completeLine);
      rest = rest.slice(nl + 1);
    }
  }

  function pollActiveRuns() {
    for (const run of runs) {
      if (run.state !== "running") continue;
      if (!run.goRunId) {
        discoverMeta(run);
      }
      tailOutput(run);
    }
  }

  function clearKillTimer(run) {
    if (run.killTimer !== null) {
      clearTimeout(run.killTimer);
      run.killTimer = null;
    }
  }

  function applyAuthoritativeSnapshot(run, snap, processCode) {
    run.hasAuthoritativeSnapshot = true;
    if (typeof snap.run_id === "string" && RUN_ID_RE.test(snap.run_id)) {
      bindGoRunId(run, snap.run_id, snap);
    }
    run.state =
      typeof snap.state === "string" && snap.state
        ? snap.state
        : processCode === 0
          ? "completed"
          : "failed";
    run.exitCode = typeof snap.exit_code === "number" ? snap.exit_code : processCode ?? -1;
    run.exitState =
      snap.exit_state === "proven" || snap.exit_state === "unproven"
        ? snap.exit_state
        : "unproven";
    run.stopped = Boolean(snap.stopped);
    run.changedPaths = Array.isArray(snap.changed_paths)
      ? snap.changed_paths.filter((p) => typeof p === "string")
      : [];
    run.diffStat = typeof snap.diff_stat === "string" ? snap.diff_stat : "";
    if (typeof snap.turns === "number") {
      run.turns = snap.turns;
    }
    if (typeof snap.last_tool === "string" && snap.last_tool) {
      run.lastTool = sanitizeSingleLine(snap.last_tool, 64);
    }
    run.usage = normalizeUsage(snap.usage);
    run.sandbox = normalizeSandbox(snap.sandbox, run.readonly);
    run.hooks = normalizeHooks(snap.hooks);
    run.finalReply = typeof snap.final_reply === "string" ? snap.final_reply : "";
    run.replyTruncated = Boolean(snap.reply_truncated);
    run.assistantStopReason =
      typeof snap.assistant_stop_reason === "string" ? snap.assistant_stop_reason : "";
    run.assistantError = typeof snap.assistant_error === "string" ? snap.assistant_error : "";
    run.error = typeof snap.error === "string" ? snap.error : "";
    run.finishedAt =
      typeof snap.finished_at === "string" && snap.finished_at
        ? snap.finished_at
        : new Date(nowFn()).toISOString();
  }

  function settleRun(run, code, signal, spawnError = null) {
    if (run.settled) return;
    run.settled = true;
    clearKillTimer(run);
    run.child = null;
    run.processExitCode = typeof code === "number" ? code : -1;
    run.processSignal = signal ?? null;
    run.spawnError = spawnError;

    // Drain any final NDJSON lines before reconciling snapshot.
    if (!run.goRunId) {
      discoverMeta(run);
    }
    tailOutput(run);

    let snap = parseSnapshotStdout(run.stdoutBuf);
    if (!snap && run.metaPath) {
      const diskMeta = readJsonBounded(run.metaPath, MAX_META_BYTES);
      if (diskMeta && diskMeta.state && diskMeta.state !== "running") {
        snap = diskMeta;
      }
    }

    if (snap && typeof snap.run_id === "string" && snap.run_id) {
      applyAuthoritativeSnapshot(run, snap, code);
    } else {
      run.hasAuthoritativeSnapshot = false;
      run.state = run.stopRequested ? "stopped" : "unproven";
      run.exitCode = typeof code === "number" ? code : -1;
      // Fail closed when supervisor did not produce an authoritative proven snapshot.
      run.exitState = "unproven";
      run.stopped = Boolean(run.stopRequested || signal);
      run.hooks = {
        pre_start: "none",
        post_exit: "none",
        teardown_held: !run.readonly,
      };
      run.error =
        spawnError?.message ||
        run.stderrTail.trim() ||
        (signal ? `supervisor terminated by ${signal}` : `supervisor exited with code ${code}`);
      run.finishedAt = new Date(nowFn()).toISOString();
    }

    retiredActiveRuns.delete(run);
    if (retainedWriters.has(run) && run.exitState === "proven" && !run.hooks?.teardown_held) {
      retainedWriters.delete(run);
    }
    run.finishedAtMs = nowFn();
    stopTickerIfIdle();
    pruneSessionRuns();
    onWidgetDirty();
    run.resolveSettled(run);

    if (!run.inStartupCheck && !run.startupRejected && !run.wakeupRetired && !run.stoppedByTool) {
      onRunSettled(run);
    }
  }

  function pruneSessionRuns() {
    while (runs.length > maxSessionRuns) {
      let evictIdx = -1;
      let evictTime = Infinity;
      for (let i = 0; i < runs.length; i += 1) {
        const candidate = runs[i];
        if (candidate.state === "running" || isWriterBlocking(candidate)) {
          continue;
        }
        const ts = candidate.finishedAtMs ?? candidate.startedAtMs ?? 0;
        if (evictIdx < 0 || ts < evictTime) {
          evictIdx = i;
          evictTime = ts;
        }
      }
      if (evictIdx < 0) {
        break;
      }
      removeRun(runs[evictIdx]);
    }
  }

  function removeRun(run) {
    const idx = runs.indexOf(run);
    if (idx >= 0) {
      runs.splice(idx, 1);
    }
    if (aliasToRun.get(run.handleId) === run) {
      aliasToRun.delete(run.handleId);
    }
    if (run.goRunId && aliasToRun.get(run.goRunId) === run) {
      aliasToRun.delete(run.goRunId);
      claimedGoRunIds.delete(run.goRunId);
    }
  }

  function sendTerminate(run) {
    const child = run.child;
    if (!child || run.settled) return;
    run.stopRequested = true;
    try {
      child.kill("SIGTERM");
    } catch {
      // Process may already have exited.
    }
    if (run.killTimer === null) {
      run.killTimer = setTimeout(() => {
        run.killTimer = null;
        if (!run.settled && run.child) {
          try {
            run.child.kill("SIGKILL");
          } catch {
            // Process already exited.
          }
        }
      }, stopGraceMs);
      run.killTimer.unref?.();
    }
  }

  async function waitForStartup(run) {
    if (run.settled) return;
    const deadline = nowFn() + startupCheckMs;

    await new Promise((resolve) => {
      let done = false;
      let timer = null;

      const finish = () => {
        if (done) return;
        done = true;
        if (timer !== null) {
          clearTimeout(timer);
          timer = null;
        }
        resolve();
      };

      run.settledPromise.then(finish);

      const step = () => {
        if (done) return;
        if (discoverMeta(run)) {
          finish();
          return;
        }
        const remaining = deadline - nowFn();
        if (remaining <= 0) {
          discoverMeta(run);
          finish();
          return;
        }
        timer = setTimeout(step, Math.min(STARTUP_POLL_MS, remaining));
        timer.unref?.();
      };

      if (startupCheckMs === 0) {
        discoverMeta(run);
        finish();
      } else {
        timer = setTimeout(step, Math.min(STARTUP_POLL_MS, startupCheckMs));
        timer.unref?.();
      }
    });
  }

  async function launchSubprocess(spec) {
    return enqueueLaunch(() => launchSubprocessSerialized(spec));
  }

  async function launchSubprocessSerialized({
    binaryPath,
    config,
    args,
    roleName,
    role,
    canonWorkdir,
    sessionCwd,
    origin,
    parentRunId = "",
  }) {
    if (activeRuns().length >= config.maxConcurrent) {
      throw new Error(
        `SUBAGENT_MAX_CONCURRENT: maximum concurrent runs (${config.maxConcurrent}) reached`,
      );
    }

    if (!role.readonly) {
      const blocker = findBlockingWriter(canonWorkdir, guardRuns());
      if (blocker) {
        const id = blocker.goRunId || blocker.handleId;
        throw new Error(
          `SUBAGENT_WRITER_CONFLICT: writable subagent ${id} already owns or holds ${blocker.workdir}`,
        );
      }
    }

    const handleId = `run_${crypto.randomBytes(6).toString("hex")}`;
    const startedAtMs = nowFn();
    let resolveSettled;
    const settledPromise = new Promise((resolve) => {
      resolveSettled = resolve;
    });

    const run = {
      handleId,
      goRunId: null,
      parentRunId,
      role: roleName,
      readonly: role.readonly,
      workdir: canonWorkdir,
      stateDir: config.stateDir,
      preExistingDirs: snapshotExistingRunDirs(config.stateDir),
      metaPath: null,
      outputPath: null,
      outputOffset: 0,
      partialLine: "",
      droppingLine: false,
      turnCounted: false,
      origin,
      state: "running",
      exitCode: -1,
      exitState: "unproven",
      stopped: false,
      changedPaths: [],
      diffStat: "",
      turns: 0,
      lastTool: "",
      usage: defaultUsage(),
      sandbox: normalizeSandbox(null, role.readonly),
      hooks: normalizeHooks(null),
      finalReply: "",
      replyTruncated: false,
      assistantStopReason: "",
      assistantError: "",
      error: "",
      startedAt: new Date(startedAtMs).toISOString(),
      startedAtMs,
      finishedAt: null,
      finishedAtMs: null,
      stdoutBuf: "",
      stdoutBytes: 0,
      stderrTail: "",
      child: null,
      killTimer: null,
      stopRequested: false,
      stoppedByTool: false,
      wakeupRetired: false,
      inStartupCheck: true,
      startupRejected: false,
      hasAuthoritativeSnapshot: false,
      processExitCode: -1,
      processSignal: null,
      spawnError: null,
      settled: false,
      settledPromise,
      resolveSettled,
    };

    runs.push(run);
    aliasToRun.set(handleId, run);

    let child;
    try {
      child = spawn(binaryPath, args, {
        cwd: sessionCwd,
        stdio: ["ignore", "pipe", "pipe"],
        windowsHide: true,
      });
    } catch (err) {
      removeRun(run);
      throw new Error(`SUBAGENT_SPAWN_FAILED: ${err?.message || err}`);
    }

    run.child = child;
    ensureTicker();
    onWidgetDirty();

    child.stdout?.on("data", (chunk) => {
      const remaining = MAX_STDOUT_BYTES - run.stdoutBytes;
      if (remaining <= 0) return;
      const slice = chunk.length > remaining ? chunk.subarray(0, remaining) : chunk;
      run.stdoutBytes += slice.length;
      run.stdoutBuf += slice.toString("utf8");
    });

    child.stderr?.on("data", (chunk) => {
      run.stderrTail = appendTail(run.stderrTail, chunk.toString("utf8"), MAX_STDERR_TAIL_BYTES);
    });

    child.on("error", (err) => {
      settleRun(run, -1, null, err);
    });

    child.on("close", (code, signal) => {
      settleRun(run, code, signal, null);
    });

    await waitForStartup(run);
    run.inStartupCheck = false;

    if (
      run.settled &&
      (run.spawnError || (run.processExitCode !== 0 && !run.hasAuthoritativeSnapshot))
    ) {
      run.startupRejected = true;
      run.wakeupRetired = true;
      removeRun(run);
      stopTickerIfIdle();
      onWidgetDirty();
      const detail =
        run.spawnError?.message ||
        run.stderrTail.trim() ||
        run.error ||
        `subagent-guard exited with code ${run.processExitCode}`;
      throw new Error(`SUBAGENT_SPAWN_FAILED: ${detail}`);
    }

    if (run.settled && !run.wakeupRetired && !run.stoppedByTool) {
      onRunSettled(run);
    }

    return {
      run_id: run.goRunId || run.handleId,
      ...(parentRunId ? { parent_run_id: parentRunId } : {}),
      role: run.role,
      workdir: run.workdir,
      readonly: run.readonly,
      state: "running",
    };
  }

  async function spawnRun({
    binaryPath,
    config,
    roleName,
    workdir,
    prompt,
    waitMemory = false,
    sessionCwd,
    origin,
  }) {
    if (typeof roleName !== "string" || !roleName.trim()) {
      throw new Error("SUBAGENT_INVALID_ARGUMENTS: role must be a non-empty string");
    }
    const role = config.roles.get(roleName);
    if (!role) {
      const available = Array.from(config.roles.keys()).sort().join(", ");
      throw new Error(
        `SUBAGENT_INVALID_ARGUMENTS: unknown role ${JSON.stringify(roleName)} (available: ${available})`,
      );
    }
    if (typeof prompt !== "string" || !prompt.trim()) {
      throw new Error("SUBAGENT_INVALID_ARGUMENTS: prompt must be a non-empty string");
    }
    if (waitMemory !== undefined && typeof waitMemory !== "boolean") {
      throw new Error("SUBAGENT_INVALID_ARGUMENTS: wait_memory must be a boolean");
    }

    const canonWorkdir = canonicalizeWorkdir(workdir, sessionCwd);
    const args = [
      "run",
      "--config",
      config.configPath,
      "--role",
      roleName,
      "--workdir",
      canonWorkdir,
      "--prompt",
      prompt,
    ];
    if (waitMemory === true) {
      args.push("--wait-memory");
    }

    return launchSubprocess({
      binaryPath,
      config,
      args,
      roleName,
      role,
      canonWorkdir,
      sessionCwd,
      origin,
    });
  }

  async function continueRun({
    binaryPath,
    config,
    runId,
    prompt,
    workdir,
    waitMemory = false,
    sessionCwd,
    origin,
  }) {
    if (typeof runId !== "string" || !runId.trim()) {
      throw new Error("SUBAGENT_INVALID_ARGUMENTS: run_id must be a non-empty string");
    }
    if (typeof prompt !== "string" || !prompt.trim()) {
      throw new Error("SUBAGENT_INVALID_ARGUMENTS: prompt must be a non-empty string");
    }
    if (waitMemory !== undefined && typeof waitMemory !== "boolean") {
      throw new Error("SUBAGENT_INVALID_ARGUMENTS: wait_memory must be a boolean");
    }

    const parent = aliasToRun.get(runId.trim());
    if (!parent) {
      throw new Error(`SUBAGENT_NOT_FOUND: unknown run_id ${JSON.stringify(runId)}`);
    }
    if (parent.state === "running") {
      throw new Error(`SUBAGENT_NOT_RESUMABLE: run ${runId} is still running`);
    }
    if (parent.exitState !== "proven") {
      throw new Error(
        `SUBAGENT_NOT_RESUMABLE: run ${runId} finished with exit_state=${parent.exitState} (requires proven)`,
      );
    }
    if (!parent.goRunId) {
      throw new Error(
        `SUBAGENT_NOT_RESUMABLE: run ${runId} has no persisted supervisor run_id`,
      );
    }

    const role = config.roles.get(parent.role);
    if (!role) {
      throw new Error(
        `SUBAGENT_CONFIG_ERROR: parent role ${JSON.stringify(parent.role)} is no longer configured`,
      );
    }

    const hasWorkdirOverride = workdir !== undefined;
    if (hasWorkdirOverride && (typeof workdir !== "string" || !workdir.trim())) {
      throw new Error("SUBAGENT_INVALID_ARGUMENTS: workdir must be a non-empty string when provided");
    }
    const canonWorkdir = hasWorkdirOverride
      ? canonicalizeWorkdir(workdir, sessionCwd)
      : parent.workdir;

    const args = [
      "continue",
      "--config",
      config.configPath,
      "--run-id",
      parent.goRunId,
      "--prompt",
      prompt,
    ];
    if (hasWorkdirOverride) {
      args.push("--workdir", canonWorkdir);
    }
    if (waitMemory === true) {
      args.push("--wait-memory");
    }

    return launchSubprocess({
      binaryPath,
      config,
      args,
      roleName: parent.role,
      role,
      canonWorkdir,
      sessionCwd,
      origin,
      parentRunId: parent.goRunId,
    });
  }

  function getStatus(runId) {
    pollActiveRuns();
    if (runId !== undefined && runId !== "") {
      if (typeof runId !== "string") {
        throw new Error("SUBAGENT_INVALID_ARGUMENTS: run_id must be a string");
      }
      const run = aliasToRun.get(runId.trim());
      if (!run) {
        throw new Error(`SUBAGENT_NOT_FOUND: unknown run_id ${JSON.stringify(runId)}`);
      }
      return formatRunEnvelope(run);
    }
    return {
      active_count: activeRuns().length,
      runs: runs.map(formatRunEnvelope),
    };
  }

  async function stopRun(runId) {
    if (typeof runId !== "string" || !runId.trim()) {
      throw new Error("SUBAGENT_INVALID_ARGUMENTS: run_id must be a non-empty string");
    }
    const run = aliasToRun.get(runId.trim());
    if (!run) {
      throw new Error(`SUBAGENT_NOT_FOUND: unknown run_id ${JSON.stringify(runId)}`);
    }
    if (run.settled) {
      return formatRunEnvelope(run);
    }
    run.stoppedByTool = true;
    sendTerminate(run);
    await run.settledPromise;
    return formatRunEnvelope(run);
  }

  function retireAllRuns() {
    if (ticker !== null) {
      clearInterval(ticker);
      ticker = null;
    }
    for (const run of runs) {
      run.wakeupRetired = true;
      run.sessionRetired = true;
      if (!run.readonly && (!run.settled || run.exitState !== "proven" || run.hooks?.teardown_held === true)) {
        retainedWriters.add(run);
      }
      if (!run.settled) {
        retiredActiveRuns.add(run);
        sendTerminate(run);
      }
    }
    runs.length = 0;
    aliasToRun.clear();
    claimedGoRunIds.clear();
  }

  function shutdown() {
    if (ticker !== null) {
      clearInterval(ticker);
      ticker = null;
    }
    const allLive = new Set([...runs, ...retiredActiveRuns, ...retainedWriters]);
    for (const run of allLive) {
      run.wakeupRetired = true;
      clearKillTimer(run);
      if (!run.settled && run.child) {
        run.stopRequested = true;
        try {
          run.child.kill("SIGTERM");
        } catch {
          // Ignore already-exited child.
        }
      }
    }
    retiredActiveRuns.clear();
  }

  return {
    spawnRun,
    continueRun,
    getStatus,
    stopRun,
    pollActiveRuns,
    retireAllRuns,
    shutdown,
    getRun: (id) => (typeof id === "string" ? aliasToRun.get(id.trim()) ?? null : null),
    listRuns: () => runs,
    guardRuns,
    activeCount: () => activeRuns().length,
    hasActiveTicker: () => ticker !== null,
  };
}
