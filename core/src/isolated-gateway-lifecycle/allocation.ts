import { isDeepStrictEqual } from "node:util";
import { isolatedGatewayId } from "@octogee/shared/types/isolated-gateway-id";
import {
  ISOLATED_GATEWAY_LOCKED_SERVICE_ACCOUNT,
  isolatedGatewayServiceAccountName,
} from "@octogee/shared/types/glm";
import type { GatewayMutableConfig } from "@octogee/shared/types/gateway-mutable-config";
import type { SizingTier } from "@octogee/shared/types/sizing";
import { projectGatewayDesiredRootForGateway } from "@octogee/shared/types/gateway-releases";
import { ephemeralPodHomeGiB, isolatedSizingTier, type GatewaySizingProfile } from "@octogee/shared/types/sizing-profile";
import type { FleetRegistryRecord } from "../platform-state/fleet-registry.js";
import type { GatewayRoot } from "../platform-state/gateways.js";
import { isPlatformStateError } from "../platform-state/errors.js";
import type { OperationRecord } from "../platform-state/operations.js";
import type { GatewayAssignment } from "../platform-state/gateways.js";
import type { PlatformUserRecord, UserActivationLease } from "../platform-state/users.js";
import type { PlatformStateStore, PlatformStateTransaction, Stored } from "../platform-state/store.js";
import { readSharedGatewayPoolConfigInStore } from "../shared-gateway-pool-read.js";
import {
  assertGatewayRuntimeMutationUnfencedInStore,
  isolatedRuntimeMutationFenced,
} from "../gateway-retirement-claim.js";
import { withCurrentSizingKey } from "../sizing-key.js";
import {
  readGatewayArtifactInStore,
  writeInitialGatewayReleaseInTransaction,
  type GatewayArtifact,
} from "../gateway-live-release.js";
import {
  ISOLATED_GATEWAY_ALLOCATION_KIND,
  ISOLATED_GATEWAY_LIFECYCLE_ACTOR,
  IsolatedGatewayFenceError,
  checkPlacementOwner,
  type AllocateIsolatedGatewayInput,
  type IsolatedLifecycleDeps,
  type LifecycleMode,
} from "./inputs.js";
import { exactLeaseFence, userAllowsInteractiveAccess, withActivationRequestSnapshot } from "./lease.js";
import { retireOwnedIsolatedGateway } from "./retirement.js";
import { enqueueDemandGuestRelease } from "../parked-gateway-prewarm.js";
import { effectiveAgentStoreShardId } from "@octogee/shared/types/agent-store-cells";
import { GUEST_RELEASE_MODE, guestReleaseImagesMatch, guestReleaseInstalled, hasCompleteGuestRelease } from "./guest-release.js";
import { parkedPrewarmInput, readActiveParkedPrewarm, readRetainedGuestDisks } from "./prewarm.js";
import type { HomeReadinessFence } from "./home-readiness.js";

export interface IsolatedGatewayAllocationDeps extends IsolatedLifecycleDeps {
  requireHomeReady: HomeReadinessFence;
  namespace: string;
  ensureAuthSecret(input: { namespace: string; gatewayId: string }): Promise<unknown>;
}

export interface IsolatedGatewayAllocation {
  gatewayId: string;
  outcome: "allocated" | "resumed";
}

function isolatedRuntimeConfig(gatewayId: string, sizingTier: SizingTier): GatewayMutableConfig {
  return {
    configSchemaVersion: 1,
    profile: null,
    gatewayClass: "isolated",
    imageProfile: "isolated",
    sizingTier,
    gcpProject: null,
    gatewayContainerSecurityContext: null,
    serviceAccountName: isolatedGatewayServiceAccountName(gatewayId),
    serviceAccount: ISOLATED_GATEWAY_LOCKED_SERVICE_ACCOUNT,
    builderAccess: {
      controlUiEnabled: true,
      controlIdentity: "per-user",
      kubeApiServerEgressCidrs: [],
      reason: "disposable-builder-runtime",
    },
    ownerUid: null,
    builderSlug: null,
    modelBrokerLimits: null,
  };
}

function resolveAllocatedShardId(
  uid: string,
  userShardId: string | null | undefined,
  sourceGatewayId: string,
  sourceShardId: string | null | undefined,
): string | undefined {
  if (
    userShardId != null &&
    sourceShardId != null &&
    effectiveAgentStoreShardId(userShardId) !== effectiveAgentStoreShardId(sourceShardId)
  ) {
    throw new IsolatedGatewayFenceError(
      `isolated gateway cell mismatch for ${uid}: user is in ${userShardId}, source ${sourceGatewayId} is in ${sourceShardId}`,
    );
  }
  return userShardId ?? sourceShardId ?? undefined;
}

export function buildIsolatedGatewayConfig(
  gatewayId: string,
  request: AllocateIsolatedGatewayInput,
  sizingProfile?: GatewaySizingProfile | null,
  agentStoreShardId?: string | null,
): GatewayMutableConfig {
  const ephemeralHomeGiB = ephemeralPodHomeGiB(sizingProfile);
  return {
    ...isolatedRuntimeConfig(gatewayId, request.sizingTier),
    sizingProfile: request.sizingKey,
    ownerUid: request.uid,
    builderSlug: request.builderSlug,
    ...(agentStoreShardId != null ? { agentStoreShardId } : {}),
    allocation: {
      kind: ISOLATED_GATEWAY_ALLOCATION_KIND,
      schemaVersion: 1,
      leaseId: request.leaseId,
      generation: request.generation,
      claimedByUid: request.uid,
      ...(ephemeralHomeGiB === undefined ? {} : { ephemeralHomeGiB }),
    },
  };
}

