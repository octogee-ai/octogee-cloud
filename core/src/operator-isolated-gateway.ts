import { randomUUID } from "node:crypto";

import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import { effectiveAgentStoreShardId } from "@octogee/shared/types/agent-store-cells";
import type { GatewayMutableConfig } from "@octogee/shared/types/gateway-mutable-config";
import {
  ISOLATED_GATEWAY_LOCKED_SERVICE_ACCOUNT,
  isolatedGatewayServiceAccountName,
} from "@octogee/shared/types/glm";
import { isolatedGatewayId } from "@octogee/shared/types/isolated-gateway-id";
import type { SizingTier } from "@octogee/shared/types/sizing";

import {
  readGatewayArtifactInStore,
  writeInitialGatewayReleaseInTransaction,
  type GatewayArtifact,
} from "./gateway-live-release.js";
import { readDurableRebuildRetiredHome } from "./durable-rebuild-home.js";
import { fleetOperationLockResources } from "./fleet-operation-lock.js";
import { isolatedRuntimeMutationFenced, moveHasNotBegun } from "./gateway-retirement-claim.js";
import type { GatewaySizingProfile } from "@octogee/shared/types/sizing-profile";
import type { GatewayRoot } from "./platform-state/gateways.js";
import type { FleetRegistryRecord } from "./platform-state/fleet-registry.js";
import type { PlatformStateRepositories, PlatformStateStore, Stored } from "./platform-state/store.js";
import type { PlatformUserRecord } from "./platform-state/users.js";

export const OPERATOR_ISOLATED_GATEWAY_SOURCE = "operator-isolated-gateway";

const OPERATOR_ALLOCATION_ID_PREFIX = "operator-";
const MIGRATE_USER_KIND = "migrate-user";
const RETIRE_GATEWAY_KIND = "retire-gateway";
const CLEAR = { clear: true } as const;
const ISOLATED_ALLOCATION_KIND = "disposable-builder";

export function operatorAllocationId(): string {
  return `${OPERATOR_ALLOCATION_ID_PREFIX}${randomUUID()}`;
}

export function isOperatorIssuedAllocation(allocation: { leaseId?: unknown } | null | undefined): boolean {
  return typeof allocation?.leaseId === "string" && allocation.leaseId.startsWith(OPERATOR_ALLOCATION_ID_PREFIX);
}

export interface OperatorIsolatedGatewayAnswer {
  status: number;
  body: Record<string, unknown>;
}

type Reader = Pick<PlatformStateRepositories, "config" | "users" | "gateways" | "fleetRegistry" | "journal">;

type IsolatedSizingProfile = Extract<GatewaySizingProfile, { isolation: "isolated" }>;

export interface NamedIsolatedSizingProfile {
  sizingKey: string;
  sizingTier: SizingTier;
}

interface GivePlan extends NamedIsolatedSizingProfile {
  uid: string;
  slug: string;
  sourceGatewayId: string;
  artifact: GatewayArtifact;
  agentStoreShardId?: string;
}

function refusal(status: number, code: string, error: string, extra: Record<string, unknown> = {}): { refusal: OperatorIsolatedGatewayAnswer } {
  return { refusal: { status, body: { code, error, ...extra } } };
}

export async function isolatedSizingProfileKeys(reader: Pick<PlatformStateRepositories, "config">): Promise<string[]> {
  const profiles = (await reader.config.orchestrator.get())?.sizingProfiles ?? {};
  return Object.entries(profiles).filter(([, profile]) => profile.isolation === "isolated").map(([key]) => key).sort();
}

export function hasComputerShape(profile: IsolatedSizingProfile): boolean {
  const { computer } = profile;
  return computer.runtime === "cluster" || (computer.machineType !== null &&
    computer.provisioningModel !== null && computer.bootDisk !== null);
}

export async function resolveIsolatedSizingProfile(
  reader: Pick<PlatformStateRepositories, "config">,
  named: unknown,
): Promise<NamedIsolatedSizingProfile | { refusal: OperatorIsolatedGatewayAnswer }> {
  const profiles = (await reader.config.orchestrator.get())?.sizingProfiles ?? {};
  const sizingProfiles = await isolatedSizingProfileKeys(reader);
  if (typeof named !== "string" || named.length === 0) {
    return refusal(400, "sizing-profile-invalid", "sizingProfile must name an isolated sizing profile", { sizingProfiles });
  }
  const profile = Object.hasOwn(profiles, named) ? profiles[named] : undefined;
  if (!profile) return refusal(400, "sizing-profile-unknown", `unknown sizing profile ${named}`, { sizingProfiles });
  if (profile.isolation !== "isolated") {
    return refusal(400, "sizing-profile-not-isolated", `sizing profile ${named} is not an isolated profile`, { sizingProfiles });
  }
  if (!hasComputerShape(profile)) {
    return refusal(400, "sizing-profile-no-vm", `sizing profile ${named} has no VM machine type, provisioning model or boot disk`, { sizingProfiles });
  }
  return { sizingKey: named, sizingTier: profile.sizingTier };
}

