import { execFile } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

export const MAX_CONFIG_BYTES = 1 << 20;
export const DEFAULT_MAX_CONCURRENT = 3;
export const DEFAULT_TIMEOUT_S = 300;
export const DEFAULT_VERSION_TIMEOUT_MS = 5000;

const ROLE_NAME_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/;
const TOOL_NAME_RE = /^[a-zA-Z0-9_.-]+$/;

export const PRIVILEGED_OVERRIDE_KEYS = new Set([
  "config",
  "config_path",
  "configPath",
  "binary",
  "binary_path",
  "binaryPath",
  "command",
  "argv",
  "bwrap",
  "bwrap_path",
  "bwrapPath",
  "sandbox",
  "hooks",
  "pre_start",
  "post_exit",
  "state_dir",
  "stateDir",
  "env",
  "env_allowlist",
  "envAllowlist",
  "pi_models_path",
  "piModelsPath",
]);

function trimNonEmpty(value) {
  if (typeof value !== "string") return "";
  return value.trim();
}

function assertNoNul(label, value) {
  if (value.includes("\0")) {
    throw new Error(`SUBAGENT_CONFIG_ERROR: ${label} must not contain NUL bytes`);
  }
}

function normalizeAbsPath(rawPath) {
  const normalized = path.normalize(rawPath);
  const root = path.parse(normalized).root;
  let trimmed = normalized;
  while (trimmed.length > root.length && (trimmed.endsWith(path.sep) || trimmed.endsWith("/"))) {
    trimmed = trimmed.slice(0, -1);
  }
  return trimmed;
}

export function defaultStateDir() {
  const uid = typeof process.getuid === "function" ? process.getuid() : 0;
  return path.join(os.tmpdir(), `subagent-guard-${uid}`);
}

export function resolveBinaryPath(options = {}, env = process.env) {
  const explicitOption = trimNonEmpty(options.binaryPath);
  if (explicitOption) {
    assertNoNul("binaryPath", explicitOption);
    if (!path.isAbsolute(explicitOption)) {
      throw new Error("SUBAGENT_CONFIG_ERROR: binaryPath must be an absolute path");
    }
    return explicitOption;
  }

  const explicitEnv = trimNonEmpty(env?.SUBAGENT_GUARD_BIN);
  if (explicitEnv) {
    assertNoNul("SUBAGENT_GUARD_BIN", explicitEnv);
    if (!path.isAbsolute(explicitEnv)) {
      throw new Error("SUBAGENT_CONFIG_ERROR: SUBAGENT_GUARD_BIN must be an absolute path");
    }
    return explicitEnv;
  }

  return "subagent-guard";
}

export function resolveConfigPath(options = {}, _cwd = process.cwd(), env = process.env, homedir = os.homedir()) {
  const explicitOption = trimNonEmpty(options.configPath);
  if (explicitOption) {
    assertNoNul("configPath", explicitOption);
    if (!path.isAbsolute(explicitOption)) {
      throw new Error("SUBAGENT_CONFIG_ERROR: configPath must be an absolute path");
    }
    return normalizeAbsPath(explicitOption);
  }

  const explicitEnv = trimNonEmpty(env?.SUBAGENT_GUARD_CONFIG);
  if (explicitEnv) {
    assertNoNul("SUBAGENT_GUARD_CONFIG", explicitEnv);
    if (!path.isAbsolute(explicitEnv)) {
      throw new Error("SUBAGENT_CONFIG_ERROR: SUBAGENT_GUARD_CONFIG must be an absolute path");
    }
    return normalizeAbsPath(explicitEnv);
  }

  const userConfig = path.join(homedir, ".config", "subagent-guard", "config.json");
  if (fs.existsSync(userConfig)) {
    return userConfig;
  }

  throw new Error(
    "SUBAGENT_CONFIG_ERROR: no operator config found (checked SUBAGENT_GUARD_CONFIG and ~/.config/subagent-guard/config.json; workspace .pi/ configs are never auto-loaded)",
  );
}