export function allocatedIsolatedGatewayId(request: AllocateIsolatedGatewayInput): string {
  return isolatedGatewayId(request.builderSlug, request.generation, request.leaseId, request.sizingTier);
}

function allocationSourceMatches(input: {
  request: AllocateIsolatedGatewayInput;
  configuredSharedGatewayIds: readonly string[];
  user: PlatformUserRecord;
}): boolean {
  const { request, user } = input;
  return userAllowsInteractiveAccess(user) &&
    input.configuredSharedGatewayIds.includes(request.sourceGatewayId) &&
    user.gateway?.gatewayId === request.sourceGatewayId &&
    user.slug === request.builderSlug;
}

function allocationLeaseMatches(
  request: AllocateIsolatedGatewayInput,
  lease: UserActivationLease,
): boolean {
  return lease.leaseId === request.leaseId &&
    lease.generation === request.generation &&
    lease.status === "requested" &&
    (lease.builderSlug === undefined || lease.builderSlug === request.builderSlug) &&
    lease.targetGatewayId === undefined &&
    lease.sourceGatewayId === request.sourceGatewayId &&
    lease.sourceAssignmentEpoch === request.sourceAssignmentEpoch;
}

function allocationSizingKeyMatches(
  request: AllocateIsolatedGatewayInput,
  lease: UserActivationLease,
  sizingKey: string | null,
  sizingProfile: GatewaySizingProfile | null,
): boolean {
  return lease.entitlementTier === request.sizingKey &&
    lease.sizingTier === request.sizingTier &&
    sizingKey === request.sizingKey &&
    isolatedSizingTier(sizingProfile) === request.sizingTier;
}

function allocationAssignmentMatches(
  request: AllocateIsolatedGatewayInput,
  assignment: GatewayAssignment,
): boolean {
  return assignment.uid === request.uid &&
    assignment.gatewayId === request.sourceGatewayId &&
    assignment.state === "serving" &&
    assignment.epoch === request.sourceAssignmentEpoch;
}

export function isolatedAllocationFenceAllows(input: {
  request: AllocateIsolatedGatewayInput;
  configuredSharedGatewayIds: readonly string[];
  user: PlatformUserRecord;
  sizingKey: string | null;
  sizingProfile: GatewaySizingProfile | null;
  assignment: GatewayAssignment | null;
}): boolean {
  const { request, user, assignment } = input;
  const lease = user.activationLease;
  if (!lease || !assignment) return false;
  return allocationSourceMatches({
    request,
    configuredSharedGatewayIds: input.configuredSharedGatewayIds,
    user,
  }) &&
    allocationLeaseMatches(request, lease) &&
    allocationSizingKeyMatches(request, lease, input.sizingKey, input.sizingProfile) &&
    allocationAssignmentMatches(request, assignment);
}

function exactExistingIsolatedGateway(
  value: unknown,
  gatewayId: string,
  request: AllocateIsolatedGatewayInput,
): boolean {
  const root = projectGatewayDesiredRootForGateway(value, gatewayId);
  const allocation = root?.allocation;
  return root !== null &&
    root.gatewayClass === "isolated" &&
    root.ownerUid === request.uid &&
    root.builderSlug === request.builderSlug &&
    allocation?.kind === ISOLATED_GATEWAY_ALLOCATION_KIND &&
    allocation.claimedByUid === request.uid &&
    allocation.leaseId === request.leaseId &&
    allocation.generation === request.generation;
}

function existingAllocationCanReplay(input: {
  gatewayExists: boolean;
  gatewayData: unknown;
  releaseExists: boolean;
  gatewayId: string;
  request: AllocateIsolatedGatewayInput;
  user: PlatformUserRecord;
}): boolean {
  const lease = input.user.activationLease;
  return [
    input.gatewayExists,
    input.releaseExists,
    exactExistingIsolatedGateway(input.gatewayData, input.gatewayId, input.request),
    lease?.leaseId === input.request.leaseId,
    lease?.generation === input.request.generation,
    lease?.status === "provisioning",
    lease?.targetGatewayId === input.gatewayId,
  ].every(Boolean);
}

export function sharedSourceRelease(value: unknown, gatewayId: string): number | null {
  const root = projectGatewayDesiredRootForGateway(value, gatewayId);
  return root &&
      root.gatewayClass === "shared" &&
      (root.desiredStatus === "running" || root.desiredStatus === "draining") &&
      root.liveRelease !== null &&
      root.desiredRelease === root.liveRelease
    ? root.liveRelease
    : null;
}

type ParkedGateway = NonNullable<AllocateIsolatedGatewayInput["parkedGateway"]>;
type ParkedSource = {
  release: number;
  liveRelease: number;
  handoffOperationId?: string;
  installedGuest?: { payload: GatewayArtifact; instanceId: string };
};
type DesiredRoot = ReturnType<typeof projectGatewayDesiredRootForGateway>;