function userRefusal(uid: string, user: Stored<PlatformUserRecord> | null): { refusal: OperatorIsolatedGatewayAnswer } | null {
  if (!user) return refusal(404, "user-not-found", "user not found", { uid });
  if (!user.slug) return refusal(409, "user-not-provisioned", "user has no workspace yet", { uid });
  if (!accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle ?? undefined })) {
    return refusal(409, "user-not-active", "user account is suspended or being deleted", { uid });
  }
  if (isolatedRuntimeMutationFenced(user)) {
    return refusal(409, "user-recovery-unresolved", "user restore or source transfer is unresolved", { uid });
  }
  return null;
}

// Completed rebuilds keep an inert registry row for disk custody.
function retainedRebuildSource(runtime: FleetRegistryRecord, uid: string): boolean {
  const marker = runtime.vmHome?.durableRebuildRetiredHome as { uid?: string; instanceId?: string } | undefined;
  if (runtime.runtime !== "gce-vm" || runtime.lifecycle !== "failed" || !runtime.retiredAt ||
      runtime.vm?.status !== "TERMINATED" || marker?.uid !== uid || marker.instanceId !== runtime.vm.instanceId) return false;
  try {
    return readDurableRebuildRetiredHome(runtime) !== null;
  } catch {
    // Invalid custody is still a placement conflict, never permission to reuse a VM.
    return false;
  }
}

async function ownedGatewayRefusal(reader: Reader, uid: string): Promise<{ refusal: OperatorIsolatedGatewayAnswer } | null> {
  const owned = await reader.gateways.roots.list({ gatewayClass: "isolated", ownerUid: uid });
  const current = owned.find((root) => root.desiredStatus !== "retired");
  if (current) {
    return refusal(409, "user-has-isolated-gateway", `user already has isolated gateway ${current.gatewayId}`, { uid, gatewayId: current.gatewayId });
  }
  const runtimes = await reader.fleetRegistry.getMany(owned.map((root) => root.gatewayId));
  for (const root of owned) {
    const runtime = runtimes.get(root.gatewayId);
    if (!runtime) continue;
    if (retainedRebuildSource(runtime, uid) && root.retirementClaim) {
      const retirement = await reader.journal.operations.get(root.retirementClaim.operationId);
      if (retirement?.kind === "retire-gateway" && retirement.status === "succeeded" &&
          retirement.input.gatewayId === root.gatewayId && await reader.gateways.assignments.isEmpty(root.gatewayId)) continue;
    }
    return refusal(409, "isolated-gateway-retiring", `isolated gateway ${root.gatewayId} is still retiring`, { uid, gatewayId: root.gatewayId });
  }
  return null;
}

function settledSharedRelease(source: Stored<GatewayRoot>): number | null {
  return (source.desiredStatus === "running" || source.desiredStatus === "draining") &&
      source.liveRelease !== null && source.desiredRelease === source.liveRelease
    ? source.liveRelease
    : null;
}

function sourceCellRefusal(
  uid: string,
  sourceGatewayId: string,
  userAgentStoreShardId: string | null | undefined,
  rootAgentStoreShardId: string | null | undefined,
): { refusal: OperatorIsolatedGatewayAnswer } | null {
  if (userAgentStoreShardId == null) return null;
  const userShard = effectiveAgentStoreShardId(userAgentStoreShardId);
  const sourceShard = effectiveAgentStoreShardId(rootAgentStoreShardId);
  return userShard === sourceShard
    ? null
    : refusal(409, "cross-cell-agent-store-mismatch", `user ${uid} is pinned to ${userShard} but source gateway ${sourceGatewayId} is in ${sourceShard}`, { uid, gatewayId: sourceGatewayId });
}