function readOperatorConfigObject(configPath) {
  if (typeof configPath !== "string" || !configPath.trim()) {
    throw new Error("SUBAGENT_CONFIG_ERROR: configPath must be an absolute path");
  }
  assertNoNul("configPath", configPath);
  if (!path.isAbsolute(configPath)) {
    throw new Error("SUBAGENT_CONFIG_ERROR: configPath must be an absolute path");
  }

  let stat;
  try {
    stat = fs.statSync(configPath);
  } catch (err) {
    throw new Error(`SUBAGENT_CONFIG_ERROR: cannot access operator config: ${err?.code || err?.message}`);
  }
  if (!stat.isFile()) {
    throw new Error("SUBAGENT_CONFIG_ERROR: operator config path is not a regular file");
  }
  if (stat.size > MAX_CONFIG_BYTES) {
    throw new Error(`SUBAGENT_CONFIG_ERROR: operator config exceeds ${MAX_CONFIG_BYTES} bytes`);
  }

  let parsed;
  try {
    parsed = JSON.parse(fs.readFileSync(configPath, "utf8"));
  } catch (err) {
    throw new Error(`SUBAGENT_CONFIG_ERROR: invalid JSON in operator config: ${err?.message}`);
  }

  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error("SUBAGENT_CONFIG_ERROR: operator config must be a JSON object");
  }
  return parsed;
}

function parseConfiguredStateDir(parsed) {
  if (parsed.state_dir === undefined) {
    return defaultStateDir();
  }
  if (typeof parsed.state_dir !== "string" || !parsed.state_dir.trim()) {
    throw new Error("SUBAGENT_CONFIG_ERROR: state_dir must be a non-empty string");
  }
  assertNoNul("state_dir", parsed.state_dir);
  if (!path.isAbsolute(parsed.state_dir)) {
    throw new Error("SUBAGENT_CONFIG_ERROR: state_dir must be an absolute path");
  }
  const normalized = normalizeAbsPath(parsed.state_dir);
  if (normalized === path.parse(normalized).root || normalized === "/") {
    throw new Error('SUBAGENT_CONFIG_ERROR: state_dir must not be "/"');
  }
  return normalized;
}

export function resolveGuardStateDir(options = {}, cwd = process.cwd(), env = process.env, homedir = os.homedir()) {
  const hasExplicit = Boolean(trimNonEmpty(options.configPath) || trimNonEmpty(env?.SUBAGENT_GUARD_CONFIG));
  let configPath;
  if (hasExplicit) {
    configPath = resolveConfigPath(options, cwd, env, homedir);
  } else {
    const userConfig = path.join(homedir, ".config", "subagent-guard", "config.json");
    try {
      fs.lstatSync(userConfig);
    } catch (err) {
      if (err?.code === "ENOENT" || err?.code === "ENOTDIR") {
        return defaultStateDir();
      }
      throw new Error(`SUBAGENT_CONFIG_ERROR: cannot access operator config: ${err?.code || err?.message}`);
    }
    configPath = userConfig;
  }
  return parseConfiguredStateDir(readOperatorConfigObject(configPath));
}

function parseOptionalInt(field, raw, fallback, minVal, maxVal) {
  if (raw === undefined) return fallback;
  if (raw === null || typeof raw !== "number" || !Number.isInteger(raw)) {
    throw new Error(`SUBAGENT_CONFIG_ERROR: ${field} must be an integer`);
  }
  if (raw < 0) {
    throw new Error(`SUBAGENT_CONFIG_ERROR: ${field} must not be negative`);
  }
  if (raw === 0) return fallback;
  if (raw < minVal || (maxVal > 0 && raw > maxVal)) {
    throw new Error(`SUBAGENT_CONFIG_ERROR: ${field} must be between ${minVal} and ${maxVal}`);
  }
  return raw;
}

