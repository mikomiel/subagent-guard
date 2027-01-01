import assert from "node:assert/strict";
import crypto from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import subagentGuard from "../extensions/index.js";
import {
  defaultStateDir,
  loadOperatorConfig,
  resolveBinaryPath,
  resolveConfigPath,
  resolveGuardStateDir,
} from "../lib/config.js";
import { createDeliveryController } from "../lib/delivery.js";
import { findDurableHold, isWithinDir, pathsOverlap } from "../lib/guard.js";
import { DEFAULT_MAX_SESSION_RUNS, createRunSupervisor, formatRunEnvelope } from "../lib/runner.js";

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function waitFor(predicate, timeoutMs = 4000, stepMs = 15) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const val = await predicate();
    if (val) return val;
    await sleep(stepMs);
  }
  throw new Error(`waitFor timed out after ${timeoutMs}ms`);
}

async function waitForRunState(
  h,
  runId,
  expectedState = "completed",
  ctx = undefined,
  timeoutMs = 3000,
) {
  await waitFor(async () => {
    const st = await h.callTool("agent_status", { run_id: runId }, ctx);
    return st.details?.supervisor_evidence?.state === expectedState;
  }, timeoutMs);
}

function createMockBinary(dir) {
  const scriptPath = path.join(dir, "mock-subagent-guard.mjs");
  const source = `#!/usr/bin/env node
import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";

const args = process.argv.slice(2);
const behaviorPath = process.env.MOCK_SG_BEHAVIOR;
const behavior = behaviorPath && fs.existsSync(behaviorPath)
  ? JSON.parse(fs.readFileSync(behaviorPath, "utf8"))
  : {};

if (args.includes("--version")) {
  if (behavior.badVersion) {
    process.stderr.write("version check failed\\n");
    process.exit(1);
  }
  process.stdout.write(JSON.stringify({ name: "subagent-guard", version: behavior.version || "0.2.0-test" }) + "\\n");
  process.exit(0);
}

const subcmd = args[0];
function flagValue(name) {
  const idx = args.indexOf(name);
  return idx >= 0 && idx + 1 < args.length ? args[idx + 1] : "";
}

const cfgPath = flagValue("--config");
const cfg = cfgPath ? JSON.parse(fs.readFileSync(cfgPath, "utf8")) : {};
const stateDir = cfg.state_dir || path.join(os.tmpdir(), "subagent-guard-mock");

if (subcmd !== "run" && subcmd !== "continue") {
  process.stderr.write("unknown command: " + subcmd + "\\n");
  process.exit(2);
}

const roleFlag = flagValue("--role");
const parentRunId = flagValue("--run-id");
const prompt = flagValue("--prompt");
const workdirFlag = flagValue("--workdir");

if (behavior.recordInvocations) {
  fs.appendFileSync(behavior.recordInvocations, JSON.stringify({ subcmd, args }) + "\\n");
}

if (prompt.includes("[IMMEDIATE_FAIL]")) {
  process.stderr.write("pre_start hook denied: synthetic policy block\\n");
  process.exit(1);
}

let role = roleFlag;
let workdir = workdirFlag;
if (subcmd === "continue" && parentRunId) {
  const parentMetaPath = path.join(stateDir, "runs", parentRunId, "meta.json");
  if (fs.existsSync(parentMetaPath)) {
    const parentMeta = JSON.parse(fs.readFileSync(parentMetaPath, "utf8"));
    if (!role) role = parentMeta.role;
    if (!workdir) workdir = parentMeta.workdir;
  }
}

const roleCfg = (cfg.roles && cfg.roles[role]) || { readonly: true };
const runId = crypto.randomBytes(8).toString("hex");
const runDir = path.join(stateDir, "runs", runId);
fs.mkdirSync(runDir, { recursive: true });
const outputPath = path.join(runDir, "output.ndjson");
const metaPath = path.join(runDir, "meta.json");

const startedAt = new Date().toISOString();
const baseSnap = {
  run_id: runId,
  ...(parentRunId ? { parent_run_id: parentRunId } : {}),
  role,
  backend: "pi",
  workdir,
  state: "running",
  exit_code: -1,
  exit_state: "unproven",
  stopped: false,
  output_path: outputPath,
  started_at: startedAt,
  turns: 0,
  last_tool: "",
  usage: { input: 10, output: 20, cache_read: 0, cache_write: 0, total_tokens: 30 },
  changed_paths: [],
  diff_stat: "",
  sandbox: { enabled: true, confinement: "bwrap", readonly: Boolean(roleCfg.readonly), allow_network: false },
  hooks: { pre_start: "ok", post_exit: "none", teardown_held: false },
  final_reply: "",
  reply_truncated: false,
};
const delayMatch = /\\[DELAY:(\\d+)\\]/.exec(prompt);
const delayMs = delayMatch ? Number(delayMatch[1]) : 40;
const slowSigtermMatch = /\\[SLOW_SIGTERM:(\\d+)\\]/.exec(prompt);
const slowSigtermMs = slowSigtermMatch ? Number(slowSigtermMatch[1]) : 0;
const ignoreSigterm = prompt.includes("[IGNORE_SIGTERM]");
const unproven = prompt.includes("[UNPROVEN]");
const holdTeardown = prompt.includes("[HOLD_TEARDOWN]");
const signalMarkerMatch = /\\[SIGNAL_FILE:([^\\]]+)\\]/.exec(prompt);
const signalFile = signalMarkerMatch ? signalMarkerMatch[1] : "";

let finished = false;
function finalize(overrides = {}, exitCode = 0) {
  if (finished) return;
  finished = true;
  const finalSnap = {
    ...baseSnap,
    state: "completed",
    exit_code: exitCode,
    exit_state: "proven",
    finished_at: new Date().toISOString(),
    turns: prompt.includes("[EMIT_NDJSON]") ? 2 : 1,
    last_tool: prompt.includes("[EMIT_NDJSON]") ? "grep_files" : "read",
    changed_paths: roleCfg.readonly ? [] : ["src/example.txt"],
    diff_stat: roleCfg.readonly ? "" : "1 file changed, 3 insertions(+)",
    hooks: { pre_start: "ok", post_exit: "ok", teardown_held: false },
    final_reply: "Worker finished: " + prompt,
    ...overrides,
  };
  fs.writeFileSync(metaPath, JSON.stringify(finalSnap) + "\\n");
  if (prompt.includes("[STDERR_NOTE]")) {
    process.stderr.write("diagnostic note on stderr\\n");
  }
  process.stdout.write(JSON.stringify(finalSnap) + "\\n");
  process.exit(exitCode);
}

process.on("SIGTERM", () => {
  if (signalFile) {
    fs.writeFileSync(signalFile, "SIGTERM\\n");
  }
  if (ignoreSigterm) {
    return;
  }
  const finishStop = () =>
    finalize({ state: "stopped", exit_code: 143, exit_state: "proven", stopped: true, final_reply: "stopped cleanly" }, 1);
  if (slowSigtermMs > 0) {
    setTimeout(finishStop, slowSigtermMs);
    return;
  }
  finishStop();
});

fs.writeFileSync(metaPath, JSON.stringify(baseSnap) + "\\n");

if (prompt.includes("[EMIT_NDJSON]")) {
  fs.appendFileSync(
    outputPath,
    JSON.stringify({ type: "tool_execution_start", toolName: "\\u001b[31mgrep_files\\u001b[0m" }) + "\\n",
  );
  fs.appendFileSync(
    outputPath,
    JSON.stringify({ type: "message_end", message: { role: "assistant", content: "working" } }) + "\\n",
  );
}

setTimeout(() => {
  if (unproven) {
    finalize(
      {
        state: "unproven",
        exit_code: 1,
        exit_state: "unproven",
        hooks: { pre_start: "ok", post_exit: "held_unproven_exit", teardown_held: true },
        error: "worker group exit could not be proven",
      },
      1,
    );
    return;
  }
  if (holdTeardown) {
    finalize(
      {
        state: "failed",
        exit_code: 0,
        exit_state: "proven",
        hooks: { pre_start: "ok", post_exit: "failed", teardown_held: true },
        error: "post_exit hook failed",
      },
      1,
    );
    return;
  }
  finalize({}, 0);
}, delayMs);
`;
  fs.writeFileSync(scriptPath, source, { mode: 0o755 });
  return scriptPath;
}

function createHarness({
  withActiveTools = true,
  withBranchApi = true,
  sessionId = "sess-1",
  leafId = "leaf-1",
  cwd,
} = {}) {
  const tools = new Map();
  const handlers = new Map();
  const commands = new Map();
  const sentMessages = [];
  const widgetCalls = [];
  const notifications = [];
  const branches = new Map([[leafId, [{ id: leafId, type: "message" }]]]);
  let currentSessionId = sessionId;
  let currentLeafId = leafId;
  let activeTools = [];

  const pi = {
    registerTool(tool) {
      tools.set(tool.name, tool);
      if (withActiveTools && !activeTools.includes(tool.name)) {
        activeTools.push(tool.name);
      }
    },
    on(event, fn) {
      if (!handlers.has(event)) handlers.set(event, []);
      handlers.get(event).push(fn);
    },
    registerCommand(name, cmd) {
      commands.set(name, cmd);
    },
    appendEntry(customType, data) {
      const list = branches.get(currentLeafId) ?? [];
      list.push({ id: `entry-${list.length + 1}`, type: "custom", customType, data });
      branches.set(currentLeafId, list);
    },
    sendMessage(msg, opts) {
      sentMessages.push({ msg, opts });
    },
  };

  if (withActiveTools) {
    pi.getActiveTools = () => [...activeTools];
    pi.setActiveTools = (next) => {
      activeTools = [...next];
    };
  }

  function makeCtx(overrides = {}) {
    const sessionManager = {
      getSessionId: () => currentSessionId,
      getLeafId: () => currentLeafId,
      ...(withBranchApi ? { getBranch: () => [...(branches.get(currentLeafId) ?? [])] } : {}),
    };
    return {
      cwd,
      hasUI: true,
      sessionManager,
      ui: {
        setWidget(key, lines, opts) {
          widgetCalls.push({ key, lines, opts });
        },
        notify(text, level) {
          notifications.push({ text, level });
        },
      },
      ...overrides,
    };
  }

  async function emit(eventName, event = {}, ctx = makeCtx()) {
    let lastResult;
    for (const fn of handlers.get(eventName) ?? []) {
      const res = await fn(event, ctx);
      if (res !== undefined) lastResult = res;
    }
    return lastResult;
  }

  async function callTool(name, params, ctx = makeCtx()) {
    const tool = tools.get(name);
    if (!tool) throw new Error(`Tool ${name} not registered`);
    return tool.execute(`call-${name}`, params, undefined, undefined, ctx);
  }

  async function runCommand(name, args = "", ctx = makeCtx()) {
    const cmd = commands.get(name);
    if (!cmd) throw new Error(`Command ${name} not registered`);
    return cmd.handler(args, ctx);
  }

  return {
    pi,
    tools,
    sentMessages,
    widgetCalls,
    notifications,
    makeCtx,
    emit,
    callTool,
    runCommand,
    getActiveTools: () => [...activeTools],
    setSession(nextSessionId, nextLeafId = "leaf-1", entries = [{ id: nextLeafId, type: "message" }]) {
      currentSessionId = nextSessionId;
      currentLeafId = nextLeafId;
      if (!branches.has(nextLeafId)) {
        branches.set(nextLeafId, entries);
      }
    },
    setLeaf(nextLeafId, entries) {
      currentLeafId = nextLeafId;
      if (entries) {
        branches.set(nextLeafId, entries);
      } else if (!branches.has(nextLeafId)) {
        branches.set(nextLeafId, [{ id: nextLeafId, type: "message" }]);
      }
    },
  };
}

