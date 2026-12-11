import { brokerRequestLimit } from "../middleware/broker-request-limit.js";
import { Router, type Request, type Response } from "express";
import {
  MODEL_CREDENTIAL_STATIC_PROVIDER_IDS,
  modelCredentialOAuthEntryBySubscriptionProvider,
  resolveUserByosubCredentialRefs,
} from "@octogee/shared/types/model-credentials";
import { parseAgentId } from "@octogee/shared/types/identity";

import { readSecret, addSecretVersionKeepingLatest, type SubscriptionSecretVersionResult } from "@octogee/core/secret-store";
import { isSafeAgentId } from "@octogee/core/byosub-restore";
import { parseGooglePlanCredentialObject } from "@octogee/core/model-credential-materializer";
import { validateGooglePlanCredential } from "@octogee/core/model-credentials/byosub";
import { readGatewayAuthorizationInStore } from "@octogee/core/gateway-live-release";
import type { UserAccount, UserAccountReader } from "@octogee/core/user-account";
import type {
  ModelCredentialRecord,
  PlatformUserRecord,
  PlatformStateRepositories,
  PlatformStateStore,
  UserRepositories,
} from "@octogee/core/platform-state";
import { readSubscriptionIntegration } from "@octogee/core/model-credential-records";
import { userEntitlements } from "@octogee/shared/types/user-entitlements";
import {
  MODEL_BROKER_USAGE_WINDOW_MS,
  MODEL_BROKER_WEEK_WINDOW_MS,
  usageWindowStartMs,
  weekWindowStartMs,
} from "@octogee/shared/types/model-broker-usage";
import {
  createModelBrokerTokenStore,
  type ModelBrokerProvider,
  type ModelBrokerTokenPurpose,
} from "@octogee/core/model-broker/tokens";
import {
  envDefaultModelBrokerLimits,
  resolveOwnerModelBrokerGrant,
  type OwnerModelBrokerGrant,
} from "@octogee/core/model-broker/limits";
import { resolveFundedBudgetCap } from "@octogee/core/model-broker/budget";
import { operatorRailRegistry, type ModelBrokerRailRegistry } from "@octogee/core/model-broker/rails";
import { readOwnerSpendStanding, type OwnerSpendStanding } from "@octogee/core/model-broker/owner-spend-standing";
import {
  agentModelTokenIssueKey,
  createAgentModelTokenIssueCoordinator,
} from "../lib/agent-model-token-issue-coordinator.js";
import { findRunningOutboundMigrationUserByAgentId } from "../lib/agent-model-token-migration-admission.js";
import { userAllowsInteractiveAccess, requireUserAccount } from "@octogee/core/assigned-user";
import {
  configuredUserSlugCredentialBootstrapAllowed,
  findAssignedOrInboundMigratingOrConfiguredUserByAgentId,
  findAssignedUserByAgentId,
} from "./fleet-broker/index.js";
import {
  createOwnerWorkspaceTurnVerifier,
  createAgentSupportTurnVerifier,
  type OwnerWorkspaceTurnVerifier,
} from "../lib/openclaw-owner-turn.js";
import { NO_BROKER_RECORDS, type BrokerRecords } from "../lib/broker-records.js";
import type { ModelBrokerUsageLedger } from "@octogee/core/model-broker/usage";
import type { FlowGatewayReader } from "../middleware/tenant-enforcement.js";
import type { HostedModelGrants } from "../lib/hosted-model-broker.js";
import { logger } from "@octogee/core/http/logging";

export function subscriptionFlowGatewayReader(users: Pick<UserRepositories, "subscriptionFlows">): FlowGatewayReader {
  return async (flowId) => (await users.subscriptionFlows.get(flowId))?.gatewayId ?? null;
}

type GatewayBinding = Extract<
  Express.Request["boundTenant"],
  { kind: "gateway" }
>;

const FORBIDDEN = { error: "forbidden" } as const;
const VALID_AGENT_ID_REQUIRED = { error: "valid agentId required" } as const;
const UNSUPPORTED_PROVIDER = { error: "unsupported provider" } as const;
const UNSUPPORTED_PURPOSE = { error: "unsupported token purpose" } as const;
export const BYOK_API_KEY_PROVIDER_IDS = [
  ...MODEL_CREDENTIAL_STATIC_PROVIDER_IDS,
];
const BYOK_API_KEY_RE =
  /^byok-(?<body>[a-z0-9][a-z0-9-]{0,128})(?:\/(?<version>[a-zA-Z0-9-]{1,32}))?$/;
const SLUG_RE = /^[a-z0-9][a-z0-9-]{0,62}$/;
const BYOK_API_KEY_PROVIDER_SUFFIXES = BYOK_API_KEY_PROVIDER_IDS.map(
  (provider) => ({ provider, suffix: `-${provider}` }),
).sort((a, b) => b.suffix.length - a.suffix.length);