function parkedRootMatches(root: DesiredRoot, request: AllocateIsolatedGatewayInput, parked: ParkedGateway): boolean {
  const allocation = root?.allocation;
  return root !== null &&
    root.gatewayClass === "isolated" &&
    root.desiredStatus === "paused" &&
    root.ownerUid === request.uid &&
    root.builderSlug === request.builderSlug &&
    root.sizingTier === request.sizingTier &&
    allocation?.kind === ISOLATED_GATEWAY_ALLOCATION_KIND &&
    allocation.claimedByUid === request.uid &&
    allocation.generation === parked.generation &&
    parked.generation < request.generation;
}

function rootOnLiveRelease(root: NonNullable<DesiredRoot>): boolean {
  return root.liveRelease !== null && root.desiredRelease === root.liveRelease;
}

async function readParkedRoot(
  store: PlatformStateStore,
  request: AllocateIsolatedGatewayInput,
  parked: ParkedGateway,
): Promise<NonNullable<DesiredRoot>> {
  const root = projectGatewayDesiredRootForGateway(await store.gateways.roots.get(parked.gatewayId), parked.gatewayId);
  if (!parkedRootMatches(root, request, parked)) {
    throw new IsolatedGatewayFenceError(`parked gateway ${parked.gatewayId} no longer matches ${request.uid}'s ${request.sizingTier} VM`);
  }
  return root!;
}

export async function gatewayRunsArtifact(
  store: Pick<PlatformStateStore, "gateways">,
  root: NonNullable<DesiredRoot>,
  artifact: unknown,
): Promise<boolean> {
  if (!rootOnLiveRelease(root)) return false;
  const liveArtifact = await readGatewayArtifactInStore(store, root.gatewayId, root.liveRelease);
  if (!liveArtifact) {
    throw new Error(`gateway ${root.gatewayId} release ${root.liveRelease} is unreadable`);
  }
  return isDeepStrictEqual(liveArtifact, artifact);
}

async function assertParkedGatewayRuntimeUnfenced(
  transaction: PlatformStateTransaction,
  gatewayId: string,
  owner: Stored<PlatformUserRecord> | null,
): Promise<void> {
  try {
    if (owner && isolatedRuntimeMutationFenced(owner)) throw new Error("owner restore or source transfer is unresolved");
    await assertGatewayRuntimeMutationUnfencedInStore(transaction, gatewayId);
  } catch (error) {
    if (isPlatformStateError(error)) throw error;
    throw new IsolatedGatewayFenceError(`parked gateway ${gatewayId} runtime mutation outcome is unresolved: ${error instanceof Error ? error.message : String(error)}`);
  }
}

function provisioningLease(
  lease: UserActivationLease,
  builderSlug: string,
  targetGatewayId: string,
  now: number,
): UserActivationLease {
  return { ...withActivationRequestSnapshot(lease, builderSlug), status: "provisioning", targetGatewayId, provisionedAt: now };
}

function assertParkedRootResumable(input: {
  stored: Stored<GatewayRoot> | null;
  runtime: FleetRegistryRecord | null;
  request: AllocateIsolatedGatewayInput;
  parked: ParkedGateway;
  liveRelease: number;
  handoff: boolean;
}): NonNullable<DesiredRoot> {
  const { parked } = input;
  const root = projectGatewayDesiredRootForGateway(input.stored, parked.gatewayId);
  const resumable = input.handoff && root?.desiredStatus === "running"
    ? { ...root, desiredStatus: "paused" as const } : root;
  if (![input.stored, input.stored?.retirementClaim == null, parkedRootMatches(resumable, input.request, parked),
    root?.liveRelease === input.liveRelease, root && rootOnLiveRelease(root)].every(Boolean)) {
    throw new IsolatedGatewayFenceError(`parked gateway ${parked.gatewayId} changed before resuming`);
  }
  if (input.runtime?.runtime !== "gce-vm") {
    throw new IsolatedGatewayFenceError(`parked gateway ${parked.gatewayId} is not a VM runtime`);
  }
  if (!input.handoff && (!input.runtime.vm?.instanceId || !["SUSPENDED", "TERMINATED", "STOPPED"].includes(input.runtime.vm.status ?? ""))) {
    throw new IsolatedGatewayFenceError(`parked gateway ${parked.gatewayId} is waiting for VM suspension to be recorded`);
  }
  return root!;
}

async function verifyPrewarmHandoff(
  transaction: PlatformStateTransaction,
  request: AllocateIsolatedGatewayInput,
  parked: ParkedGateway,
  expected: string | undefined,
): Promise<OperationRecord | null> {
  const prewarm = await readActiveParkedPrewarm(transaction, request.uid);
  if (prewarm && prewarm.output?.prewarmState !== "handoff") {
    throw new IsolatedGatewayFenceError("Owner computer prewarm has not released the allocation");
  }
  const handoff = prewarm?.gatewayId === parked.gatewayId ? prewarm : null;
  if ((handoff?.id ?? undefined) !== expected) throw new IsolatedGatewayFenceError("Owner computer prewarm handoff changed");
  return handoff;
}