export function loadOperatorConfig(configPath, _cwd = process.cwd()) {
  const parsed = readOperatorConfigObject(configPath);

  const maxConcurrent = parseOptionalInt(
    "max_concurrent",
    parsed.max_concurrent,
    DEFAULT_MAX_CONCURRENT,
    1,
    64,
  );

  const stateDir = parseConfiguredStateDir(parsed);

  if (!parsed.roles || typeof parsed.roles !== "object" || Array.isArray(parsed.roles)) {
    throw new Error("SUBAGENT_CONFIG_ERROR: roles must be a non-empty object");
  }

  const roleEntries = Object.entries(parsed.roles);
  if (roleEntries.length === 0) {
    throw new Error("SUBAGENT_CONFIG_ERROR: roles must contain at least one role");
  }

  const roles = new Map();
  for (const [name, rawRole] of roleEntries) {
    if (!ROLE_NAME_RE.test(name)) {
      throw new Error(`SUBAGENT_CONFIG_ERROR: invalid role name ${JSON.stringify(name)}`);
    }
    if (!rawRole || typeof rawRole !== "object" || Array.isArray(rawRole)) {
      throw new Error(`SUBAGENT_CONFIG_ERROR: role ${JSON.stringify(name)} must be an object`);
    }

    const isScout = rawRole.backend === "scout";
    let readonly = isScout;
    if (rawRole.readonly !== undefined) {
      if (typeof rawRole.readonly !== "boolean") {
        throw new Error(`SUBAGENT_CONFIG_ERROR: roles.${name}.readonly must be a boolean`);
      }
      if (isScout && rawRole.readonly === false) {
        throw new Error(`SUBAGENT_CONFIG_ERROR: roles.${name}.readonly must be true for scout backend`);
      }
      readonly = rawRole.readonly;
    }

    const tools = [];
    if (rawRole.tools !== undefined) {
      if (!Array.isArray(rawRole.tools)) {
        throw new Error(`SUBAGENT_CONFIG_ERROR: roles.${name}.tools must be an array`);
      }
      for (const tool of rawRole.tools) {
        if (typeof tool !== "string" || !TOOL_NAME_RE.test(tool)) {
          throw new Error(`SUBAGENT_CONFIG_ERROR: roles.${name}.tools contains invalid tool name`);
        }
        tools.push(tool);
      }
    }

    const timeoutS = parseOptionalInt(
      `roles.${name}.timeout_s`,
      rawRole.timeout_s,
      DEFAULT_TIMEOUT_S,
      1,
      86400,
    );

    roles.set(
      name,
      Object.freeze({
        name,
        readonly,
        tools: Object.freeze(tools),
        timeout_s: timeoutS,
      }),
    );
  }

  return Object.freeze({
    configPath,
    maxConcurrent,
    stateDir,
    roles,
  });
}

export function summarizeRoles(config) {
  return Array.from(config.roles.values())
    .sort((a, b) => a.name.localeCompare(b.name))
    .map((role) => ({
      name: role.name,
      readonly: role.readonly,
      tools: [...role.tools],
      timeout_s: role.timeout_s,
    }));
}

export function verifyBinary(binaryPath, timeoutMs = DEFAULT_VERSION_TIMEOUT_MS) {
  return new Promise((resolve, reject) => {
    execFile(
      binaryPath,
      ["--version"],
      {
        timeout: timeoutMs,
        maxBuffer: 64 * 1024,
        windowsHide: true,
      },
      (err, stdout, stderr) => {
        if (err) {
          const detail = trimNonEmpty(stderr) || err.code || err.message;
          reject(new Error(`SUBAGENT_BINARY_ERROR: failed to execute subagent-guard --version: ${detail}`));
          return;
        }
        let parsed;
        try {
          parsed = JSON.parse(String(stdout).trim());
        } catch {
          reject(new Error("SUBAGENT_BINARY_ERROR: subagent-guard --version did not return valid JSON"));
          return;
        }
        if (
          !parsed ||
          typeof parsed !== "object" ||
          typeof parsed.version !== "string" ||
          !parsed.version.trim() ||
          (parsed.name !== undefined && parsed.name !== "subagent-guard")
        ) {
          reject(new Error("SUBAGENT_BINARY_ERROR: unexpected subagent-guard --version response"));
          return;
        }
        resolve({
          name: parsed.name || "subagent-guard",
          version: parsed.version.trim(),
        });
      },
    );
  });
}

export function validateToolArgs(params, allowedKeys) {
  if (params === undefined || params === null) {
    return {};
  }
  if (typeof params !== "object" || Array.isArray(params)) {
    throw new Error("SUBAGENT_INVALID_ARGUMENTS: tool parameters must be a JSON object");
  }
  const allowed = new Set(allowedKeys);
  for (const key of Object.keys(params)) {
    if (PRIVILEGED_OVERRIDE_KEYS.has(key)) {
      throw new Error(
        `SUBAGENT_INVALID_ARGUMENTS: ${key} is operator-owned and cannot be set by tool arguments`,
      );
    }
    if (!allowed.has(key)) {
      throw new Error(`SUBAGENT_INVALID_ARGUMENTS: unknown parameter ${JSON.stringify(key)}`);
    }
  }
  return params;
}