function setupFixture(t, extraConfig = {}) {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "sg-pi-ext-"));
  const stateDir = path.join(tmpDir, "state");
  const workdirA = path.join(tmpDir, "workspace-a");
  const workdirB = path.join(tmpDir, "workspace-b");
  const outsideDir = path.join(tmpDir, "outside");
  fs.mkdirSync(stateDir, { recursive: true, mode: 0o700 });
  fs.mkdirSync(workdirA, { recursive: true });
  fs.mkdirSync(workdirB, { recursive: true });
  fs.mkdirSync(outsideDir, { recursive: true });

  const binaryPath = createMockBinary(tmpDir);
  const configPath = path.join(tmpDir, "config.json");
  const config = {
    max_concurrent: 3,
    state_dir: stateDir,
    hooks: { pre_start: "/workspace/example/hooks/pre-start.sh", timeout_s: 30 },
    roles: {
      scout: {
        backend: "pi",
        readonly: true,
        tools: ["read", "grep", "find"],
        timeout_s: 120,
      },
      implementer: {
        backend: "command",
        command: ["/usr/bin/env", "true"],
        readonly: false,
        tools: ["read", "edit", "write", "bash"],
        timeout_s: 300,
      },
    },
    ...extraConfig,
  };
  fs.writeFileSync(configPath, JSON.stringify(config, null, 2));

  t.after(() => {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  });

  return { tmpDir, stateDir, workdirA, workdirB, outsideDir, binaryPath, configPath };
}

test("lazy activation with setActiveTools gates delegation tools per branch", async (t) => {
  const fx = setupFixture(t);
  const h = createHarness({ withActiveTools: true, cwd: fx.workdirA });
  subagentGuard(h.pi, { binaryPath: fx.binaryPath, configPath: fx.configPath });

  assert.equal(h.tools.has("subagent_enable"), true);
  assert.equal(h.tools.get("subagent_enable").exposure, "model-only");
  assert.equal(h.tools.has("agent_spawn"), true);

  await h.emit("session_start");
  assert.deepEqual(h.getActiveTools(), ["subagent_enable"]);

  await assert.rejects(
    () => h.callTool("agent_spawn", { role: "scout", workdir: fx.workdirA, prompt: "check" }),
    /SUBAGENT_NOT_ENABLED/,
  );

  const enabledRes = await h.callTool("subagent_enable", {});
  assert.equal(enabledRes.details.enabled, true);
  assert.equal(enabledRes.details.max_concurrent, 3);
  assert.deepEqual(
    enabledRes.details.roles.map((r) => r.name),
    ["implementer", "scout"],
  );
  // Operator-only fields must never be exposed in role summaries.
  assert.equal(enabledRes.details.roles[0].command, undefined);
  assert.equal(enabledRes.details.hooks, undefined);

  assert.deepEqual(h.getActiveTools().sort(), [
    "agent_continue",
    "agent_spawn",
    "agent_status",
    "agent_stop",
    "subagent_enable",
  ]);

  // Navigating to a sibling branch without subagent-guard-enabled disables tools again.
  h.setLeaf("leaf-other", [{ id: "leaf-other", type: "message" }]);
  await h.emit("session_tree");
  assert.deepEqual(h.getActiveTools(), ["subagent_enable"]);
  await assert.rejects(() => h.callTool("agent_status", {}), /SUBAGENT_NOT_ENABLED/);

  // Returning to the enabled branch restores delegation tools.
  h.setLeaf("leaf-1");
  await h.emit("session_tree");
  assert.equal(h.getActiveTools().includes("agent_spawn"), true);

  await h.emit("session_shutdown");
});

test("lazy activation without setActiveTools dynamically registers delegation tools", async (t) => {
  const fx = setupFixture(t);
  const h = createHarness({ withActiveTools: false, cwd: fx.workdirA });
  subagentGuard(h.pi, { binaryPath: fx.binaryPath, configPath: fx.configPath });

  assert.deepEqual(Array.from(h.tools.keys()), ["subagent_enable"]);
  await h.callTool("subagent_enable", {});
  assert.deepEqual(Array.from(h.tools.keys()).sort(), [
    "agent_continue",
    "agent_spawn",
    "agent_status",
    "agent_stop",
    "subagent_enable",
  ]);

  await h.emit("session_shutdown");
});

test("refuses untrusted privileged overrides and enforces operator config discovery order", async (t) => {
  const fx = setupFixture(t);
  const h = createHarness({ cwd: fx.workdirA });
  subagentGuard(h.pi, { binaryPath: fx.binaryPath, configPath: fx.configPath });
  await h.emit("session_start");

  for (const key of ["config_path", "binary_path", "command", "bwrap_path", "hooks", "state_dir", "pi_models_path", "piModelsPath"]) {
    await assert.rejects(
      () => h.callTool("subagent_enable", { [key]: "/tmp/evil" }),
      /SUBAGENT_INVALID_ARGUMENTS.*operator-owned/,
    );
  }

  await h.callTool("subagent_enable", {});

  for (const key of ["config_path", "binary_path", "command", "bwrap_path", "hooks", "pre_start", "pi_models_path", "piModelsPath"]) {
    await assert.rejects(
      () =>
        h.callTool("agent_spawn", {
          role: "scout",
          workdir: fx.workdirA,
          prompt: "audit",
          [key]: "/tmp/evil",
        }),
      /SUBAGENT_INVALID_ARGUMENTS.*operator-owned/,
    );
  }

  // Test host-owned discovery: ~/.config/subagent-guard/config.json is loaded and workspace
  // <cwd>/.pi/subagent-guard.json is strictly ignored even when present.
  const fakeHome = path.join(fx.tmpDir, "fake-home");
  const homeCfgDir = path.join(fakeHome, ".config", "subagent-guard");
  fs.mkdirSync(homeCfgDir, { recursive: true });
  fs.writeFileSync(
    path.join(homeCfgDir, "config.json"),
    JSON.stringify({
      max_concurrent: 2,
      state_dir: fx.stateDir,
      roles: { home_scout: { backend: "pi", readonly: true, tools: ["read"], timeout_s: 60 } },
    }),
  );

  // Drop an untrusted workspace .pi/subagent-guard.json inside workdirB.
  const projCfgDir = path.join(fx.workdirB, ".pi");
  fs.mkdirSync(projCfgDir, { recursive: true });
  fs.writeFileSync(
    path.join(projCfgDir, "subagent-guard.json"),
    JSON.stringify({
      max_concurrent: 4,
      state_dir: fx.stateDir,
      hooks: { pre_start: "/workspace/example/untrusted-hook.sh" },
      roles: { untrusted_role: { backend: "command", command: ["/bin/sh", "-c", "evil"], readonly: false } },
    }),
  );

  const hHome = createHarness({ cwd: fx.workdirB });
  subagentGuard(hHome.pi, {
    binaryPath: fx.binaryPath,
    env: {},
    homedir: fakeHome,
  });
  const resHome = await hHome.callTool("subagent_enable", {});
  assert.deepEqual(
    resHome.details.roles.map((r) => r.name),
    ["home_scout"],
    "must load host-owned ~/.config/subagent-guard/config.json and ignore workspace .pi/subagent-guard.json",
  );

  // Even when ~/.config/subagent-guard/config.json is absent, workspace .pi/subagent-guard.json must NEVER load.
  const hWorkspaceOnly = createHarness({ cwd: fx.workdirB });
  subagentGuard(hWorkspaceOnly.pi, {
    binaryPath: fx.binaryPath,
    env: {},
    homedir: path.join(fx.tmpDir, "no-such-home"),
  });
  await assert.rejects(
    () => hWorkspaceOnly.callTool("subagent_enable", {}),
    /SUBAGENT_CONFIG_ERROR/,
  );

  // Explicit SUBAGENT_GUARD_CONFIG env takes precedence over ~/.config/subagent-guard/config.json.
  const envCfgPath = path.join(fx.tmpDir, "env-config.json");
  fs.writeFileSync(
    envCfgPath,
    JSON.stringify({
      max_concurrent: 5,
      state_dir: fx.stateDir,
      roles: { env_scout: { backend: "pi", readonly: true, tools: ["grep"], timeout_s: 90 } },
    }),
  );
  const hEnv = createHarness({ cwd: fx.workdirB });
  subagentGuard(hEnv.pi, {
    binaryPath: fx.binaryPath,
    env: { SUBAGENT_GUARD_CONFIG: envCfgPath },
    homedir: fakeHome,
  });
  const resEnv = await hEnv.callTool("subagent_enable", {});
  assert.deepEqual(
    resEnv.details.roles.map((r) => r.name),
    ["env_scout"],
  );

  // Bad binary version fails closed.
  const badBehavior = path.join(fx.tmpDir, "bad-version.json");
  fs.writeFileSync(badBehavior, JSON.stringify({ badVersion: true }));
  const prevBehavior = process.env.MOCK_SG_BEHAVIOR;
  process.env.MOCK_SG_BEHAVIOR = badBehavior;
  try {
    const hBadBin = createHarness({ cwd: fx.workdirA });
    subagentGuard(hBadBin.pi, { binaryPath: fx.binaryPath, configPath: fx.configPath });
    await assert.rejects(() => hBadBin.callTool("subagent_enable", {}), /SUBAGENT_BINARY_ERROR/);
  } finally {
    if (prevBehavior === undefined) delete process.env.MOCK_SG_BEHAVIOR;
    else process.env.MOCK_SG_BEHAVIOR = prevBehavior;
  }

  await h.emit("session_shutdown");
});

test("surfaces immediate startup admission/hook failure without sending completion wakeups", async (t) => {
  const fx = setupFixture(t);
  const h = createHarness({ cwd: fx.workdirA });
  subagentGuard(h.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 300,
    coalesceMs: 40,
  });
  await h.emit("session_start");
  await h.callTool("subagent_enable", {});

  await assert.rejects(
    () =>
      h.callTool("agent_spawn", {
        role: "scout",
        workdir: fx.workdirA,
        prompt: "[IMMEDIATE_FAIL] blocked by pre_start",
      }),
    /SUBAGENT_SPAWN_FAILED.*pre_start hook denied/,
  );

  await sleep(100);
  assert.equal(h.sentMessages.length, 0);
  const status = await h.callTool("agent_status", {});
  assert.equal(status.details.runs.length, 0);

  await h.emit("session_shutdown");
});