function assertGuestHandoffInstalled(runtime: FleetRegistryRecord | null, owner: PlatformUserRecord | null, handoff: OperationRecord): void {
  const request = parkedPrewarmInput(handoff);
  if (request.mode !== GUEST_RELEASE_MODE) return;
  const expected = readRetainedGuestDisks(handoff.output?.guestDisks);
  const id = handoff.output?.previousInstanceId;
  if (!expected || typeof id !== "string" || runtime?.vm?.instanceId !== id ||
      owner?.home.homeDisk?.id !== expected.homeDiskId ||
      !guestReleaseInstalled(request.payload, id, runtime.vmImages, handoff.startedAt ?? undefined)) {
    throw new IsolatedGatewayFenceError("Guest release handoff lost installed image or retained VM authority");
  }
}

function assertInstalledGuestForAllocation(runtime: FleetRegistryRecord | null, installed: ParkedSource["installedGuest"]): void {
  if (installed && (runtime?.vm?.instanceId !== installed.instanceId ||
      !guestReleaseInstalled(installed.payload, installed.instanceId, runtime.vmImages))) {
    throw new IsolatedGatewayFenceError("Installed guest release changed before allocation");
  }
}

async function assertGuestAllocationReady(input: {
  transaction: PlatformStateTransaction; runtime: FleetRegistryRecord | null; user: PlatformUserRecord | null;
  handoff: OperationRecord | null; source: ParkedSource; gatewayId: string;
}): Promise<void> {
  const { transaction, runtime, user, handoff, source, gatewayId } = input;
  if (handoff?.input.mode === GUEST_RELEASE_MODE) {
    if (runtime?.heartbeat?.mountedCustomers.length !== 0 || !await transaction.gateways.assignments.isEmpty(gatewayId)) {
      throw new IsolatedGatewayFenceError("Owner computer prewarm handoff no longer has an empty roster");
    }
    assertGuestHandoffInstalled(runtime, user, handoff);
  } else {
    assertInstalledGuestForAllocation(runtime, source.installedGuest);
  }
}

async function resumeParkedIsolatedGateway(
  input: IsolatedLifecycleDeps & Pick<IsolatedGatewayAllocationDeps, "requireHomeReady">,
  request: AllocateIsolatedGatewayInput,
  parked: ParkedGateway,
  source: ParkedSource,
  mode: LifecycleMode,
): Promise<void> {
  const sizingKeyRead = { store: input.store, readSizingKey: input.readSizingKey, uid: request.uid, now: input.now() };
  const resume = () => withCurrentSizingKey(sizingKeyRead, ({ sizingKey, profile: sizingProfile, assertCurrent }) => input.store.transaction({ label: "disposable-gateway.resume-parked", readOnly: mode === "plan" }, async (transaction) => {
      await input.requireOwner(transaction);
      const [roots, runtime, user, assignment, pool] = await Promise.all([
        transaction.gateways.roots.getMany([parked.gatewayId, request.sourceGatewayId]),
        transaction.fleetRegistry.get(parked.gatewayId),
        transaction.users.records.get(request.uid),
        transaction.gateways.assignments.get(request.sourceGatewayId, request.uid),
        readSharedGatewayPoolConfigInStore(transaction),
      ]);
      assertCurrent(user);
      const stored = roots.get(parked.gatewayId) ?? null;
      const handoff = await verifyPrewarmHandoff(transaction, request, parked, source.handoffOperationId);
      const root = assertParkedRootResumable({ stored, runtime, request, parked, liveRelease: source.liveRelease, handoff: handoff !== null });
      await assertGuestAllocationReady({ transaction, runtime, user, handoff, source, gatewayId: parked.gatewayId });
      if (sharedSourceRelease(roots.get(request.sourceGatewayId), request.sourceGatewayId) !== source.release) {
        throw new IsolatedGatewayFenceError(`isolated gateway source ${request.sourceGatewayId} changed`);
      }
      await assertParkedGatewayRuntimeUnfenced(transaction, parked.gatewayId, user);
      const lease = user?.activationLease;
      if (!user || !lease || !isolatedAllocationFenceAllows({
        request,
        configuredSharedGatewayIds: pool?.sharedGatewayIds ?? [],
        user,
        sizingKey,
        sizingProfile,
        assignment,
      })) {
        throw new IsolatedGatewayFenceError(`isolated gateway demand fence changed for ${request.uid}`);
      }
      input.requireHomeReady({ user, request, sizingProfile });
      if (mode === "plan") return;
      const now = input.now();
      await transaction.gateways.roots.patch(parked.gatewayId, {
        desiredStatus: "running",
        allocation: { ...root.allocation!, leaseId: request.leaseId, generation: request.generation },
        updatedAt: now,
        updatedBy: ISOLATED_GATEWAY_LIFECYCLE_ACTOR,
      }, { revision: stored!.revision });
      await transaction.users.records.setActivationLease(
        request.uid,
        provisioningLease(lease, request.builderSlug, parked.gatewayId, now),
        exactLeaseFence(lease, ["requested"]),
      );
    }));
  if (mode === "plan") {
    await resume();
    return;
  }
  await input.mutations({
    actor: ISOLATED_GATEWAY_LIFECYCLE_ACTOR,
    forced: false,
    what: "resume-parked-builder-gateway",
    why: "Reuse the owner's suspended VM for the next activation lease",
    target: { uid: request.uid, gatewayId: parked.gatewayId },
    preActionStatus: { desiredStatus: "paused", generation: parked.generation },
    mutation: { desiredStatus: "running", leaseId: request.leaseId, generation: request.generation },
    action: resume,
  });
}

