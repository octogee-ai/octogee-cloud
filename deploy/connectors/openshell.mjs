import path from "node:path";

const WORKSPACE_NAME = /^[a-z0-9](?:[a-z0-9-]{0,17}[a-z0-9])?$/;
const PROVIDER_NAME = /^[a-z0-9][a-z0-9-]{0,62}$/;
const CREDENTIAL_NAME = /^[a-z][a-z0-9_]{0,62}$/;
const WORKER_PROVIDER_ID = /^[a-z0-9][a-z0-9_-]*$/;
const WORKER_AGENT_ID = /^[a-z0-9][a-z0-9_-]{0,63}$/;
const WORKER_PROFILE_NAME = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$/;
const WORKER_DEVICE_ID = /^[a-f0-9]{64}$/;
const WORKER_CREDENTIAL_ENV =
  /^(?!NODE_|OPENCLAW_|OPENSHELL_|PATH$|HOME$|TMPDIR$|TMP$|TEMP$|LANG$|TZ$)[A-Z][A-Z0-9_]*$/;
const MANAGED_REMOTE_PATH = /^\/(?:sandbox|agent)(?:\/|$)/;
const FORBIDDEN_WORKSPACE_CHARS = ["\\", "\0", "*", "?", "[", "]", "{", "}", "!", "(", ")"];
const FORBIDDEN_PROFILE_NAMES = new Set(["__proto__", "prototype", "constructor"]);
const ALLOWED_CATEGORIES = new Set(["agent", "data", "inference", "other", "source_control"]);
const ALLOWED_LANDLOCK_MODES = new Set(["hard_requirement", "best_effort"]);
const ALLOWED_HTTP_METHODS = new Set(["GET", "HEAD", "OPTIONS", "POST", "PUT", "PATCH", "DELETE"]);
const ALLOWED_PROTOCOLS = new Set(["rest", "graphql", "http", "https"]);
const ALLOWED_ACCESS = new Set(["read-only", "read-write", "full"]);
const ALLOWED_TLS_MODES = new Set(["skip", "terminate"]);
const ALLOWED_WORKER_APIS = new Set([
  "openai-completions",
  "openai-responses",
  "anthropic-messages",
]);
const ALLOWED_WORKER_INPUTS = new Set(["text", "image"]);
const BUNDLED_GATEWAY_MODEL_PROVIDERS = new Set(["openai", "anthropic", "requesty"]);
const WORKER_PROVIDER_PRESETS = {
  openai: {
    api: "openai-responses",
    baseUrl: "https://api.openai.com/v1",
    credentialEnv: "OPENAI_API_KEY",
  },
  requesty: {
    api: "openai-completions",
    baseUrl: "https://router.requesty.ai/v1",
    credentialEnv: "REQUESTY_API_KEY",
  },
  anthropic: {
    api: "anthropic-messages",
    baseUrl: "https://api.anthropic.com",
    credentialEnv: "ANTHROPIC_API_KEY",
  },
};
const BROKERABLE_MODEL_KEYS = new Set([
  "REQUESTY_API_KEY",
  "OPENAI_API_KEY",
  "ANTHROPIC_API_KEY",
]);
const DEFAULT_WORKER_STATE_DIR = "/sandbox/.openclaw-node";
const DEFAULT_WORKER_CONTEXT_WINDOW = 128000;
const DEFAULT_WORKER_MAX_TOKENS = 16384;

const DEFAULT_READ_ONLY_PATHS = [
  "/usr",
  "/lib",
  "/lib64",
  "/proc",
  "/dev/urandom",
  "/etc",
  "/opt",
];

const DEFAULT_READ_WRITE_PATHS = ["/sandbox", "/tmp", "/dev/null"];

const FORBIDDEN_SANDBOX_ENV_KEYS = [
  "GITHUB_TOKEN",
  "GH_TOKEN",
  "REQUESTY_API_KEY",
  "OPENAI_API_KEY",
  "ANTHROPIC_API_KEY",
  "MATTERMOST_BOT_TOKEN",
  "SLACK_BOT_TOKEN",
  "SLACK_APP_TOKEN",
  "MSTEAMS_APP_PASSWORD",
  "OPENCLAW_GATEWAY_TOKEN",
];