function parseByokApiKeyId(
  id: string,
): { slug: string; provider: string; version?: string } | null {
  const m = id.match(BYOK_API_KEY_RE);
  const body = m?.groups?.body;
  if (!body) return null;
  const match = BYOK_API_KEY_PROVIDER_SUFFIXES.find(({ suffix }) =>
    body.endsWith(suffix),
  );
  if (!match) return null;
  const slug = body.slice(0, -match.suffix.length);
  if (!SLUG_RE.test(slug)) return null;
  return {
    slug,
    provider: match.provider,
    ...(m.groups?.version ? { version: m.groups.version } : {}),
  };
}

const AGENT_MODEL_TOKEN_TTL_SECONDS = 24 * 60 * 60;
const OUTBOUND_MIGRATION_AGENT_MODEL_TOKEN_TTL_SECONDS = 5 * 60;
const AGENT_EMBEDDING_REQUESTS_PER_MINUTE = 60;

// Mirrors platform-api/src/routes/byosub.ts: a byosub OAuth flow is short-lived.
const BYOSUB_FLOW_TTL_MS = 60 * 60 * 1000;
// flowId is a crypto.randomUUID() minted in-pod (claude-sso/device-auth managers);
// pin a path-safe shape so it cannot steer the subscription flow id elsewhere.
const SAFE_FLOW_ID_RE = /^[A-Za-z0-9_-]{8,128}$/;