const WAITING_FOR_GUEST_RELEASE = "The retained computer is waiting for its in-guest release";

async function resumeMatchingGuestRelease(options: {
  input: IsolatedLifecycleDeps & Pick<IsolatedGatewayAllocationDeps, "requireHomeReady">;
  request: AllocateIsolatedGatewayInput; parked: ParkedGateway; root: NonNullable<DesiredRoot>;
  source: { release: number; artifact: GatewayArtifact }; mode: LifecycleMode;
}): Promise<string> {
  const { input, request, parked, root, source, mode } = options;
  if (await gatewayRunsArtifact(input.store, root, source.artifact)) {
    await resumeParkedIsolatedGateway(input, request, parked, { release: source.release, liveRelease: root.liveRelease! }, mode);
    return parked.gatewayId;
  }
  if (!hasCompleteGuestRelease(source.artifact)) {
    throw new IsolatedGatewayFenceError("Same-tier guest upgrade requires the exact immutable gateway, edge and OpenClaw release");
  }
  const runtime = await input.store.fleetRegistry.get(parked.gatewayId);
  const live = await readGatewayArtifactInStore(input.store, parked.gatewayId, root.liveRelease);
  const instanceId = runtime?.vm?.instanceId;
  if (live && instanceId && rootOnLiveRelease(root) && guestReleaseImagesMatch(live, source.artifact) &&
    guestReleaseInstalled(source.artifact, instanceId, runtime.vmImages)) {
    await resumeParkedIsolatedGateway(input, request, parked, { release: source.release, liveRelease: root.liveRelease!,
      installedGuest: { instanceId, payload: source.artifact } }, mode);
    return parked.gatewayId;
  }
  if (mode === "apply") {
    const queued = await enqueueDemandGuestRelease(input.store, {
      uid: request.uid, gatewayId: parked.gatewayId, demandSource: { gatewayId: request.sourceGatewayId, release: source.release },
      payload: source.artifact, createdBy: ISOLATED_GATEWAY_LIFECYCLE_ACTOR,
    });
    if (queued.status === "ineligible") throw new IsolatedGatewayFenceError(queued.reason);
    if (queued.status === "queued" && queued.previousRefusal) {
      throw new IsolatedGatewayFenceError(`${WAITING_FOR_GUEST_RELEASE}; the last attempt did not start: ${queued.previousRefusal}`);
    }
  }
  throw new IsolatedGatewayFenceError(WAITING_FOR_GUEST_RELEASE);
}

async function parkedVmWasArchived(
  state: Pick<PlatformStateStore, "users">,
  uid: string,
  gatewayId: string,
): Promise<boolean> {
  const archive = (await state.users.records.get(uid))?.home.homeArchive;
  return archive?.phase === "archived" && archive.gatewayId === gatewayId;
}

async function resumeOrRetireParkedGateway(
  input: IsolatedLifecycleDeps & Pick<IsolatedGatewayAllocationDeps, "requireHomeReady">,
  request: AllocateIsolatedGatewayInput,
  parked: ParkedGateway,
  source: { release: number; artifact: GatewayArtifact },
  mode: LifecycleMode,
): Promise<string | null> {
  const root = await readParkedRoot(input.store, request, parked);
  const archived = await parkedVmWasArchived(input.store, request.uid, parked.gatewayId);
  const sameProfile = root.sizingProfile === request.sizingKey;
  if (sameProfile && !archived) return resumeMatchingGuestRelease({ input, request, parked, root, source, mode });
  const retirement = await retireOwnedIsolatedGateway(input, {
    uid: request.uid,
    builderSlug: request.builderSlug,
    gatewayId: parked.gatewayId,
    generation: parked.generation,
    reason: "parked-computer-replaced",
  }, mode);
  if (!retirement.retired) {
    const replaced = sameProfile ? "has an archived home" : `was not created from sizing profile ${request.sizingKey}`;
    throw new IsolatedGatewayFenceError(`parked gateway ${parked.gatewayId} ${replaced} and could not be retired`);
  }
  return null;
}

async function matchingParkedGateway(
  state: Pick<PlatformStateStore, "gateways" | "fleetRegistry" | "config">,
  request: AllocateIsolatedGatewayInput,
): Promise<ParkedGateway | undefined> {
  if (ephemeralPodHomeGiB(await state.config.orchestrator.getSizingProfile(request.sizingKey)) !== undefined) return undefined;
  const roots = await state.gateways.roots.list({ gatewayClass: "isolated", ownerUid: request.uid });
  const matches: ParkedGateway[] = [];
  for (const root of roots) {
    if (!root.allocation || root.sizingProfile !== request.sizingKey) continue;
    const parked = { gatewayId: root.gatewayId, generation: root.allocation.generation };
    const projected = projectGatewayDesiredRootForGateway(root, root.gatewayId);
    if (projected && parkedRootMatches(projected, request, parked) &&
        (await state.fleetRegistry.get(root.gatewayId))?.runtime === "gce-vm") {
      matches.push(parked);
    }
  }
  if (matches.length > 1) throw new IsolatedGatewayFenceError("More than one parked computer matches the current Shared release");
  return matches[0];
}

