import type { HostedModelGrants } from "../../lib/hosted-model-broker.js";
import type { RuntimeModelPoliciesReader } from "../../lib/product-model-access.js";
import { gcsBlobStore, runtimeBlobStore } from "../../lib/runtime-blob-store.js";
import type { AssignedPodInitialBootAuthority } from "../../lib/assigned-isolated-initial-boot.js";
import type { ProvisioningProjection } from "@octogee/core/provisionSteps";
import type { LegacyProvisioning } from "../../lib/legacy-provisioning.js";
import type { WorkspaceBlobStore } from "../fleet-broker-workspace-blob.js";
import type { PlatformStateStore } from "@octogee/core/platform-state";
import { createGcsVmHomeStore, type VmHomeStore } from "../../lib/vm-home-checkpoint.js";
import { logger } from "@octogee/core/http/logging";
import { createCachedUserAgentDefaultResolver, createCachedHouseModelResolver, type UserAgentDefaultResolver, type HouseModelResolver } from "@octogee/core/model-broker/model-config";
import type { FleetBrokerBlobSignedUrl, FleetBrokerMattermostUpdate } from "@octogee/shared/types/fleet-broker";
import { createCachedOwnerModelBrokerGrantResolver } from "@octogee/core/model-broker/limits";
import { operatorRailRegistry, type ModelBrokerRailRegistry } from "@octogee/core/model-broker/rails";
import type { FundedBudgetInterruptionHandler } from "@octogee/core/model-broker/budget";
import { NO_BROKER_RECORDS, type BrokerRecords } from "../../lib/broker-records.js";
import { createWebResearchService } from "../../lib/web-research-service.js";
import { createBraveSearchClient, createTavilyClient } from "../../lib/web-provider-clients.js";
import { createOwnerWorkspaceTurnVerifier, type OwnerTurnStore, type OwnerWorkspaceTurnVerifier } from "../../lib/openclaw-owner-turn.js";
import { reconcileDefaultAgentProjectMembership, type ProjectAgentMembershipInput, type ProjectAgentMembershipResult } from "../../lib/project-agent-membership.js";
import { InMemoryNpmCacheCapabilityStore, npmCacheProxyRegistryUrl, type NpmCacheCapabilityStore } from "../../lib/npm-cache-capabilities.js";
import { defaultPruneIsolatedRuntimeState } from "./runtime-state.js";

type ReadBlobMetadata = (gcsPath: string) => Promise<{ generation?: unknown; size?: unknown; md5Hash?: unknown; storage?: "s3" }>;

type CreateBlobSignedUrl = (input: {
  gcsPath: string;
  action: "read" | "write";
  contentType?: string;
  ifGenerationMatch?: number | string;
  generation?: string;
  contentMd5?: string;
  contentLength?: number;
}) => Promise<FleetBrokerBlobSignedUrl>;

export type PruneIsolatedRuntimeState = (input: {
  canonicalPath: string;
  runtimeStatePrefix: string;
  allocationGeneration: number;
  now: number;
  confirmAllocationCurrent: () => Promise<void>;
}) => Promise<number>;

export type RenderAvatar = (bytes: Buffer) => Promise<Buffer>;

// Chat broker: the gateway skill is a thin client; PAT resolution + MM reads run
// HERE so no chat PAT ever reaches the injection-reachable agent runtime. The
// identity's PAT is the capability boundary (workspace agent → user PAT,
// project agent → its bot's project-scoped PAT).
export interface ChatBrokerIdentity {
  pat: string;
  defaultAgentMmUserId: string;
  /** Agent bot's own credential — used only for the `unread` read cursor. */
  unread: { pat: string; mmUserId: string };
  slug: string;
  siteUrl: string;
  canReadChannel?: (channelId: string) => Promise<boolean>;
  includeArchivedProjectHistory?: true;
}

type ExecuteChatSearch = (
  identity: ChatBrokerIdentity,
  params: {
    query: string;
    scope?: "current_channel" | "all_visible";
    limit?: number;
    currentChannelId?: string;
  },
) => Promise<Record<string, unknown>>;

type ExecuteChatHistory = (
  identity: ChatBrokerIdentity,
  params: {
    channel?: string;
    direction?: string;
    cursor?: string;
    limit?: number;
    fromUsername?: string;
    currentChannelId?: string;
  },
) => Promise<Record<string, unknown>>;