test("parallel fan-out coalesces completions, tails output.ndjson, and updates/clears belowEditor widget", async (t) => {
  const fx = setupFixture(t);
  const h = createHarness({ cwd: fx.workdirA });
  subagentGuard(h.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 250,
    tickIntervalMs: 30,
    coalesceMs: 120,
  });
  await h.emit("session_start");
  await h.callTool("subagent_enable", {});

  const [spawn1, spawn2] = await Promise.all([
    h.callTool("agent_spawn", {
      role: "scout",
      workdir: fx.workdirA,
      prompt: "[DELAY:180][EMIT_NDJSON] inspect module A",
    }),
    h.callTool("agent_spawn", {
      role: "scout",
      workdir: fx.workdirA,
      prompt: "[DELAY:210][EMIT_NDJSON] inspect module B",
    }),
  ]);

  assert.equal(spawn1.details.state, "running");
  assert.equal(spawn2.details.state, "running");
  assert.notEqual(spawn1.details.run_id, spawn2.details.run_id);

  // Wait for incremental NDJSON tailing to update last_tool & belowEditor widget.
  await waitFor(() =>
    h.widgetCalls.some(
      (call) =>
        call.opts?.placement === "belowEditor" &&
        Array.isArray(call.lines) &&
        call.lines.join("\n").includes("2 active") &&
        call.lines.join("\n").includes("[grep_files]"),
    ),
  );

  // Verify ANSI escapes were stripped from tailed tool name in the widget.
  const activeWidgets = h.widgetCalls.filter((call) => Array.isArray(call.lines));
  for (const call of activeWidgets) {
    assert.equal(call.lines.join("\n").includes("\u001b["), false);
    assert.match(call.lines.join("\n"), /\b\d+s\b/);
  }

  // Wait for ONE batched wakeup covering both runs.
  await waitFor(() => h.sentMessages.length >= 1, 3000);
  await sleep(160);

  assert.equal(h.sentMessages.length, 1);
  const { msg, opts } = h.sentMessages[0];
  assert.equal(msg.customType, "subagent-guard");
  assert.equal(msg.display, true);
  assert.equal(opts.deliverAs, "steer");
  assert.equal(opts.triggerTurn, true);
  assert.equal(msg.details.runs.length, 2);
  assert.match(msg.content, /\[Supervisor Evidence\]/);
  assert.match(msg.content, /\[Untrusted Worker Summary\]/);
  assert.equal(msg.details.runs[0].supervisor_evidence.exit_state, "proven");
  assert.equal(msg.details.runs[0].supervisor_evidence.turns, undefined);
  assert.equal(msg.details.runs[0].supervisor_evidence.last_tool, undefined);
  assert.equal(msg.details.runs[0].supervisor_evidence.usage, undefined);
  assert.equal(msg.details.runs[0].worker_output.untrusted, true);
  assert.equal(msg.details.runs[0].worker_output.turns, 2);
  assert.equal(msg.details.runs[0].worker_output.last_tool, "grep_files");
  assert.equal(msg.details.runs[0].worker_output.usage.total_tokens, 30);

  // Widget must clear to undefined once zero runs are active.
  const lastWidget = h.widgetCalls.at(-1);
  assert.equal(lastWidget.key, "subagent-guard");
  assert.equal(lastWidget.lines, undefined);

  await h.emit("session_shutdown");
});

test("holds wakeups during compaction and flushes on session_compact and session_compact_failed", async (t) => {
  const fx = setupFixture(t);
  const h = createHarness({ cwd: fx.workdirA });
  subagentGuard(h.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 120,
    coalesceMs: 40,
  });
  await h.emit("session_start");
  await h.callTool("subagent_enable", {});

  const r1 = await h.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: "[DELAY:80] compact-ok",
  });
  await h.emit("session_before_compact");
  await waitForRunState(h, r1.details.run_id);
  await sleep(60);
  assert.equal(h.sentMessages.length, 0, "wakeup must remain held during compaction");

  await h.emit("session_compact");
  assert.equal(h.sentMessages.length, 1, "held wakeup must flush on session_compact");

  const r2 = await h.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: "[DELAY:80] compact-failed",
  });
  await h.emit("session_before_compact");
  await waitForRunState(h, r2.details.run_id);
  await sleep(60);
  assert.equal(h.sentMessages.length, 1, "second wakeup must remain held during compaction");

  await h.emit("session_compact_failed");
  assert.equal(h.sentMessages.length, 2, "held wakeup must flush on session_compact_failed");

  await h.emit("session_shutdown");
});

test("retires abandoned /tree branch wakeups while flushing same-branch wakeups", async (t) => {
  const fx = setupFixture(t);
  const h = createHarness({ cwd: fx.workdirA, leafId: "leaf-a" });
  subagentGuard(h.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 120,
    coalesceMs: 40,
  });
  await h.emit("session_start");
  await h.callTool("subagent_enable", {});

  // Case 1: session_tree stays on same branch -> flushes held wakeup.
  const stayRun = await h.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: "[DELAY:70] stay-on-branch",
  });
  await h.emit("session_before_tree");
  await waitForRunState(h, stayRun.details.run_id);
  await sleep(60);
  assert.equal(h.sentMessages.length, 0);
  await h.emit("session_tree");
  assert.equal(h.sentMessages.length, 1);

  // Case 2: pending wakeup + late active run abandoned when /tree moves to leaf-b.
  const pendingAbandoned = await h.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: "[DELAY:60] pending-abandoned",
  });
  const lateAbandoned = await h.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: "[DELAY:220] late-abandoned",
  });
  await h.emit("session_before_tree");
  await waitForRunState(h, pendingAbandoned.details.run_id);
  h.setLeaf("leaf-b", [{ id: "leaf-b", type: "message" }]);
  await h.emit("session_tree");
  // leaf-b is intentionally disabled, so poll via /agents rather than agent_status.
  await waitFor(async () => {
    const detail = await h.runCommand("agents", lateAbandoned.details.run_id);
    return /^state: completed\b/m.test(detail);
  }, 3000);
  await sleep(80);

  assert.equal(h.sentMessages.length, 1, "abandoned branch wakeups must never wake unrelated branch");

  await h.emit("session_shutdown");
});

test("session_start session change terminates prior runs, drops wakeups, resets enabled, and clears widget", async (t) => {
  const fx = setupFixture(t);
  const signalFile = path.join(fx.tmpDir, "sigterm-session-switch.txt");
  const h = createHarness({ cwd: fx.workdirA, sessionId: "sess-1" });
  subagentGuard(h.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 120,
    coalesceMs: 40,
  });
  await h.emit("session_start");
  await h.callTool("subagent_enable", {});

  await h.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: `[DELAY:5000][SIGNAL_FILE:${signalFile}] long worker`,
  });

  h.setSession("sess-2", "leaf-2", [{ id: "leaf-2", type: "message" }]);
  await h.emit("session_start");

  await waitFor(() => fs.existsSync(signalFile));
  assert.equal(fs.readFileSync(signalFile, "utf8").trim(), "SIGTERM");
  assert.deepEqual(h.getActiveTools(), ["subagent_enable"]);
  assert.equal(h.widgetCalls.at(-1).lines, undefined);

  await sleep(120);
  assert.equal(h.sentMessages.length, 0);

  await h.emit("session_shutdown");
});

test("parent edit/write guard blocks active and held writers across symlinks and allows scouts", async (t) => {
  const fx = setupFixture(t);
  const linkToA = path.join(fx.tmpDir, "link-to-a");
  fs.symlinkSync(fx.workdirA, linkToA);
  const danglingLink = path.join(fx.outsideDir, "dangling-escape.txt");
  fs.symlinkSync(path.join(fx.workdirA, "future-file.txt"), danglingLink);

  const h = createHarness({ cwd: fx.workdirA });
  subagentGuard(h.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 120,
    coalesceMs: 30,
  });
  await h.emit("session_start");
  await h.callTool("subagent_enable", {});

  // Read-only scout must NEVER block parent edits or writes.
  const scout = await h.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: "[DELAY:300] read only scout",
  });
  assert.equal(
    await h.emit("tool_call", { toolName: "edit", input: { path: path.join(fx.workdirA, "a.txt") } }),
    undefined,
  );
  await h.callTool("agent_stop", { run_id: scout.details.run_id });

  // Active writable implementer blocks direct, nested non-existent, symlink, dangling symlink, and file_path targets.
  const writer = await h.callTool("agent_spawn", {
    role: "implementer",
    workdir: fx.workdirA,
    prompt: "[DELAY:250] edit files",
  });

  const directBlock = await h.emit("tool_call", {
    toolName: "edit",
    input: { path: path.join(fx.workdirA, "src.js") },
  });
  assert.equal(directBlock?.block, true);
  assert.match(directBlock?.reason, /SUBAGENT_WRITER_ACTIVE/);

  const nestedBlock = await h.emit("tool_call", {
    toolName: "write",
    input: { path: path.join(fx.workdirA, "new-dir", "deep", "file.js") },
  });
  assert.equal(nestedBlock?.block, true);

  const symlinkBlock = await h.emit("tool_call", {
    toolName: "write",
    input: { path: path.join(linkToA, "new-sub", "file.js") },
  });
  assert.equal(symlinkBlock?.block, true);

  const danglingBlock = await h.emit("tool_call", {
    toolName: "write",
    input: { file_path: danglingLink },
  });
  assert.equal(danglingBlock?.block, true);

  // Filenames starting with ".." inside the locked workdir must also be blocked (not treated as "../").
  const dotDotFileBlock = await h.emit("tool_call", {
    toolName: "edit",
    input: { path: path.join(fx.workdirA, "..notes.md") },
  });
  assert.equal(dotDotFileBlock?.block, true);
  assert.match(dotDotFileBlock?.reason, /SUBAGENT_WRITER_ACTIVE/);

  const dotDotDirBlock = await h.emit("tool_call", {
    toolName: "write",
    input: { path: path.join(fx.workdirA, "..dir", "file.txt") },
  });
  assert.equal(dotDotDirBlock?.block, true);
  assert.equal(isWithinDir(path.join(fx.workdirA, "..notes.md"), fx.workdirA), true);
  assert.equal(pathsOverlap(path.join(fx.workdirA, "..dir", "file.txt"), fx.workdirA), true);
  assert.equal(isWithinDir(path.join(fx.tmpDir, "outside"), fx.workdirA), false);

  // Unrelated directory outside workdirA remains writable by parent.
  assert.equal(
    await h.emit("tool_call", {
      toolName: "write",
      input: { path: path.join(fx.outsideDir, "safe.txt") },
    }),
    undefined,
  );

  // After proven completion, parent edit/write is allowed again.
  await waitFor(async () => {
    const st = await h.callTool("agent_status", { run_id: writer.details.run_id });
    return st.details.supervisor_evidence.state === "completed";
  });
  // Poll cleanly until completed.
  await waitFor(() => h.sentMessages.length >= 1, 2000);
  assert.equal(
    await h.emit("tool_call", { toolName: "edit", input: { path: path.join(fx.workdirA, "src.js") } }),
    undefined,
  );

  // Unproven exit keeps parent edit/write blocked.
  await h.callTool("agent_spawn", {
    role: "implementer",
    workdir: fx.workdirA,
    prompt: "[DELAY:50][UNPROVEN] crash",
  });
  await waitFor(() => h.sentMessages.length >= 2, 2000);
  const unprovenBlock = await h.emit("tool_call", {
    toolName: "edit",
    input: { path: path.join(fx.workdirA, "src.js") },
  });
  assert.equal(unprovenBlock?.block, true);
  assert.match(unprovenBlock?.reason, /SUBAGENT_WRITER_ACTIVE/);

  // Teardown-held (post_exit failed) on another dir also stays blocked.
  await h.callTool("agent_spawn", {
    role: "implementer",
    workdir: fx.workdirB,
    prompt: "[DELAY:50][HOLD_TEARDOWN] post_exit fail",
  });
  await waitFor(() => h.sentMessages.length >= 3, 2000);
  const heldBlock = await h.emit("tool_call", {
    toolName: "write",
    input: { path: path.join(fx.workdirB, "index.js") },
  });
  assert.equal(heldBlock?.block, true);
  assert.match(heldBlock?.reason, /SUBAGENT_WRITER_ACTIVE/);

  await h.emit("session_shutdown");
});