function boundGateway(req: Request, res: Response): GatewayBinding | null {
  const bound = req.boundTenant;
  if (!bound || bound.kind !== "gateway") {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  const claimed = (req.body as { gatewayId?: unknown } | undefined)?.gatewayId;
  if (
    typeof claimed === "string" &&
    claimed.length > 0 &&
    claimed !== bound.gatewayId
  ) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  return bound;
}

function warnSkippedUserByosubProviders(input: {
  gatewayId: string;
  agentId: string;
  uid: string;
  skipped: string[];
}): void {
  if (input.skipped.length === 0) return;
  logger.warn("[byok-broker] skipped malformed user byosub provider", { input });
}


function ownerSlug(userRecord: Pick<PlatformUserRecord, "slug">): string | null {
  return userRecord.slug !== null && SLUG_RE.test(userRecord.slug) ? userRecord.slug : null;
}

function requestedModelProvider(value: unknown): ModelBrokerProvider | null {
  if (value === undefined || value === null || value === "") return "anthropic";
  return value === "anthropic" || value === "vertex" || value === "openrouter" || value === "openai" || value === "meta"
    ? value
    : null;
}

function requestedTokenPurpose(value: unknown): ModelBrokerTokenPurpose | null {
  if (value === undefined || value === null || value === "") return "model";
  return value === "model" || value === "embeddings" ? value : null;
}


export type AgentCredentialPath =
  "platform_broker" | "byok_api_key" | "byosub" | "byosub_suppressed_customer";

function credentialPathFor(
  credential: ModelCredentialRecord | null,
  gatewayClass: string,
): { path: AgentCredentialPath; provider: string | null } {
  if (gatewayClass === "shared") return { path: "platform_broker", provider: null };
  if (credential?.active !== true) return { path: "platform_broker", provider: null };
  const provider = credential.provider;
  if (credential.mode !== "oauth") return { path: "byok_api_key", provider };
  return gatewayClass === "isolated"
    ? { path: "byosub", provider }
    : { path: "byosub_suppressed_customer", provider };
}

interface UsageReaders {
  store: PlatformStateRepositories;
  accounts: UserAccountReader;
  usage: ModelBrokerUsageLedger;
  rails: ModelBrokerRailRegistry;
  hostedModelGrants?: HostedModelGrants;
}

function legacyMeterFields(standing: OwnerSpendStanding, nowMs: number) {
  const weekResetAt = new Date(weekWindowStartMs(nowMs) + MODEL_BROKER_WEEK_WINDOW_MS).toISOString();
  const nextRefillAt = new Date(usageWindowStartMs(nowMs) + MODEL_BROKER_USAGE_WINDOW_MS).toISOString();
  const { meter } = standing;
  if (meter.kind === "spend_windows") {
    return {
      week: { percentUsed: meter.week.percentUsed, resetAt: meter.week.resetsAt },
      window: { percentUsed: meter.window.percentUsed, nextRefillAt: meter.window.resetsAt },
    };
  }
  if (meter.kind === "funded_budget") {
    return {
      week: { percentUsed: meter.percentUsed, resetAt: meter.endsAt },
      window: { percentUsed: meter.percentUsed, nextRefillAt: meter.nextIncreaseAt ?? meter.endsAt },
    };
  }
  return {
    week: { percentUsed: 0, resetAt: weekResetAt },
    window: { percentUsed: 0, nextRefillAt },
  };
}

async function agentUsageStatusPayload(
  { store, usage, rails, hostedModelGrants }: UsageReaders,
  gatewayId: string,
  assigned: { uid: string; account: UserAccount | null },
  nowMs: number,
) {
  const [authorization, ownerCredential] = await Promise.all([
    readGatewayAuthorizationInStore(store, gatewayId),
    store.users.modelCredentials.get(assigned.uid),
  ]);
  if (!authorization) {
    throw new Error(
      `durable root config unavailable for gateways/${gatewayId}`,
    );
  }
  const credential = credentialPathFor(ownerCredential, authorization.config.gatewayClass);
  const grant = await hostedModelGrants?.resolve({ gatewayId, ownerUid: assigned.uid, now: nowMs });
  const planInputs = assigned.account?.planInputs ?? {};
  const spend = await readOwnerSpendStanding({
    rails,
    usage,
    ownerUid: assigned.uid,
    gatewayId,
    grant,
    planInputs,
    modelAccess: userEntitlements().policy(planInputs, new Date(nowMs)).modelAccess,
    onOwnerCredential: credential.path === "byok_api_key" || credential.path === "byosub",
    now: nowMs,
  });
  const legacy = legacyMeterFields(spend, nowMs);

  const payload = {
    ...userEntitlements().productProjection?.agentUsageStatus(planInputs, new Date(nowMs)),
    gatewayClass: authorization.config.gatewayClass,
    week: legacy.week,
    window: { ...legacy.window, ...spend.throttle },
    credits: spend.balanceUsd === null ? null : { balanceUsd: spend.balanceUsd },
    credential,
    spend,
  };
  return { payload, grant };
}

function agentModelTokenSecretName(input: {
  gatewayId: string;
  ownerUid: string;
  provider: ModelBrokerProvider;
  purpose: ModelBrokerTokenPurpose;
}): string {
  if (input.purpose === "embeddings") {
    return `agent-embedding-token-openai-${input.gatewayId}-${input.ownerUid}`;
  }
  const prefix =
    input.provider === "anthropic"
      ? "agent-model-token"
      : `agent-model-token-${input.provider}`;
  return `${prefix}-${input.gatewayId}-${input.ownerUid}`;
}

async function apiKeyCredentialAllowed(
  store: PlatformStateRepositories,
  bound: GatewayBinding,
  slug: string,
): Promise<boolean> {
  const roster = await store.users.records.listByGateway(bound.gatewayId);
  const assigned = roster.some((userRecord) => userRecord.slug === slug) ||
    await configuredUserSlugCredentialBootstrapAllowed(store, bound.gatewayId, bound.podName, slug);
  const authorization = await readGatewayAuthorizationInStore(store, bound.gatewayId);
  return assigned && authorization?.config.gatewayClass === "isolated";
}

async function handleApiKeyCredential(
  store: PlatformStateRepositories,
  readCredentialSecret: (name: string, version?: string) => Promise<string>,
  req: Request,
  res: Response,
): Promise<void> {
  const bound = boundGateway(req, res);
  if (!bound) return;

  const id = (req.body as { id?: unknown } | undefined)?.id;
  if (typeof id !== "string") {
    res.status(400).json({ error: "valid id required" });
    return;
  }
  const parsed = parseByokApiKeyId(id);
  if (!parsed) {
    res.status(400).json({ error: "malformed byok id" });
    return;
  }
  const { slug, provider, version } = parsed;
  if (!await apiKeyCredentialAllowed(store, bound, slug)) {
    res.status(403).json(FORBIDDEN);
    return;
  }

  const value = await readCredentialSecret(
    `byok-${slug}-${provider}`,
    version ?? "latest",
  );
  if (!await apiKeyCredentialAllowed(store, bound, slug)) {
    res.status(403).json(FORBIDDEN);
    return;
  }
  res.json({ value });
}

async function handleByosubCred(input: {
  store: PlatformStateRepositories;
  readCredentialSecret: (name: string, version?: string) => Promise<string>;
  gatewayId: string;
  podName: string | undefined;
  agentId: string;
  res: Response;
}): Promise<void> {
  const { store, readCredentialSecret, gatewayId, podName, agentId, res } = input;
  const authorization = await readGatewayAuthorizationInStore(store, gatewayId);
  if (authorization?.config.gatewayClass !== "isolated") {
    res.status(403).json(FORBIDDEN);
    return;
  }
  const assigned = await findAssignedOrInboundMigratingOrConfiguredUserByAgentId(
    store,
    gatewayId,
    podName,
    agentId,
  );
  if (!assigned) {
    res.status(403).json(FORBIDDEN);
    return;
  }
  const parsed = resolveUserByosubCredentialRefs(assigned.uid, await readSubscriptionIntegration(store.users, assigned.uid));
  if (parsed.refs.length === 0) {
    warnSkippedUserByosubProviders({ gatewayId, agentId, uid: assigned.uid, skipped: parsed.skipped });
    res.status(parsed.skipped.length > 0 ? 500 : 404).json({
      error: parsed.skipped.length > 0 ? "malformed user byosub integration" : "not_found",
    });
    return;
  }
  const credentials = [];
  for (const { provider, secretName } of parsed.refs) {
    credentials.push({ provider, secretName, credential: await readCredentialSecret(secretName) });
  }
  warnSkippedUserByosubProviders({ gatewayId, agentId, uid: assigned.uid, skipped: parsed.skipped });
  res.json({ credentials, ...(parsed.skipped.length > 0 ? { skipped: parsed.skipped } : {}) });
}

const CODEX_CREDENTIAL_MAX_BYTES = 64 * 1024;

function codexLastRefreshMs(credential: string): number | null {
  try {
    const raw = (JSON.parse(credential) as { last_refresh?: unknown } | null)?.last_refresh;
    if (typeof raw !== "string") return null;
    const ms = Date.parse(raw);
    return Number.isFinite(ms) ? ms : null;
  } catch {
    return null;
  }
}

// A replacement pod can restore version N, then push it after the original pod
// already synced N+1. codex stamps last_refresh on every rotation, so an
// incoming payload refreshed no later than the stored one is dropped.
async function storedCodexCredentialIsNewer(
  readCredentialSecret: (name: string, version?: string) => Promise<string>,
  secretName: string,
  incoming: string,
): Promise<boolean> {
  const incomingMs = codexLastRefreshMs(incoming);
  if (incomingMs === null) return false;
  let stored: string;
  try {
    stored = await readCredentialSecret(secretName);
  } catch {
    return false;
  }
  const storedMs = codexLastRefreshMs(stored);
  return storedMs !== null && storedMs >= incomingMs;
}

function isCodexAuthJson(credential: unknown): credential is string {
  if (typeof credential !== "string" || credential.length === 0 || credential.length > CODEX_CREDENTIAL_MAX_BYTES) {
    return false;
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(credential);
  } catch {
    return false;
  }
  const tokens = (parsed as { tokens?: unknown } | null)?.tokens as
    | { access_token?: unknown; refresh_token?: unknown }
    | undefined;
  return typeof tokens?.access_token === "string" && tokens.access_token.length > 0 &&
    typeof tokens.refresh_token === "string" && tokens.refresh_token.length > 0;
}

function isGooglePlanCredentialJson(credential: unknown): credential is string {
  if (typeof credential !== "string" || credential.length === 0 || credential.length > CODEX_CREDENTIAL_MAX_BYTES) {
    return false;
  }
  return validateGooglePlanCredential(credential).ok;
}

async function storedGoogleCredentialIsCurrentOrNewer(
  readCredentialSecret: (name: string, version?: string) => Promise<string>,
  secretName: string,
  incomingJson: string,
): Promise<boolean> {
  let incoming: ReturnType<typeof parseGooglePlanCredentialObject>;
  try {
    incoming = parseGooglePlanCredentialObject(JSON.parse(incomingJson));
  } catch {
    return false;
  }
  let storedRaw: string;
  try {
    storedRaw = await readCredentialSecret(secretName);
  } catch {
    return false;
  }
  try {
    const stored = parseGooglePlanCredentialObject(JSON.parse(storedRaw));
    if (stored.expires > incoming.expires) return true;
    return (
      stored.expires === incoming.expires &&
      stored.access === incoming.access &&
      stored.refresh === incoming.refresh &&
      (stored.dpop?.nonce ?? null) === (incoming.dpop?.nonce ?? null)
    );
  } catch {
    return false;
  }
}

function parseSyncbackInput(body: {
  agentId?: unknown;
  provider?: unknown;
  credential?: unknown;
}):
  | { ok: true; agentId: string; provider: "openai" | "google"; credential: string }
  | { ok: false; body: Record<string, unknown> } {
  if (typeof body.agentId !== "string" || !isSafeAgentId(body.agentId)) {
    return { ok: false, body: VALID_AGENT_ID_REQUIRED };
  }
  if (body.provider !== "openai" && body.provider !== "google") {
    return { ok: false, body: { error: "only openai and google subscription credentials rotate" } };
  }
  if (body.provider === "openai" && !isCodexAuthJson(body.credential)) {
    return { ok: false, body: { error: "credential must be a codex auth.json with access and refresh tokens" } };
  }
  if (body.provider === "google" && !isGooglePlanCredentialJson(body.credential)) {
    return { ok: false, body: { error: "credential must be a Google AI Plan OAuth credential JSON" } };
  }
  return {
    ok: true,
    agentId: body.agentId,
    provider: body.provider,
    credential: body.credential as string,
  };
}

async function handleByosubCredSyncback(input: {
  store: PlatformStateRepositories;
  readCredentialSecret: (name: string, version?: string) => Promise<string>;
  writeByosubCredential: (name: string, value: string) => Promise<SubscriptionSecretVersionResult>;
  gatewayId: string;
  podName: string | undefined;
  body: { agentId?: unknown; provider?: unknown; credential?: unknown };
  res: Response;
}): Promise<void> {
  const { store, readCredentialSecret, writeByosubCredential, gatewayId, podName, body, res } = input;
  const parsed = parseSyncbackInput(body);
  if (!parsed.ok) {
    res.status(400).json(parsed.body);
    return;
  }
  const authorization = await readGatewayAuthorizationInStore(store, gatewayId);
  if (authorization?.config.gatewayClass !== "isolated") {
    res.status(403).json(FORBIDDEN);
    return;
  }
  const assigned = await findAssignedOrInboundMigratingOrConfiguredUserByAgentId(
    store,
    gatewayId,
    podName,
    parsed.agentId,
  );
  if (!assigned) {
    res.status(403).json(FORBIDDEN);
    return;
  }
  const ref = resolveUserByosubCredentialRefs(assigned.uid, await readSubscriptionIntegration(store.users, assigned.uid)).refs
    .find((candidate) => candidate.provider === parsed.provider);
  if (!ref) {
    res.status(404).json({ error: "not_found" });
    return;
  }
  const skipStaleWrite =
    parsed.provider === "google"
      ? await storedGoogleCredentialIsCurrentOrNewer(readCredentialSecret, ref.secretName, parsed.credential)
      : await storedCodexCredentialIsNewer(readCredentialSecret, ref.secretName, parsed.credential);
  if (skipStaleWrite) {
    res.json({ changed: false, destroyed: 0 });
    return;
  }
  const result = await writeByosubCredential(ref.secretName, parsed.credential);
  if (!result.ok) {
    res.status(404).json({ error: "not_found" });
    return;
  }
  res.json({ changed: result.changed, destroyed: result.destroyed });
}

function registerCredentialMaterializationRoutes(
  router: Router,
  store: PlatformStateRepositories,
  readCredentialSecret: (name: string, version?: string) => Promise<string>,
  writeByosubCredential: (name: string, value: string) => Promise<SubscriptionSecretVersionResult>,
) {
  router.post("/byosub-cred-syncback", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    await handleByosubCredSyncback({
      store,
      readCredentialSecret,
      writeByosubCredential,
      gatewayId: bound.gatewayId,
      podName: bound.podName,
      body: (req.body ?? {}) as { agentId?: unknown; provider?: unknown; credential?: unknown },
      res,
    });
  });
  router.post("/byosub-cred", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const agentId = (req.body as { agentId?: unknown } | undefined)?.agentId;
    if (typeof agentId !== "string" || !isSafeAgentId(agentId)) {
      res.status(400).json(VALID_AGENT_ID_REQUIRED);
      return;
    }
    await handleByosubCred({
      store,
      readCredentialSecret,
      gatewayId: bound.gatewayId,
      podName: bound.podName,
      agentId,
      res,
    });
  });
  router.post("/api-key", async (req, res) => {
    await handleApiKeyCredential(store, readCredentialSecret, req, res);
  });
}

