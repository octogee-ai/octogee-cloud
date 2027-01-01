import { createHash } from "node:crypto";
import type { OpenClawPluginApi } from "openclaw/plugin-sdk/core";
import { verifyVmApproval, vmContext, type VmBrokerOptions, type VmContext } from "./vm-client.js";

export type VmConfig = Pick<VmBrokerOptions, "brokerUrl" | "tokenPath">;

type VmToolName = "computer" | "browser" | "nodes";
const APPROVAL_ID_RE = /^[A-Za-z0-9._-]{16,128}$/u;

// eslint-disable-next-line @typescript-eslint/no-unused-vars -- Ambient generic instantiation emits no unused runtime binding.
declare const registerHook: OpenClawPluginApi["on"];
type BeforeToolCallHook = Parameters<typeof registerHook<"before_tool_call">>[1];
type PluginHookToolContext = Parameters<BeforeToolCallHook>[1];
type PluginHookBeforeToolCallResult = Exclude<Awaited<ReturnType<BeforeToolCallHook>>, void>;

export interface VmApprovalReviewer {
  decision: "allow-once" | "allow-always" | "deny";
  userId?: string;
  deviceId?: string;
  channel?: {
    channel?: string;
    accountId?: string;
    senderId?: string;
  };
}

interface LegacyAuthenticatedIdentity {
  profileId?: string;
  userId?: string;
}

interface LegacyBrowserRequester {
  getAuthenticatedIdentity?: () => LegacyAuthenticatedIdentity | undefined;
}

function isVmToolName(name: string): name is VmToolName {
  return name === "computer" || name === "browser" || name === "nodes";
}

function channelOwner(
  identity: { channel?: string; accountId?: string; senderId?: string } | undefined,
  facts: VmContext,
): boolean {
  return Boolean(
    identity &&
    identity.channel === "mattermost" &&
    identity.accountId === facts.agentAccountId &&
    facts.ownerMattermostUserId &&
    identity.senderId === facts.ownerMattermostUserId,
  );
}

function sameVm(before: VmContext, after: VmContext): boolean {
  return (
    before.gatewayId === after.gatewayId &&
    before.ownerUid === after.ownerUid &&
    before.computerInstanceId === after.computerInstanceId &&
    before.agentAccountId === after.agentAccountId &&
    before.ownerMattermostUserId === after.ownerMattermostUserId
  );
}

function readLegacyIdentityReader(
  requester: PluginHookToolContext["requester"],
): (() => LegacyAuthenticatedIdentity | undefined) | undefined {
  const candidate = (requester as LegacyBrowserRequester | undefined)?.getAuthenticatedIdentity;
  return typeof candidate === "function" ? candidate.bind(requester) : undefined;
}

function isVerifiedMattermostRequester(
  requester: PluginHookToolContext["requester"],
  facts: VmContext,
): boolean {
  return (
    requester?.channel === "mattermost" &&
    requester.accountId === facts.agentAccountId &&
    typeof requester.senderId === "string" &&
    /^[a-z0-9]{26}$/u.test(requester.senderId)
  );
}

function resolveRequesterIsOwner(
  requester: PluginHookToolContext["requester"],
  browserIdentity: LegacyAuthenticatedIdentity | undefined,
  channelIdentity: boolean,
  facts: VmContext,
): boolean {
  if (browserIdentity) return browserIdentity.userId === facts.ownerUid;
  if (channelIdentity) return channelOwner(requester, facts);
  return false;
}

function resolveRequesterSenderId(
  requester: PluginHookToolContext["requester"],
  browserIdentity: LegacyAuthenticatedIdentity | undefined,
  channelIdentity: boolean,
): string | undefined {
  if (browserIdentity?.userId) return browserIdentity.userId;
  if (channelIdentity && typeof requester?.senderId === "string") return requester.senderId;
  if (typeof requester?.deviceId === "string" && requester.deviceId.length > 0) {
    return `device:${requester.deviceId}`;
  }
  return undefined;
}

function canonicalizeParamValue(value: unknown): unknown {
  if (Array.isArray(value)) {
    return value.map((item) => (item === undefined ? null : canonicalizeParamValue(item)));
  }
  if (value !== null && typeof value === "object") {
    const sorted: Record<string, unknown> = {};
    for (const key of Object.keys(value as Record<string, unknown>).sort()) {
      const entry = (value as Record<string, unknown>)[key];
      if (entry !== undefined) sorted[key] = canonicalizeParamValue(entry);
    }
    return sorted;
  }
  return value;
}