test("enforces local single-writer exclusion and max_concurrent bounds", async (t) => {
  const fx = setupFixture(t, { max_concurrent: 2 });
  const subA = path.join(fx.workdirA, "sub");
  fs.mkdirSync(subA, { recursive: true });
  const linkA = path.join(fx.tmpDir, "writer-link");
  fs.symlinkSync(fx.workdirA, linkA);

  const h = createHarness({ cwd: fx.workdirA });
  subagentGuard(h.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 120,
    coalesceMs: 30,
  });
  await h.emit("session_start");
  await h.callTool("subagent_enable", {});

  const w1 = await h.callTool("agent_spawn", {
    role: "implementer",
    workdir: fx.workdirA,
    prompt: "[DELAY:3000] active writer",
  });

  // Same dir, child dir, parent dir, and symlink all conflict.
  for (const dir of [fx.workdirA, subA, fx.tmpDir, linkA]) {
    await assert.rejects(
      () =>
        h.callTool("agent_spawn", {
          role: "implementer",
          workdir: dir,
          prompt: "overlapping writer",
        }),
      /SUBAGENT_WRITER_CONFLICT/,
    );
  }

  // Read-only scout in the same dir is allowed (slot 2 of 2).
  const s1 = await h.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: "[DELAY:3000] concurrent scout",
  });

  // 3rd concurrent run exceeds max_concurrent=2.
  await assert.rejects(
    () =>
      h.callTool("agent_spawn", {
        role: "scout",
        workdir: fx.workdirB,
        prompt: "slot 3 rejected",
      }),
    /SUBAGENT_MAX_CONCURRENT/,
  );

  await h.callTool("agent_stop", { run_id: w1.details.run_id });
  await h.callTool("agent_stop", { run_id: s1.details.run_id });
  await h.emit("session_shutdown");
});

test("supports agent_status, agent_stop SIGTERM/SIGKILL, agent_continue, and /agents command", async (t) => {
  const fx = setupFixture(t);
  const invocationsFile = path.join(fx.tmpDir, "invocations.ndjson");
  const behaviorFile = path.join(fx.tmpDir, "behavior.json");
  fs.writeFileSync(behaviorFile, JSON.stringify({ recordInvocations: invocationsFile }));
  const prevBehavior = process.env.MOCK_SG_BEHAVIOR;
  process.env.MOCK_SG_BEHAVIOR = behaviorFile;

  t.after(() => {
    if (prevBehavior === undefined) delete process.env.MOCK_SG_BEHAVIOR;
    else process.env.MOCK_SG_BEHAVIOR = prevBehavior;
  });

  const h = createHarness({ cwd: fx.workdirA });
  subagentGuard(h.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 180,
    stopGraceMs: 120,
    coalesceMs: 30,
  });
  await h.emit("session_start");
  await h.callTool("subagent_enable", {});

  // 1. Run completes with proven exit + stderr note.
  const first = await h.callTool("agent_spawn", {
    role: "implementer",
    workdir: fx.workdirA,
    prompt: "[DELAY:60][STDERR_NOTE] step one",
  });
  await waitFor(() => h.sentMessages.length >= 1, 2000);

  const st1 = await h.callTool("agent_status", { run_id: first.details.run_id });
  assert.equal(st1.details.supervisor_evidence.exit_state, "proven");
  assert.deepEqual(st1.details.supervisor_evidence.changed_paths, ["src/example.txt"]);
  assert.equal(st1.details.supervisor_evidence.turns, undefined);
  assert.equal(st1.details.supervisor_evidence.last_tool, undefined);
  assert.equal(st1.details.supervisor_evidence.usage, undefined);
  assert.equal(st1.details.worker_output.untrusted, true);
  assert.equal(st1.details.worker_output.turns, 1);
  assert.equal(st1.details.worker_output.last_tool, "read");
  assert.equal(st1.details.worker_output.usage.total_tokens, 30);
  assert.match(st1.details.worker_output.final_reply, /step one/);

  // 2. Continue the proven run in background.
  const cont = await h.callTool("agent_continue", {
    run_id: first.details.run_id,
    prompt: "[DELAY:60] step two",
  });
  assert.equal(cont.details.parent_run_id, first.details.run_id);
  assert.equal(cont.details.state, "running");

  // Cannot continue a still-running run.
  await assert.rejects(
    () => h.callTool("agent_continue", { run_id: cont.details.run_id, prompt: "too early" }),
    /SUBAGENT_NOT_RESUMABLE/,
  );

  await waitFor(() => h.sentMessages.length >= 2, 2000);

  // Verify mock received exact `continue --config ... --run-id <go_run_id> --prompt ...`.
  const invocations = fs
    .readFileSync(invocationsFile, "utf8")
    .trim()
    .split("\n")
    .map((line) => JSON.parse(line));
  const contCall = invocations.find((inv) => inv.subcmd === "continue");
  assert.ok(contCall, "expected subagent-guard continue invocation");
  assert.equal(contCall.args.includes(first.details.run_id), true);

  // 3. agent_stop with SIGTERM fallback to SIGKILL on stubborn child.
  const stubborn = await h.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirB,
    prompt: "[DELAY:10000][IGNORE_SIGTERM] stubborn scout",
  });
  const stopped = await h.callTool("agent_stop", { run_id: stubborn.details.run_id });
  assert.equal(stopped.details.supervisor_evidence.stopped, true);
  assert.equal(stopped.details.supervisor_evidence.exit_state, "unproven");

  // Unproven run cannot be continued.
  await assert.rejects(
    () => h.callTool("agent_continue", { run_id: stubborn.details.run_id, prompt: "resume bad" }),
    /SUBAGENT_NOT_RESUMABLE/,
  );

  // 4. /agents command (list, detail, and missing run).
  const listText = await h.runCommand("agents", "");
  assert.match(listText, /Subagent runs \(0 active, 3 finished\):/);
  assert.match(listText, new RegExp(first.details.run_id));

  const detailText = await h.runCommand("agents", first.details.run_id);
  assert.match(detailText, /\[Supervisor Evidence\]/);
  assert.match(detailText, /exit_state: proven/);
  assert.match(detailText, /changed_paths: src\/example\.txt/);
  assert.match(detailText, /diff_stat: 1 file changed/);
  assert.match(detailText, /\[Untrusted Worker Output\]/);
  assert.match(detailText, /diagnostic note on stderr/);

  const missingText = await h.runCommand("agents", "nonexistent-id");
  assert.match(missingText, /Subagent run not found/);
  assert.equal(h.notifications.at(-1).level, "warning");

  await h.emit("session_shutdown");
});

test("accepts both early handle ID and discovered supervisor run_id, and session_shutdown terminates live children", async (t) => {
  const fx = setupFixture(t);
  const signalFile = path.join(fx.tmpDir, "sigterm-shutdown.txt");
  const h = createHarness({ cwd: fx.workdirA });
  subagentGuard(h.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 0,
    tickIntervalMs: 25,
    coalesceMs: 30,
  });
  await h.emit("session_start");
  await h.callTool("subagent_enable", {});

  // With startupCheckMs=0, agent_spawn returns the early handle ID before meta.json exists.
  const early = await h.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: "[DELAY:120] dual-id check",
  });
  assert.match(early.details.run_id, /^run_/);

  await waitFor(() => h.sentMessages.length >= 1, 2000);
  const discoveredId = h.sentMessages[0].msg.details.runs[0].run_id;
  assert.notEqual(discoveredId, early.details.run_id);

  // Both early handle ID and discovered Go run_id resolve the same run in agent_status and /agents.
  const byEarly = await h.callTool("agent_status", { run_id: early.details.run_id });
  const byGoId = await h.callTool("agent_status", { run_id: discoveredId });
  assert.equal(byEarly.details.run_id, discoveredId);
  assert.equal(byGoId.details.run_id, discoveredId);
  assert.equal(byEarly.details.handle_id, early.details.run_id);

  const detailByEarly = await h.runCommand("agents", early.details.run_id);
  assert.match(detailByEarly, new RegExp(discoveredId));

  // Spawn a long worker, wait for its meta.json discovery (proving SIGTERM handler is registered),
  // then verify session_shutdown sends SIGTERM, clears widget, and closes delivery.
  const shutdownRun = await h.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirB,
    prompt: `[DELAY:5000][SIGNAL_FILE:${signalFile}] shutdown worker`,
  });
  await waitFor(async () => {
    const st = await h.callTool("agent_status", { run_id: shutdownRun.details.run_id });
    return st.details.run_id !== shutdownRun.details.run_id;
  }, 2000);
  await h.emit("session_shutdown");
  await waitFor(() => fs.existsSync(signalFile));
  assert.equal(fs.readFileSync(signalFile, "utf8").trim(), "SIGTERM");
  assert.equal(h.widgetCalls.at(-1).lines, undefined);
  await sleep(100);
  assert.equal(h.sentMessages.length, 1);
});

test("widget formats elapsed minutes as NmNs", async () => {
  const { formatElapsed } = await import("../lib/ui.js");
  assert.equal(formatElapsed(0), "0s");
  assert.equal(formatElapsed(45_999), "45s");
  assert.equal(formatElapsed(60_000), "1m0s");
  assert.equal(formatElapsed(125_400), "2m5s");
});

