import { isIP } from "node:net";

import { WebToolError } from "./web-client.js";

const BLOCKED_URL_CODE = "blocked-url" as const;

const INTERNAL_HOST_SUFFIXES = [
  ".localhost",
  ".internal",
  ".cluster.local",
  ".svc",
  ".pod",
] as const;

const BLOCKED_EXACT_HOSTS = new Set([
  "localhost",
  "metadata",
  "kubernetes",
]);

function normalizeHost(rawHost: string): string {
  let host = rawHost.trim().toLowerCase();
  if (host.startsWith("[") && host.endsWith("]")) {
    host = host.slice(1, -1);
  }
  while (host.endsWith(".")) {
    host = host.slice(0, -1);
  }
  return host;
}

function parseIpv4Octets(host: string): [number, number, number, number] | null {
  if (isIP(host) !== 4) return null;
  const parts = host.split(".").map((part) => Number(part));
  if (parts.length !== 4 || parts.some((n) => !Number.isInteger(n) || n < 0 || n > 255)) {
    return null;
  }
  return [parts[0]!, parts[1]!, parts[2]!, parts[3]!];
}

function isBlockedIpv4Octets(octets: [number, number, number, number]): boolean {
  const [a, b] = octets;
  if (a === 0 || a === 10 || a === 127) return true;
  if (a === 169 && b === 254) return true;
  if (a === 172 && b >= 16 && b <= 31) return true;
  if (a === 192 && b === 168) return true;
  if (a === 100 && b >= 64 && b <= 127) return true;
  return a >= 224;
}

function extractMappedIpv4FromIpv6(host: string): [number, number, number, number] | null {
  const lower = host.toLowerCase();
  if (!lower.startsWith("::ffff:")) return null;
  const tail = lower.slice("::ffff:".length);
  if (tail.includes(".")) {
    return parseIpv4Octets(tail);
  }
  const groups = tail.split(":");
  if (groups.length !== 2) return null;
  const hi = Number.parseInt(groups[0]!, 16);
  const lo = Number.parseInt(groups[1]!, 16);
  if (!Number.isFinite(hi) || !Number.isFinite(lo)) return null;
  return [(hi >> 8) & 0xff, hi & 0xff, (lo >> 8) & 0xff, lo & 0xff];
}

function isBlockedIpv6(host: string): boolean {
  const clean = host.split("%")[0] ?? host;
  if (isIP(clean) !== 6) return false;
  const lower = clean.toLowerCase();
  if (lower === "::" || lower === "::1") return true;
  const mapped = extractMappedIpv4FromIpv6(lower);
  if (mapped) return isBlockedIpv4Octets(mapped);
  const firstGroup = lower.split(":")[0] ?? "";
  if (!firstGroup) return false;
  const word = Number.parseInt(firstGroup, 16);
  if (!Number.isFinite(word)) return true;
  // fc00::/7 (unique local) and fe80::/10 (link-local) and ff00::/8 (multicast)
  return (word & 0xfe00) === 0xfc00 || (word & 0xffc0) === 0xfe80 || (word & 0xff00) === 0xff00;
}

function collectConfiguredInternalHosts(extraUrls: readonly (string | undefined)[]): Set<string> {
  const blocked = new Set<string>();
  const candidates = [
    process.env.FLEET_BROKER_URL,
    process.env.OCTOGEE_API_URL,
    process.env.GATEWAY_EDGE_INTERNAL_URL,
    ...extraUrls,
  ];
  for (const raw of candidates) {
    if (!raw) continue;
    try {
      const parsed = new URL(raw);
      const host = normalizeHost(parsed.hostname);
      if (host) blocked.add(host);
    } catch {
      // Ignore malformed env values
    }
  }
  return blocked;
}

function isBlockedHostname(host: string, internalHosts: Set<string>): boolean {
  if (!host || BLOCKED_EXACT_HOSTS.has(host) || internalHosts.has(host)) return true;
  if (INTERNAL_HOST_SUFFIXES.some((suffix) => host.endsWith(suffix))) return true;
  // Single-label cluster service names (e.g. "pgbouncer", "octogee-api", "mattermost")
  return !host.includes(".");
}

export function validateOutboundWebUrl(
  rawUrl: string,
  configuredInternalUrls: readonly (string | undefined)[] = [],
): string | null {
  const trimmed = rawUrl.trim();
  if (!trimmed) return "URL must not be empty";
  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch {
    return "Malformed URL";
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    return `Disallowed URL scheme (${parsed.protocol})`;
  }
  if (parsed.username || parsed.password) {
    return "Embedded URL credentials are not allowed";
  }
  const host = normalizeHost(parsed.hostname);
  const ipv4 = parseIpv4Octets(host);
  if (ipv4) {
    return isBlockedIpv4Octets(ipv4) ? `Private or internal IPv4 target (${host}) is forbidden` : null;
  }
  if (host.includes(":") || isIP(host) === 6) {
    return isBlockedIpv6(host) ? `Private or internal IPv6 target (${host}) is forbidden` : null;
  }
  const internalHosts = collectConfiguredInternalHosts(configuredInternalUrls);
  if (isBlockedHostname(host, internalHosts)) {
    return `Internal or control-plane host (${host}) is forbidden`;
  }
  return null;
}

export function assertAllowedOutboundWebUrls(
  urls: readonly string[],
  configuredInternalUrls: readonly (string | undefined)[] = [],
): void {
  for (const url of urls) {
    const reason = validateOutboundWebUrl(url, configuredInternalUrls);
    if (reason) {
      throw new WebToolError(BLOCKED_URL_CODE, `Outbound web fetch blocked: ${reason}`);
    }
  }
}