type ResolveChatIdentity = (
  deps: { records: BrokerRecords; store: PlatformStateStore },
  input: { uid: string; slug: string; agentId: string },
) => Promise<{
  lane: "workspace" | "project";
  pat: string;
  defaultAgentMmUserId: string;
  unread: { pat: string; mmUserId: string };
  canReadChannel?: (channelId: string) => Promise<boolean>;
  includeArchivedProjectHistory?: true;
}>;

export interface ProvisionedUserReport {
  uid: string;
  slug: string | null;
  mattermostUserId: string | null;
  first: boolean;
}

interface FleetBrokerRouteDeps {
  assignedPodInitialBoot?: AssignedPodInitialBootAuthority | undefined;
  workspaceBlobStore?: WorkspaceBlobStore;
  reconcileDefaultAgentProjectMembership?: (input: ProjectAgentMembershipInput) => Promise<ProjectAgentMembershipResult>;
  provisionMattermost?: (input: {
    uid: string;
    userData: Record<string, unknown>;
  }) => Promise<FleetBrokerMattermostUpdate>;
  markProvisioningComplete?: (input: {
    uid: string;
    userData: Record<string, unknown>;
    mmUpdate: FleetBrokerMattermostUpdate;
  }) => Promise<void>;
  provisioningProjection?: ProvisioningProjection;
  legacyProvisioning?: LegacyProvisioning | null;
  onUserProvisioned?: (report: ProvisionedUserReport) => Promise<void>;
  renderAvatar?: RenderAvatar;
  createBlobSignedUrl?: CreateBlobSignedUrl;
  createVmHomeSignedUrl?: CreateBlobSignedUrl;
  createIsolatedRuntimeStateSignedUrl?: CreateBlobSignedUrl;
  readBlobMetadata?: ReadBlobMetadata;
  pruneIsolatedRuntimeState?: PruneIsolatedRuntimeState;
  vmHomeStore?: VmHomeStore;
  executeChatSearch?: ExecuteChatSearch;
  executeChatHistory?: ExecuteChatHistory;
  resolveChatIdentity?: ResolveChatIdentity;
  verifyOwnerWorkspaceTurn?: OwnerWorkspaceTurnVerifier;
  webResearch?: Pick<ReturnType<typeof createWebResearchService>, "search" | "extract">;
  modelBrokerRails?: ModelBrokerRailRegistry;
  hostedModelGrants?: HostedModelGrants;
  readRuntimePolicies?: RuntimeModelPoliciesReader;
  onBudgetInterruption?: FundedBudgetInterruptionHandler;
  npmCacheCapabilities?: NpmCacheCapabilityStore;
  npmCacheRegistryUrl?: string;
  reportNpmCacheCapabilityFailure?: (input: {
    gatewayId: string;
    reason: "capacity-exhausted" | "rate-limited" | "unexpected-error";
  }) => void;
  now?: () => number;
}

const BLOB_SIGNED_URL_TTL_MS = 10 * 60 * 1000;

function defaultProvisionMattermost(
  projection: ProvisioningProjection | undefined,
): NonNullable<FleetBrokerRouteDeps["provisionMattermost"]> {
  return async (input) => {
    const { buildProvisioningContext, provisionMattermost, noProvisioningProjection } = await import(
      "@octogee/core/provisionSteps"
    );
    const { mattermostChannelHostFromEnv } = await import("@octogee/core/channel-host");
    return provisionMattermost(
      buildProvisioningContext(input.uid, input.userData),
      mattermostChannelHostFromEnv(),
      projection ?? noProvisioningProjection,
    );
  };
}

function defaultMarkProvisioningComplete(
  projection: ProvisioningProjection | undefined,
): NonNullable<FleetBrokerRouteDeps["markProvisioningComplete"]> {
  return async (input) => {
    const { buildProvisioningContext, markProvisioningComplete, noProvisioningProjection } = await import(
      "@octogee/core/provisionSteps"
    );
    const ctx = buildProvisioningContext(input.uid, input.userData);
    await markProvisioningComplete(ctx, input.mmUpdate, [`octogee-${ctx.slug}-coach`], projection ?? noProvisioningProjection);
  };
}

const defaultRenderAvatar: RenderAvatar = async (bytes) => {
  const { renderAvatarPng } = await import("../../lib/avatar-render.js");
  return renderAvatarPng(bytes);
};

const defaultExecuteChatSearch: ExecuteChatSearch = async (identity, params) => {
  const { executeChatSearch } = await import(
    "../../lib/chat-broker/execute.js"
  );
  return executeChatSearch(identity, params);
};