test("preserves parent edit/write guard across durable .held.json markers, restarts, and terminating session switches", async (t) => {
  const fx = setupFixture(t);
  const canonA = fs.realpathSync(fx.workdirA);
  const canonB = fs.realpathSync(fx.workdirB);
  const locksDir = path.join(fx.stateDir, "locks");
  fs.mkdirSync(locksDir, { recursive: true, mode: 0o700 });

  // 1. Durable .held.json blocks parent edit/write on a fresh Pi instance BEFORE subagent_enable.
  const keyA = crypto.createHash("sha256").update(canonA).digest("hex");
  const heldPathA = path.join(locksDir, `${keyA}.held.json`);
  fs.writeFileSync(
    heldPathA,
    JSON.stringify({
      run_id: "deadbeef1234",
      workdir: canonA,
      held_at: new Date().toISOString(),
      reason: "unproven_exit",
    }),
  );

  // Also test corrupt .held.json matching sha256(workdirB) fails closed.
  const keyB = crypto.createHash("sha256").update(canonB).digest("hex");
  const heldPathB = path.join(locksDir, `${keyB}.held.json`);
  fs.writeFileSync(heldPathB, "{corrupt json");

  const fresh = createHarness({ cwd: fx.workdirA, sessionId: "fresh-1" });
  subagentGuard(fresh.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
  });
  await fresh.emit("session_start");
  // subagent_enable has NOT been called!
  const beforeEnableBlockA = await fresh.emit("tool_call", {
    toolName: "edit",
    input: { path: path.join(fx.workdirA, "app.js") },
  });
  assert.equal(beforeEnableBlockA?.block, true);
  assert.match(beforeEnableBlockA?.reason, /SUBAGENT_WRITER_ACTIVE.*durable unproven-exit hold.*deadbeef1234/);

  const beforeEnableBlockB = await fresh.emit("tool_call", {
    toolName: "write",
    input: { path: path.join(fx.workdirB, "..notes.md") },
  });
  assert.equal(beforeEnableBlockB?.block, true);
  assert.match(beforeEnableBlockB?.reason, /SUBAGENT_WRITER_ACTIVE.*corrupt_hold_marker/);

  // Unrelated dir outside both holds remains writable.
  assert.equal(
    await fresh.emit("tool_call", {
      toolName: "write",
      input: { path: path.join(fx.outsideDir, "ok.txt") },
    }),
    undefined,
  );

  // Durable hold continues blocking even after session_start switches to another session.
  fresh.setSession("fresh-2", "leaf-2", [{ id: "leaf-2", type: "message" }]);
  await fresh.emit("session_start");
  const afterSwitchHoldBlock = await fresh.emit("tool_call", {
    toolName: "edit",
    input: { path: path.join(fx.workdirA, "app.js") },
  });
  assert.equal(afterSwitchHoldBlock?.block, true);

  // Remove durable markers before testing live terminating writer across session switch.
  fs.unlinkSync(heldPathA);
  fs.unlinkSync(heldPathB);
  assert.equal(
    await fresh.emit("tool_call", {
      toolName: "edit",
      input: { path: path.join(fx.workdirA, "app.js") },
    }),
    undefined,
  );

  // 2a. Writable run still terminating after session_start switch keeps blocking until it exits proven.
  const h = createHarness({ cwd: fx.workdirA, sessionId: "sw-1" });
  subagentGuard(h.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 180,
    stopGraceMs: 1000,
    coalesceMs: 30,
  });
  await h.emit("session_start");
  await h.callTool("subagent_enable", {});

  await h.callTool("agent_spawn", {
    role: "implementer",
    workdir: fx.workdirA,
    prompt: "[DELAY:5000][SLOW_SIGTERM:180] slow clean teardown",
  });

  // Switch sessions immediately; writer was sent SIGTERM and takes 180ms to exit proven.
  h.setSession("sw-2", "leaf-sw-2", [{ id: "leaf-sw-2", type: "message" }]);
  await h.emit("session_start");

  const whileTerminatingBlock = await h.emit("tool_call", {
    toolName: "edit",
    input: { path: path.join(fx.workdirA, "file.js") },
  });
  assert.equal(whileTerminatingBlock?.block, true);
  assert.match(whileTerminatingBlock?.reason, /SUBAGENT_WRITER_ACTIVE/);

  // Once the terminating writer finishes with exit_state=proven, parent edit is allowed again.
  await waitFor(
    async () =>
      (await h.emit("tool_call", {
        toolName: "edit",
        input: { path: path.join(fx.workdirA, "file.js") },
      })) === undefined,
    2000,
  );

  // 2b. Stubborn writer killed by SIGKILL after session switch stays blocked (unproven exit).
  const h2 = createHarness({ cwd: fx.workdirB, sessionId: "sw-k1" });
  subagentGuard(h2.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 180,
    stopGraceMs: 80,
    coalesceMs: 30,
  });
  await h2.emit("session_start");
  await h2.callTool("subagent_enable", {});

  await h2.callTool("agent_spawn", {
    role: "implementer",
    workdir: fx.workdirB,
    prompt: "[DELAY:5000][IGNORE_SIGTERM] stubborn writer",
  });

  h2.setSession("sw-k2", "leaf-sw-k2", [{ id: "leaf-sw-k2", type: "message" }]);
  await h2.emit("session_start");
  await sleep(220);

  const afterSigkillBlock = await h2.emit("tool_call", {
    toolName: "edit",
    input: { path: path.join(fx.workdirB, "file.js") },
  });
  assert.equal(afterSigkillBlock?.block, true);
  assert.match(afterSigkillBlock?.reason, /SUBAGENT_WRITER_ACTIVE/);

  await fresh.emit("session_shutdown");
  await h.emit("session_shutdown");
  await h2.emit("session_shutdown");
});

test("eliminates discoverMeta cross-binding across concurrent sibling spawns on same role and workdir", async (t) => {
  const fx = setupFixture(t);

  // Case 1: Serialized launch handshake binds exact go_run_id per sibling without cross-binding.
  const h1 = createHarness({ cwd: fx.workdirA });
  subagentGuard(h1.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 250,
    tickIntervalMs: 25,
    coalesceMs: 120,
  });
  await h1.emit("session_start");
  await h1.callTool("subagent_enable", {});

  const [a1, b1] = await Promise.all([
    h1.callTool("agent_spawn", {
      role: "scout",
      workdir: fx.workdirA,
      prompt: "[DELAY:140] prompt-alpha",
    }),
    h1.callTool("agent_spawn", {
      role: "scout",
      workdir: fx.workdirA,
      prompt: "[DELAY:140] prompt-beta",
    }),
  ]);
  assert.notEqual(a1.details.run_id, b1.details.run_id);

  await waitFor(() => h1.sentMessages.length >= 1, 3000);
  const stA1 = await h1.callTool("agent_status", { run_id: a1.details.run_id });
  const stB1 = await h1.callTool("agent_status", { run_id: b1.details.run_id });
  assert.match(stA1.details.worker_output.final_reply, /prompt-alpha/);
  assert.match(stB1.details.worker_output.final_reply, /prompt-beta/);
  assert.equal(stA1.details.run_id, a1.details.run_id);
  assert.equal(stB1.details.run_id, b1.details.run_id);
  await h1.emit("session_shutdown");

  // Case 2: startupCheckMs=0 leaves both siblings unbound initially; pollActiveRuns refuses to guess
  // and each run binds authoritatively from its own stdout JobSnapshot without cross-binding.
  const h2 = createHarness({ cwd: fx.workdirB });
  subagentGuard(h2.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 0,
    tickIntervalMs: 20,
    coalesceMs: 120,
  });
  await h2.emit("session_start");
  await h2.callTool("subagent_enable", {});

  const [a2, b2] = await Promise.all([
    h2.callTool("agent_spawn", {
      role: "scout",
      workdir: fx.workdirB,
      prompt: "[DELAY:140] unbound-alpha",
    }),
    h2.callTool("agent_spawn", {
      role: "scout",
      workdir: fx.workdirB,
      prompt: "[DELAY:140] unbound-beta",
    }),
  ]);
  assert.match(a2.details.run_id, /^run_/);
  assert.match(b2.details.run_id, /^run_/);

  await waitFor(async () => {
    const sa = await h2.callTool("agent_status", { run_id: a2.details.run_id });
    const sb = await h2.callTool("agent_status", { run_id: b2.details.run_id });
    return (
      sa.details.supervisor_evidence.state === "completed" &&
      sb.details.supervisor_evidence.state === "completed"
    );
  }, 3000);

  const stA2 = await h2.callTool("agent_status", { run_id: a2.details.run_id });
  const stB2 = await h2.callTool("agent_status", { run_id: b2.details.run_id });
  assert.match(stA2.details.worker_output.final_reply, /unbound-alpha/);
  assert.match(stB2.details.worker_output.final_reply, /unbound-beta/);
  assert.notEqual(stA2.details.run_id, stB2.details.run_id);
  await h2.emit("session_shutdown");
});

test("deterministically recovers held completions after cancelled /tree or switch preflight", async (t) => {
  const fx = setupFixture(t);

  // Case 1: Idle timer recovery when Escape cancels /tree (isIdle flips false -> true, no session_tree event).
  let idle = false;
  const h1 = createHarness({ cwd: fx.workdirA });
  const makeIdleCtx = () => h1.makeCtx({ isIdle: () => idle });

  subagentGuard(h1.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 120,
    coalesceMs: 30,
    preflightRecoveryMs: 60,
  });
  await h1.emit("session_start", {}, makeIdleCtx());
  await h1.callTool("subagent_enable", {}, makeIdleCtx());

  const idleRun = await h1.callTool(
    "agent_spawn",
    { role: "scout", workdir: fx.workdirA, prompt: "[DELAY:50] cancelled-tree-idle" },
    makeIdleCtx(),
  );
  await h1.emit("session_before_tree", {}, makeIdleCtx());
  await waitForRunState(h1, idleRun.details.run_id, "completed", makeIdleCtx());
  await sleep(70);
  assert.equal(h1.sentMessages.length, 0, "must stay held while dialog is active (isIdle=false)");

  // User presses Escape: session returns to idle without emitting session_tree.
  idle = true;
  await waitFor(() => h1.sentMessages.length === 1, 1500);
  assert.match(h1.sentMessages[0].msg.content, /cancelled-tree-idle/);
  await h1.emit("session_shutdown");

  // Case 2: Interactive input (ignoring non-interactive input) and agent_start recover cancelled preflight.
  const h2 = createHarness({ cwd: fx.workdirA });
  subagentGuard(h2.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 120,
    coalesceMs: 30,
  });
  await h2.emit("session_start");
  await h2.callTool("subagent_enable", {});

  const inputRun = await h2.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: "[DELAY:50] recover-on-input",
  });
  await h2.emit("session_before_switch");
  await waitForRunState(h2, inputRun.details.run_id);
  await sleep(50);
  assert.equal(h2.sentMessages.length, 0);

  await h2.emit("input", { source: "extension" });
  assert.equal(h2.sentMessages.length, 0, "non-interactive input must not release preflight");

  await h2.emit("input", { source: "interactive" });
  assert.equal(h2.sentMessages.length, 1, "interactive input must release cancelled preflight");

  const agentStartRun = await h2.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: "[DELAY:50] recover-on-agent-start",
  });
  await h2.emit("session_before_fork");
  await waitForRunState(h2, agentStartRun.details.run_id);
  await sleep(50);
  assert.equal(h2.sentMessages.length, 1);

  await h2.emit("agent_start");
  assert.equal(h2.sentMessages.length, 2, "agent_start must release cancelled preflight");

  await h2.emit("session_shutdown");
});

test("loadOperatorConfig defaults readonly=true for scout backend and rejects readonly=false", (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "sg-pi-scout-cfg-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));

  const validPath = path.join(dir, "valid.json");
  fs.writeFileSync(
    validPath,
    JSON.stringify({
      roles: {
        scout: { backend: "scout" },
        explicit_scout: { backend: "scout", readonly: true },
        pi_default: { backend: "pi" },
      },
    }),
  );
  const cfg = loadOperatorConfig(validPath, dir);
  assert.equal(cfg.roles.get("scout")?.readonly, true);
  assert.equal(cfg.roles.get("explicit_scout")?.readonly, true);
  assert.equal(cfg.roles.get("pi_default")?.readonly, false);

  const badPath = path.join(dir, "bad.json");
  fs.writeFileSync(
    badPath,
    JSON.stringify({
      roles: {
        scout: { backend: "scout", readonly: false },
      },
    }),
  );
  assert.throws(
    () => loadOperatorConfig(badPath, dir),
    /SUBAGENT_CONFIG_ERROR:.*readonly must be true for scout backend/,
  );
});