export function computeVmApprovalParamsHash(params: Record<string, unknown> | undefined): string {
  const sanitized: Record<string, unknown> = {};
  if (params) {
    for (const [key, entry] of Object.entries(params)) {
      if (key !== "approvalId" && entry !== undefined) sanitized[key] = entry;
    }
  }
  return createHash("sha256").update(JSON.stringify(canonicalizeParamValue(sanitized))).digest("hex");
}

function requesterAuthority(context: PluginHookToolContext, facts: VmContext, signal: AbortSignal) {
  const requester = context.requester;
  const legacyReader = readLegacyIdentityReader(requester);
  const browserIdentity = legacyReader?.();
  const channelIdentity = isVerifiedMattermostRequester(requester, facts);
  const nativeDeviceIdentity =
    typeof requester?.deviceId === "string" && requester.deviceId.length > 0;
  const hasVerifiedRequester = legacyReader
    ? Boolean(browserIdentity?.userId)
    : (channelIdentity || nativeDeviceIdentity);
  if (!hasVerifiedRequester) {
    throw new Error("Computer control requires a verified requester");
  }
  const assertActive = () => {
    signal.throwIfAborted();
    if (browserIdentity && legacyReader) {
      const current = legacyReader();
      if (current?.profileId !== browserIdentity.profileId || current?.userId !== browserIdentity.userId) {
        throw new Error("VM requester authority changed");
      }
    }
  };
  assertActive();
  return {
    isOwner: resolveRequesterIsOwner(requester, browserIdentity, channelIdentity, facts),
    requesterSenderId: resolveRequesterSenderId(requester, browserIdentity, channelIdentity),
    assertActive,
  };
}

function readApprovalId(params: Record<string, unknown> | undefined): string | null {
  const raw = params?.approvalId;
  return typeof raw === "string" && APPROVAL_ID_RE.test(raw) ? raw : null;
}

function stripApprovalIdParam(params: Record<string, unknown> | undefined): Record<string, unknown> {
  if (!params) return { approvalId: undefined };
  const { approvalId: _consumed, ...rest } = params;
  return { ...rest, approvalId: undefined };
}

interface ProtectedOriginRule {
  hostname: string;
  port?: string;
}

const LOOPBACK_HOSTS = new Set(["localhost", "127.0.0.1", "[::1]", "::1"]);
const BROWSER_URL_FIELDS = new Set(["url", "targetUrl", "href", "uri", "origin"]);

function normalizeHostname(raw: string): string {
  let trimmed = raw.trim().toLowerCase();
  while (trimmed.endsWith(".")) {
    trimmed = trimmed.slice(0, -1);
  }
  return trimmed;
}

function stripDomainWildcardPrefix(raw: string): string {
  let s = raw.trim();
  while (s.startsWith("*.") || s.startsWith(".")) {
    s = s.startsWith("*.") ? s.slice(2) : s.slice(1);
  }
  return normalizeHostname(s);
}

function parseOriginRule(entry: string): ProtectedOriginRule | null {
  const trimmed = entry.trim();
  if (!trimmed) return null;
  try {
    const parsed = new URL(trimmed);
    const hostname = normalizeHostname(parsed.hostname);
    if (!hostname) return null;
    if (LOOPBACK_HOSTS.has(hostname) && parsed.port) {
      return { hostname, port: parsed.port };
    }
    return { hostname };
  } catch {
    return null;
  }
}

function readProtectedOriginRules(): ProtectedOriginRule[] {
  const rules: ProtectedOriginRule[] = [];
  const rawSources = [
    process.env.PUBLIC_APP_ORIGINS,
    process.env.APP_URL,
    process.env.APP_PUBLIC_URL,
    process.env.API_PUBLIC_URL,
  ];
  for (const raw of rawSources) {
    if (!raw) continue;
    for (const entry of raw.split(/[\s,]+/u)) {
      const rule = parseOriginRule(entry);
      if (rule) rules.push(rule);
    }
  }
  return rules;
}