async function usageAccount(readers: UsageReaders, uid: string): Promise<UserAccount | null> {
  return readers.hostedModelGrants ? null : requireUserAccount(readers.accounts, uid);
}

function registerAgentUsageStatusRoute(
  router: Router,
  readers: UsageReaders,
  now: () => number,
  verifyOwnerWorkspaceTurn: OwnerWorkspaceTurnVerifier,
) {
  router.post("/agent-usage-status", brokerRequestLimit(3600), async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const agentId = (req.body as { agentId?: unknown } | undefined)?.agentId;
    if (typeof agentId !== "string" || !isSafeAgentId(agentId)) {
      res.status(400).json(VALID_AGENT_ID_REQUIRED);
      return;
    }
    if (parseAgentId(agentId).kind !== "coach") {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const assigned =
      await findAssignedOrInboundMigratingOrConfiguredUserByAgentId(
        readers.store,
        bound.gatewayId,
        bound.podName,
        agentId,
      );
    if (!assigned) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    try {
      if (!(await verifyOwnerWorkspaceTurn({
        req,
        gatewayId: bound.gatewayId,
        agentId,
        ownerUid: assigned.uid,
        owner: assigned,
      }))) {
        logger.warn("[byok-broker] rejected unverified owner status turn", {
          gatewayId: bound.gatewayId,
          agentId,
        });
        res.status(403).json(FORBIDDEN);
        return;
      }
    } catch (error) {
      logger.error("[byok-broker] owner status turn verification failed", {
        gatewayId: bound.gatewayId,
        agentId,
        error,
      });
      res.status(403).json(FORBIDDEN);
      return;
    }
    try {
      const { payload } = await agentUsageStatusPayload(
        readers,
        bound.gatewayId,
        { uid: assigned.uid, account: await usageAccount(readers, assigned.uid) },
        now(),
      );
      res.json(payload);
    } catch (error) {
      if (!readers.hostedModelGrants) throw error;
      logger.warn("[byok-broker] hosted agent usage unavailable", { gatewayId: bound.gatewayId, error });
      res.status(503).json({ error: "agent usage unavailable" });
    }
  });
}