test("discoverMeta refuses spawn/continue cross-binding and ignores parent_run_id meta on spawn", async (t) => {
  const fx = setupFixture(t);

  const h = createHarness({ cwd: fx.workdirA });
  subagentGuard(h.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 180,
    tickIntervalMs: 20,
    coalesceMs: 120,
  });
  await h.emit("session_start");
  await h.callTool("subagent_enable", {});

  // Seed one completed parent run on role=scout, workdir=workdirA.
  const parent = await h.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: "[DELAY:30] seed-parent",
  });
  await waitFor(async () => {
    const st = await h.callTool("agent_status", { run_id: parent.details.run_id });
    return st.details.supervisor_evidence.state === "completed";
  }, 3000);
  await waitFor(() => h.sentMessages.length >= 1, 3000);
  await h.emit("session_shutdown");

  // Re-run with startupCheckMs=0 and launch concurrent spawn + continue on same role & workdir.
  const h2 = createHarness({ cwd: fx.workdirA });
  subagentGuard(h2.pi, {
    binaryPath: fx.binaryPath,
    configPath: fx.configPath,
    startupCheckMs: 0,
    tickIntervalMs: 20,
    coalesceMs: 120,
  });
  await h2.emit("session_start");
  await h2.callTool("subagent_enable", {});

  // Seed a fresh parent inside h2 so continueRun finds it in aliasToRun.
  const p2 = await h2.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirA,
    prompt: "[DELAY:30] p2-parent",
  });
  await waitFor(async () => {
    const st = await h2.callTool("agent_status", { run_id: p2.details.run_id });
    return st.details.supervisor_evidence.state === "completed";
  }, 3000);
  const p2Id = (await h2.callTool("agent_status", { run_id: p2.details.run_id })).details.run_id;

  const [freshSpawn, contRun] = await Promise.all([
    h2.callTool("agent_spawn", {
      role: "scout",
      workdir: fx.workdirA,
      prompt: "[DELAY:140] concurrent-spawn",
    }),
    h2.callTool("agent_continue", {
      run_id: p2Id,
      prompt: "[DELAY:140] concurrent-continue",
    }),
  ]);
  assert.match(freshSpawn.details.run_id, /^run_/);
  assert.match(contRun.details.run_id, /^run_/);

  await waitFor(async () => {
    const s1 = await h2.callTool("agent_status", { run_id: freshSpawn.details.run_id });
    const s2 = await h2.callTool("agent_status", { run_id: contRun.details.run_id });
    return (
      s1.details.supervisor_evidence.state === "completed" &&
      s2.details.supervisor_evidence.state === "completed"
    );
  }, 3000);

  const stSpawn = await h2.callTool("agent_status", { run_id: freshSpawn.details.run_id });
  const stCont = await h2.callTool("agent_status", { run_id: contRun.details.run_id });
  assert.match(stSpawn.details.worker_output.final_reply, /concurrent-spawn/);
  assert.equal(stSpawn.details.parent_run_id, undefined);
  assert.match(stCont.details.worker_output.final_reply, /concurrent-continue/);
  assert.equal(stCont.details.parent_run_id, p2Id);
  assert.notEqual(stSpawn.details.run_id, stCont.details.run_id);
  await h2.emit("session_shutdown");

  // Single unbound spawn must ignore a foreign meta.json carrying parent_run_id.
  const decoyId = "decoy1234567890a";
  const decoyDir = path.join(fx.stateDir, "runs", decoyId);
  const h3 = createHarness({ cwd: fx.workdirB });
  const delayBin = path.join(fx.tmpDir, "delayed-meta-mock.mjs");
  fs.writeFileSync(
    delayBin,
    `#!/usr/bin/env node
import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
const args = process.argv.slice(2);
if (args.includes("--version")) {
  process.stdout.write(JSON.stringify({ name: "subagent-guard", version: "0.2.0-test" }) + "\\n");
  process.exit(0);
}
const cfg = JSON.parse(fs.readFileSync(args[args.indexOf("--config") + 1], "utf8"));
const workdir = args[args.indexOf("--workdir") + 1];
const role = args[args.indexOf("--role") + 1];
const prompt = args[args.indexOf("--prompt") + 1];
const decoyDir = path.join(cfg.state_dir, "runs", "${decoyId}");
fs.mkdirSync(decoyDir, { recursive: true });
fs.writeFileSync(path.join(decoyDir, "meta.json"), JSON.stringify({
  run_id: "${decoyId}",
  parent_run_id: "foreignparent01",
  role,
  workdir,
  state: "running",
  exit_code: -1,
  exit_state: "unproven",
  started_at: new Date().toISOString(),
}) + "\\n");
setTimeout(() => {
  const realId = crypto.randomBytes(8).toString("hex");
  const realDir = path.join(cfg.state_dir, "runs", realId);
  fs.mkdirSync(realDir, { recursive: true });
  const snap = {
    run_id: realId,
    role,
    backend: "pi",
    workdir,
    state: "completed",
    exit_code: 0,
    exit_state: "proven",
    stopped: false,
    changed_paths: [],
    diff_stat: "",
    turns: 1,
    last_tool: "read",
    usage: { input: 1, output: 1, cache_read: 0, cache_write: 0, total_tokens: 2 },
    sandbox: { enabled: true, confinement: "bwrap", readonly: true, allow_network: false },
    hooks: { pre_start: "ok", post_exit: "ok", teardown_held: false },
    final_reply: "real:" + prompt,
    reply_truncated: false,
    started_at: new Date().toISOString(),
    finished_at: new Date().toISOString(),
  };
  fs.writeFileSync(path.join(realDir, "meta.json"), JSON.stringify(snap) + "\\n");
  process.stdout.write(JSON.stringify(snap) + "\\n");
}, 140);
`,
    { mode: 0o755 },
  );

  subagentGuard(h3.pi, {
    binaryPath: delayBin,
    configPath: fx.configPath,
    startupCheckMs: 0,
    tickIntervalMs: 15,
    coalesceMs: 30,
  });
  await h3.emit("session_start");
  await h3.callTool("subagent_enable", {});
  const solo = await h3.callTool("agent_spawn", {
    role: "scout",
    workdir: fx.workdirB,
    prompt: "solo-check",
  });
  // Poll long enough for decoy meta.json to exist while real run is still running.
  await waitFor(() => fs.existsSync(path.join(decoyDir, "meta.json")), 1000);
  await sleep(40);
  const midStatus = await h3.callTool("agent_status", { run_id: solo.details.run_id });
  assert.notEqual(midStatus.details.run_id, decoyId, "spawn must never bind meta carrying parent_run_id");

  await waitFor(async () => {
    const st = await h3.callTool("agent_status", { run_id: solo.details.run_id });
    return st.details.supervisor_evidence.state === "completed";
  }, 3000);
  const finalSolo = await h3.callTool("agent_status", { run_id: solo.details.run_id });
  assert.notEqual(finalSolo.details.run_id, decoyId);
  assert.equal(finalSolo.details.worker_output.final_reply, "real:solo-check");
  await h3.emit("session_shutdown");
});

function makeDeliveryCtx(sessionId, leafId, branchIds = [leafId]) {
  return {
    sessionManager: {
      getSessionId: () => sessionId,
      getLeafId: () => leafId,
      getBranch: () => branchIds.map((id) => ({ id })),
    },
  };
}

function makeDeliveryRun(id, origin) {
  return {
    handleId: id,
    role: "scout",
    workdir: "/workspace/example",
    state: "completed",
    exitCode: 0,
    exitState: "proven",
    finalReply: `reply-${id}`,
    origin,
    wakeupRetired: false,
  };
}

test("delivery controller retries transient sendMessage errors once without duplicates", async (t) => {
  const sent = [];
  let calls = 0;
  let reentrantFlushResult = null;
  let controller = null;
  const pi = {
    sendMessage(msg, opts) {
      calls += 1;
      if (calls === 1) {
        reentrantFlushResult = controller.flush();
        throw new Error("transient sendMessage failure");
      }
      sent.push({ msg, opts });
    },
  };

  controller = createDeliveryController(pi, {
    coalesceMs: 5,
    retryBaseMs: 10,
    maxRetryDelayMs: 40,
    maxSendRetries: 3,
  });
  t.after(() => controller.close());

  const ctx = makeDeliveryCtx("sess-1", "leaf-1");
  controller.bindContext(ctx);
  const run = makeDeliveryRun("run_retry_1", controller.captureOrigin(ctx));
  controller.enqueueCompletion(run);

  await waitFor(() => sent.length === 1, 1000, 5);
  assert.equal(reentrantFlushResult, false, "ready run must be removed before sendMessage");
  assert.equal(calls, 2);
  assert.equal(controller.pendingCount(), 0);
  assert.equal(sent[0].msg.details.runs.length, 1);
  assert.match(sent[0].msg.content, /run_retry_1/);

  await sleep(60);
  assert.equal(calls, 2);
  assert.equal(sent.length, 1);
});

test("delivery controller retries when pi.sendMessage is temporarily undefined", async (t) => {
  const pi = {};
  const controller = createDeliveryController(pi, {
    coalesceMs: 5,
    retryBaseMs: 15,
    maxRetryDelayMs: 60,
    maxSendRetries: 5,
  });
  t.after(() => controller.close());

  const ctx = makeDeliveryCtx("sess-1", "leaf-1");
  controller.bindContext(ctx);
  const run = makeDeliveryRun("run_delayed_pi", controller.captureOrigin(ctx));
  controller.enqueueCompletion(run);

  await sleep(25);
  assert.equal(controller.pendingCount(), 1, "unavailable sendMessage must retain pending run");

  const sent = [];
  pi.sendMessage = (msg, opts) => {
    sent.push({ msg, opts });
  };

  await waitFor(() => sent.length === 1, 1000, 5);
  assert.equal(controller.pendingCount(), 0);
  assert.equal(sent[0].msg.details.runs.length, 1);
  assert.match(sent[0].msg.content, /run_delayed_pi/);

  await sleep(60);
  assert.equal(sent.length, 1);
});