async function assertNoParkedGatewayAvailable(
  state: Pick<PlatformStateStore, "gateways" | "fleetRegistry" | "config">,
  request: AllocateIsolatedGatewayInput,
  plannedReplacement: ParkedGateway | undefined,
): Promise<void> {
  const available = await matchingParkedGateway(state, request);
  if (available && available.gatewayId !== plannedReplacement?.gatewayId) {
    throw new IsolatedGatewayFenceError("A matching parked computer became available before allocation");
  }
}

async function readAllocationSource(
  store: PlatformStateStore,
  request: AllocateIsolatedGatewayInput,
): Promise<{ release: number; artifact: GatewayArtifact }> {
  const poolConfig = await readSharedGatewayPoolConfigInStore(store);
  if (!poolConfig?.sharedGatewayIds.includes(request.sourceGatewayId)) {
    throw new IsolatedGatewayFenceError(
      `isolated gateway source ${request.sourceGatewayId} is not a shared pool member`,
    );
  }
  const release = sharedSourceRelease(
    await store.gateways.roots.get(request.sourceGatewayId),
    request.sourceGatewayId,
  );
  if (release === null) {
    throw new IsolatedGatewayFenceError(`isolated gateway source ${request.sourceGatewayId} is unavailable`);
  }
  if (request.targetArtifact !== undefined) {
    return { release, artifact: request.targetArtifact };
  }
  const artifact = await readGatewayArtifactInStore(store, request.sourceGatewayId, release);
  if (!artifact) {
    throw new Error(
      `isolated gateway source ${request.sourceGatewayId} release ${release} is unreadable`,
    );
  }
  return { release, artifact };
}

async function checkHomeReadiness(input: IsolatedGatewayAllocationDeps, request: AllocateIsolatedGatewayInput, gatewayId: string): Promise<void> {
  const sizingKeyRead = { store: input.store, readSizingKey: input.readSizingKey, uid: request.uid, now: input.now() };
  await withCurrentSizingKey(sizingKeyRead, ({ profile: sizingProfile }) => input.store.transaction(
    { label: "isolated-gateway.home-readiness", readOnly: true },
    async (transaction) => {
      const [existingGateway, existingRelease, user] = await Promise.all([
        transaction.gateways.roots.get(gatewayId),
        transaction.gateways.releases.get(gatewayId, 1),
        transaction.users.records.get(request.uid),
      ]);
      if (!user) throw new IsolatedGatewayFenceError(`isolated gateway owner ${request.uid} is missing`);
      if (existingAllocationCanReplay({
        gatewayExists: existingGateway !== null,
        gatewayData: existingGateway,
        releaseExists: existingRelease !== null,
        gatewayId,
        request,
        user,
      })) return;
      input.requireHomeReady({ user, request, sizingProfile });
    },
  ));
}

async function resumeGuestPrewarmHandoff(
  input: IsolatedGatewayAllocationDeps, request: AllocateIsolatedGatewayInput, source: { release: number; artifact: GatewayArtifact },
  prewarm: OperationRecord, mode: LifecycleMode,
): Promise<IsolatedGatewayAllocation> {
  const { gatewayId, generation, mode: upgradeMode } = parkedPrewarmInput(prewarm);
  const root = projectGatewayDesiredRootForGateway(await input.store.gateways.roots.get(gatewayId), gatewayId);
  if (!root || root.sizingProfile !== request.sizingKey) throw new IsolatedGatewayFenceError("Owner computer prewarm handoff sizing changed");
  const guestArtifact = upgradeMode === GUEST_RELEASE_MODE
    ? await readGatewayArtifactInStore(input.store, root.gatewayId, root.liveRelease) : null;
  const matches = guestArtifact ? guestReleaseImagesMatch(guestArtifact, source.artifact)
    : await gatewayRunsArtifact(input.store, root, source.artifact);
  if (!matches) throw new IsolatedGatewayFenceError("Owner computer prewarm handoff no longer matches the current Shared release");
  await resumeParkedIsolatedGateway(input, request, { gatewayId, generation }, {
    release: source.release, liveRelease: root.liveRelease!, handoffOperationId: prewarm.id,
  }, mode);
  return { gatewayId, outcome: "resumed" };
}