function assertAbsolutePath(value, label) {
  if (typeof value !== "string" || !value.startsWith("/") || /[\r\n\0]/.test(value)) {
    throw new Error(`${label} must be a single-line absolute path.`);
  }
  return value;
}

function assertSingleLineText(value, label) {
  const text = String(value ?? "").trim();
  if (!text || /[\r\n\0]/.test(text)) {
    throw new Error(`${label} must be non-empty single-line text without control characters.`);
  }
  return text;
}

function validateEnum(value, allowed, label) {
  const normalized = String(value ?? "").trim();
  if (!allowed.has(normalized)) {
    throw new Error(`Unsupported ${label} "${normalized}".`);
  }
  return normalized;
}

/** Validate an OpenShell control-plane workspace name (1-19 lowercase alnum or single hyphens). */
export function validateOpenShellWorkspace(name) {
  if (typeof name !== "string" || !WORKSPACE_NAME.test(name) || name.includes("--")) {
    throw new Error(
      `Invalid OpenShell workspace "${name}". Use 1-19 lowercase letters, digits, or single hyphens.`,
    );
  }
  return name;
}

function validateProviderNames(providers) {
  const unique = [];
  for (const raw of providers) {
    const name = String(raw).trim();
    if (!name) continue;
    if (!PROVIDER_NAME.test(name)) {
      throw new Error(`Invalid OpenShell provider name "${name}".`);
    }
    if (!unique.includes(name)) unique.push(name);
  }
  return unique;
}