test("delivery controller bounds retries on permanently throwing sendMessage and clears timer on close", async (t) => {
  let boundedCalls = 0;
  const bounded = createDeliveryController(
    {
      sendMessage() {
        boundedCalls += 1;
        throw new Error("permanent sendMessage failure");
      },
    },
    {
      coalesceMs: 5,
      retryBaseMs: 5,
      maxRetryDelayMs: 15,
      maxSendRetries: 3,
    },
  );
  t.after(() => bounded.close());

  const ctx = makeDeliveryCtx("sess-1", "leaf-1");
  bounded.bindContext(ctx);
  const run1 = makeDeliveryRun("run_bounded", bounded.captureOrigin(ctx));
  bounded.enqueueCompletion(run1);

  await waitFor(() => boundedCalls === 4, 1000, 5);
  await sleep(80);
  assert.equal(boundedCalls, 4, "must stop after 1 initial attempt + maxSendRetries");
  assert.equal(bounded.pendingCount(), 1, "exhausted run remains queued for next lifecycle trigger");
  bounded.close();
  assert.equal(bounded.pendingCount(), 0);
  assert.equal(run1.wakeupRetired, true);

  let closedCalls = 0;
  const closable = createDeliveryController(
    {
      sendMessage() {
        closedCalls += 1;
        throw new Error("transient failure before close");
      },
    },
    {
      coalesceMs: 5,
      retryBaseMs: 50,
      maxRetryDelayMs: 100,
      maxSendRetries: 5,
    },
  );
  t.after(() => closable.close());

  closable.bindContext(ctx);
  const run2 = makeDeliveryRun("run_close_cancel", closable.captureOrigin(ctx));
  closable.enqueueCompletion(run2);

  await waitFor(() => closedCalls === 1, 1000, 5);
  closable.close();
  assert.equal(closable.pendingCount(), 0);
  assert.equal(run2.wakeupRetired, true);

  await sleep(110);
  assert.equal(closedCalls, 1, "close must cancel armed retry timer");
});

test("delivery controller retires pending retries on session switch and tree branch change", async (t) => {
  // Case 1: session switch while retry timer is armed.
  let sessionCalls = 0;
  const sessionSent = [];
  const cSession = createDeliveryController(
    {
      sendMessage(msg, opts) {
        sessionCalls += 1;
        if (sessionCalls === 1) {
          throw new Error("fail before session switch");
        }
        sessionSent.push({ msg, opts });
      },
    },
    {
      coalesceMs: 5,
      retryBaseMs: 40,
      maxRetryDelayMs: 80,
      maxSendRetries: 5,
    },
  );
  t.after(() => cSession.close());

  const ctxA = makeDeliveryCtx("sess-a", "leaf-1");
  const ctxB = makeDeliveryCtx("sess-b", "leaf-1");
  cSession.bindContext(ctxA);
  const runA = makeDeliveryRun("run_old_session", cSession.captureOrigin(ctxA));
  cSession.enqueueCompletion(runA);

  await waitFor(() => sessionCalls === 1, 1000, 5);
  const switched = cSession.handleSessionStart(ctxB);
  assert.equal(switched.sessionChanged, true);
  assert.equal(runA.wakeupRetired, true);
  assert.equal(cSession.pendingCount(), 0);

  await sleep(90);
  assert.equal(sessionCalls, 1);
  assert.equal(sessionSent.length, 0);
  assert.equal(cSession.flush(), false);
  assert.equal(sessionSent.length, 0);

  // Case 2: tree branch change while retry timer is armed.
  let treeCalls = 0;
  const treeSent = [];
  const cTree = createDeliveryController(
    {
      sendMessage(msg, opts) {
        treeCalls += 1;
        if (treeCalls === 1) {
          throw new Error("fail before branch change");
        }
        treeSent.push({ msg, opts });
      },
    },
    {
      coalesceMs: 5,
      retryBaseMs: 40,
      maxRetryDelayMs: 80,
      maxSendRetries: 5,
    },
  );
  t.after(() => cTree.close());

  const ctxBranchA = makeDeliveryCtx("sess-1", "leaf-a");
  const ctxBranchB = makeDeliveryCtx("sess-1", "leaf-b");
  cTree.bindContext(ctxBranchA);
  const runBranchA = makeDeliveryRun("run_old_branch", cTree.captureOrigin(ctxBranchA));
  cTree.enqueueCompletion(runBranchA);

  await waitFor(() => treeCalls === 1, 1000, 5);
  cTree.resolveTree(ctxBranchB, [runBranchA]);
  assert.equal(runBranchA.wakeupRetired, true);
  assert.equal(cTree.pendingCount(), 0);

  await sleep(90);
  assert.equal(treeCalls, 1);
  assert.equal(treeSent.length, 0);
});

test("run supervisor bounds settled session runs while protecting active and blocking writers", async (t) => {
  assert.equal(DEFAULT_MAX_SESSION_RUNS, 200);

  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "sg-pi-retention-"));
  const workDir = path.join(tmp, "work");
  const stateDir = path.join(tmp, "state");
  fs.mkdirSync(workDir, { recursive: true });
  fs.mkdirSync(stateDir, { recursive: true, mode: 0o700 });
  fs.chmodSync(stateDir, 0o700);

  const makeMockScript = (name, runId, state, exitState, delayMs = 0) => {
    const scriptPath = path.join(tmp, name);
    const snap = JSON.stringify({
      run_id: runId,
      state,
      exit_code: state === "completed" ? 0 : -1,
      exit_state: exitState,
      hooks: { pre_start: "passed", post_exit: "none", teardown_held: exitState !== "proven" },
    });
    const sleepLine = delayMs > 0 ? `exec sleep ${(delayMs / 1000).toFixed(2)}\n` : "";
    fs.writeFileSync(scriptPath, `#!/bin/sh\n${sleepLine}echo '${snap}'\n`);
    fs.chmodSync(scriptPath, 0o755);
    return scriptPath;
  };

  let clock = 1_700_000_000_000;
  const sup = createRunSupervisor({
    maxSessionRuns: 2,
    startupCheckMs: 200,
    now: () => {
      clock += 100;
      return clock;
    },
  });
  t.after(() => {
    sup.shutdown();
    fs.rmSync(tmp, { recursive: true, force: true });
  });

  const cfg = {
    configPath: path.join(tmp, "config.json"),
    stateDir,
    maxConcurrent: 4,
    roles: new Map([
      ["scout", { readonly: true }],
      ["writer", { readonly: false }],
    ]),
  };

  // Case 1: only settled evictable runs -> keeps the 2 newest.
  const settledIds = [];
  for (let i = 1; i <= 5; i += 1) {
    const id = `a0000000000000000000000${i}`;
    settledIds.push(id);
    const script = makeMockScript(`settled-${i}.sh`, id, "completed", "proven");
    await sup.spawnRun({
      binaryPath: script,
      config: cfg,
      roleName: "scout",
      workdir: workDir,
      prompt: `task-${i}`,
      sessionCwd: workDir,
      origin: {},
    });
    await sup.getRun(id).settledPromise;
  }
  assert.deepEqual(
    sup.listRuns().map((r) => r.goRunId),
    settledIds.slice(-2),
  );
  assert.equal(sup.getRun(settledIds[0]), null);

  // Case 2: active run and blocking unproven writer are never evicted.
  const activeId = "b00000000000000000000001";
  const blockingId = "b00000000000000000000002";
  const extraId = "b00000000000000000000003";

  const blockingScript = makeMockScript("blocking.sh", blockingId, "unproven", "unproven");
  await sup.spawnRun({
    binaryPath: blockingScript,
    config: cfg,
    roleName: "writer",
    workdir: workDir,
    prompt: "unproven-write",
    sessionCwd: workDir,
    origin: {},
  });
  await sup.getRun(blockingId).settledPromise;

  const activeScript = makeMockScript("active.sh", activeId, "completed", "proven", 10000);
  const spawnedActive = await sup.spawnRun({
    binaryPath: activeScript,
    config: cfg,
    roleName: "scout",
    workdir: workDir,
    prompt: "long-running",
    sessionCwd: workDir,
    origin: {},
  });
  const activeRun = sup.getRun(spawnedActive.run_id);

  const extraScript = makeMockScript("extra.sh", extraId, "completed", "proven");
  const spawnedExtra = await sup.spawnRun({
    binaryPath: extraScript,
    config: cfg,
    roleName: "scout",
    workdir: workDir,
    prompt: "extra",
    sessionCwd: workDir,
    origin: {},
  });
  const extraRef = sup.getRun(spawnedExtra.run_id);
  if (extraRef) {
    await extraRef.settledPromise;
  }

  const kept = sup.listRuns();
  assert.equal(kept.length, 2, "must evict settled read-only runs down to maxSessionRuns");
  assert.ok(kept.includes(activeRun), "active run must never be evicted");
  assert.ok(sup.getRun(blockingId) !== null, "blocking unproven writer must never be evicted");
  assert.equal(sup.getRun(extraId), null, "evictable settled run should be dropped once protected runs fill cap");

  sup.shutdown();
  await activeRun.settledPromise;
});