export async function allocateIsolatedGateway(
  input: IsolatedGatewayAllocationDeps,
  request: AllocateIsolatedGatewayInput,
  mode: LifecycleMode = "apply",
): Promise<IsolatedGatewayAllocation> {
  await checkPlacementOwner(input);
  const gatewayId = allocatedIsolatedGatewayId(request);
  await checkHomeReadiness(input, request, gatewayId);
  const prewarm = await readActiveParkedPrewarm(input.store, request.uid);
  if (prewarm && prewarm.output?.prewarmState !== "handoff") throw new IsolatedGatewayFenceError("Owner computer prewarm has not released the allocation");
  const source = await readAllocationSource(input.store, request);
  const ephemeralHome = ephemeralPodHomeGiB(await input.store.config.orchestrator.getSizingProfile(request.sizingKey)) !== undefined;
  if (ephemeralHome && (prewarm || request.parkedGateway)) {
    throw new IsolatedGatewayFenceError("Ephemeral allocation requires a fresh gateway");
  }
  if (prewarm?.output?.prewarmState === "handoff") return resumeGuestPrewarmHandoff(input, request, source, prewarm, mode);
  const parked = request.parkedGateway ?? await matchingParkedGateway(input.store, request);
  if (parked) {
    const resumed = await resumeOrRetireParkedGateway(input, request, parked, source, mode);
    if (resumed) return { gatewayId: resumed, outcome: "resumed" };
  }
  if (mode === "apply") await input.ensureAuthSecret({ namespace: input.namespace, gatewayId });

  const now = input.now();
  const sizingKeyRead = { store: input.store, readSizingKey: input.readSizingKey, uid: request.uid, now };

  await withCurrentSizingKey(sizingKeyRead, ({ sizingKey, profile: sizingProfile, assertCurrent }) => input.store.transaction({ label: "disposable-gateway.allocate", readOnly: mode === "plan" }, async (transaction) => {
    await input.requireOwner(transaction);
    const [
      existingGateway,
      existingRelease,
      user,
      assignment,
      currentSource,
      currentPool,
    ] = await Promise.all([
      transaction.gateways.roots.get(gatewayId),
      transaction.gateways.releases.get(gatewayId, 1),
      transaction.users.records.get(request.uid),
      transaction.gateways.assignments.get(request.sourceGatewayId, request.uid),
      transaction.gateways.roots.get(request.sourceGatewayId),
      readSharedGatewayPoolConfigInStore(transaction),
    ]);
    assertCurrent(user);
    if (!user) {
      throw new IsolatedGatewayFenceError(`isolated gateway owner ${request.uid} is missing`);
    }
    if (existingGateway || existingRelease) {
      if (existingAllocationCanReplay({
        gatewayExists: existingGateway !== null,
        gatewayData: existingGateway,
        releaseExists: existingRelease !== null,
        gatewayId,
        request,
        user,
      })) {
        return;
      }
      throw new IsolatedGatewayFenceError(`isolated gateway id collision at ${gatewayId}`);
    }
    if (sharedSourceRelease(currentSource, request.sourceGatewayId) !== source.release) {
      throw new IsolatedGatewayFenceError(`isolated gateway source ${request.sourceGatewayId} changed`);
    }
    const allocatedShardId = resolveAllocatedShardId(
      request.uid,
      user.agentStoreShardId,
      request.sourceGatewayId,
      currentSource?.agentStoreShardId,
    );
    const lease = user.activationLease;
    if (!lease || !isolatedAllocationFenceAllows({
      request,
      configuredSharedGatewayIds: currentPool?.sharedGatewayIds ?? [],
      user,
      sizingKey,
      sizingProfile,
      assignment,
    })) {
      throw new IsolatedGatewayFenceError(`isolated gateway demand fence changed for ${request.uid}`);
    }
    if (await readActiveParkedPrewarm(transaction, request.uid)) throw new IsolatedGatewayFenceError("Owner computer prewarm changed before fresh allocation");
    await assertNoParkedGatewayAvailable(transaction, request, mode === "plan" ? parked : undefined);
    input.requireHomeReady({ user, request, sizingProfile });
    if (mode === "plan") return;
    await writeInitialGatewayReleaseInTransaction(transaction, {
      gatewayId,
      config: buildIsolatedGatewayConfig(gatewayId, request, sizingProfile, allocatedShardId),
      artifact: source.artifact,
      createdBy: ISOLATED_GATEWAY_LIFECYCLE_ACTOR,
      now,
      desiredStatus: "running",
    });
    await transaction.users.records.setActivationLease(
      request.uid,
      provisioningLease(lease, request.builderSlug, gatewayId, now),
      exactLeaseFence(lease, ["requested"]),
    );
  }));
  return { gatewayId, outcome: "allocated" };
}

function refreshFenceHolds(input: {
  current: PlatformUserRecord;
  lease: UserActivationLease;
  assigned: GatewayAssignment;
  root: unknown;
  request: AllocateIsolatedGatewayInput;
  sourceGatewayId: string;
}): boolean {
  const { current, request, sourceGatewayId } = input;
  return userAllowsInteractiveAccess(current) && allocationLeaseMatches(request, input.lease) &&
    current.gateway?.gatewayId === sourceGatewayId && current.fences.migration === undefined &&
    current.slug === request.builderSlug && sharedSourceRelease(input.root, sourceGatewayId) !== null &&
    refreshedSourceAssignmentMatches(input.assigned, request, sourceGatewayId);
}

function refreshedSourceAssignmentMatches(
  assigned: GatewayAssignment,
  request: AllocateIsolatedGatewayInput,
  sourceGatewayId: string,
): boolean {
  return assigned.uid === request.uid && assigned.slug === request.builderSlug &&
    assigned.gatewayId === sourceGatewayId && assigned.state === "serving" &&
    typeof assigned.epoch === "number" && Number.isSafeInteger(assigned.epoch) && assigned.epoch >= 0;
}

function hasLegacyAllocationSizing(lease: UserActivationLease | null, sizingKey: string): boolean {
  return lease?.sizingKey === sizingKey && lease.entitlementTier === undefined && lease.sizingTier === undefined;
}