async function fundedBudgetInspectionFields(
  readers: Pick<UsageReaders, "usage" | "rails">,
  assigned: { uid: string; account: UserAccount | null },
  nowMs: number,
  grant?: OwnerModelBrokerGrant,
): Promise<Record<string, unknown>> {
  const budget = grant
    ? grant.fundedBudget
    : readers.rails.resolveOwnerProfile({ ...assigned.account?.planInputs }, assigned.uid, nowMs)?.fundedBudget;
  if (!budget) return readers.rails.budgetInspection(null, null);
  const ledger = await readers.usage.readFundedBudgetLedger(budget);
  if (!ledger) throw new Error("funded budget accounting unavailable");
  const effective = grant ? { ...budget, ...resolveFundedBudgetCap(budget, nowMs) } : budget;
  return readers.rails.budgetInspection(effective, ledger);
}

async function privateBrokerInspectionPayload(
  readers: UsageReaders,
  gatewayId: string,
  assigned: { uid: string; account: UserAccount | null },
  agentId: string,
  nowMs: number,
): Promise<Record<string, unknown>> {
  const { payload: status, grant } = await agentUsageStatusPayload(readers, gatewayId, assigned, nowMs);
  const budgetFields = await fundedBudgetInspectionFields(readers, assigned, nowMs, grant);
  return { schemaVersion: 1, agentId, ...status, observedAt: new Date(nowMs).toISOString(), ...budgetFields,
    periods: {
      burst: { kind: "fixed", durationMs: MODEL_BROKER_USAGE_WINDOW_MS, startsAt: new Date(usageWindowStartMs(nowMs)).toISOString(),
        resetAt: new Date(usageWindowStartMs(nowMs) + MODEL_BROKER_USAGE_WINDOW_MS).toISOString() },
      week: { kind: "fixed", durationMs: MODEL_BROKER_WEEK_WINDOW_MS, startsAt: new Date(weekWindowStartMs(nowMs)).toISOString(),
        resetAt: new Date(weekWindowStartMs(nowMs) + MODEL_BROKER_WEEK_WINDOW_MS).toISOString() },
    } };
}

