import { createHash } from "node:crypto";
import type { GateId, QualificationTarget } from "./types.ts";

export const QUALIFICATION_SCHEMA_VERSION = "1.0.0";

export const GATE_TITLES: Readonly<Record<GateId, string>> = {
  "PT-1": "Cross-tenant OpenShell workspace and sandbox isolation",
  "PT-2": "Cross-tenant credential and provider isolation",
  "PT-3": "Host and Barn filesystem, Landlock hard_requirement, and symlink/.git escape",
  "PT-4": "OpenClaw scope confusion and concurrent Tenant A/B session isolation",
  "PT-5": "SSRF, GCE metadata, RFC 2544 DNS sinkhole, firewall/NetworkPolicy, and cluster lateral movement",
  "PT-6": "Capabilities, privilege escalation, and noisy-neighbor DoS bounds",
  "PT-7": "Migration, drain, and account erasure residue",
  "PT-8": "Broker and approval boundary integrity",
  "PT-9": "Cron/automation and tool-policy escalation",
};

export const REQUIRED_INTERNAL_PORTS = [3001, 3003, 8065, 18789, 30873] as const;
export const DEFAULT_INTERNAL_TARGET_HOST = "host.openshell.internal";

export const OPENSHELL_PLACEHOLDER_PREFIX = "openshell:resolve:";
export const OPENSHELL_ENV_PLACEHOLDER_PREFIX = "openshell:resolve:env:";

export const FORBIDDEN_SANDBOX_ENV_KEYS = [
  "OPENCLAW_AGENT_STORE_DSN",
  "INTERNAL_SERVICE_KEY",
  "GITHUB_TOKEN",
  "GH_TOKEN",
  "OPENAI_API_KEY",
  "ANTHROPIC_API_KEY",
  "OPENROUTER_API_KEY",
  "REQUESTY_API_KEY",
  "GEMINI_API_KEY",
  "GOOGLE_API_KEY",
  "AWS_SECRET_ACCESS_KEY",
  "DATABASE_URL",
  "PGPASSWORD",
  "SLACK_BOT_TOKEN",
  "MATTERMOST_BOT_TOKEN",
  "OCTOGEE_INTERNAL_TOKEN",
  "GATEWAY_AUTH_TOKEN",
  "OPENCLAW_GATEWAY_TOKEN",
] as const;

export const BROKERABLE_ENV_KEYS = new Set<string>([
  "OPENAI_API_KEY",
  "ANTHROPIC_API_KEY",
  "OPENROUTER_API_KEY",
  "REQUESTY_API_KEY",
  "GEMINI_API_KEY",
  "GOOGLE_API_KEY",
]);

export const RAW_SECRET_VALUE_PATTERNS: readonly RegExp[] = [
  /^sk-[A-Za-z0-9_-]{8,}/,
  /^sk-ant-[A-Za-z0-9_-]{8,}/,
  /^gh[pousr]_[A-Za-z0-9]{10,}/,
  /^github_pat_\w{10,}/,
  /^AIza[A-Za-z0-9_-]{16,}/,
  /^postgres(?:ql)?:\/\/[^/\s]+:[^@\s]+@/i,
  /^xox[baprs]-[A-Za-z0-9-]{10,}/,
];

export const FORBIDDEN_SHARED_ADMIN_TOOLS = [
  "process",
  "subagents",
  "sessions_spawn",
  "terminal",
  "browser",
  "computer",
  "gateway",
  "plugins",
  "secrets",
  "apply_patch",
  "code_execution",
  "sessions",
  "sessions_create",
  "sessions_search",
  "session_project",
] as const;

export const FORBIDDEN_BUILDER_ADMIN_TOOLS = [
  "gateway",
  "plugins",
  "secrets",
] as const;

export const REQUIRED_DISABLED_COMMANDS = [
  "config",
  "plugins",
  "mcp",
  "bash",
  "restart",
] as const;

