import { formatWakeupBatch } from "./ui.js";

export const DEFAULT_COALESCE_MS = 150;
export const DEFAULT_PREFLIGHT_RECOVERY_MS = 250;
export const DEFAULT_RETRY_BASE_MS = 250;
export const MAX_RETRY_DELAY_MS = 2000;
export const DEFAULT_MAX_SEND_RETRIES = 5;
const MAX_PREFLIGHT_RECOVERY_MS = 1000;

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
  const preflightRecoveryMs =
    Number.isFinite(options.preflightRecoveryMs) && options.preflightRecoveryMs > 0
      ? options.preflightRecoveryMs
      : DEFAULT_PREFLIGHT_RECOVERY_MS;
  const retryBaseMs =
    Number.isFinite(options.retryBaseMs) && options.retryBaseMs >= 0
      ? options.retryBaseMs
      : DEFAULT_RETRY_BASE_MS;
  const maxRetryDelayMs =
    Number.isFinite(options.maxRetryDelayMs) && options.maxRetryDelayMs >= 0
      ? options.maxRetryDelayMs
      : MAX_RETRY_DELAY_MS;
  const maxSendRetries =
    Number.isInteger(options.maxSendRetries) && options.maxSendRetries >= 0
      ? options.maxSendRetries
      : DEFAULT_MAX_SEND_RETRIES;
  const formatEnvelope = options.formatEnvelope ?? ((run) => run);

  let currentCtx = null;
  let boundSessionId = null;
  let preflight = false;
  let preflightEpoch = 0;
  let preflightRecoveryTimer = null;
  let compacting = false;
  let closed = false;
  let coalesceTimer = null;
  let retryTimer = null;
  let consecutiveFailures = 0;
  const pending = [];

  function clearCoalesceTimer() {
    if (coalesceTimer !== null) {
      clearTimeout(coalesceTimer);
      coalesceTimer = null;
    }
  }

  function clearRetryTimer() {
    if (retryTimer !== null) {
      clearTimeout(retryTimer);
      retryTimer = null;
    }
  }

  function clearPreflightRecoveryTimer() {
    if (preflightRecoveryTimer !== null) {
      clearTimeout(preflightRecoveryTimer);
      preflightRecoveryTimer = null;
    }
  }

  function schedulePreflightRecovery(attempt, delayMs) {
    clearPreflightRecoveryTimer();
    if (closed || !preflight || preflightEpoch !== attempt.epoch) {
      return;
    }
    const probeCtx = attempt.ctx ?? currentCtx;
    if (typeof probeCtx?.isIdle !== "function") {
      return;
    }
    preflightRecoveryTimer = setTimeout(() => {
      preflightRecoveryTimer = null;
      if (closed || !preflight || preflightEpoch !== attempt.epoch) {
        return;
      }
      const activeCtx = attempt.ctx ?? currentCtx;
      const curSid = getSessionId(activeCtx) ?? getSessionId(currentCtx) ?? boundSessionId;
      if (attempt.sessionId !== null && curSid !== null && curSid !== attempt.sessionId) {
        return;
      }
      let idle;
      try {
        idle = activeCtx?.isIdle?.();
      } catch {
        return;
      }
      if (idle === true) {
        preflight = false;
        if (!compacting && pending.length > 0) {
          flush();
        }
        return;
      }
      if (idle === false) {
        const nextDelay = Math.min(
          MAX_PREFLIGHT_RECOVERY_MS,
          Math.max(preflightRecoveryMs, delayMs * 2),
        );
        schedulePreflightRecovery(attempt, nextDelay);
      }
    }, delayMs);
    preflightRecoveryTimer.unref?.();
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

  function isWrongSession(run, activeSessionId) {
    return (
      run.origin?.sessionId !== null &&
      activeSessionId !== null &&
      run.origin.sessionId !== activeSessionId
    );
  }

  function requeueEligible(items) {
    if (closed) return;
    const activeSessionId = getSessionId(currentCtx) ?? boundSessionId;
    const requeue = [];
    for (const run of items) {
      if (run.wakeupRetired) continue;
      if (isWrongSession(run, activeSessionId)) {
        run.wakeupRetired = true;
        continue;
      }
      if (!pending.includes(run)) {
        requeue.push(run);
      }
    }
    if (requeue.length > 0) {
      pending.unshift(...requeue);
    }
  }

  function scheduleRetry() {
    clearRetryTimer();
    if (
      closed ||
      preflight ||
      compacting ||
      pending.length === 0 ||
      consecutiveFailures > maxSendRetries
    ) {
      return;
    }
    const delayMs = Math.min(
      maxRetryDelayMs,
      retryBaseMs * (2 ** (consecutiveFailures - 1)),
    );
    retryTimer = setTimeout(() => {
      retryTimer = null;
      flush();
    }, delayMs);
    retryTimer.unref?.();
  }

  function flush() {
    clearCoalesceTimer();
    clearRetryTimer();
    if (closed || preflight || compacting || pending.length === 0) {
      return false;
    }

    const activeSessionId = getSessionId(currentCtx) ?? boundSessionId;
    const ready = [];
    const batch = pending.splice(0, pending.length);
    for (const run of batch) {
      if (run.wakeupRetired) continue;
      if (isWrongSession(run, activeSessionId)) {
        run.wakeupRetired = true;
        continue;
      }
      ready.push(run);
    }

    if (ready.length === 0) {
      consecutiveFailures = 0;
      return false;
    }

    if (typeof pi?.sendMessage !== "function") {
      requeueEligible(ready);
      if (!closed && !preflight && !compacting && pending.length > 0) {
        consecutiveFailures += 1;
        scheduleRetry();
      }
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
      consecutiveFailures = 0;
      return true;
    } catch {
      requeueEligible(ready);
      if (!closed && !preflight && !compacting && pending.length > 0) {
        consecutiveFailures += 1;
        scheduleRetry();
      }
      return false;
    }
  }

  function scheduleFlush() {
    if (closed || preflight || compacting || pending.length === 0) {
      return;
    }
    clearRetryTimer();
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
    if (isWrongSession(run, activeSessionId)) {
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
    preflightEpoch += 1;
    clearCoalesceTimer();
    clearRetryTimer();
    schedulePreflightRecovery(
      {
        epoch: preflightEpoch,
        sessionId: getSessionId(ctx) ?? boundSessionId,
        ctx: ctx ?? currentCtx,
      },
      preflightRecoveryMs,
    );
  }

  function holdCompaction(ctx) {
    if (closed) return;
    bindContext(ctx);
    compacting = true;
    clearCoalesceTimer();
    clearRetryTimer();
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
    clearPreflightRecoveryTimer();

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

    if (pending.length === 0) {
      clearCoalesceTimer();
      clearRetryTimer();
      consecutiveFailures = 0;
      return;
    }

    if (!compacting) {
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
    clearPreflightRecoveryTimer();
    if (pending.length > 0) {
      flush();
    }
  }

  function handleSessionStart(ctx) {
    if (closed) return { sessionChanged: false };
    const newSessionId = getSessionId(ctx);
    const sessionChanged =
      boundSessionId !== null && newSessionId !== null && newSessionId !== boundSessionId;
    currentCtx = ctx ?? currentCtx;
    clearPreflightRecoveryTimer();
    if (sessionChanged) {
      clearCoalesceTimer();
      clearRetryTimer();
      consecutiveFailures = 0;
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
    clearRetryTimer();
    clearPreflightRecoveryTimer();
    consecutiveFailures = 0;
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