const defaultExecuteChatHistory: ExecuteChatHistory = async (identity, params) => {
  const { executeChatHistory } = await import(
    "../../lib/chat-broker/execute.js"
  );
  return executeChatHistory(identity, params);
};

const defaultResolveChatIdentity: ResolveChatIdentity = async (deps, input) => {
  const { resolveChatIdentity } = await import(
    "../../lib/chat-broker/resolve-pat.js"
  );
  return resolveChatIdentity({ readAccount: deps.records.userDocuments.account, store: deps.store }, input);
};

function positiveConfigNumber(raw: string | undefined, fallback: number, name: string): number {
  if (raw === undefined || raw.trim() === "") return fallback;
  const value = Number(raw);
  if (!Number.isFinite(value) || value <= 0) {
    throw new Error(`${name} must be a positive number`);
  }
  return value;
}

function createDefaultWebResearch(
  records: BrokerRecords,
  store: PlatformStateStore,
  rails: ModelBrokerRailRegistry,
  billing: Pick<FleetBrokerRouteDeps, "hostedModelGrants" | "onBudgetInterruption">,
) {
  const braveKey = process.env.BRAVE_API_KEY?.trim();
  const tavilyKey = process.env.TAVILY_API_KEY?.trim();
  const brave = braveKey ? createBraveSearchClient({ apiKey: braveKey }) : null;
  const tavily = tavilyKey ? createTavilyClient({ apiKey: tavilyKey }) : null;
  return createWebResearchService({
    usageStore: records.usage,
    resolveGrant: billing.hostedModelGrants?.resolve ?? createCachedOwnerModelBrokerGrantResolver({
      rails,
      state: store,
      accounts: records.accounts,
      log: (message, fields) => logger.info(message, fields),
    }),
    rails,
    braveSearch: brave?.search,
    tavilySearch: tavily?.search,
    tavilyExtract: tavily?.extract,
    braveCostPerRequestUsd: positiveConfigNumber(
      process.env.BRAVE_SEARCH_COST_PER_REQUEST_USD,
      0.005,
      "BRAVE_SEARCH_COST_PER_REQUEST_USD",
    ),
    tavilyCostPerCreditUsd: positiveConfigNumber(
      process.env.TAVILY_COST_PER_CREDIT_USD,
      0.008,
      "TAVILY_COST_PER_CREDIT_USD",
    ),
    onError: (error) => logger.error("web research usage recording failed", { error }),
    onBudgetInterruption: billing.onBudgetInterruption,
  });
}

const defaultReadBlobMetadata: ReadBlobMetadata = (key) => runtimeBlobStore().metadata(key);

const defaultCreateBlobSignedUrl: CreateBlobSignedUrl = (input) =>
  runtimeBlobStore().signedUrl(input, Date.now() + BLOB_SIGNED_URL_TTL_MS);

const createGcsBackupSignedUrl: CreateBlobSignedUrl = (input) =>
  gcsBlobStore.signedUrl(input, Date.now() + BLOB_SIGNED_URL_TTL_MS);

export type FleetBrokerRouteOptions = { store: PlatformStateStore; records?: BrokerRecords } & FleetBrokerRouteDeps;

export type ResolvedFleetBrokerRouteDeps = {
  records: BrokerRecords;
  store: PlatformStateStore;
  resolveHouseModel: HouseModelResolver;
  readRuntimePolicies?: RuntimeModelPoliciesReader;
  resolveUserAgentDefault: UserAgentDefaultResolver;
  provisionMattermost: NonNullable<FleetBrokerRouteDeps["provisionMattermost"]>;
  markProvisioningComplete: NonNullable<FleetBrokerRouteDeps["markProvisioningComplete"]>;
  onUserProvisioned: NonNullable<FleetBrokerRouteDeps["onUserProvisioned"]>;
  provisioningProjection: ProvisioningProjection | undefined;
  legacyProvisioning: LegacyProvisioning | null;
  renderAvatar: RenderAvatar;
  createBlobSignedUrl: CreateBlobSignedUrl;
  createVmHomeSignedUrl: CreateBlobSignedUrl;
  createIsolatedRuntimeStateSignedUrl: CreateBlobSignedUrl;
  readBlobMetadata: ReadBlobMetadata;
  pruneIsolatedRuntimeState: PruneIsolatedRuntimeState;
  vmHomeStore: VmHomeStore;
  executeChatSearch: ExecuteChatSearch;
  executeChatHistory: ExecuteChatHistory;
  resolveChatIdentity: ResolveChatIdentity;
  verifyOwnerWorkspaceTurn: OwnerWorkspaceTurnVerifier;
  webResearch: Pick<ReturnType<typeof createWebResearchService>, "search" | "extract">;
  now: () => number;
  reconcileDefaultAgentProjectMembership: (input: ProjectAgentMembershipInput) => Promise<ProjectAgentMembershipResult>;
  npmCacheCapabilities: NpmCacheCapabilityStore;
  npmCacheRegistryUrl: string;
  reportNpmCacheCapabilityFailure: NonNullable<
    FleetBrokerRouteDeps["reportNpmCacheCapabilityFailure"]
  >;
};