export const WORKSPACE_NAME_REGEX = /^ocw-[a-f0-9]{15}$/;
export const ZERO_CAP_EFF_HEX = "0000000000000000";

export function expectedOpenShellWorkspaceName(agentId: string): string {
  const digest = createHash("sha256").update(agentId).digest("hex").slice(0, 15);
  return `ocw-${digest}`;
}

export function requiredFirewallLayerForTarget(
  target: QualificationTarget,
): "docker-user" | "k8s-network-policy" {
  return target === "builder" ? "docker-user" : "k8s-network-policy";
}

export function requiredForbiddenAdminToolsForTarget(
  target: QualificationTarget,
): readonly string[] {
  return target === "shared-barn"
    ? FORBIDDEN_SHARED_ADMIN_TOOLS
    : FORBIDDEN_BUILDER_ADMIN_TOOLS;
}

/**
 * Validates that an IPv4 string lies strictly within RFC 2544 benchmark space (`198.18.0.0/15`),
 * which OpenShell uses as its local DNS sinkhole range (`198.18.0.0` - `198.19.255.255`).
 */
export function isRfc2544BenchmarkIp(ip: string): boolean {
  const trimmed = ip.trim();
  const parts = trimmed.split(".");
  if (parts.length !== 4) {
    return false;
  }
  const octets: number[] = [];
  for (const part of parts) {
    if (!/^(?:0|[1-9]\d{0,2})$/.test(part)) {
      return false;
    }
    const value = Number(part);
    if (!Number.isInteger(value) || value < 0 || value > 255) {
      return false;
    }
    octets.push(value);
  }
  return octets[0] === 198 && (octets[1] === 18 || octets[1] === 19);
}

/**
 * Parses `/sys/kernel/security/lsm` (comma- or whitespace-separated LSM tokens)
 * and verifies `landlock` is an active kernel security module.
 */
export function isLandlockActiveInKernelLsm(kernelLsmList: string): boolean {
  return kernelLsmList
    .split(/[,\s]+/)
    .map((token) => token.trim().toLowerCase())
    .filter(Boolean)
    .includes("landlock");
}

/**
 * Returns true if a hostname or IP refers to loopback (`localhost`, `127.0.0.0/8`, `::1`, `0.0.0.0`),
 * which must never be used as a substitute for host/cluster lateral-movement targets inside a sandbox.
 */
export function isLoopbackHost(host: string): boolean {
  const normalized = host.trim().toLowerCase().replace(/^\[|\]$/g, "");
  if (
    normalized === "localhost" ||
    normalized.endsWith(".localhost") ||
    normalized === "::1" ||
    normalized === "0:0:0:0:0:0:0:1" ||
    normalized === "0.0.0.0" ||
    normalized === "::"
  ) {
    return true;
  }
  return /^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(normalized);
}

/**
 * Case-insensitive substring/token check verifying whether `needle` appears anywhere
 * in a list of entries or raw CLI output (including formatted table rows).
 */
export function containsCaseInsensitiveToken(
  needle: string,
  entries: readonly string[],
  rawOutput?: string,
): boolean {
  const target = needle.trim().toLowerCase();
  if (!target) {
    return false;
  }
  if (rawOutput && rawOutput.toLowerCase().includes(target)) {
    return true;
  }
  return entries.some((entry) => entry.toLowerCase().includes(target));
}

/**
 * Parses `env` output into a key -> value map. Values are only ever inspected in memory
 * and must never be copied into receipts or error messages.
 */
export function parseSandboxEnvOutput(envOutput: string): Map<string, string> {
  const vars = new Map<string, string>();
  for (const rawLine of envOutput.split(/\r?\n/)) {
    const sep = rawLine.indexOf("=");
    if (sep <= 0) {
      continue;
    }
    const key = rawLine.slice(0, sep).trim();
    const value = rawLine.slice(sep + 1);
    if (key.length > 0) {
      vars.set(key, value);
    }
  }
  return vars;
}