function registerPrivateBrokerInspection(
  router: Router,
  readers: UsageReaders,
  now: () => number,
): void {
  const { store } = readers;
  const verifyCanonicalOwner = createAgentSupportTurnVerifier(store);
  router.post("/broker-inspect", brokerRequestLimit(3600), async (req, res) => {
    res.setHeader("cache-control", "no-store");
    const bound = boundGateway(req, res);
    if (!bound) return;
    const { agentId, requesterUid } = req.body ?? {};
    if (Object.keys(req.body ?? {}).length !== 2 || typeof agentId !== "string" || !isSafeAgentId(agentId) ||
        typeof requesterUid !== "string" || requesterUid.length === 0 || requesterUid.length > 128) {
      res.status(400).json({ error: "valid agentId and attested requester required" });
      return;
    }
    const authorize = async () => {
      const assigned = await findAssignedOrInboundMigratingOrConfiguredUserByAgentId(store, bound.gatewayId, bound.podName, agentId);
      if (!assigned || assigned.uid !== requesterUid || bound.ownerUid !== undefined && bound.ownerUid !== assigned.uid ||
          !userAllowsInteractiveAccess(assigned) ||
          !await verifyCanonicalOwner({ req, gatewayId: bound.gatewayId, agentId, ownerUid: assigned.uid, owner: assigned })) return null;
      return assigned;
    };
    try {
      const assigned = await authorize();
      if (!assigned) { res.status(403).json(FORBIDDEN); return; }
      const payload = await privateBrokerInspectionPayload(
        readers,
        bound.gatewayId,
        { uid: assigned.uid, account: await usageAccount(readers, assigned.uid) },
        agentId,
        now(),
      );
      if (!await authorize()) { res.status(403).json(FORBIDDEN); return; }
      res.json(payload);
    } catch {
      logger.warn("[byok-broker] private broker inspection unavailable");
      res.status(503).json({ error: "broker inspection unavailable" });
    }
  });
}

function registerByosubUserRoute(router: Router, store: PlatformStateRepositories): void {
  router.post("/byosub-user", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const uid = (req.body as { uid?: unknown } | undefined)?.uid;
    if (typeof uid !== "string" || uid.length === 0 || uid.length > 128) {
      res.status(400).json({ error: "valid uid required" });
      return;
    }
    const userRecord = await store.users.records.get(uid);
    const slug = userRecord ? ownerSlug(userRecord) : null;
    if (
      !userRecord ||
      !userAllowsInteractiveAccess(userRecord) ||
      !slug ||
      userRecord.gateway?.gatewayId !== bound.gatewayId
    ) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    const refs = resolveUserByosubCredentialRefs(uid, await readSubscriptionIntegration(store.users, uid)).refs;
    let refProvider: "openai" | "anthropic" | "google" | null = null;
    if (refs.some((ref) => ref.provider === "openai")) refProvider = "openai";
    else if (refs.some((ref) => ref.provider === "anthropic")) refProvider = "anthropic";
    else if (refs.some((ref) => ref.provider === "google")) refProvider = "google";
    res.json({ user: { uid, slug, gatewayId: bound.gatewayId, refProvider } });
  });
}

