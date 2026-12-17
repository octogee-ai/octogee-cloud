const WORKSPACE_NAME = /^[a-z0-9](?:[a-z0-9-]{0,17}[a-z0-9])?$/;
const PROVIDER_NAME = /^[a-z0-9][a-z0-9-]{0,62}$/;
const CREDENTIAL_NAME = /^[a-z][a-z0-9_]{0,62}$/;
const ALLOWED_CATEGORIES = new Set(["agent", "data", "inference", "other", "source_control"]);
const ALLOWED_LANDLOCK_MODES = new Set(["hard_requirement", "best_effort"]);
const ALLOWED_HTTP_METHODS = new Set(["GET", "HEAD", "OPTIONS", "POST", "PUT", "PATCH", "DELETE"]);
const ALLOWED_PROTOCOLS = new Set(["rest", "graphql", "http", "https"]);
const ALLOWED_ACCESS = new Set(["read-only", "read-write", "full"]);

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

function validateHost(host, label) {
  const trimmed = String(host ?? "").trim();
  if (!trimmed || /\s/.test(trimmed)) {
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
  if (Array.isArray(entry.allowedIps) && entry.allowedIps.length > 0) {
    lines.push(`${indent}allowed_ips: ${JSON.stringify(entry.allowedIps)}`);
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
    lines.push(`    allowed_ips: ${JSON.stringify(allowedIps)}`);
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

  const findings = [];
  for (const key of FORBIDDEN_SANDBOX_ENV_KEYS) {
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