async function sourceRefusalOrArtifact(
  reader: Reader,
  uid: string,
  sourceGatewayId: string | null,
  userAgentStoreShardId?: string | null,
): Promise<{ refusal: OperatorIsolatedGatewayAnswer } | { sourceGatewayId: string; artifact: GatewayArtifact; agentStoreShardId?: string }> {
  const notShared = refusal(409, "user-not-on-shared-gateway", "user is not on a shared gateway", { uid, gatewayId: sourceGatewayId });
  if (!sourceGatewayId) return notShared;
  const [root, assignment, operations] = await Promise.all([
    reader.gateways.roots.get(sourceGatewayId),
    reader.gateways.assignments.get(sourceGatewayId, uid),
    reader.journal.operations.listForUid(uid, { statuses: ["pending", "running"] }),
  ]);
  if (root?.gatewayClass !== "shared") return notShared;
  const cellMismatch = sourceCellRefusal(uid, sourceGatewayId, userAgentStoreShardId, root.agentStoreShardId);
  if (cellMismatch !== null) return cellMismatch;
  const migration = operations.find((operation) => operation.kind === MIGRATE_USER_KIND);
  if (migration) {
    return refusal(409, "user-migration-in-flight", "a migration for this user is already pending or running", { uid, operationId: migration.id });
  }
  if (assignment?.state !== "serving") {
    return refusal(409, "user-assignment-unsettled", `user roster state ${assignment?.state ?? "missing"} must settle first`, { uid, gatewayId: sourceGatewayId });
  }
  const release = settledSharedRelease(root);
  if (release === null) {
    return refusal(409, "source-gateway-rolling", `shared gateway ${sourceGatewayId} is between releases; retry when its roll finishes`, { uid, gatewayId: sourceGatewayId });
  }
  const artifact = await readGatewayArtifactInStore(reader, sourceGatewayId, release);
  const shardId = userAgentStoreShardId ?? root.agentStoreShardId ?? undefined;
  return artifact
    ? { sourceGatewayId, artifact, ...(shardId !== undefined ? { agentStoreShardId: shardId } : {}) }
    : refusal(409, "source-release-unreadable", `shared gateway ${sourceGatewayId} release ${release} is unreadable`, { uid, gatewayId: sourceGatewayId });
}

export async function planOperatorIsolatedGateway(
  reader: Reader,
  input: { uid: string; sizingProfile: unknown; artifactOverride?: GatewayArtifact },
): Promise<GivePlan | { refusal: OperatorIsolatedGatewayAnswer }> {
  const named = await resolveIsolatedSizingProfile(reader, input.sizingProfile);
  if ("refusal" in named) return named;
  const user = await reader.users.records.get(input.uid);
  const refused = userRefusal(input.uid, user) ?? await ownedGatewayRefusal(reader, input.uid);
  if (refused) return refused;
  const source = await sourceRefusalOrArtifact(reader, input.uid, user!.gateway?.gatewayId ?? null, user!.agentStoreShardId);
  if ("refusal" in source) return source;
  return { ...named, ...source, artifact: input.artifactOverride ?? source.artifact, uid: input.uid, slug: user!.slug! };
}

export function operatorIsolatedGatewayConfig(input: {
  gatewayId: string;
  uid: string;
  slug: string;
  sizingKey: string;
  sizingTier: SizingTier;
  allocationId: string;
  allocationGeneration?: number;
  agentStoreShardId?: string | null;
}): GatewayMutableConfig {
  return {
    configSchemaVersion: 1,
    profile: null,
    gatewayClass: "isolated",
    imageProfile: "isolated",
    sizingTier: input.sizingTier,
    sizingProfile: input.sizingKey,
    gcpProject: null,
    gatewayContainerSecurityContext: null,
    serviceAccountName: isolatedGatewayServiceAccountName(input.gatewayId),
    serviceAccount: ISOLATED_GATEWAY_LOCKED_SERVICE_ACCOUNT,
    builderAccess: {
      controlUiEnabled: true,
      controlIdentity: "per-user",
      kubeApiServerEgressCidrs: [],
      reason: "disposable-builder-runtime",
    },
    ownerUid: input.uid,
    builderSlug: input.slug,
    modelBrokerLimits: null,
    ...(input.agentStoreShardId != null ? { agentStoreShardId: input.agentStoreShardId } : {}),
    allocation: {
      kind: ISOLATED_ALLOCATION_KIND,
      schemaVersion: 1,
      leaseId: input.allocationId,
      generation: input.allocationGeneration ?? 1,
      claimedByUid: input.uid,
    },
  };
}

export async function giveOperatorIsolatedGateway(
  store: PlatformStateStore,
  input: { uid: string; sizingProfile: unknown; actor: string; allocationId: string; now: number; artifactOverride?: GatewayArtifact },
): Promise<OperatorIsolatedGatewayAnswer> {
  return store.transaction({ label: "admin.fleet.giveIsolatedGateway" }, async (transaction) => {
    const plan = await planOperatorIsolatedGateway(transaction, input);
    if ("refusal" in plan) return plan.refusal;
    const gatewayId = isolatedGatewayId(plan.slug, 1, input.allocationId, plan.sizingTier);
    await writeInitialGatewayReleaseInTransaction(transaction, {
      gatewayId,
      config: operatorIsolatedGatewayConfig({ ...plan, gatewayId, allocationId: input.allocationId }),
      artifact: plan.artifact,
      createdBy: input.actor,
      now: input.now,
      desiredStatus: "running",
    });
    await transaction.users.records.patch(plan.uid, { openclaw: { managedBy: "operator" } });
    const operationId = await transaction.journal.operations.enqueue({
      kind: MIGRATE_USER_KIND,
      status: "pending",
      createdBy: input.actor,
      createdAt: input.now,
      startedAt: null,
      completedAt: null,
      input: {
        uid: plan.uid,
        userSlug: plan.slug,
        fromGatewayId: plan.sourceGatewayId,
        toGatewayId: gatewayId,
        source: OPERATOR_ISOLATED_GATEWAY_SOURCE,
      },
      steps: [],
      gatewayId,
      inputUid: plan.uid,
    });
    return {
      status: 202,
      body: { uid: plan.uid, gatewayId, operationId, sizingProfile: plan.sizingKey, fromGatewayId: plan.sourceGatewayId, managedBy: "operator" },
    };
  });
}