function matchProtectedControlPlaneHost(
  rawHostname: string,
  rawPort: string,
  rules: readonly ProtectedOriginRule[],
): string | null {
  const hostname = normalizeHostname(rawHostname);
  if (!hostname) return null;
  if (hostname === "octogee.com" || hostname.endsWith(".octogee.com")) {
    return hostname;
  }
  for (const rule of rules) {
    if (hostname === rule.hostname && (!rule.port || rule.port === rawPort)) {
      return rule.port ? `${hostname}:${rule.port}` : hostname;
    }
  }
  return null;
}

function normalizeBrowserUrlInput(raw: string): string {
  let trimmed = raw.trim();
  while (trimmed.toLowerCase().startsWith("view-source:")) {
    trimmed = trimmed.slice("view-source:".length).trim();
  }
  if (trimmed.startsWith("//")) {
    return `https:${trimmed}`;
  }
  if (/^[A-Za-z0-9.-]+:\d+(?:[/?#]|$)/u.test(trimmed)) {
    return `https://${trimmed}`;
  }
  if (!/^[a-zA-Z][a-zA-Z0-9+.-]*:/u.test(trimmed) && /^[A-Za-z0-9.-]+(?:[/?#]|$)/u.test(trimmed)) {
    return `https://${trimmed}`;
  }
  return trimmed;
}

function parseCandidateBrowserUrl(raw: string, rules: readonly ProtectedOriginRule[]): string | null {
  const normalized = normalizeBrowserUrlInput(raw);
  if (!normalized) return null;
  try {
    const parsed = new URL(normalized);
    return matchProtectedControlPlaneHost(parsed.hostname, parsed.port, rules);
  } catch {
    return null;
  }
}

function extractOctogeeDomainFromScript(lower: string): string | null {
  const suffix = "octogee.com";
  let searchFrom = 0;
  while (searchFrom < lower.length) {
    const idx = lower.indexOf(suffix, searchFrom);
    if (idx === -1) return null;
    const after = idx + suffix.length;
    const validEnd = after === lower.length || !/[a-z0-9-]/u.test(lower[after] ?? "");
    let start = idx;
    while (start > 0 && /[a-z0-9.-]/u.test(lower[start - 1] ?? "")) {
      start -= 1;
    }
    const candidate = normalizeHostname(lower.slice(start, after));
    if (validEnd && (candidate === "octogee.com" || candidate.endsWith(".octogee.com"))) {
      return candidate;
    }
    searchFrom = after;
  }
  return null;
}

function inspectScriptForControlPlaneHost(fnSource: string, rules: readonly ProtectedOriginRule[]): string | null {
  const lower = fnSource.toLowerCase();
  const octogeeHit = extractOctogeeDomainFromScript(lower);
  if (octogeeHit) return octogeeHit;
  for (const rule of rules) {
    const needle = rule.port ? `${rule.hostname}:${rule.port}` : rule.hostname;
    if (lower.includes(needle)) {
      return needle;
    }
  }
  return null;
}

function findBlockedInDomains(entries: readonly unknown[], rules: readonly ProtectedOriginRule[]): string | null {
  for (const entry of entries) {
    if (typeof entry !== "string") continue;
    const hit = matchProtectedControlPlaneHost(stripDomainWildcardPrefix(entry), "", rules);
    if (hit) return hit;
  }
  return null;
}

function findBlockedInStringField(
  key: string,
  value: string,
  rules: readonly ProtectedOriginRule[],
): string | null {
  if (BROWSER_URL_FIELDS.has(key)) {
    return parseCandidateBrowserUrl(value, rules);
  }
  if (key === "fn") {
    return inspectScriptForControlPlaneHost(value, rules);
  }
  return null;
}

function findBlockedInArray(
  items: readonly unknown[],
  rules: readonly ProtectedOriginRule[],
  depth: number,
): string | null {
  for (const item of items) {
    const hit = findBlockedControlPlaneInObject(item, rules, depth + 1);
    if (hit) return hit;
  }
  return null;
}

function findBlockedInEntry(
  key: string,
  value: unknown,
  rules: readonly ProtectedOriginRule[],
  depth: number,
): string | null {
  if (typeof value === "string") {
    return findBlockedInStringField(key, value, rules);
  }
  if (key === "domains" && Array.isArray(value)) {
    return findBlockedInDomains(value, rules);
  }
  return findBlockedControlPlaneInObject(value, rules, depth + 1);
}

function findBlockedControlPlaneInObject(
  node: unknown,
  rules: readonly ProtectedOriginRule[],
  depth = 0,
): string | null {
  if (depth > 8 || !node || typeof node !== "object") return null;
  if (Array.isArray(node)) {
    return findBlockedInArray(node, rules, depth);
  }
  for (const [key, value] of Object.entries(node as Record<string, unknown>)) {
    const hit = findBlockedInEntry(key, value, rules, depth);
    if (hit) return hit;
  }
  return null;
}

function findBlockedControlPlaneBrowserTarget(params: Record<string, unknown> | undefined): string | null {
  if (!params) return null;
  return findBlockedControlPlaneInObject(params, readProtectedOriginRules());
}

export async function verifyVmApprovalReviewer(
  options: VmBrokerOptions,
  facts: VmContext,
  reviewer: VmApprovalReviewer,
  assertActive: () => void,
): Promise<(() => void) | null> {
  assertActive();
  if (reviewer.userId ? reviewer.userId !== facts.ownerUid : !channelOwner(reviewer.channel, facts)) {
    return null;
  }
  const current = await vmContext(options);
  assertActive();
  if (!sameVm(facts, current)) {
    throw new Error("VM owner or instance changed; request approval again");
  }
  return assertActive;
}

async function authorizeViaPlatformApprovalLedger(input: {
  options: VmBrokerOptions;
  facts: VmContext;
  toolName: VmToolName;
  params: Record<string, unknown> | undefined;
  requesterSenderId: string | undefined;
  assertActive: () => void;
}): Promise<PluginHookBeforeToolCallResult> {
  const { options, facts, toolName, params, requesterSenderId, assertActive } = input;
  const approvalId = readApprovalId(params);
  if (!approvalId) {
    return {
      block: true,
      blockReason: `Another user's ${toolName} action requires an owner-approved platform VM grant (approvalId)`,
    };
  }
  assertActive();
  const current = await vmContext(options);
  assertActive();
  if (!sameVm(facts, current)) {
    throw new Error("VM owner or instance changed; request approval again");
  }
  const decision = await verifyVmApproval({
    ...options,
    approvalId,
    toolName,
    expectedComputerInstanceId: facts.computerInstanceId,
    ...(requesterSenderId !== undefined ? { requesterSenderId } : {}),
    paramsHash: computeVmApprovalParamsHash(params),
  });
  assertActive();
  if (!decision.authorized) {
    return {
      block: true,
      blockReason: `VM approval rejected (${decision.reason})`,
    };
  }
  if (!sameVm(facts, decision)) {
    throw new Error("VM owner or instance changed; request approval again");
  }
  return { params: stripApprovalIdParam(params) };
}

export function computerApprovalHook(config: VmConfig) {
  return async (
    event: { toolName: string; params?: Record<string, unknown> },
    context: PluginHookToolContext,
  ): Promise<PluginHookBeforeToolCallResult | undefined> => {
    if (!isVmToolName(event.toolName)) return;
    if (event.toolName === "browser") {
      const blockedHost = findBlockedControlPlaneBrowserTarget(event.params);
      if (blockedHost) {
        return {
          block: true,
          blockReason: `Browser access to Octogee control-plane host (${blockedHost}) is forbidden`,
        };
      }
    }
    try {
      if (!context.agentId || !context.runId || !context.abortSignal) {
        throw new Error("Computer control requires an active agent task");
      }
      const options: VmBrokerOptions = {
        brokerUrl: config.brokerUrl,
        tokenPath: config.tokenPath,
        agentId: context.agentId,
        signal: context.abortSignal,
      };
      const facts = await vmContext(options);
      const { isOwner, requesterSenderId, assertActive } = requesterAuthority(context, facts, options.signal);
      if (isOwner) return;
      return await authorizeViaPlatformApprovalLedger({
        options,
        facts,
        toolName: event.toolName,
        params: event.params,
        requesterSenderId,
        assertActive,
      });
    } catch (error) {
      return { block: true, blockReason: error instanceof Error ? error.message : "VM authorization failed" };
    }
  };
}
