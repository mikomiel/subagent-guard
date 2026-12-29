import { formatWakeupBatch } from "./ui.js";

export const DEFAULT_COALESCE_MS = 150;

export function getSessionId(ctx) {
  try {
    const id = ctx?.sessionManager?.getSessionId?.();
    return typeof id === "string" && id.length > 0 ? id : null;
  } catch {
    return null;
  }
}

export function getLeafId(ctx) {
  try {
    const id = ctx?.sessionManager?.getLeafId?.();
    return typeof id === "string" && id.length > 0 ? id : null;
  } catch {
    return null;
  }
}

export function isBranchEnabled(ctx, customType = "subagent-guard-enabled") {
  try {
    const branch = ctx?.sessionManager?.getBranch?.();
    if (!Array.isArray(branch)) return false;
    for (let i = branch.length - 1; i >= 0; i--) {
      const entry = branch[i];
      if (entry?.type === "custom" && entry?.customType === customType) {
        return entry?.data?.enabled === true;
      }
    }
    return false;
  } catch {
    return false;
  }
}

export function isOriginOnBranch(origin, ctx, fallbackSessionId = null) {
  if (!origin) return true;
  const currentSessionId = getSessionId(ctx) ?? fallbackSessionId;
  if (origin.sessionId !== null && currentSessionId !== null && origin.sessionId !== currentSessionId) {
    return false;
  }
  if (origin.leafId === null) {
    return true;
  }
  const currentLeafId = getLeafId(ctx);
  if (currentLeafId === null) {
    return true;
  }
  if (currentLeafId === origin.leafId) {
    return true;
  }
  try {
    const branch = ctx?.sessionManager?.getBranch?.();
    if (Array.isArray(branch) && branch.some((entry) => entry && typeof entry.id === "string")) {
      return branch.some((entry) => entry?.id === origin.leafId);
    }
  } catch {
    return false;
  }
  return false;
}

export function createDeliveryController(pi, options = {}) {
  const coalesceMs =
    Number.isFinite(options.coalesceMs) && options.coalesceMs >= 0
      ? options.coalesceMs
      : DEFAULT_COALESCE_MS;
  const formatEnvelope = options.formatEnvelope ?? ((run) => run);

  let currentCtx = null;
  let boundSessionId = null;
  let preflight = false;
  let compacting = false;
  let closed = false;
  let coalesceTimer = null;
  const pending = [];

  function clearCoalesceTimer() {
    if (coalesceTimer !== null) {
      clearTimeout(coalesceTimer);
      coalesceTimer = null;
    }
  }

  function bindContext(ctx) {
    if (ctx) {
      currentCtx = ctx;
      const sid = getSessionId(ctx);
      if (boundSessionId === null && sid !== null) {
        boundSessionId = sid;
      }
    }
  }

  function captureOrigin(ctx) {
    bindContext(ctx);
    return {
      sessionId: getSessionId(ctx) ?? boundSessionId,
      leafId: getLeafId(ctx),
    };
  }

  function flush() {
    clearCoalesceTimer();
    if (closed || preflight || compacting || pending.length === 0) {
      return false;
    }

    const activeSessionId = getSessionId(currentCtx) ?? boundSessionId;
    const ready = [];
    const batch = pending.splice(0, pending.length);
    for (const run of batch) {
      if (run.wakeupRetired) continue;
      if (
        run.origin?.sessionId !== null &&
        activeSessionId !== null &&
        run.origin.sessionId !== activeSessionId
      ) {
        run.wakeupRetired = true;
        continue;
      }
      ready.push(run);
    }

    if (ready.length === 0) {
      return false;
    }

    if (typeof pi?.sendMessage !== "function") {
      return false;
    }

    const { content, details } = formatWakeupBatch(ready, formatEnvelope);
    try {
      pi.sendMessage(
        {
          customType: "subagent-guard",
          content,
          display: true,
          details,
        },
        {
          deliverAs: "steer",
          triggerTurn: true,
        },
      );
      return true;
    } catch {
      return false;
    }
  }

  function scheduleFlush() {
    if (closed || preflight || compacting || pending.length === 0) {
      return;
    }
    if (coalesceTimer !== null) {
      return;
    }
    coalesceTimer = setTimeout(() => {
      coalesceTimer = null;
      flush();
    }, coalesceMs);
    coalesceTimer.unref?.();
  }

  function enqueueCompletion(run) {
    if (closed || !run || run.wakeupRetired) {
      return;
    }
    const activeSessionId = getSessionId(currentCtx) ?? boundSessionId;
    if (
      run.origin?.sessionId !== null &&
      activeSessionId !== null &&
      run.origin.sessionId !== activeSessionId
    ) {
      run.wakeupRetired = true;
      return;
    }
    if (!pending.includes(run)) {
      pending.push(run);
    }
    scheduleFlush();
  }

  function holdPreflight(ctx) {
    if (closed) return;
    bindContext(ctx);
    preflight = true;
    clearCoalesceTimer();
  }

  function holdCompaction(ctx) {
    if (closed) return;
    bindContext(ctx);
    compacting = true;
    clearCoalesceTimer();
  }

  function releaseCompaction(ctx) {
    if (closed) return;
    bindContext(ctx);
    compacting = false;
    if (!preflight && pending.length > 0) {
      flush();
    }
  }

  function resolveTree(ctx, allRuns = []) {
    if (closed) return;
    bindContext(ctx);
    preflight = false;

    for (const run of allRuns) {
      if (!isOriginOnBranch(run.origin, ctx, boundSessionId)) {
        run.wakeupRetired = true;
      }
    }

    for (let i = pending.length - 1; i >= 0; i--) {
      const run = pending[i];
      if (run.wakeupRetired || !isOriginOnBranch(run.origin, ctx, boundSessionId)) {
        run.wakeupRetired = true;
        pending.splice(i, 1);
      }
    }

    if (!compacting && pending.length > 0) {
      flush();
    }
  }

  function recoverCancelledPreflight(ctx) {
    if (closed || !preflight || compacting) return;
    const sid = getSessionId(ctx) ?? boundSessionId;
    if (boundSessionId !== null && sid !== null && sid !== boundSessionId) {
      return;
    }
    bindContext(ctx);
    preflight = false;
    if (pending.length > 0) {
      scheduleFlush();
    }
  }

  function handleSessionStart(ctx) {
    if (closed) return { sessionChanged: false };
    const newSessionId = getSessionId(ctx);
    const sessionChanged =
      boundSessionId !== null && newSessionId !== null && newSessionId !== boundSessionId;
    currentCtx = ctx ?? currentCtx;
    if (sessionChanged) {
      clearCoalesceTimer();
      for (const run of pending) {
        run.wakeupRetired = true;
      }
      pending.length = 0;
      preflight = false;
      compacting = false;
      boundSessionId = newSessionId;
      return { sessionChanged: true };
    }
    if (newSessionId !== null) {
      boundSessionId = newSessionId;
    }
    preflight = false;
    return { sessionChanged: false };
  }

  function close() {
    closed = true;
    preflight = false;
    compacting = false;
    clearCoalesceTimer();
    for (const run of pending) {
      run.wakeupRetired = true;
    }
    pending.length = 0;
    currentCtx = null;
  }

  return {
    bindContext,
    captureOrigin,
    enqueueCompletion,
    holdPreflight,
    holdCompaction,
    releaseCompaction,
    resolveTree,
    recoverCancelledPreflight,
    handleSessionStart,
    flush,
    close,
    getContext: () => currentCtx,
    getBoundSessionId: () => boundSessionId,
    pendingCount: () => pending.length,
    isHolding: () => preflight || compacting,
  };
}