export async function ownIsolatedGatewayTargetRefusal(
  reader: Pick<PlatformStateRepositories, "gateways">,
  uid: string,
  gatewayId: string,
): Promise<OperatorIsolatedGatewayAnswer | null> {
  const root = await reader.gateways.roots.get(gatewayId);
  const allocation = root?.allocation;
  if (root?.gatewayClass === "isolated" && root.ownerUid === uid &&
      allocation?.kind === ISOLATED_ALLOCATION_KIND && allocation.claimedByUid === uid) return null;
  return { status: 400, body: {
    code: "migration-target-not-own-isolated-gateway",
    error: "manual migration target must be a shared gateway or the user's own isolated gateway",
    gatewayId,
  } };
}

export async function isolatedGatewayRetireRefusal(
  reader: Pick<PlatformStateRepositories, "gateways">,
  gatewayId: string,
  asked: { force: boolean; deleteHome: boolean; retainData: boolean },
): Promise<Record<string, unknown> | null> {
  if (asked.deleteHome) {
    return {
      code: "isolated-gateway-home-delete-undecided",
      error: "retiring an isolated gateway keeps its VM and home disk; deleting them is not offered yet",
      gatewayId,
    };
  }
  if (asked.retainData) {
    return {
      code: "isolated-gateway-retain-data-unsupported",
      error: "an isolated gateway keeps its VM and home disk on retire; retainData applies to pod gateways and would block erasing the user later",
      gatewayId,
    };
  }
  const assignments = await reader.gateways.assignments.list(gatewayId);
  if (assignments.length === 0) return null;
  return asked.force
    ? {
        code: "isolated-gateway-forced-return-undecided",
        error: "a forced return is not offered yet; park the gateway, replace its VM, resume it, then return the user",
        gatewayId,
        assignedUsers: assignments.map((assignment) => assignment.slug),
      }
    : {
        code: "isolated-gateway-has-user",
        error: "return the user to a shared gateway first",
        gatewayId,
        assignedUsers: assignments.map((assignment) => assignment.slug),
      };
}

export async function movesTouchingGateway(
  reader: Pick<PlatformStateRepositories, "journal">,
  gatewayId: string,
): Promise<{ waiting: string[]; blocking: string | null }> {
  const active = await reader.journal.operations.listByStatus(["pending", "running"]);
  const moves = active.filter((operation) => operation.kind === MIGRATE_USER_KIND &&
    fleetOperationLockResources({ id: operation.id, kind: operation.kind, input: operation.input, userMigrationV2: operation.userMigrationV2 }).has(gatewayId));
  const waiting = moves.filter((operation) => moveHasNotBegun(operation, gatewayId));
  const blocking = moves.find((operation) => !waiting.includes(operation));
  return { waiting: waiting.map((operation) => operation.id), blocking: blocking?.id ?? null };
}

export async function failedRetirementOf(
  reader: Pick<PlatformStateRepositories, "journal">,
  root: { desiredStatus?: unknown; retirementClaim?: unknown },
): Promise<string | null> {
  const claim = root.retirementClaim as { operationId?: unknown } | null | undefined;
  if (root.desiredStatus !== "retired" || typeof claim?.operationId !== "string") return null;
  const operation = await reader.journal.operations.get(claim.operationId);
  return operation?.kind === RETIRE_GATEWAY_KIND && operation.status === "failed" ? claim.operationId : null;
}

export async function rearmFailedRetirement(store: PlatformStateStore, operationId: string): Promise<void> {
  await store.transaction({ label: "admin.fleet.rearmRetirement" }, async (transaction) => {
    await transaction.journal.operations.patch(operationId, {
      status: "pending",
      startedAt: null,
      completedAt: null,
      steps: [],
      error: CLEAR,
      lastProgressAt: CLEAR,
      expireAt: CLEAR,
      nextAttemptAt: CLEAR,
    }, { status: ["failed"] });
  });
}
