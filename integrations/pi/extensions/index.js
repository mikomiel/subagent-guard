import {
  loadOperatorConfig,
  resolveBinaryPath,
  resolveConfigPath,
  resolveGuardStateDir,
  summarizeRoles,
  validateToolArgs,
  verifyBinary,
} from "../lib/config.js";
import { createDeliveryController, isBranchEnabled } from "../lib/delivery.js";
import { checkParentMutationGuard } from "../lib/guard.js";
import { createRunSupervisor, formatRunEnvelope } from "../lib/runner.js";
import { formatAgentDetail, formatAgentsList, sanitizeSingleLine, updateWidget } from "../lib/ui.js";

const ENABLED_ENTRY_TYPE = "subagent-guard-enabled";
const DELEGATION_TOOL_NAMES = [
  "agent_spawn",
  "agent_status",
  "agent_stop",
  "agent_continue",
];

function jsonToolResult(summaryText, details) {
  return {
    content: [{ type: "text", text: summaryText }],
    details,
  };
}

export default function subagentGuard(pi, options = {}) {
  if (!pi || (typeof pi.registerTool !== "function" && typeof pi.on !== "function")) {
    return;
  }

  const nowFn = typeof options.now === "function" ? options.now : () => Date.now();
  const env = options.env ?? process.env;
  const homedir = options.homedir;
  const supportsActiveTools =
    typeof pi.setActiveTools === "function" && typeof pi.getActiveTools === "function";

  let enabled = false;
  let delegationToolsRegistered = false;
  let resolvedBinaryPath = null;
  let resolvedConfig = null;

  const delivery = createDeliveryController(pi, {
    coalesceMs: options.coalesceMs,
    preflightRecoveryMs: options.preflightRecoveryMs,
    formatEnvelope: formatRunEnvelope,
  });

  const supervisor = createRunSupervisor({
    startupCheckMs: options.startupCheckMs,
    tickIntervalMs: options.tickIntervalMs,
    stopGraceMs: options.stopGraceMs,
    now: nowFn,
    onRunSettled: (run) => delivery.enqueueCompletion(run),
    onWidgetDirty: () => updateWidget(delivery.getContext(), supervisor.listRuns(), nowFn()),
  });

  function syncActiveTools() {
    if (!supportsActiveTools) return;
    const current = pi.getActiveTools();
    if (!Array.isArray(current)) return;

    if (enabled) {
      const next = [...current];
      let changed = false;
      for (const name of DELEGATION_TOOL_NAMES) {
        if (!next.includes(name)) {
          next.push(name);
          changed = true;
        }
      }
      if (changed) {
        pi.setActiveTools(next);
      }
      return;
    }

    const blocked = new Set(DELEGATION_TOOL_NAMES);
    const filtered = current.filter((name) => !blocked.has(name));
    if (filtered.length !== current.length) {
      pi.setActiveTools(filtered);
    }
  }

  function ensureOperatorContext(ctx) {
    const cwd = ctx?.cwd ?? process.cwd();
    const binaryPath = resolvedBinaryPath ?? resolveBinaryPath(options, env);
    const config =
      resolvedConfig ??
      loadOperatorConfig(resolveConfigPath(options, cwd, env, homedir), cwd);
    resolvedBinaryPath = binaryPath;
    resolvedConfig = config;
    return { binaryPath, config, cwd };
  }

  function resolveGuardStateDirForContext(ctx) {
    if (resolvedConfig?.stateDir) {
      return resolvedConfig.stateDir;
    }
    return resolveGuardStateDir(options, ctx?.cwd ?? process.cwd(), env, homedir);
  }

  function requireEnabled() {
    if (!enabled) {
      throw new Error(
        "SUBAGENT_NOT_ENABLED: call subagent_enable before using subagent delegation tools",
      );
    }
  }

  function buildDelegationTools() {
    return [
      {
        name: "agent_spawn",
        label: "Agent Spawn",
        description:
          "Start a bounded background subagent run supervised by subagent-guard. " +
          "Returns immediately; end your turn to receive a batched completion wakeup.",
        promptSnippet: "Launch a bounded background subagent in a workdir",
        parameters: {
          type: "object",
          properties: {
            role: {
              type: "string",
              minLength: 1,
              description: "Operator-configured role name returned by subagent_enable.",
            },
            workdir: {
              type: "string",
              minLength: 1,
              description: "Target workspace directory for this run.",
            },
            prompt: {
              type: "string",
              minLength: 1,
              description: "Bounded task prompt for the worker.",
            },
            wait_memory: {
              type: "boolean",
              description: "Optional flag to wait for host memory headroom before admission.",
            },
          },
          required: ["role", "workdir", "prompt"],
          additionalProperties: false,
        },
        async execute(_toolCallId, params, _signal, _onUpdate, ctx) {
          requireEnabled();
          const args = validateToolArgs(params, ["role", "workdir", "prompt", "wait_memory"]);
          const { binaryPath, config, cwd } = ensureOperatorContext(ctx);
          const origin = delivery.captureOrigin(ctx);
          const handle = await supervisor.spawnRun({
            binaryPath,
            config,
            roleName: args.role,
            workdir: args.workdir,
            prompt: args.prompt,
            waitMemory: Object.hasOwn(args, "wait_memory") ? args.wait_memory : false,
            sessionCwd: cwd,
            origin,
          });
          return jsonToolResult(JSON.stringify(handle), handle);
        },
      },
      {
        name: "agent_status",
        label: "Agent Status",
        description:
          "Inspect structured supervisor evidence and untrusted worker output for one run_id or all session runs.",
        promptSnippet: "Inspect subagent run status and supervisor evidence",
        parameters: {
          type: "object",
          properties: {
            run_id: {
              type: "string",
              minLength: 1,
              description: "Optional run identifier (early handle ID or supervisor run_id).",
            },
          },
          additionalProperties: false,
        },
        async execute(_toolCallId, params, _signal, _onUpdate, ctx) {
          requireEnabled();
          const args = validateToolArgs(params, ["run_id"]);
          delivery.bindContext(ctx);
          const snapshot = supervisor.getStatus(args.run_id);
          return jsonToolResult(JSON.stringify(snapshot), snapshot);
        },
      },
      {
        name: "agent_stop",
        label: "Agent Stop",
        description:
          "Terminate a running background subagent via SIGTERM (with bounded SIGKILL fallback) and return its settled status.",
        promptSnippet: "Stop a running background subagent",
        parameters: {
          type: "object",
          properties: {
            run_id: {
              type: "string",
              minLength: 1,
              description: "Run identifier to stop.",
            },
          },
          required: ["run_id"],
          additionalProperties: false,
        },
        async execute(_toolCallId, params, _signal, _onUpdate, ctx) {
          requireEnabled();
          const args = validateToolArgs(params, ["run_id"]);
          delivery.bindContext(ctx);
          const settled = await supervisor.stopRun(args.run_id);
          return jsonToolResult(JSON.stringify(settled), settled);
        },
      },
      {
        name: "agent_continue",
        label: "Agent Continue",
        description:
          "Continue a completed run with exit_state=proven by launching a fresh background worker seeded from its saved session.jsonl.",
        promptSnippet: "Continue a proven completed subagent run",
        parameters: {
          type: "object",
          properties: {
            run_id: {
              type: "string",
              minLength: 1,
              description: "Completed proven run identifier to continue.",
            },
            prompt: {
              type: "string",
              minLength: 1,
              description: "Follow-up prompt for the continuation run.",
            },
            workdir: {
              type: "string",
              minLength: 1,
              description: "Optional override workspace directory.",
            },
            wait_memory: {
              type: "boolean",
              description: "Optional flag to wait for host memory headroom before admission.",
            },
          },
          required: ["run_id", "prompt"],
          additionalProperties: false,
        },
        async execute(_toolCallId, params, _signal, _onUpdate, ctx) {
          requireEnabled();
          const args = validateToolArgs(params, ["run_id", "prompt", "workdir", "wait_memory"]);
          const { binaryPath, config, cwd } = ensureOperatorContext(ctx);
          const origin = delivery.captureOrigin(ctx);
          const handle = await supervisor.continueRun({
            binaryPath,
            config,
            runId: args.run_id,
            prompt: args.prompt,
            workdir: Object.hasOwn(args, "workdir") ? args.workdir : undefined,
            waitMemory: Object.hasOwn(args, "wait_memory") ? args.wait_memory : false,
            sessionCwd: cwd,
            origin,
          });
          return jsonToolResult(JSON.stringify(handle), handle);
        },
      },
    ];
  }

  function registerDelegationToolsIfNeeded() {
    if (delegationToolsRegistered || typeof pi.registerTool !== "function") return;
    for (const tool of buildDelegationTools()) {
      pi.registerTool(tool);
    }
    delegationToolsRegistered = true;
  }

  if (typeof pi.registerTool === "function") {
    pi.registerTool({
      name: "subagent_enable",
      label: "Subagent Enable",
      description:
        "Verify the operator-configured subagent-guard binary and configuration, enable background delegation tools on this branch, and return available role summaries.",
      promptSnippet: "Enable supervised background subagent delegation for this session",
      exposure: "model-only",
      parameters: {
        type: "object",
        properties: {},
        additionalProperties: false,
      },
      async execute(_toolCallId, params, _signal, _onUpdate, ctx) {
        validateToolArgs(params, []);
        delivery.bindContext(ctx);

        const cwd = ctx?.cwd ?? process.cwd();
        const binaryPath = resolveBinaryPath(options, env);
        const configPath = resolveConfigPath(options, cwd, env, homedir);
        const config = loadOperatorConfig(configPath, cwd);
        const versionInfo = await verifyBinary(binaryPath, options.versionTimeoutMs);

        resolvedBinaryPath = binaryPath;
        resolvedConfig = config;
        enabled = true;

        pi.appendEntry?.(ENABLED_ENTRY_TYPE, { enabled: true });

        if (supportsActiveTools) {
          syncActiveTools();
        } else {
          registerDelegationToolsIfNeeded();
        }

        const details = {
          enabled: true,
          binary_version: versionInfo.version,
          max_concurrent: config.maxConcurrent,
          roles: summarizeRoles(config),
        };
        return jsonToolResult(JSON.stringify(details), details);
      },
    });

    if (supportsActiveTools) {
      registerDelegationToolsIfNeeded();
    }
  }

  if (typeof pi.on === "function") {
    pi.on("session_start", (_event, ctx) => {
      const prevCtx = delivery.getContext();
      const { sessionChanged } = delivery.handleSessionStart(ctx);
      if (sessionChanged) {
        supervisor.retireAllRuns();
        resolvedConfig = null;
        resolvedBinaryPath = null;
        if (prevCtx && prevCtx !== ctx) {
          updateWidget(prevCtx, [], nowFn());
        }
      }
      const hasBranchApi = typeof ctx?.sessionManager?.getBranch === "function";
      enabled = hasBranchApi ? isBranchEnabled(ctx, ENABLED_ENTRY_TYPE) : false;
      if (supportsActiveTools) {
        syncActiveTools();
      }
      updateWidget(ctx, supervisor.listRuns(), nowFn());
    });

    for (const eventName of ["session_before_switch", "session_before_fork", "session_before_tree"]) {
      pi.on(eventName, (_event, ctx) => {
        delivery.holdPreflight(ctx);
      });
    }

    pi.on("session_before_compact", (_event, ctx) => {
      delivery.holdCompaction(ctx);
    });

    pi.on("session_compact", (_event, ctx) => {
      delivery.releaseCompaction(ctx);
    });

    pi.on("session_compact_failed", (_event, ctx) => {
      delivery.releaseCompaction(ctx);
    });

    pi.on("session_tree", (_event, ctx) => {
      delivery.resolveTree(ctx, supervisor.listRuns());
      if (typeof ctx?.sessionManager?.getBranch === "function") {
        enabled = isBranchEnabled(ctx, ENABLED_ENTRY_TYPE);
        if (supportsActiveTools) {
          syncActiveTools();
        }
      }
      updateWidget(ctx, supervisor.listRuns(), nowFn());
    });

    pi.on("session_shutdown", () => {
      const ctx = delivery.getContext();
      supervisor.shutdown();
      updateWidget(ctx, [], nowFn());
      delivery.close();
    });

    pi.on("input", (event, ctx) => {
      if (!event || event.source === undefined || event.source === "interactive") {
        delivery.recoverCancelledPreflight(ctx);
      }
    });

    pi.on("agent_start", (_event, ctx) => {
      delivery.recoverCancelledPreflight(ctx);
    });

    pi.on("tool_call", (event, ctx) => {
      delivery.recoverCancelledPreflight(ctx);
      return checkParentMutationGuard(
        event,
        ctx,
        () => supervisor.guardRuns(),
        resolveGuardStateDirForContext,
      );
    });
  }

  if (typeof pi.registerCommand === "function") {
    pi.registerCommand("agents", {
      description: "List subagent runs in this session, or inspect detailed supervisor evidence for one run_id",
      handler: async (args, ctx) => {
        delivery.bindContext(ctx);
        supervisor.pollActiveRuns();
        const query = typeof args === "string" ? args.trim() : "";

        let output;
        let level = "info";
        if (!query) {
          output = formatAgentsList(supervisor.listRuns(), nowFn());
        } else {
          const run = supervisor.getRun(query);
          if (!run) {
            output = `Subagent run not found: ${sanitizeSingleLine(query, 80)}`;
            level = "warning";
          } else {
            output = formatAgentDetail(run, nowFn());
          }
        }

        if (ctx?.hasUI !== false && typeof ctx?.ui?.notify === "function") {
          ctx.ui.notify(output, level);
        }
        return output;
      },
    });
  }
}