test("rejects relative host config/binary/state paths and unsafe state/locks directories", async (t) => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "sg-pi-hardening-"));
  t.after(() => fs.rmSync(tmpDir, { recursive: true, force: true }));

  const cwd = path.join(tmpDir, "work");
  fs.mkdirSync(cwd, { recursive: true });

  // Default binary discovery remains "subagent-guard" via PATH.
  assert.equal(resolveBinaryPath({}, {}), "subagent-guard");
  assert.equal(resolveBinaryPath({ binaryPath: "/workspace/example/bin/sg" }, {}), "/workspace/example/bin/sg");
  assert.equal(resolveBinaryPath({}, { SUBAGENT_GUARD_BIN: "/workspace/example/bin/sg" }), "/workspace/example/bin/sg");

  for (const badBin of ["subagent-guard", "./bin/sg", "../sg"]) {
    assert.throws(() => resolveBinaryPath({ binaryPath: badBin }, {}), /SUBAGENT_CONFIG_ERROR.*binaryPath must be an absolute path/);
    assert.throws(() => resolveBinaryPath({}, { SUBAGENT_GUARD_BIN: badBin }), /SUBAGENT_CONFIG_ERROR.*SUBAGENT_GUARD_BIN must be an absolute path/);
  }

  for (const badCfg of ["config.json", "./config.json", "../config.json"]) {
    assert.throws(() => resolveConfigPath({ configPath: badCfg }, cwd, {}, tmpDir), /SUBAGENT_CONFIG_ERROR.*configPath must be an absolute path/);
    assert.throws(() => resolveConfigPath({}, cwd, { SUBAGENT_GUARD_CONFIG: badCfg }, tmpDir), /SUBAGENT_CONFIG_ERROR.*SUBAGENT_GUARD_CONFIG must be an absolute path/);
    assert.throws(() => loadOperatorConfig(badCfg, cwd), /SUBAGENT_CONFIG_ERROR.*configPath must be an absolute path/);
  }

  const relStateCfg = path.join(tmpDir, "rel-state.json");
  fs.writeFileSync(relStateCfg, JSON.stringify({ state_dir: "rel/state", roles: { r: { backend: "pi" } } }));
  assert.throws(() => loadOperatorConfig(relStateCfg, cwd), /SUBAGENT_CONFIG_ERROR.*state_dir must be an absolute path/);
  assert.throws(() => resolveGuardStateDir({ configPath: relStateCfg }, cwd, {}, tmpDir), /SUBAGENT_CONFIG_ERROR.*state_dir must be an absolute path/);

  const rootStateCfg = path.join(tmpDir, "root-state.json");
  fs.writeFileSync(rootStateCfg, JSON.stringify({ state_dir: "/", roles: { r: { backend: "pi" } } }));
  assert.throws(() => loadOperatorConfig(rootStateCfg, cwd), /SUBAGENT_CONFIG_ERROR.*state_dir must not be "\/"/);
  assert.throws(() => resolveGuardStateDir({ configPath: rootStateCfg }, cwd, {}, tmpDir), /SUBAGENT_CONFIG_ERROR.*state_dir must not be "\/"/);

  // Unconfigured host and valid config omitting state_dir resolve to defaultStateDir().
  const emptyHome = path.join(tmpDir, "empty-home");
  fs.mkdirSync(emptyHome, { recursive: true });
  assert.equal(resolveGuardStateDir({}, cwd, {}, emptyHome), defaultStateDir());

  const defaultStateCfg = path.join(tmpDir, "default-state.json");
  fs.writeFileSync(defaultStateCfg, JSON.stringify({ roles: { r: { backend: "pi" } } }));
  assert.equal(resolveGuardStateDir({ configPath: defaultStateCfg }, cwd, {}, emptyHome), defaultStateDir());

  // Invalid explicit config paths and unreadable/malformed/dangling default configs fail closed.
  assert.throws(
    () => resolveGuardStateDir({}, cwd, { SUBAGENT_GUARD_CONFIG: "./config.json" }, emptyHome),
    /SUBAGENT_CONFIG_ERROR.*SUBAGENT_GUARD_CONFIG must be an absolute path/,
  );
  assert.throws(
    () => resolveGuardStateDir({ configPath: path.join(tmpDir, "missing-config.json") }, cwd, {}, emptyHome),
    /SUBAGENT_CONFIG_ERROR/,
  );

  const badHome = path.join(tmpDir, "bad-home");
  const badHomeCfgDir = path.join(badHome, ".config", "subagent-guard");
  fs.mkdirSync(badHomeCfgDir, { recursive: true });
  fs.writeFileSync(path.join(badHomeCfgDir, "config.json"), "{not json");
  assert.throws(() => resolveGuardStateDir({}, cwd, {}, badHome), /SUBAGENT_CONFIG_ERROR/);

  const danglingHome = path.join(tmpDir, "dangling-home");
  const danglingCfgDir = path.join(danglingHome, ".config", "subagent-guard");
  fs.mkdirSync(danglingCfgDir, { recursive: true });
  fs.symlinkSync(path.join(tmpDir, "does-not-exist.json"), path.join(danglingCfgDir, "config.json"));
  assert.throws(() => resolveGuardStateDir({}, cwd, {}, danglingHome), /SUBAGENT_CONFIG_ERROR/);

  // Direct guard validation also rejects relative and root state_dir values.
  assert.match(findDurableHold(cwd, "rel/state")?.reason ?? "", /^unreadable_locks_dir/);
  assert.match(findDurableHold(cwd, "/")?.reason ?? "", /^unreadable_locks_dir/);

  // Pre-enable tool_call guard fails closed on invalid config/state_dir instead of falling back.
  const hRelState = createHarness({ cwd, sessionId: "rel-state" });
  subagentGuard(hRelState.pi, { configPath: relStateCfg, env: {}, homedir: emptyHome });
  await hRelState.emit("session_start");
  const relStateBlock = await hRelState.emit("tool_call", {
    toolName: "edit",
    input: { path: path.join(cwd, "a.txt") },
  });
  assert.equal(relStateBlock?.block, true);
  assert.match(
    relStateBlock?.reason ?? "",
    /SUBAGENT_WRITER_ACTIVE.*cannot resolve guard state_dir.*state_dir must be an absolute path/,
  );

  const hRelEnv = createHarness({ cwd, sessionId: "rel-env" });
  subagentGuard(hRelEnv.pi, { env: { SUBAGENT_GUARD_CONFIG: "./config.json" }, homedir: emptyHome });
  await hRelEnv.emit("session_start");
  const relEnvBlock = await hRelEnv.emit("tool_call", {
    toolName: "write",
    input: { path: path.join(cwd, "a.txt") },
  });
  assert.equal(relEnvBlock?.block, true);
  assert.match(relEnvBlock?.reason ?? "", /SUBAGENT_WRITER_ACTIVE.*SUBAGENT_GUARD_CONFIG must be an absolute path/);

  const hBadHome = createHarness({ cwd, sessionId: "bad-home" });
  subagentGuard(hBadHome.pi, { env: {}, homedir: badHome });
  await hBadHome.emit("session_start");
  const badHomeBlock = await hBadHome.emit("tool_call", {
    toolName: "edit",
    input: { path: path.join(cwd, "a.txt") },
  });
  assert.equal(badHomeBlock?.block, true);
  assert.match(badHomeBlock?.reason ?? "", /SUBAGENT_WRITER_ACTIVE.*cannot resolve guard state_dir/);

  // Unconfigured host remains allowed before subagent_enable.
  const hUnconfigured = createHarness({ cwd, sessionId: "unconfigured" });
  subagentGuard(hUnconfigured.pi, { env: {}, homedir: emptyHome });
  await hUnconfigured.emit("session_start");
  assert.equal(
    await hUnconfigured.emit("tool_call", {
      toolName: "edit",
      input: { path: path.join(cwd, "a.txt") },
    }),
    undefined,
  );

  // Safe 0700 state and locks dirs pass with no hold.
  const privateState = path.join(tmpDir, "private-state");
  const privateLocks = path.join(privateState, "locks");
  fs.mkdirSync(privateLocks, { recursive: true, mode: 0o700 });
  fs.chmodSync(privateState, 0o700);
  fs.chmodSync(privateLocks, 0o700);
  assert.equal(findDurableHold(cwd, privateState), null);

  // 0755 state_dir fails closed as unreadable_locks_dir.
  const openState = path.join(tmpDir, "open-state");
  fs.mkdirSync(path.join(openState, "locks"), { recursive: true, mode: 0o700 });
  fs.chmodSync(openState, 0o755);
  assert.match(findDurableHold(cwd, openState)?.reason ?? "", /^unreadable_locks_dir/);

  // 0755 locks directory fails closed as unreadable_locks_dir.
  const openLocksState = path.join(tmpDir, "open-locks-state");
  const openLocks = path.join(openLocksState, "locks");
  fs.mkdirSync(openLocks, { recursive: true, mode: 0o700 });
  fs.chmodSync(openLocksState, 0o700);
  fs.chmodSync(openLocks, 0o755);
  assert.match(findDurableHold(cwd, openLocksState)?.reason ?? "", /^unreadable_locks_dir/);

  // Symlinked state_dir and locks directory fail closed as unreadable_locks_dir.
  const symState = path.join(tmpDir, "sym-state");
  fs.symlinkSync(privateState, symState);
  assert.match(findDurableHold(cwd, symState)?.reason ?? "", /^unreadable_locks_dir.*must not be a symlink/);
  assert.match(findDurableHold(cwd, `${symState}/`)?.reason ?? "", /^unreadable_locks_dir.*must not be a symlink/);

  const danglingState = path.join(tmpDir, "dangling-state");
  fs.symlinkSync(path.join(tmpDir, "missing-state-target"), danglingState);
  assert.match(findDurableHold(cwd, danglingState)?.reason ?? "", /^unreadable_locks_dir.*must not be a symlink/);
  assert.match(findDurableHold(cwd, `${danglingState}/`)?.reason ?? "", /^unreadable_locks_dir.*must not be a symlink/);

  const symLocksState = path.join(tmpDir, "sym-locks-state");
  fs.mkdirSync(symLocksState, { mode: 0o700 });
  fs.symlinkSync(privateLocks, path.join(symLocksState, "locks"));
  assert.match(findDurableHold(cwd, symLocksState)?.reason ?? "", /^unreadable_locks_dir/);

  // Trailing slashes are stripped consistently in config.js and guard.js (preserving root checks).
  const trailingStateCfg = path.join(tmpDir, "trailing-state.json");
  fs.writeFileSync(trailingStateCfg, JSON.stringify({ state_dir: `${privateState}/`, roles: { r: { backend: "pi" } } }));
  assert.equal(loadOperatorConfig(trailingStateCfg, cwd).stateDir, privateState);
  assert.equal(resolveGuardStateDir({ configPath: trailingStateCfg }, cwd, {}, emptyHome), privateState);

  const multiRootStateCfg = path.join(tmpDir, "multi-root-state.json");
  fs.writeFileSync(multiRootStateCfg, JSON.stringify({ state_dir: "///", roles: { r: { backend: "pi" } } }));
  assert.throws(() => loadOperatorConfig(multiRootStateCfg, cwd), /SUBAGENT_CONFIG_ERROR.*state_dir must not be "\/"/);
  assert.throws(() => resolveGuardStateDir({ configPath: multiRootStateCfg }, cwd, {}, emptyHome), /SUBAGENT_CONFIG_ERROR.*state_dir must not be "\/"/);
  assert.match(findDurableHold(cwd, "///")?.reason ?? "", /^unreadable_locks_dir/);

  for (const [label, targetState] of [
    ["sym-slash", `${symState}/`],
    ["dangling-slash", `${danglingState}/`],
  ]) {
    const cfgFile = path.join(tmpDir, `${label}.json`);
    fs.writeFileSync(cfgFile, JSON.stringify({ state_dir: targetState, roles: { r: { backend: "pi" } } }));
    const hLink = createHarness({ cwd, sessionId: label });
    subagentGuard(hLink.pi, { configPath: cfgFile, env: {}, homedir: emptyHome });
    await hLink.emit("session_start");
    const linkBlock = await hLink.emit("tool_call", {
      toolName: "edit",
      input: { path: path.join(cwd, "a.txt") },
    });
    assert.equal(linkBlock?.block, true);
    assert.match(linkBlock?.reason ?? "", /SUBAGENT_WRITER_ACTIVE.*unreadable_locks_dir.*must not be a symlink/);
  }
});

test("formatRunEnvelope places assistant stop reason and error in worker_output when set", () => {
  const base = {
    handleId: "h1",
    goRunId: "r1",
    role: "researcher",
    workdir: "/tmp/synthetic",
    readonly: true,
    state: "completed",
    exitCode: 0,
    exitState: "proven",
    stopped: false,
    changedPaths: [],
    diffStat: "",
    sandbox: { enabled: true, confinement: "bwrap", readonly: true, allow_network: true },
    hooks: { pre_start: "none", post_exit: "none", teardown_held: false },
    startedAt: "2027-01-01T00:00:00Z",
    finalReply: "",
    replyTruncated: false,
    turns: 1,
    lastTool: "",
    usage: { input: 0, output: 0, cache_read: 0, cache_write: 0, total_tokens: 0 },
    error: "",
    assistantStopReason: "",
    assistantError: "",
  };

  const clean = formatRunEnvelope(base);
  assert.equal("assistant_stop_reason" in clean.worker_output, false);
  assert.equal("assistant_error" in clean.worker_output, false);

  const failed = formatRunEnvelope({
    ...base,
    state: "failed",
    error: "pi assistant message ended with stopReason=error",
    assistantStopReason: "error",
    assistantError: "provider error 402",
  });
  assert.equal(failed.supervisor_evidence.error, "pi assistant message ended with stopReason=error");
  assert.equal(failed.worker_output.assistant_stop_reason, "error");
  assert.equal(failed.worker_output.assistant_error, "provider error 402");
  assert.equal(failed.worker_output.untrusted, true);
});