function renderRuleLines(rules, indent) {
  if (!Array.isArray(rules) || rules.length === 0) return [];
  const lines = [`${indent}rules:`];
  for (const rule of rules) {
    const method = String(rule?.method ?? "").toUpperCase();
    const path = String(rule?.path ?? "");
    if (!ALLOWED_HTTP_METHODS.has(method) || !path.startsWith("/") || /[\r\n"']/.test(path)) {
      throw new Error(`Invalid L7 HTTP rule: ${JSON.stringify(rule)}`);
    }
    lines.push(`${indent}  - allow: { method: ${method}, path: ${JSON.stringify(path)} }`);
  }
  return lines;
}

function validatePort(port, label) {
  const num = Number(port);
  if (!Number.isInteger(num) || num < 1 || num > 65535) {
    throw new Error(`Invalid ${label} port: ${port}`);
  }
  return num;
}

function assertNoWhitespaceToken(value, label) {
  const text = assertSingleLineText(value, label);
  if (/\s/.test(text)) {
    throw new Error(`${label} must not contain whitespace.`);
  }
  return text;
}

function stripTrailingSlashes(value) {
  let end = value.length;
  while (end > 1 && value.charCodeAt(end - 1) === 47) {
    end -= 1;
  }
  return value.slice(0, end);
}

function assertManagedRemotePath(value, label) {
  const raw = assertAbsolutePath(value, label);
  const normalized = stripTrailingSlashes(path.posix.normalize(raw));
  if (!MANAGED_REMOTE_PATH.test(raw) || !MANAGED_REMOTE_PATH.test(normalized)) {
    throw new Error(`${label} must stay under /sandbox or /agent.`);
  }
  return normalized;
}

function validatePositiveInt(value, defaultValue, label) {
  if (value === undefined || value === null || String(value).trim() === "") {
    return defaultValue;
  }
  const text = String(value).trim();
  if (!/^\d+$/.test(text)) {
    throw new Error(`${label} must be a positive integer.`);
  }
  const num = Number(text);
  if (!Number.isSafeInteger(num) || num <= 0) {
    throw new Error(`${label} must be a positive integer.`);
  }
  return num;
}

function validateStrictBoolean(value, defaultValue, label) {
  if (value === undefined || value === null || String(value).trim() === "") {
    return defaultValue;
  }
  const normalized = String(value).trim().toLowerCase();
  if (normalized === "true") return true;
  if (normalized === "false") return false;
  throw new Error(`${label} must be "true" or "false".`);
}

function validateHost(host, label) {
  const trimmed = String(host ?? "").trim();
  if (!trimmed || /[\s\0]/.test(trimmed)) {
    throw new Error(`Invalid ${label} host "${host}".`);
  }
  return trimmed;
}

function validateBinaries(binaries, label) {
  if (!Array.isArray(binaries) || binaries.length === 0) {
    throw new Error(`${label} must declare at least one allowed binary path.`);
  }
  return binaries.map(bin => assertAbsolutePath(bin, `binary in ${label}`));
}

function renderEndpointAccessLines(entry, indent) {
  const lines = [];
  if (entry.tls !== undefined) {
    const tls = validateEnum(entry.tls, ALLOWED_TLS_MODES, "endpoint tls mode");
    lines.push(`${indent}tls: ${tls}`);
  }
  if (Array.isArray(entry.allowedIps) && entry.allowedIps.length > 0) {
    const ips = entry.allowedIps.map(ip => assertSingleLineText(ip, "allowedIp"));
    lines.push(`${indent}allowed_ips: ${JSON.stringify(ips)}`);
  }
  if (Array.isArray(entry.rules) && entry.rules.length > 0) {
    lines.push(...renderRuleLines(entry.rules, indent));
  } else {
    const access = validateEnum(entry.access || "read-only", ALLOWED_ACCESS, "endpoint access");
    lines.push(`${indent}access: ${access}`);
  }
  return lines;
}

function renderNetworkPolicyBlock(entry) {
  const key = String(entry?.key ?? "").trim();
  if (!/^[a-z0-9_]+$/.test(key)) {
    throw new Error(`Invalid network policy key: ${JSON.stringify(entry?.key)}`);
  }
  const host = validateHost(entry?.host, key);
  const port = validatePort(entry?.port, key);
  const binaries = validateBinaries(entry?.binaries, `Network policy "${key}"`);
  const name = assertSingleLineText(entry?.name ?? key, `network policy name (${key})`);
  const protocol = validateEnum(entry?.protocol || "rest", ALLOWED_PROTOCOLS, "protocol");

  const lines = [
    `  ${key}:`,
    `    name: ${JSON.stringify(name)}`,
    "    endpoints:",
    `      - host: ${host}`,
    `        port: ${port}`,
    `        protocol: ${protocol}`,
    "        enforcement: enforce",
    ...renderEndpointAccessLines(entry, "        "),
    "    binaries:",
    ...binaries.map(bin => `      - path: ${JSON.stringify(bin)}`),
  ];
  return lines;
}

/**
 * Render an NVIDIA OpenShell v0.1.x sandbox policy YAML file.
 * Defaults to strict Linux Landlock (`hard_requirement`), non-root `sandbox` user,
 * read-write strictly under `/sandbox` and `/tmp`, and default-deny outbound network egress.
 */
export function renderOpenShellPolicy({
  landlockMode = "hard_requirement",
  readOnlyPaths = DEFAULT_READ_ONLY_PATHS,
  readWritePaths = DEFAULT_READ_WRITE_PATHS,
  networkPolicies = [],
} = {}) {
  if (!ALLOWED_LANDLOCK_MODES.has(landlockMode)) {
    throw new Error(`Unsupported landlockMode "${landlockMode}".`);
  }
  const ro = readOnlyPaths.map(p => assertAbsolutePath(p, "readOnlyPath"));
  const rw = readWritePaths.map(p => assertAbsolutePath(p, "readWritePath"));

  const lines = [
    "# Managed by Octogee Cloud OpenShell integration",
    "version: 1",
    "",
    "filesystem_policy:",
    "  include_workdir: true",
    "  read_only:",
    ...ro.map(p => `    - ${p}`),
    "  read_write:",
    ...rw.map(p => `    - ${p}`),
    "",
    "landlock:",
    `  compatibility: ${landlockMode}`,
    "",
    "process:",
    "  run_as_user: sandbox",
    "  run_as_group: sandbox",
  ];

  if (networkPolicies.length > 0) {
    lines.push("", "network_policies:");
    for (const policy of networkPolicies) {
      lines.push(...renderNetworkPolicyBlock(policy));
    }
  }
  lines.push("");
  return lines.join("\n");
}

function validateProviderProfileInput(opts) {
  if (!PROVIDER_NAME.test(String(opts.id || ""))) {
    throw new Error(`Invalid provider profile id "${opts.id}".`);
  }
  if (!ALLOWED_CATEGORIES.has(opts.category)) {
    throw new Error(`Unsupported provider profile category "${opts.category}".`);
  }
  if (!CREDENTIAL_NAME.test(String(opts.credentialName || ""))) {
    throw new Error(`Invalid provider credentialName "${opts.credentialName}".`);
  }
  if (!/^[A-Z][A-Z0-9_]*$/.test(String(opts.envVar || ""))) {
    throw new Error(`Invalid provider credential envVar "${opts.envVar}".`);
  }
  return {
    displayName: assertSingleLineText(opts.displayName || opts.id, "provider displayName"),
    description: assertSingleLineText(opts.description, "provider description"),
    host: validateHost(opts.host, "provider"),
    port: validatePort(opts.port, "provider"),
    binaries: validateBinaries(opts.binaries, "Provider profile"),
  };
}

/**
 * Render an NVIDIA OpenShell v0.1.9+ provider profile YAML for supervisor-side
 * credential brokering (`openshell:resolve:env:...` placeholder inside the sandbox).
 */
export function renderOpenShellProviderProfile({
  id,
  displayName,
  description = "Scoped credential provider managed by OpenShell",
  category = "other",
  credentialName = "api_token",
  envVar,
  host,
  port = 443,
  allowedIps = [],
  rules = [],
  binaries = [],
} = {}) {
  const checked = validateProviderProfileInput({
    id,
    displayName,
    description,
    category,
    credentialName,
    envVar,
    host,
    port,
    binaries,
  });

  const credDesc = JSON.stringify("Brokered " + envVar + " held exclusively by OpenShell supervisor");

  const lines = [
    `id: ${id}`,
    `display_name: ${JSON.stringify(checked.displayName)}`,
    `description: ${JSON.stringify(checked.description)}`,
    `category: ${category}`,
    `inference_capable: ${category === "inference"}`,
    "credentials:",
    `  - name: ${credentialName}`,
    `    description: ${credDesc}`,
    `    env_vars: [${envVar}]`,
    "    required: true",
    "    auth_style: bearer",
    "    header_name: authorization",
    "discovery:",
    `  credentials: [${credentialName}]`,
    "endpoints:",
    `  - host: ${checked.host}`,
    `    port: ${checked.port}`,
    "    protocol: rest",
    "    enforcement: enforce",
  ];
  if (allowedIps.length > 0) {
    const ips = allowedIps.map(ip => assertSingleLineText(ip, "allowedIp"));
    lines.push(`    allowed_ips: ${JSON.stringify(ips)}`);
  }
  if (rules.length > 0) {
    lines.push(...renderRuleLines(rules, "    "));
  } else {
    lines.push("    access: read-only");
  }
  lines.push(`binaries: [${checked.binaries.join(", ")}]`, "");
  return lines.join("\n");
}

/**
 * Build OpenClaw sandbox and `@openclaw/openshell-sandbox` plugin settings
 * when `OCTOGEE_SANDBOX_BACKEND=openshell` is enabled on a connector.
 */
export function openshellSandboxConfig(env) {
  const policyPath = assertAbsolutePath(
    env.OCTOGEE_OPENSHELL_POLICY_PATH?.trim(),
    "OCTOGEE_OPENSHELL_POLICY_PATH",
  );
  const workspace = validateOpenShellWorkspace(
    (env.OCTOGEE_OPENSHELL_WORKSPACE || "octogee").trim(),
  );
  const from = (env.OCTOGEE_OPENSHELL_IMAGE || "octogee-openshell-sandbox:local").trim();
  if (!from || /\s/.test(from)) {
    throw new Error("OCTOGEE_OPENSHELL_IMAGE must be a non-empty image or rootfs reference.");
  }
  const providers = validateProviderNames(
    (env.OCTOGEE_OPENSHELL_PROVIDERS || "").split(","),
  );
  const gateway = env.OCTOGEE_OPENSHELL_GATEWAY?.trim();

  const pluginConfig = {
    from,
    mode: "mirror",
    workspace,
    policy: policyPath,
    providers,
    autoProviders: false,
    remoteWorkspaceDir: "/sandbox/workspace",
    remoteAgentWorkspaceDir: "/sandbox/agent",
    timeoutSeconds: 180,
  };
  if (gateway) {
    pluginConfig.gateway = gateway;
  }

  return {
    sandbox: {
      mode: "all",
      backend: "openshell",
      scope: "session",
      workspaceAccess: "rw",
    },
    pluginEntry: {
      enabled: true,
      config: pluginConfig,
    },
  };
}

/**
 * Validate an OpenShell worker sandbox name (1-19 lowercase alnum or single hyphens),
 * matching `openclaw/extensions/openshell/src/worker-cli.ts`.
 */
export function validateOpenShellWorkerSandboxName(name) {
  if (typeof name !== "string" || !WORKSPACE_NAME.test(name) || name.includes("--")) {
    throw new Error(
      `Invalid OpenShell worker sandbox name "${name}". Use 1-19 lowercase letters, digits, or single hyphens.`,
    );
  }
  return name;
}

function validateWorkerBaseUrl(rawUrl) {
  const value = assertNoWhitespaceToken(rawUrl, "OCTOGEE_OPENSHELL_WORKER_MODEL_BASE_URL");
  let parsed;
  try {
    parsed = new URL(value);
  } catch {
    throw new Error(`Invalid worker.model.baseUrl "${value}".`);
  }
  if (
    parsed.protocol !== "https:" ||
    parsed.username ||
    parsed.password ||
    parsed.search ||
    parsed.hash
  ) {
    throw new Error(
      "worker.model.baseUrl must be an HTTPS endpoint without credentials, query, or fragment.",
    );
  }
  return value;
}

function validateWorkerInputs(rawInput) {
  if (rawInput === undefined || rawInput === null || String(rawInput).trim() === "") {
    return ["text"];
  }
  const unique = [];
  for (const part of String(rawInput).split(",")) {
    const token = part.trim();
    if (!token) continue;
    if (!ALLOWED_WORKER_INPUTS.has(token)) {
      throw new Error(`Unsupported worker.model.input "${token}". Use "text" and/or "image".`);
    }
    if (!unique.includes(token)) unique.push(token);
  }
  if (unique.length === 0) {
    throw new Error("worker.model.input must contain at least one modality (text or image).");
  }
  return unique;
}

function resolveWorkerModelIdentity(env) {
  const explicitProvider = env.OCTOGEE_OPENSHELL_WORKER_MODEL_PROVIDER?.trim();
  const explicitId = env.OCTOGEE_OPENSHELL_WORKER_MODEL_ID?.trim();
  const rawModelRef = env.OCTOGEE_MODEL?.trim();

  let refProvider = "";
  let refId = "";
  if (rawModelRef) {
    const cleaned = assertNoWhitespaceToken(rawModelRef, "OCTOGEE_MODEL");
    const slash = cleaned.indexOf("/");
    if (slash <= 0 || slash === cleaned.length - 1) {
      throw new Error('OCTOGEE_MODEL must use "<provider>/<model-id>" format in worker mode.');
    }
    refProvider = cleaned.slice(0, slash);
    refId = cleaned.slice(slash + 1);
  }

  const provider = explicitProvider || refProvider || "openai";
  const id = explicitId || refId || "gpt-5-mini";
  if (!WORKER_PROVIDER_ID.test(provider)) {
    throw new Error(`Invalid worker.model.provider "${provider}".`);
  }
  assertNoWhitespaceToken(id, "worker.model.id");
  if (rawModelRef && rawModelRef !== `${provider}/${id}`) {
    throw new Error(
      `OCTOGEE_MODEL ("${rawModelRef}") must match worker model "${provider}/${id}".`,
    );
  }
  return { provider, id };
}

function resolveWorkerModelConfig(env) {
  const { provider, id } = resolveWorkerModelIdentity(env);
  const preset = WORKER_PROVIDER_PRESETS[provider];

  const api = validateEnum(
    env.OCTOGEE_OPENSHELL_WORKER_MODEL_API?.trim() || preset?.api || "",
    ALLOWED_WORKER_APIS,
    "worker.model.api",
  );
  const rawBaseUrl = env.OCTOGEE_OPENSHELL_WORKER_MODEL_BASE_URL?.trim() || preset?.baseUrl;
  if (!rawBaseUrl) {
    throw new Error(
      `Set OCTOGEE_OPENSHELL_WORKER_MODEL_BASE_URL for worker provider "${provider}".`,
    );
  }
  const baseUrl = validateWorkerBaseUrl(rawBaseUrl);

  const credentialEnv =
    env.OCTOGEE_OPENSHELL_WORKER_CREDENTIAL_ENV?.trim() || preset?.credentialEnv || "";
  if (!WORKER_CREDENTIAL_ENV.test(credentialEnv)) {
    throw new Error(
      `Invalid worker.model.credentialEnv "${credentialEnv}". Use a dedicated uppercase model credential env var.`,
    );
  }

  const contextWindow = validatePositiveInt(
    env.OCTOGEE_OPENSHELL_WORKER_CONTEXT_WINDOW,
    DEFAULT_WORKER_CONTEXT_WINDOW,
    "OCTOGEE_OPENSHELL_WORKER_CONTEXT_WINDOW",
  );
  const maxTokens = validatePositiveInt(
    env.OCTOGEE_OPENSHELL_WORKER_MAX_TOKENS,
    DEFAULT_WORKER_MAX_TOKENS,
    "OCTOGEE_OPENSHELL_WORKER_MAX_TOKENS",
  );
  const reasoning = validateStrictBoolean(
    env.OCTOGEE_OPENSHELL_WORKER_REASONING,
    false,
    "OCTOGEE_OPENSHELL_WORKER_REASONING",
  );
  const input = validateWorkerInputs(env.OCTOGEE_OPENSHELL_WORKER_INPUT);

  return {
    provider,
    id,
    api,
    baseUrl,
    credentialEnv,
    contextWindow,
    maxTokens,
    reasoning,
    input,
  };
}

function resolveWorkerAgentWorkspace(env, stateDir) {
  const agentId = env.OCTOGEE_OPENSHELL_WORKER_AGENT_ID?.trim();
  const remoteRoot = env.OCTOGEE_OPENSHELL_WORKER_AGENT_REMOTE_ROOT?.trim();
  if (!agentId && !remoteRoot) return undefined;
  if (!agentId || !remoteRoot) {
    throw new Error(
      "Set both OCTOGEE_OPENSHELL_WORKER_AGENT_ID and OCTOGEE_OPENSHELL_WORKER_AGENT_REMOTE_ROOT together.",
    );
  }
  if (!WORKER_AGENT_ID.test(agentId)) {
    throw new Error(`Invalid worker.agentWorkspace.agentId "${agentId}".`);
  }
  const normalized = assertManagedRemotePath(
    remoteRoot,
    "OCTOGEE_OPENSHELL_WORKER_AGENT_REMOTE_ROOT",
  );
  if (
    normalized !== remoteRoot ||
    normalized === "/sandbox" ||
    normalized === "/agent" ||
    FORBIDDEN_WORKSPACE_CHARS.some(ch => remoteRoot.includes(ch))
  ) {
    throw new Error(
      "worker.agentWorkspace.remoteRoot must be a normalized directory strictly below /sandbox or /agent without glob characters.",
    );
  }
  const canonicalStateDir = stripTrailingSlashes(path.posix.normalize(stateDir));
  if (
    normalized === canonicalStateDir ||
    normalized.startsWith(`${canonicalStateDir}/`) ||
    canonicalStateDir.startsWith(`${normalized}/`)
  ) {
    throw new Error("worker.agentWorkspace.remoteRoot must not overlap worker.stateDir.");
  }
  return { agentId, remoteRoot: normalized };
}

function validateWorkerProfileName(name) {
  const profileName = assertNoWhitespaceToken(name, "OCTOGEE_OPENSHELL_WORKER_PROFILE");
  if (FORBIDDEN_PROFILE_NAMES.has(profileName) || !WORKER_PROFILE_NAME.test(profileName)) {
    throw new Error(
      `Invalid worker profile name "${profileName}". Use 1-64 alphanumeric characters, dots, underscores, or hyphens.`,
    );
  }
  return profileName;
}

function validateWorkerDeviceId(deviceId) {
  const trimmed = String(deviceId ?? "").trim();
  if (!WORKER_DEVICE_ID.test(trimmed)) {
    throw new Error(
      "OCTOGEE_OPENSHELL_WORKER_DEVICE_ID must be a 64-character lowercase hexadecimal device ID.",
    );
  }
  return trimmed;
}

function validateTargetFileArg(targetFile) {
  const value = assertAbsolutePath(targetFile, "targetFile");
  if (/[\s"'`$&;|<>]/.test(value)) {
    throw new Error("targetFile must not contain whitespace or shell metacharacters.");
  }
  return value;
}

/**
 * Render exact `openclaw openshell worker` setup commands matching
 * `openclaw/extensions/openshell/src/worker-cli.ts`.
 */
export function renderOpenShellWorkerSetupCommands({
  sandboxName = "octogee-worker",
  workerProfile = "openshell-native",
  required = true,
  targetFile = "/private/path/join-target",
  deviceId,
} = {}) {
  const validSandbox = validateOpenShellWorkerSandboxName(sandboxName);
  const validProfile = validateWorkerProfileName(workerProfile);
  const validTargetFile = validateTargetFileArg(targetFile);
  const validDeviceId = deviceId ? validateWorkerDeviceId(deviceId) : undefined;

  const configureParts = [
    "openclaw openshell worker configure",
    validSandbox,
    "--worker-profile",
    validProfile,
  ];
  if (validDeviceId) {
    configureParts.push("--device", validDeviceId);
  }
  if (required) {
    configureParts.push("--required");
  }
  const configurePreview = configureParts.join(" ");

  return {
    create: `openclaw openshell worker create ${validSandbox}`,
    run: `openclaw openshell worker run ${validSandbox} --target-file ${validTargetFile}`,
    reconnect: `openclaw openshell worker run ${validSandbox}`,
    configurePreview,
    configureApply: `${configurePreview} --apply`,
  };
}

function buildGatewayModelCatalog(model) {
  const providerEntry = {
    api: model.api,
    models: [
      {
        id: model.id,
        name: model.id,
        contextWindow: model.contextWindow,
        maxTokens: model.maxTokens,
        reasoning: model.reasoning,
        input: model.input,
        cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
      },
    ],
  };
  if (!BUNDLED_GATEWAY_MODEL_PROVIDERS.has(model.provider)) {
    providerEntry.baseUrl = model.baseUrl;
  }
  return { providers: { [model.provider]: providerEntry } };
}

function buildWorkerSpec(env, model) {
  const stateDir = assertManagedRemotePath(
    env.OCTOGEE_OPENSHELL_WORKER_STATE_DIR?.trim() || DEFAULT_WORKER_STATE_DIR,
    "OCTOGEE_OPENSHELL_WORKER_STATE_DIR",
  );
  const agentWorkspace = resolveWorkerAgentWorkspace(env, stateDir);
  return {
    nodeExecutable: assertNoWhitespaceToken(
      env.OCTOGEE_OPENSHELL_WORKER_NODE_EXECUTABLE || "/usr/local/bin/node",
      "OCTOGEE_OPENSHELL_WORKER_NODE_EXECUTABLE",
    ),
    nodeCommand: assertNoWhitespaceToken(
      env.OCTOGEE_OPENSHELL_WORKER_NODE_COMMAND || "/usr/local/bin/openclaw",
      "OCTOGEE_OPENSHELL_WORKER_NODE_COMMAND",
    ),
    stateDir,
    model,
    ...(agentWorkspace ? { agentWorkspace } : {}),
  };
}

function buildWorkerPluginConfig(env, model) {
  const policyPath = assertAbsolutePath(
    env.OCTOGEE_OPENSHELL_POLICY_PATH?.trim(),
    "OCTOGEE_OPENSHELL_POLICY_PATH",
  );
  const workspace = validateOpenShellWorkspace(
    (env.OCTOGEE_OPENSHELL_WORKSPACE || "octogee").trim(),
  );
  const from = assertNoWhitespaceToken(
    env.OCTOGEE_OPENSHELL_WORKER_IMAGE ||
      env.OCTOGEE_OPENSHELL_IMAGE ||
      "octogee-openshell-worker:local",
    "OCTOGEE_OPENSHELL_WORKER_IMAGE",
  );
  const providers = validateProviderNames((env.OCTOGEE_OPENSHELL_PROVIDERS || "").split(","));
  if (providers.length === 0) {
    throw new Error(
      "OCTOGEE_OPENSHELL_PROVIDERS must declare at least one existing OpenShell credential provider in worker mode.",
    );
  }

  const pluginConfig = {
    from,
    workspace,
    policy: policyPath,
    providers,
    autoProviders: false,
    worker: buildWorkerSpec(env, model),
  };
  const gateway = env.OCTOGEE_OPENSHELL_GATEWAY?.trim();
  if (gateway) {
    pluginConfig.gateway = assertNoWhitespaceToken(gateway, "OCTOGEE_OPENSHELL_GATEWAY");
  }
  const gatewayEndpoint = env.OCTOGEE_OPENSHELL_GATEWAY_ENDPOINT?.trim();
  if (gatewayEndpoint) {
    pluginConfig.gatewayEndpoint = assertNoWhitespaceToken(
      gatewayEndpoint,
      "OCTOGEE_OPENSHELL_GATEWAY_ENDPOINT",
    );
  }
  return pluginConfig;
}

function buildWorkerRouting(env) {
  const sandboxName = validateOpenShellWorkerSandboxName(
    (env.OCTOGEE_OPENSHELL_WORKER_SANDBOX || "octogee-worker").trim(),
  );
  const workerProfile = validateWorkerProfileName(
    env.OCTOGEE_OPENSHELL_WORKER_PROFILE || "openshell-native",
  );
  const required = validateStrictBoolean(
    env.OCTOGEE_OPENSHELL_WORKER_REQUIRED,
    true,
    "OCTOGEE_OPENSHELL_WORKER_REQUIRED",
  );
  const rawDeviceId = env.OCTOGEE_OPENSHELL_WORKER_DEVICE_ID?.trim();
  const deviceId = rawDeviceId ? validateWorkerDeviceId(rawDeviceId) : undefined;
  const cloudWorkers = deviceId
    ? {
        profiles: {
          [workerProfile]: {
            provider: "device",
            settings: { device: deviceId, inference: "worker" },
          },
        },
        ...(required ? { requiredProfile: workerProfile } : {}),
      }
    : undefined;

  return {
    cloudWorkers,
    setupCommands: renderOpenShellWorkerSetupCommands({
      sandboxName,
      workerProfile,
      required,
      deviceId,
    }),
  };
}

/**
 * Build OpenClaw `plugins.entries.openshell` worker-inference configuration and
 * companion Gateway routing metadata when `OCTOGEE_OPENSHELL_INFERENCE_MODE=worker`
 * is enabled. Keeps raw model API keys strictly off the OpenClaw Gateway host.
 */
export function openshellWorkerConfig(env) {
  const model = resolveWorkerModelConfig(env);
  const pluginConfig = buildWorkerPluginConfig(env, model);
  const { cloudWorkers, setupCommands } = buildWorkerRouting(env);
  const includeCatalog = validateStrictBoolean(
    env.OCTOGEE_OPENSHELL_WORKER_GATEWAY_CATALOG,
    false,
    "OCTOGEE_OPENSHELL_WORKER_GATEWAY_CATALOG",
  );
  const modelRef = `${model.provider}/${model.id}`;

  return {
    modelRef,
    isBundledProvider: BUNDLED_GATEWAY_MODEL_PROVIDERS.has(model.provider),
    agentModels: { [modelRef]: { agentRuntime: { id: "openclaw" } } },
    pluginEntry: {
      enabled: true,
      config: pluginConfig,
    },
    ...(cloudWorkers ? { cloudWorkers } : {}),
    ...(includeCatalog ? { models: buildGatewayModelCatalog(model) } : {}),
    setupCommands,
  };
}

/**
 * Audit `env` output captured inside an OpenShell sandbox.
 * Fails if any host/channel/model secret is present or if a brokered env var
 * contains a raw value instead of an `openshell:resolve:` placeholder.
 */
export function evaluateSandboxEnvHygiene(envOutput, { brokeredEnvVars = [] } = {}) {
  const vars = new Map();
  for (const rawLine of String(envOutput || "").split("\n")) {
    const line = rawLine.trim();
    const sep = line.indexOf("=");
    if (sep > 0) {
      vars.set(line.slice(0, sep), line.slice(sep + 1));
    }
  }

  const brokeredSet = new Set(brokeredEnvVars);
  const findings = [];
  for (const key of FORBIDDEN_SANDBOX_ENV_KEYS) {
    if (BROKERABLE_MODEL_KEYS.has(key) && brokeredSet.has(key)) continue;
    if (vars.get(key)) {
      findings.push(`Forbidden secret ${key} is present in sandbox environment.`);
    }
  }
  for (const brokerKey of brokeredEnvVars) {
    const value = vars.get(brokerKey);
    if (value && !value.startsWith("openshell:resolve:")) {
      findings.push(
        `Brokered variable ${brokerKey} holds a raw value instead of an openshell:resolve: placeholder.`,
      );
    }
  }

  return {
    ok: findings.length === 0,
    findings,
  };
}