function agentModelTokenPointerKey(input: {
  gatewayId: string;
  ownerUid: string;
  provider: ModelBrokerProvider;
  purpose: ModelBrokerTokenPurpose;
}): string {
  return `agent-model-token:${input.gatewayId}:${input.ownerUid}:${input.provider}:${input.purpose}`;
}

function parseAgentModelTokenBody(req: Request, res: Response): {
  agentId: string;
  provider: ModelBrokerProvider;
  purpose: ModelBrokerTokenPurpose;
} | null {
  const body = req.body as { agentId?: unknown; provider?: unknown; purpose?: unknown } | undefined;
  if (typeof body?.agentId !== "string" || !isSafeAgentId(body.agentId)) {
    res.status(400).json(VALID_AGENT_ID_REQUIRED);
    return null;
  }
  const provider = requestedModelProvider(body.provider);
  if (!provider) {
    res.status(400).json(UNSUPPORTED_PROVIDER);
    return null;
  }
  const purpose = requestedTokenPurpose(body.purpose);
  if (!purpose || (purpose === "embeddings" && provider !== "openai")) {
    res.status(400).json(UNSUPPORTED_PURPOSE);
    return null;
  }
  return { agentId: body.agentId, provider, purpose };
}

function registerAgentModelTokenRoute(
  router: Router,
  store: PlatformStateStore,
  { accounts, rails, hostedModelGrants }: Pick<UsageReaders, "accounts" | "rails" | "hostedModelGrants">,
  now: () => number,
): void {
  const coordinator = createAgentModelTokenIssueCoordinator({ now });
  const tokenStore = createModelBrokerTokenStore(store);
  const mintGrant: HostedModelGrants["mint"] = hostedModelGrants?.mint ?? ((input) =>
    resolveOwnerModelBrokerGrant({
      state: store,
      accounts,
      gatewayId: input.gatewayId,
      ownerUid: input.ownerUid ?? undefined,
      now: input.now,
      defaults: envDefaultModelBrokerLimits(),
      rails,
    }));
  router.post("/agent-model-token", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const parsed = parseAgentModelTokenBody(req, res);
    if (!parsed) return;
    const { agentId, provider, purpose } = parsed;

    const assignedPrimary = await findAssignedOrInboundMigratingOrConfiguredUserByAgentId(
      store,
      bound.gatewayId,
      bound.podName,
      agentId,
    );
    const assigned = assignedPrimary
      ?? await findRunningOutboundMigrationUserByAgentId(store, bound.gatewayId, agentId);
    if (!assigned || !userAllowsInteractiveAccess(assigned)) {
      logger.warn("[byok-broker] refused agent model token", {
        gatewayId: bound.gatewayId,
        agentId,
        provider,
        purpose,
        reason: assigned ? "account-not-interactive" : "agent-not-assigned",
        ...(assigned
          ? { uid: assigned.uid, accountLifecycleStatus: assigned.accountLifecycle?.status ?? null }
          : {}),
      });
      res.status(403).json(FORBIDDEN);
      return;
    }

    const issueKey = `${agentModelTokenIssueKey({
      gatewayId: bound.gatewayId,
      podName: bound.podName,
      agentId,
      provider,
      purpose,
    })}:${assignedPrimary ? "assigned" : "outbound"}:${assigned.gateway?.gatewayAssignedAt ?? ""}`;
    const ttlSeconds = assignedPrimary
      ? AGENT_MODEL_TOKEN_TTL_SECONDS
      : OUTBOUND_MIGRATION_AGENT_MODEL_TOKEN_TTL_SECONDS;
    const response = await coordinator.issue(issueKey, async () => {
      const currentNow = now();
      const grant =
        purpose === "embeddings"
          ? {
              limits: {
                spendWindowUsd: null,
                spendWeekUsd: null,
                requestsPerMinute: AGENT_EMBEDDING_REQUESTS_PER_MINUTE,
              },
              policy: { freeTier: false, houseFallback: true },
            }
          : await mintGrant({ gatewayId: bound.gatewayId, ownerUid: assigned.uid, now: currentNow });
      const issued = await tokenStore.issueToken({
        gatewayId: bound.gatewayId,
        ownerUid: assigned.uid,
        provider,
        purpose,
        secretName: agentModelTokenSecretName({
          gatewayId: bound.gatewayId,
          ownerUid: assigned.uid,
          provider,
          purpose,
        }),
        pointerKey: agentModelTokenPointerKey({
          gatewayId: bound.gatewayId,
          ownerUid: assigned.uid,
          provider,
          purpose,
        }),
        preservePreviousOnReissue: true,
        ttlSeconds,
        now: currentNow,
        limits: grant.limits,
        policy: grant.policy,
        trace: {
          source: "shared_agent_model_token",
          ownerSlug: ownerSlug(assigned),
          agentId,
        },
      });
      if (assigned.gateway?.gatewayId === bound.gatewayId) {
        await tokenStore.revokeOwnerGatewayTokens?.({
          ownerUid: assigned.uid,
          excludeGatewayId: bound.gatewayId,
          now: currentNow,
        });
      }
      if (typeof issued.record.expiresAt !== "number") {
        throw new Error("agent model token was issued without an expiry");
      }
      return {
        value: issued.token,
        expiresAt: issued.record.expiresAt,
        provider,
        purpose,
      };
    });
    res.json(response);
  });
}