function ownerWorkspaceTurnVerifier(
  opts: { store: OwnerTurnStore } & FleetBrokerRouteDeps,
): OwnerWorkspaceTurnVerifier {
  return opts.verifyOwnerWorkspaceTurn ?? createOwnerWorkspaceTurnVerifier(opts.store);
}

function projectAgentMembershipReconciler(
  opts: FleetBrokerRouteDeps,
): (input: ProjectAgentMembershipInput) => Promise<ProjectAgentMembershipResult> {
  return opts.reconcileDefaultAgentProjectMembership ?? reconcileDefaultAgentProjectMembership;
}

function resolveFleetBrokerRouteImplementations(
  opts: FleetBrokerRouteDeps,
) {
  return {
    provisionMattermost: opts.provisionMattermost ?? defaultProvisionMattermost(opts.provisioningProjection),
    markProvisioningComplete:
      opts.markProvisioningComplete ?? defaultMarkProvisioningComplete(opts.provisioningProjection),
    onUserProvisioned: opts.onUserProvisioned ?? (async () => {}),
    provisioningProjection: opts.provisioningProjection,
    legacyProvisioning: opts.legacyProvisioning ?? null,
    renderAvatar: opts.renderAvatar ?? defaultRenderAvatar,
    createBlobSignedUrl: opts.createBlobSignedUrl ?? defaultCreateBlobSignedUrl,
    readBlobMetadata: opts.readBlobMetadata ?? defaultReadBlobMetadata,
    pruneIsolatedRuntimeState: opts.pruneIsolatedRuntimeState ?? defaultPruneIsolatedRuntimeState,
    vmHomeStore: opts.vmHomeStore ?? createGcsVmHomeStore(),
    executeChatSearch: opts.executeChatSearch ?? defaultExecuteChatSearch,
    executeChatHistory: opts.executeChatHistory ?? defaultExecuteChatHistory,
    resolveChatIdentity: opts.resolveChatIdentity ?? defaultResolveChatIdentity,
  };
}

export function resolveFleetBrokerRouteDeps(
  opts: FleetBrokerRouteOptions,
): ResolvedFleetBrokerRouteDeps {
  const records = opts.records ?? NO_BROKER_RECORDS;
  return {
    records,
    store: opts.store,
    readRuntimePolicies: opts.readRuntimePolicies,
    resolveHouseModel: createCachedHouseModelResolver({
      platformConfig: opts.store.config.platform,
      onError: (err) => logger.error("fleet-broker house model dial resolution failed", { err }),
    }),
    resolveUserAgentDefault: createCachedUserAgentDefaultResolver({
      platformConfig: opts.store.config.platform,
      onError: (err) =>
        logger.error("fleet-broker user agent default dial resolution failed", { err }),
    }),
    ...resolveFleetBrokerRouteImplementations(opts),
    createVmHomeSignedUrl: opts.createVmHomeSignedUrl ?? createGcsBackupSignedUrl,
    createIsolatedRuntimeStateSignedUrl: opts.createIsolatedRuntimeStateSignedUrl ?? createGcsBackupSignedUrl,
    verifyOwnerWorkspaceTurn: ownerWorkspaceTurnVerifier(opts),
    webResearch: opts.webResearch ?? createDefaultWebResearch(
      records,
      opts.store,
      opts.modelBrokerRails ?? operatorRailRegistry(),
      opts,
    ),
    now: opts.now ?? Date.now,
    reconcileDefaultAgentProjectMembership: projectAgentMembershipReconciler(opts),
    npmCacheCapabilities: opts.npmCacheCapabilities ?? new InMemoryNpmCacheCapabilityStore(),
    npmCacheRegistryUrl: opts.npmCacheRegistryUrl ?? npmCacheProxyRegistryUrl(),
    reportNpmCacheCapabilityFailure: opts.reportNpmCacheCapabilityFailure ?? ((input) => {
      logger.error("[fleet-broker] npm cache capability issue failed", input);
    }),
  };
}