function allocationSnapshotIsCurrent(
  request: AllocateIsolatedGatewayInput,
  sizingKey: string,
  sizingTier: string,
  sourceGatewayId: string,
  sourceAssignmentEpoch: number | undefined,
): boolean {
  return sizingKey === request.sizingKey && sizingTier === request.sizingTier &&
    sourceGatewayId === request.sourceGatewayId && sourceAssignmentEpoch === request.sourceAssignmentEpoch;
}

type RefreshRequestedAllocationInput = AllocateIsolatedGatewayInput & { refreshOnly?: true };

async function assertCurrentRefreshOnlyLease(
  input: IsolatedLifecycleDeps,
  request: RefreshRequestedAllocationInput,
): Promise<void> {
  if (!request.refreshOnly) return;
  const { store, readSizingKey } = input;
  await withCurrentSizingKey({ store, readSizingKey, uid: request.uid, now: input.now() },
    ({ sizingKey, profile, assertCurrent }) => store.transaction({
      label: "disposable-gateway.verify-current-allocation",
      readOnly: true,
    }, async (transaction) => {
      await input.requireOwner(transaction);
      const [current, root, assigned] = await Promise.all([
        transaction.users.records.get(request.uid),
        transaction.gateways.roots.get(request.sourceGatewayId),
        transaction.gateways.assignments.get(request.sourceGatewayId, request.uid),
      ]);
      assertCurrent(current);
      const lease = current?.activationLease;
      if (!current || !lease || !assigned ||
          !refreshFenceHolds({ current, lease, assigned, root, request, sourceGatewayId: request.sourceGatewayId }) ||
          !allocationSizingKeyMatches(request, lease, sizingKey, profile) ||
          !allocationAssignmentMatches(request, assigned)) {
        throw new IsolatedGatewayFenceError(`isolated gateway demand fence changed for ${request.uid}`);
      }
    }));
}

export async function refreshRequestedAllocation(
  input: IsolatedLifecycleDeps,
  request: RefreshRequestedAllocationInput,
  mode: LifecycleMode = "apply",
): Promise<boolean> {
  await checkPlacementOwner(input);
  const initial = await input.store.users.records.get(request.uid);
  if (!initial) throw new IsolatedGatewayFenceError("User owner disappeared");
  const sizingKey = await input.readSizingKey(request.uid, input.now());
  const sizingProfile = sizingKey === null ? null : await input.store.config.orchestrator.getSizingProfile(sizingKey);
  if (sizingKey === null || sizingProfile?.isolation !== "isolated") throw new IsolatedGatewayFenceError("User tier no longer authorizes this allocation");
  const sourceGatewayId = initial.gateway?.gatewayId;
  if (!sourceGatewayId) throw new IsolatedGatewayFenceError("Isolated allocation has no current source");
  const sourceAssignmentEpoch = (await input.store.gateways.assignments.get(sourceGatewayId, request.uid))?.epoch;
  const repairsLegacySizing = hasLegacyAllocationSizing(initial.activationLease, sizingKey) && sizingKey === request.sizingKey;
  if (!repairsLegacySizing && allocationSnapshotIsCurrent(
    request, sizingKey, sizingProfile.sizingTier, sourceGatewayId, sourceAssignmentEpoch,
  )) {
    await assertCurrentRefreshOnlyLease(input, request);
    return false;
  }
  const refresh = () => {
      const sizingKeyRead = { store: input.store, readSizingKey: input.readSizingKey, uid: request.uid, now: input.now() };
      return withCurrentSizingKey(sizingKeyRead, ({ sizingKey: currentSizingKey, profile: currentProfile, assertCurrent }) => input.store.transaction({ label: "disposable-gateway.refresh-allocation", readOnly: mode === "plan" }, async (transaction) => {
        await input.requireOwner(transaction);
        const [current, root, assigned] = await Promise.all([
          transaction.users.records.get(request.uid),
          transaction.gateways.roots.get(sourceGatewayId),
          transaction.gateways.assignments.get(sourceGatewayId, request.uid),
        ]);
        assertCurrent(current);
        const lease = current?.activationLease ?? null;
        if (!current || !lease || !assigned || currentSizingKey !== sizingKey ||
            currentProfile?.isolation !== "isolated" || currentProfile.sizingTier !== sizingProfile.sizingTier ||
            (repairsLegacySizing && !hasLegacyAllocationSizing(lease, sizingKey)) ||
            !refreshFenceHolds({ current, lease, assigned, root, request, sourceGatewayId })) {
          throw new IsolatedGatewayFenceError("Isolated allocation changed before refreshing its source or tier");
        }
        if (mode === "plan") return;
        await transaction.users.records.setActivationLease(request.uid, {
          ...lease, entitlementTier: sizingKey, sizingTier: sizingProfile.sizingTier,
          sourceGatewayId, sourceAssignmentEpoch: assigned.epoch,
        }, exactLeaseFence(lease, ["requested"]));
      }));
  };
  if (mode === "plan") {
    await refresh();
    return true;
  }
  await input.mutations({
    actor: ISOLATED_GATEWAY_LIFECYCLE_ACTOR, forced: false, what: "refresh-builder-allocation", why: "Honor the current sizing profile and serving Shared assignment while storage is being prepared",
    target: { uid: request.uid }, preActionStatus: { leaseId: request.leaseId, generation: request.generation }, mutation: { tier: sizingKey, sourceGatewayId },
    action: refresh,
  });
  return true;
}