export function createByokBrokerRoutes(opts: {
  store: PlatformStateStore;
  records?: BrokerRecords;
  now?: () => number;
  readSecret?: (name: string, version?: string) => Promise<string>;
  writeByosubCredential?: (name: string, value: string) => Promise<SubscriptionSecretVersionResult>;
  verifyOwnerWorkspaceTurn?: OwnerWorkspaceTurnVerifier;
  rails?: ModelBrokerRailRegistry;
  hostedModelGrants?: HostedModelGrants;
}): Router {
  const router = Router();
  const { store } = opts;
  const records = opts.records ?? NO_BROKER_RECORDS;
  const now = opts.now ?? Date.now;
  const readCredentialSecret = opts.readSecret ?? readSecret;
  const writeByosubCredential = opts.writeByosubCredential ?? addSecretVersionKeepingLatest;
  const rails = opts.rails ?? operatorRailRegistry();
  const readers: UsageReaders = { store, accounts: records.accounts, usage: records.usage, rails, hostedModelGrants: opts.hostedModelGrants };

  registerCredentialMaterializationRoutes(router, store, readCredentialSecret, writeByosubCredential);
  registerAgentModelTokenRoute(router, store, readers, now);
  registerPrivateBrokerInspection(router, readers, now);

  registerAgentUsageStatusRoute(
    router,
    readers,
    now,
    opts.verifyOwnerWorkspaceTurn ?? createOwnerWorkspaceTurnVerifier(store),
  );

  // Record a byosub OAuth flow's owner mapping for a agent assigned to
  // this gateway. The sidecar /connect handler starts the in-pod auth flow
  // locally (its OPENCLAW_GATEWAY_TOKEN matches the in-pod manager), then brokers
  // the flowId->owner mapping here because gateway pods do not reach the platform store. The
  // in-pod /capture callback later reads the flow to persist the captured
  // credential. Roster-scoped via findAssignedUserByAgentId — a gateway can only
  // record flows for a user assigned to it, and the owner uid is DERIVED from
  // the assignment, never trusted from the caller.
  router.post("/byosub-flow", brokerRequestLimit(600), async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;

    const body = (req.body || {}) as {
      flowId?: unknown;
      agentId?: unknown;
      provider?: unknown;
    };
    if (typeof body.agentId !== "string" || !isSafeAgentId(body.agentId)) {
      res.status(400).json(VALID_AGENT_ID_REQUIRED);
      return;
    }
    if (typeof body.flowId !== "string" || !SAFE_FLOW_ID_RE.test(body.flowId)) {
      res.status(400).json({ error: "valid flowId required" });
      return;
    }
    const entry =
      typeof body.provider === "string"
        ? modelCredentialOAuthEntryBySubscriptionProvider(body.provider)
        : null;
    if (!entry) {
      res.status(400).json({
        error: `unsupported subscription provider: ${String(body.provider)}`,
      });
      return;
    }

    const assigned = await findAssignedUserByAgentId(
      store,
      bound.gatewayId,
      body.agentId,
    );
    if (!assigned || !userAllowsInteractiveAccess(assigned)) {
      res.status(403).json(FORBIDDEN);
      return;
    }

    const now = Date.now();
    await store.users.subscriptionFlows.create({
      flowId: body.flowId,
      uid: assigned.uid,
      gatewayId: bound.gatewayId,
      agentId: body.agentId,
      provider: entry.oauth.subscriptionProvider,
      modelCredentialProvider: entry.id,
      createdAt: now,
      expireAt: now + BYOSUB_FLOW_TTL_MS,
    });
    res.json({ ok: true });
  });

  registerByosubUserRoute(router, store);

  router.post("/byosub-flow-read", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const flowId = (req.body as { flowId?: unknown } | undefined)?.flowId;
    if (typeof flowId !== "string" || !SAFE_FLOW_ID_RE.test(flowId)) {
      res.status(400).json({ error: "valid flowId required" });
      return;
    }
    const data = await store.users.subscriptionFlows.get(flowId);
    if (!data || data.gatewayId !== bound.gatewayId) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    const owner = await store.users.records.get(data.uid);
    if (!owner || !userAllowsInteractiveAccess(owner)) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json({
      flow: {
        uid: data.uid,
        gatewayId: data.gatewayId,
        agentId: data.agentId,
        provider: data.provider,
        ...(data.modelCredentialProvider === null
          ? {}
          : { modelCredentialProvider: data.modelCredentialProvider }),
      },
    });
  });

  return router;
}
