import { expiredRebuildPreparationRetirementId } from "./lib/rebuild-source-retirement.js";
import { createHash } from "node:crypto";
import type { Request, Router } from "express";
import { resolveImmutableGatewayRelease, type CentralReleaseAuthority } from "@octogee/core/artifact-registry";
import { createAdminFleetMutationRunner, respondToAdminFleetMutationError } from "@octogee/core/admin-fleet-router";
import { builderHasActiveEnvironmentRollout, builderHasDurableReleaseSelection, builderHasPreparedRebuildDestination, durableRebuildAllowsSourceHome, durableRebuildCandidateRuntime, durableRebuildPreparationExpired, durableRebuildSourceLeaseMatches, readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import { initialGatewayReleaseDocuments, readGatewayArtifactInStore, writeInitialGatewayReleaseInTransaction } from "@octogee/core/gateway-live-release";
import { hasComputerShape, operatorIsolatedGatewayConfig } from "@octogee/core/operator-isolated-gateway";
import { admitAdminDryRunMarker } from "@octogee/core/admin-dry-run";
import { requireClientPlacementOwner } from "@octogee/core/placement-automation-owner";
import { FleetMutationIdempotencyError } from "@octogee/core/normal-fleet-mutation";
import { PLACEMENT_MIGRATION_KIND } from "@octogee/core/placement-migrations";
import type { FleetRegistryRecord, GatewayAssignment, GatewayRoot, OperationRecord, PlatformStateStore, PlatformStateTransaction, PlatformUserRecord } from "@octogee/core/platform-state";
import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import { isolatedGatewayId } from "@octogee/shared/types/isolated-gateway-id";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import { isValidGatewayId } from "@octogee/shared/types/glm";
import { dualReadIsolatedProfileImage } from "@octogee/shared/types/gateway-releases";
import { provisioningRuntimeDoc } from "./converge-gateway.js";
import { immutableImageDigest, readVerifiedGatewayOpenClawBuild, type VerifiedOpenClawBuild } from "./lib/verified-openclaw-build.js";

const PATH = "/users/:uid/durable-rebuild";
const SOURCE = "operator-durable-rebuild";
const NO_STORE = { "Cache-Control": "no-store" };
const PREVIEW_ID = /^rebuild-[a-f0-9]{64}$/u;
const IMMUTABLE_DIGEST = /^sha256:[a-f0-9]{64}$/u;
const SOURCE_SHA = /^[a-f0-9]{40}$/u;

interface WakeLease {
  leaseId: string;
  generation: number;
}

interface Selection {
  uid: string;
  toGatewayId: string;
  sourceSha: string;
  manifestDigest: string;
  ownerRequested?: true;
  environmentBuilderRollout?: true;
}

export interface DurableRebuildPreflightScope extends Selection {
  userSlug: string;
  fromGatewayId: string;
  expectedSourceEpoch: number;
  sourceInstanceId?: string;
  sourcePodUid?: string;
  sourceConfigRevision?: string;
  sourcePayloadHash?: string;
  targetInstanceId: string;
  targetRelease: Pick<VerifiedOpenClawBuild, "release" | "openclawSourceSha" | "payloadHash">;
}

export interface DurableRebuildCompatibility {
  configRevision: string;
  workspaceCheckpoint: string;
  scheduleCheckpoint: string;
  skippedSettings: readonly { path: string; reason: "target_rejected" }[];
  heldSchedules: readonly { id: string; reason: string }[];
}

export interface AdminDurableRebuildDeps {
  store: PlatformStateStore;
  releaseEnvironment?: "test" | "prod" | null;
  releaseAuthority?: CentralReleaseAuthority;
  verifyPreflight?: (scope: DurableRebuildPreflightScope) => Promise<DurableRebuildCompatibility | null>;
  now?: () => number;
}

class RebuildRequestError extends Error {
  constructor(readonly status: number, message: string) {
    super(message);
  }
}

function selection(req: Request, confirmation: boolean, owner: boolean): Selection {
  const { uid, body } = releaseRequest(req, owner);
  const { toGatewayId, sourceSha, manifestDigest } = body;
  if (Object.keys(body).length !== (confirmation ? 4 : 3) ||
      !isValidGatewayId(toGatewayId) || typeof sourceSha !== "string" || !SOURCE_SHA.test(sourceSha) ||
      typeof manifestDigest !== "string" || !IMMUTABLE_DIGEST.test(manifestDigest)) {
    throw new RebuildRequestError(400, "An exact target and immutable manifest digest are required");
  }
  return { uid, toGatewayId, sourceSha, manifestDigest, ...(owner ? { ownerRequested: true } : {}) };
}

function expectedAssignment(id: unknown, epoch: unknown) {
  if (id === undefined && epoch === undefined) return null;
  if (!isValidGatewayId(id) || typeof epoch !== "number" || !Number.isSafeInteger(epoch) || epoch < 0) {
    throw new RebuildRequestError(400, "An exact source assignment and immutable release are required");
  }
  return { gatewayId: id, epoch };
}

function releaseRequest(req: Pick<Request, "params" | "body" | "uid">, owner: boolean) {
  const uid = owner ? req.uid : req.params.uid;
  const body: unknown = req.body;
  if (typeof uid !== "string" || !uid || uid.length > 128 || uid.includes("/") ||
      body === null || typeof body !== "object" || Array.isArray(body)) {
    throw new RebuildRequestError(400, "An exact owner and release are required");
  }
  return { uid, body: body as Record<string, unknown> };
}

function preparationSizing(value: unknown): string | undefined {
  if (value === undefined) return undefined;
  if (typeof value !== "string" || !/^[a-z0-9_-]{1,64}$/.test(value)) {
    throw new RebuildRequestError(400, "The requested Builder size is invalid");
  }
  return value;
}

function ownerPreparationFields(source: ReturnType<typeof expectedAssignment>, payloadHash: unknown, sizing: string | undefined) {
  if (!source || sizing !== undefined || typeof payloadHash !== "string" || !/^[a-f0-9]{64}$/u.test(payloadHash)) {
    throw new RebuildRequestError(400, "An owner switch requires the exact active Builder source");
  }
  return { ownerRequested: true as const, sourcePayloadHash: payloadHash };
}

interface CandidatePreparation {
  uid: string;
  sourceSha: string;
  manifestDigest: string;
  expectedSource: ReturnType<typeof expectedAssignment>;
  sizingProfile?: string;
  sourcePayloadHash?: string;
  ownerRequested?: true;
  environmentBuilderRollout?: true;
}

function preparation(req: Pick<Request, "params" | "body" | "uid">, owner = false, environment = false): CandidatePreparation {
  const { uid, body } = releaseRequest(req, owner);
  const { sourceSha, manifestDigest, sourceGatewayId, sourceAssignmentEpoch, sourcePayloadHash } = body;
  const expectedSource = expectedAssignment(sourceGatewayId, sourceAssignmentEpoch);
  const sizingProfile = preparationSizing(body.sizingProfile);
  const ownerFields = owner || environment ? ownerPreparationFields(expectedSource, sourcePayloadHash, sizingProfile) : undefined;
  const purpose = environment ? { sourcePayloadHash: ownerFields?.sourcePayloadHash } : ownerFields;
  if (Object.keys(body).length !== (expectedSource ? 4 : 2) + Number(sizingProfile !== undefined) + Number(owner || environment) ||
      typeof sourceSha !== "string" || !SOURCE_SHA.test(sourceSha) ||
      typeof manifestDigest !== "string" || !IMMUTABLE_DIGEST.test(manifestDigest)) {
    throw new RebuildRequestError(400, "An exact source assignment and immutable release are required");
  }
  return { uid, sourceSha, manifestDigest, expectedSource, ...purpose, ...(sizingProfile ? { sizingProfile } : {}) };
}

function currentSharedPod(runtime: FleetRegistryRecord | null, now: number) {
  const observed = runtime?.kubernetes;
  if (runtime?.runtime !== "cluster" || observed?.status !== "ready" ||
      observed.totalPods !== 1 || observed.readyPods !== 1 || observed.pods?.length !== 1 ||
      observed.observedAt > now || now - observed.observedAt > GATEWAY_UNREACHABLE_AFTER_MS) return null;
  return observed.pods[0].uid;
}

function hasRecoverableSharedLease(user: PlatformUserRecord) {
  const { home, activationLease } = user;
  return ![home.homeDisk, home.computer, home.homeArchive, home.homeStorage, home.homeMigration, home.homeErasure].some(Boolean) &&
    activationLease && ["parked", "requested", "provisioning"].includes(activationLease.status);
}

function sameRecoveredOwner(input: Readonly<Record<string, unknown>>, user: PlatformUserRecord, assignment: GatewayAssignment) {
  return input.durableRecovery === true && input.uid === user.uid &&
    input.userSlug === user.slug && input.toGatewayId === assignment.gatewayId;
}

function validSourceRevision(revision: unknown): revision is string {
  return typeof revision === "string" && SOURCE_SHA.test(revision);
}

async function sourceConfigRevision(tx: PlatformStateTransaction, user: PlatformUserRecord, assignment: GatewayAssignment) {
  const last = assignment.updatedByOperationId ? await tx.journal.operations.get(assignment.updatedByOperationId) : null;
  const attempt = last?.restoreAttempt;
  const checkpoint = attempt?.sourceConfigCheckpoint as { commit?: string } | undefined;
  const revision = attempt?.expectedSystemConfigCommit ?? checkpoint?.commit;
  if (last?.kind !== PLACEMENT_MIGRATION_KIND || last.status !== "succeeded" || !sameRecoveredOwner(last.input, user, assignment) ||
      attempt?.phase !== "acknowledged" || attempt.assignmentEpoch !== assignment.epoch ||
      !validSourceRevision(revision)) {
    throw new RebuildRequestError(409, "The Shared source has no acknowledged owner-specific durable configuration revision");
  }
  return revision;
}

async function readServingOwner(tx: PlatformStateTransaction, uid: string, failure: string) {
  const [user, assignments] = await Promise.all([tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid)]);
  const serving = assignments.filter(row => row.state === "serving");
  const assignment = serving.length === 1 ? serving[0] : undefined;
  if (!user?.slug || user.openclaw.status !== "complete" || user.openclaw.managedBy === "operator" ||
      !accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle }) ||
      !assignment || user.gateway?.gatewayId !== assignment.gatewayId || assignment.slug !== user.slug ||
      user.fences.restoreFence || user.fences.sourceTransferFence) throw new RebuildRequestError(409, failure);
  return { user, slug: user.slug, assignment };
}

function nativeSourceInstance(source: GatewayRoot, runtime: FleetRegistryRecord | null, uid: string): string | undefined {
  return source.ownerUid === uid && source.allocation?.ephemeralHomeGiB === undefined &&
    runtime?.runtime === "gce-vm" && runtime.vm?.status === "RUNNING" ? runtime.vm.instanceId ?? undefined : undefined;
}

function requireActiveBuilderOwner(user: PlatformUserRecord, assignment: GatewayAssignment, source: GatewayRoot | null) {
  const lease = user.activationLease;
  if (source?.gatewayClass !== "isolated" || source.ownerUid !== user.uid || source.builderSlug !== user.slug ||
      source.allocation?.claimedByUid !== user.uid || lease?.status !== "active" ||
      lease.targetGatewayId !== assignment.gatewayId || lease.returnOperationId !== undefined ||
      !candidateAllocationMatches(source, lease)) {
    throw new RebuildRequestError(403, "An active owned Builder is required");
  }
}

async function verifyActiveOwnerBuild(transaction: PlatformStateTransaction, source: GatewayRoot | null, now: number) {
  if (source?.liveRelease == null) throw new RebuildRequestError(409, "The running Builder release is unavailable");
  const build = await readVerifiedGatewayOpenClawBuild(transaction, source.gatewayId, source.liveRelease, {
    listClusterPods: async () => { throw new Error("Expected an isolated Builder"); }, now,
  });
  if (!build) throw new RebuildRequestError(409, "The running Builder release is unavailable");
  return build;
}

async function requireUnpinnedEnvironmentBuilder(transaction: PlatformStateTransaction, uid: string) {
  if (await builderHasDurableReleaseSelection(transaction, uid)) {
    throw new RebuildRequestError(409, "The Builder has an accepted owner release selection");
  }
}

async function readOwnerRebuildSource(deps: AdminDurableRebuildDeps, uid: string) {
  return deps.store.transaction({ label: "owner.rebuild.source", readOnly: true }, async tx => {
    const { user, assignment } = await readServingOwner(tx, uid, "An active owned Builder is required");
    const gatewayId = assignment.gatewayId;
    const source = await tx.gateways.roots.get(gatewayId);
    requireActiveBuilderOwner(user, assignment, source);
    const build = await verifyActiveOwnerBuild(tx, source, (deps.now ?? Date.now)());
    const artifact = await readGatewayArtifactInStore(tx, gatewayId, build.release);
    if (!artifact) throw new RebuildRequestError(409, "The running Builder release is unavailable");
    const openclawVersion = /^[a-f0-9]{7,40}-oc(\d{4}\.\d+\.\d+(?:-[A-Za-z0-9.]+)?)(?:@|$)/u.exec(artifact.imageTag)?.[1] ?? null;
    return { sourceGatewayId: gatewayId, sourceAssignmentEpoch: assignment.epoch,
      running: { payloadHash: build.payloadHash, openclawSourceSha: build.openclawSourceSha, openclawVersion } };
  });
}

function requiresActiveBuilderLease(input: { ownerRequested?: true; environmentBuilderRollout?: true }): boolean {
  return input.ownerRequested === true || input.environmentBuilderRollout === true;
}

async function readSourceIdentity(tx: PlatformStateTransaction, user: PlatformUserRecord, assignment: GatewayAssignment,
  gateway: { source: GatewayRoot | null; runtime: FleetRegistryRecord | null; requireActiveLease?: boolean }, now: number) {
  const { source, runtime, requireActiveLease = false } = gateway;
  if (source?.desiredStatus !== "running" || source.retirementClaim || source.runtimeRestartFence) {
    throw new RebuildRequestError(409, "Source gateway changed before destination preparation");
  }
  if (source.gatewayClass === "isolated") {
    const sourceInstanceId = nativeSourceInstance(source, runtime, user.uid);
    if (!sourceInstanceId) throw new RebuildRequestError(409, "A running persistent Builder VM is required for a planned rebuild");
    if (!durableRebuildSourceLeaseMatches({
      lease: user.activationLease, fromGatewayId: assignment.gatewayId, isSharedSource: false, requireActiveLease,
    })) {
      throw new RebuildRequestError(409, "The Builder source has an active or conflicting activation lease");
    }
    if (!durableRebuildAllowsSourceHome(user, assignment.gatewayId)) {
      throw new RebuildRequestError(409, "The native source has unsettled or changed home preparation custody");
    }
    return { sourceInstanceId };
  }
  const sourcePodUid = currentSharedPod(runtime, now);
  if (source.gatewayClass !== "shared" || !sourcePodUid || !hasRecoverableSharedLease(user)) {
    throw new RebuildRequestError(409, "The Shared source has no eligible activation or has retained native home custody");
  }
  return { sourcePodUid, sourceConfigRevision: await sourceConfigRevision(tx, user, assignment) };
}

interface CandidateIdentity {
  uid: string;
  sourceGatewayId: string;
  sourceAssignmentEpoch: number;
  payloadHash: string;
  allocation: WakeLease;
}

function requireExistingCandidate(existing: GatewayRoot, existingHash: string | undefined,
  marker: ReturnType<typeof readDurableRebuildCandidateHome>, scope: CandidateIdentity) {
  const { uid, allocation, payloadHash, sourceGatewayId, sourceAssignmentEpoch } = scope;
  if (existing.ownerUid !== uid || !candidateAllocationMatches(existing, allocation) || existing.desiredStatus !== "running" ||
      existingHash !== payloadHash || marker?.phase !== "preparing" || marker.uid !== uid ||
      marker.sourceGatewayId !== sourceGatewayId || marker.sourceAssignmentEpoch !== sourceAssignmentEpoch ||
      marker.targetRelease.payloadHash !== payloadHash) {
    throw new RebuildRequestError(409, "The recorded destination no longer matches this preparation");
  }
}

function candidateAllocationMatches(root: GatewayRoot | null, allocation: WakeLease): boolean {
  return root?.allocation?.leaseId === allocation.leaseId && root.allocation.generation === allocation.generation;
}

async function existingCandidate(tx: PlatformStateTransaction, gatewayId: string, scope: CandidateIdentity) {
  const { uid, sourceGatewayId } = scope;
  const [existing, existingRelease, existingRuntime, active] = await Promise.all([
    tx.gateways.roots.get(gatewayId), tx.gateways.releases.get(gatewayId, 1), tx.fleetRegistry.get(gatewayId),
    tx.journal.operations.listForUid(uid, { kind: PLACEMENT_MIGRATION_KIND, statuses: ["pending", "running"] }),
  ]);
  if (existing) {
    const marker = readDurableRebuildCandidateHome(existingRuntime);
    requireExistingCandidate(existing, existingRelease?.payloadHash, marker, scope);
    return true;
  }
  if (existingRuntime) throw new RebuildRequestError(409, "Orphaned destination runtime custody blocks preparation");
  if (active.length) throw new RebuildRequestError(409, "The owner already has an active migration");
  await requireNoOtherPreparedDestination(tx, uid, sourceGatewayId);
  return false;
}

async function requireNoOtherPreparedDestination(tx: PlatformStateTransaction, uid: string, sourceGatewayId: string) {
  if (await builderHasPreparedRebuildDestination(tx, uid, sourceGatewayId)) {
    throw new RebuildRequestError(409, "The owner already has another prepared rebuild destination");
  }
}

function candidateSizing(sizingKey: string | null | undefined, config: Awaited<ReturnType<PlatformStateTransaction["config"]["orchestrator"]["get"]>>) {
  const sizing = typeof sizingKey === "string" ? config?.sizingProfiles?.[sizingKey] : null;
  if (typeof sizingKey !== "string" || !sizingKey || sizing?.isolation !== "isolated" || sizing.computer.runtime !== "gce-vm" || !hasComputerShape(sizing)) {
    throw new RebuildRequestError(409, "No supported destination sizing profile is available");
  }
  return { sizingKey, sizingTier: sizing.sizingTier };
}

function candidateAllocationIdentity(placement: readonly (string | number)[], lease: PlatformUserRecord["activationLease"],
  environment = false) {
  const identity = [...placement, ...(environment ? ["environment-builder"] : []), lease?.leaseId, lease?.generation];
  const digest = createHash("sha256").update(JSON.stringify(identity)).digest("hex");
  const candidateId = `operator-rebuild-${digest}`;
  return { candidateId, allocation: { leaseId: lease?.leaseId ?? candidateId, generation: lease?.generation ?? 1 } };
}

async function chooseCandidateGateway(transaction: PlatformStateTransaction, input: {
  identity: readonly (string | number)[];
  lease: PlatformUserRecord["activationLease"];
  slug: string;
  sizingTier: ReturnType<typeof candidateSizing>["sizingTier"];
  environment?: true;
  now: number;
}) {
  for (let attempt = 0; ; attempt += 1) {
    const identity = attempt === 0 ? input.identity : [...input.identity, attempt];
    const { candidateId, allocation } = candidateAllocationIdentity(identity, input.lease, input.environment);
    const gatewayId = isolatedGatewayId(input.slug, allocation.generation, candidateId, input.sizingTier);
    const existing = await transaction.gateways.roots.get(gatewayId);
    const expiredClaim = expiredRebuildPreparationRetirementId(gatewayId);
    if (existing?.desiredStatus !== "retired" || existing.retirementClaim?.operationId !== expiredClaim) return { gatewayId, allocation };
    if (input.environment) {
      const retirement = await transaction.journal.operations.get(expiredClaim);
      if (attempt !== 0 || existing.liveRelease !== null || retirement?.status !== "succeeded" ||
          typeof retirement.completedAt !== "number" || !durableRebuildPreparationExpired(retirement.completedAt, input.now)) {
        return { gatewayId, allocation };
      }
    }
  }
}

function requireExpectedSource(expected: ReturnType<typeof expectedAssignment>, assignment: GatewayAssignment, failure: string) {
  if (expected && (assignment.gatewayId !== expected.gatewayId || assignment.epoch !== expected.epoch)) {
    throw new RebuildRequestError(409, failure);
  }
}

async function verifyScopedPreparationSource(tx: PlatformStateTransaction, request: CandidatePreparation,
  owner: { user: PlatformUserRecord; assignment: GatewayAssignment; source: GatewayRoot | null }, now: number) {
  if (!request.ownerRequested && !request.environmentBuilderRollout) return;
  if (request.environmentBuilderRollout) await requireUnpinnedEnvironmentBuilder(tx, request.uid);
  requireActiveBuilderOwner(owner.user, owner.assignment, owner.source);
  const build = await verifyActiveOwnerBuild(tx, owner.source, now);
  if (build.payloadHash !== request.sourcePayloadHash) throw new RebuildRequestError(409, "The active Builder release has changed");
}

function preparationIdentity(request: CandidatePreparation, assignment: GatewayAssignment, sizingKey: string) {
  const common = [request.uid, assignment.gatewayId, assignment.epoch, request.manifestDigest, sizingKey];
  return request.environmentBuilderRollout && request.sourcePayloadHash ? [...common, request.sourcePayloadHash] : common;
}

async function prepareCandidate(deps: AdminDurableRebuildDeps,
  request: CandidatePreparation, actor: string, wakeLease?: WakeLease) {
  const { uid, sourceSha, manifestDigest, expectedSource } = request;
  const resolved = await resolveImmutableGatewayRelease(deps, sourceSha);
  if ("error" in resolved) throw new RebuildRequestError(resolved.error.status, String(resolved.error.body.error));
  const { artifact, openclawSourceSha, openclawUpstreamRef, payloadHash } = resolved.ok;
  if (resolved.ok.manifestDigest !== manifestDigest || !openclawSourceSha || !openclawUpstreamRef) {
    throw new RebuildRequestError(409, "The target release manifest or upstream provenance cannot be verified");
  }
  return deps.store.transaction({ label: "operator.rebuild.prepare-candidate" }, async tx => {
    if (wakeLease) await requireClientPlacementOwner(tx);
    const failure = "Source assignment changed before destination preparation";
    const [{ user, slug, assignment }, config] = await Promise.all([readServingOwner(tx, uid, failure), tx.config.orchestrator.get()]);
    requireExpectedSource(expectedSource, assignment, failure);
    const { gatewayId: sourceGatewayId, epoch: sourceAssignmentEpoch } = assignment;
    const [source, sourceRuntime] = await Promise.all([tx.gateways.roots.get(sourceGatewayId), tx.fleetRegistry.get(sourceGatewayId)]);
    await verifyScopedPreparationSource(tx, request, { user, assignment, source }, (deps.now ?? Date.now)());
    const identity = await readSourceIdentity(tx, user, assignment,
      { source, runtime: sourceRuntime, requireActiveLease: requiresActiveBuilderLease(request) }, (deps.now ?? Date.now)());
    if (wakeLease && !identity.sourcePodUid) throw new RebuildRequestError(409, "Pinned wake requires a Shared source");
    if (wakeLease) assertWakeLease(user, wakeLease);
    const sizingKey = identity.sourcePodUid ? request.sizingProfile : source?.sizingProfile;
    const { sizingTier, sizingKey: key } = candidateSizing(sizingKey, config);
    const { gatewayId, allocation } = await chooseCandidateGateway(tx, {
      identity: preparationIdentity(request, assignment, key),
      lease: user.activationLease, slug, sizingTier, environment: request.environmentBuilderRollout, now: (deps.now ?? Date.now)(),
    });
    const targetRelease = { release: 1, openclawSourceSha, payloadHash };
    const scope = { uid, sourceGatewayId, sourceAssignmentEpoch, payloadHash, allocation };
    if (await existingCandidate(tx, gatewayId, scope)) {
      const existing = await tx.gateways.roots.get(gatewayId);
      if (existing && durableRebuildPreparationExpired(existing.createdAt, (deps.now ?? Date.now)())) {
        throw new RebuildRequestError(409, "The prepared destination has expired");
      }
      return { status: "preparing", toGatewayId: gatewayId, sourceAssignmentEpoch };
    }
    const now = (deps.now ?? Date.now)();
    const initial = {
      gatewayId, artifact, config: operatorIsolatedGatewayConfig({ gatewayId, uid, slug, sizingKey: key, sizingTier,
        allocationId: allocation.leaseId, allocationGeneration: allocation.generation,
        ...rebuildAgentStoreShardId(user, source) }),
      createdBy: actor, now, desiredStatus: "running" as const,
    };
    const { gatewayDoc } = initialGatewayReleaseDocuments(initial);
    await writeInitialGatewayReleaseInTransaction(tx, initial);
    const { docKind: _docKind, ...runtime } = provisioningRuntimeDoc({ gateway: gatewayDoc, artifact, existing: null, now });
    const candidate = durableRebuildCandidateRuntime(runtime, { uid, sourceGatewayId, sourceAssignmentEpoch, targetRelease });
    await tx.fleetRegistry.upsert(gatewayId, candidate, {});
    return { status: "preparing", toGatewayId: gatewayId, sourceAssignmentEpoch };
  });
}

function rebuildAgentStoreShardId(
  user: PlatformUserRecord,
  source: GatewayRoot | null,
): { agentStoreShardId?: string } {
  const shardId = user.agentStoreShardId ?? source?.agentStoreShardId ?? undefined;
  return shardId !== undefined ? { agentStoreShardId: shardId } : {};
}

function emptyHeldProcess(runtime: FleetRegistryRecord) {
  const { heartbeat } = runtime;
  return heartbeat.openclawProcess?.state === "held" && heartbeat.openclawProcess.migrationId === null &&
    heartbeat.mountedCustomers.length === 0;
}

function heldTarget(target: GatewayRoot | null, targetRuntime: FleetRegistryRecord | null, targetEmpty: boolean,
  owner: { uid: string; slug: string; sourceInstanceId?: string }) {
  const { uid, slug, sourceInstanceId } = owner;
  if (target?.gatewayClass !== "isolated" || target.ownerUid !== uid || target.builderSlug !== slug ||
      target.allocation?.claimedByUid !== uid || !targetEmpty || target.liveRelease === null ||
      targetRuntime?.runtime !== "gce-vm" || !targetRuntime.vm?.instanceId || targetRuntime.vm.instanceId === sourceInstanceId ||
      !emptyHeldProcess(targetRuntime)) {
    throw new RebuildRequestError(409, "The destination must be a fresh owned isolated VM with effects held");
  }
  return { release: target.liveRelease, instanceId: targetRuntime.vm.instanceId };
}

async function readScopedOwnerBuild(transaction: PlatformStateTransaction, selected: Selection,
  current: { user: PlatformUserRecord; assignment: GatewayAssignment; source: GatewayRoot | null }, now: number) {
  if (!selected.ownerRequested && !selected.environmentBuilderRollout) return;
  if (selected.environmentBuilderRollout) await requireUnpinnedEnvironmentBuilder(transaction, selected.uid);
  requireActiveBuilderOwner(current.user, current.assignment, current.source);
  return verifyActiveOwnerBuild(transaction, current.source, now);
}

function requireUnexpiredPreparation(target: GatewayRoot | null, now: number) {
  if (target && durableRebuildPreparationExpired(target.createdAt, now)) {
    throw new RebuildRequestError(409, "The prepared destination has expired");
  }
}

async function readScope(transaction: PlatformStateTransaction, selected: Selection, now: number): Promise<DurableRebuildPreflightScope> {
  const { uid, toGatewayId } = selected;
  const failure = "The source assignment is unavailable for durable rebuild";
  const [{ user, slug, assignment: sourceAssignment }, target, targetRuntime, targetEmpty] = await Promise.all([
    readServingOwner(transaction, uid, failure), transaction.gateways.roots.get(toGatewayId),
    transaction.fleetRegistry.get(toGatewayId), transaction.gateways.assignments.isEmpty(toGatewayId),
  ]);
  if (sourceAssignment.gatewayId === toGatewayId) throw new RebuildRequestError(409, failure);
  requireUnexpiredPreparation(target, now);
  const fromGatewayId = sourceAssignment.gatewayId;
  const [source, sourceRuntime] = await Promise.all([
    transaction.gateways.roots.get(fromGatewayId), transaction.fleetRegistry.get(fromGatewayId),
  ]);
  const ownerBuild = await readScopedOwnerBuild(transaction, selected, { user, assignment: sourceAssignment, source }, now);
  const sourceIdentity = await readSourceIdentity(transaction, user, sourceAssignment,
    { source, runtime: sourceRuntime, requireActiveLease: requiresActiveBuilderLease(selected) }, now);
  const { release: installedRelease, instanceId } = heldTarget(target, targetRuntime, targetEmpty, { uid, slug, sourceInstanceId: sourceIdentity.sourceInstanceId });
  if (user.activationLease && !candidateAllocationMatches(target, user.activationLease)) {
    throw new RebuildRequestError(409, "The prepared destination belongs to a different activation lease");
  }
  const build = await readVerifiedGatewayOpenClawBuild(transaction, toGatewayId, installedRelease, {
    allowHeldTarget: true,
    listClusterPods: async () => { throw new Error("Expected an isolated VM"); }, now,
  });
  const candidate = readDurableRebuildCandidateHome(targetRuntime);
  if (!build || candidate?.phase !== "preparing" || candidate.uid !== uid || candidate.sourceGatewayId !== fromGatewayId ||
      candidate.sourceAssignmentEpoch !== sourceAssignment.epoch || candidate.instanceId !== instanceId ||
      candidate.targetRelease.release !== build.release || candidate.targetRelease.payloadHash !== build.payloadHash ||
      candidate.targetRelease.openclawSourceSha !== build.openclawSourceSha) {
    throw new RebuildRequestError(409, "The destination runtime has no verified fresh candidate custody");
  }
  const { release, openclawSourceSha, payloadHash } = build;
  return {
    ...selected,
    userSlug: slug,
    fromGatewayId,
    expectedSourceEpoch: sourceAssignment.epoch,
    ...sourceIdentity,
    ...(ownerBuild ? { sourcePayloadHash: ownerBuild.payloadHash } : {}),
    targetInstanceId: instanceId,
    targetRelease: { release, openclawSourceSha, payloadHash },
  };
}

async function readPreparedScope(deps: AdminDurableRebuildDeps, selected: Selection) {
  const resolved = await resolveImmutableGatewayRelease(deps, selected.sourceSha);
  if ("error" in resolved) {
    throw new RebuildRequestError(resolved.error.status, String(resolved.error.body.error));
  }
  const { manifestDigest, openclawSourceSha, openclawVersion, openclawUpstreamRef, payloadHash } = resolved.ok;
  if (!openclawUpstreamRef) throw new RebuildRequestError(409, "The published release has no immutable upstream provenance");
  if (manifestDigest !== selected.manifestDigest) throw new RebuildRequestError(409, "The published manifest digest has changed");
  const scope = await deps.store.transaction({ label: "operator.rebuild.preview", readOnly: true }, tx => readScope(tx, selected, (deps.now ?? Date.now)()));
  if (scope.targetRelease.openclawSourceSha !== openclawSourceSha || scope.targetRelease.payloadHash !== payloadHash) {
    throw new RebuildRequestError(409, "The destination build differs from the published selection");
  }
  const compatibility = await deps.verifyPreflight?.(scope) ?? null;
  return { scope, compatibility, openclawVersion };
}

function previewKey(scope: DurableRebuildPreflightScope, compatibility: DurableRebuildCompatibility): string {
  return `rebuild-${createHash("sha256").update(JSON.stringify([scope, compatibility])).digest("hex")}`;
}

function respondError(error: unknown, req: Request, res: Parameters<typeof respondToAdminFleetMutationError>[2], next: Parameters<typeof respondToAdminFleetMutationError>[3]) {
  if (error instanceof RebuildRequestError) {
    res.status(error.status).json({ error: error.message });
    return;
  }
  respondToAdminFleetMutationError(error, req, res, next);
}

function matchingOperationSelection(input: Readonly<Record<string, unknown>>, selected: Selection): boolean {
  return input.source === SOURCE && input.durableRebuild === true && input.uid === selected.uid &&
    input.toGatewayId === selected.toGatewayId && input.sourceSha === selected.sourceSha &&
    input.manifestDigest === selected.manifestDigest && (input.ownerRequested === true) === (selected.ownerRequested === true) &&
    (input.environmentBuilderRollout === true) === (selected.environmentBuilderRollout === true);
}

function acceptedRebuildReceipt(operation: OperationRecord, selected: Selection, actor: string) {
  const sourceAssignmentEpoch = operation.input.expectedSourceEpoch;
  const { createdAt: acceptedAt, id: operationId } = operation;
  if (operation.kind !== PLACEMENT_MIGRATION_KIND || operation.createdBy !== actor || operation.inputUid !== selected.uid ||
      !matchingOperationSelection(operation.input, selected) || !validReceiptNumber(sourceAssignmentEpoch) || !validReceiptNumber(acceptedAt)) {
    throw new RebuildRequestError(409, "The confirmation does not match the recorded rebuild");
  }
  return { operationId, sourceAssignmentEpoch, acceptedAt };
}

function validReceiptNumber(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}

async function confirmRebuild(
  deps: AdminDurableRebuildDeps, journal: ReturnType<typeof createAdminFleetMutationRunner>, req: Request,
  selected: Selection, previewId: string,
) {
  try {
    return await journal({
      req,
      what: "queue durable gateway rebuild",
      why: selected.ownerRequested ? "Builder owner confirmed the destination and compatibility preview" : "operator confirmed the destination and compatibility preview",
      target: { uid: selected.uid, gatewayId: selected.toGatewayId },
      preActionStatus: { previewId },
      mutation: { kind: PLACEMENT_MIGRATION_KIND, source: SOURCE, previewId, ...selected },
      action: () => enqueueRebuild(deps, req, selected, previewId),
    });
  } catch (error) {
    if (!(error instanceof FleetMutationIdempotencyError)) throw error;
    const accepted = await deps.store.journal.operations.get(previewId);
    if (!accepted) throw error;
    return acceptedRebuildReceipt(accepted, selected, req.uid!);
  }
}

async function enqueueRebuild(deps: AdminDurableRebuildDeps, req: Request, selected: Selection, operationId: string, wakeLease?: WakeLease) {
  const existing = await deps.store.journal.operations.get(operationId);
  if (existing) return acceptedRebuildReceipt(existing, selected, req.uid!);
  const { scope, compatibility, openclawVersion } = await readPreparedScope(deps, selected);
  if (!compatibility) throw new RebuildRequestError(409, "The exact-target compatibility and durable context preflight is unavailable");
  if (previewKey(scope, compatibility) !== operationId) throw new RebuildRequestError(409, "The rebuild preview has changed");
  if ((wakeLease || selected.environmentBuilderRollout) && (compatibility.skippedSettings.length || compatibility.heldSchedules.length)) {
    throw new RebuildRequestError(409, "The automatic rebuild requires operator review");
  }
  return deps.store.transaction({ label: "operator.rebuild.enqueue" }, async tx => {
    if (wakeLease) {
      await requireClientPlacementOwner(tx);
      assertWakeLease(await tx.users.records.get(selected.uid), wakeLease);
    }
    const replay = await tx.journal.operations.get(operationId);
    if (replay) return acceptedRebuildReceipt(replay, selected, req.uid!);
    const current = await readScope(tx, selected, (deps.now ?? Date.now)());
    if (previewKey(current, compatibility) !== operationId) throw new RebuildRequestError(409, "The source or destination has changed");
    if (selected.environmentBuilderRollout && await findEnvironmentRebuild(tx, {
      uid: selected.uid, sourceSha: selected.sourceSha, manifestDigest: selected.manifestDigest,
      expectedSource: { gatewayId: current.fromGatewayId, epoch: current.expectedSourceEpoch }, sourcePayloadHash: current.sourcePayloadHash,
    })) throw new RebuildRequestError(409, "This environment rebuild has already been journaled");
    const active = await tx.journal.operations.listForUid(selected.uid, { kind: PLACEMENT_MIGRATION_KIND, statuses: ["pending", "running"] });
    if (active.some(operation => operation.id !== operationId)) throw new RebuildRequestError(409, "The owner already has an active migration");
    if (await builderHasActiveEnvironmentRollout(tx, selected.uid)) {
      throw new RebuildRequestError(409, "The owner already has an active environment release rollout");
    }
    const acceptedAt = (deps.now ?? Date.now)();
    if (!active.some(operation => operation.id === operationId)) {
      await tx.journal.operations.create({
        id: operationId, kind: PLACEMENT_MIGRATION_KIND, status: "pending", origin: wakeLease || selected.environmentBuilderRollout ? "automatic" : "operator",
        createdBy: req.uid!, createdAt: acceptedAt, startedAt: null, completedAt: null, steps: [],
        gatewayId: selected.toGatewayId, inputUid: selected.uid,
        input: {
          ...scope, source: SOURCE, durableRebuild: true, openclawVersion,
          ...(wakeLease ? { wakeLease } : {}),
          approvedDurableInputs: {
            configRevision: compatibility.configRevision,
            workspaceCheckpoint: compatibility.workspaceCheckpoint,
            scheduleCheckpoint: compatibility.scheduleCheckpoint,
            configOmissions: compatibility.skippedSettings,
            heldScheduleIds: compatibility.heldSchedules.map(schedule => schedule.id),
          },
        },
      });
    }
    return { operationId, sourceAssignmentEpoch: scope.expectedSourceEpoch, acceptedAt };
  });
}

function assertWakeLease(user: PlatformUserRecord | null, requested: WakeLease) {
  const lease = user?.activationLease;
  if (!lease || lease.leaseId !== requested.leaseId || lease.generation !== requested.generation || lease.status !== "requested") {
    throw new RebuildRequestError(409, "The requested pinned wake lease changed");
  }
}

function pinnedWakeRequest(req: Request) {
  if (!req.body || typeof req.body !== "object" || Array.isArray(req.body)) {
    throw new RebuildRequestError(400, "An exact pinned wake request is required");
  }
  const { leaseId, generation, ...body } = req.body;
  if (typeof leaseId !== "string" || !/^[a-z0-9_-]{1,128}$/i.test(leaseId) ||
      typeof generation !== "number" || !Number.isSafeInteger(generation) || generation < 1) {
    throw new RebuildRequestError(400, "A requested pinned wake lease is required");
  }
  const prepared = preparation({ params: req.params, body });
  if (!prepared.expectedSource || !prepared.sizingProfile) {
    throw new RebuildRequestError(400, "Pinned wake requires the exact source epoch and native sizing profile");
  }
  return { ...prepared, expectedSource: prepared.expectedSource, wakeLease: { leaseId, generation } };
}

async function wakePinnedRebuild(deps: AdminDurableRebuildDeps, req: Request, input: ReturnType<typeof pinnedWakeRequest>) {
  const { uid, sourceSha, manifestDigest, wakeLease, expectedSource } = input;
  const previous = await deps.store.transaction({ label: "pinned-rebuild.read-wake", readOnly: true }, async tx => {
    await requireClientPlacementOwner(tx);
    const [user, operations] = await Promise.all([
      tx.users.records.get(uid), tx.journal.operations.listForUid(uid, { kind: PLACEMENT_MIGRATION_KIND }),
    ]);
    const lease = user?.activationLease;
    if (lease?.leaseId !== wakeLease.leaseId || lease.generation !== wakeLease.generation) {
      throw new RebuildRequestError(409, "The requested pinned wake lease changed");
    }
    const operation = operations.find(candidate => {
      const used = candidate.input.wakeLease as WakeLease | undefined;
      return candidate.input.source === SOURCE && candidate.input.durableRebuild === true && used?.leaseId === wakeLease.leaseId &&
        used.generation === wakeLease.generation && candidate.input.fromGatewayId === expectedSource.gatewayId &&
        candidate.input.expectedSourceEpoch === expectedSource.epoch && candidate.input.sourceSha === sourceSha &&
        candidate.input.manifestDigest === manifestDigest;
    });
    if (operation) return operation;
    assertWakeLease(user, wakeLease);
    return null;
  });
  if (previous) return { status: "queued", operationId: previous.id, operationStatus: previous.status,
    toGatewayId: previous.input.toGatewayId, sourceAssignmentEpoch: expectedSource.epoch };
  const prepared = await prepareCandidate(deps, input, req.uid!, wakeLease);
  const { toGatewayId } = prepared;
  const [target, runtime] = await Promise.all([deps.store.gateways.roots.get(toGatewayId), deps.store.fleetRegistry.get(toGatewayId)]);
  const candidate = readDurableRebuildCandidateHome(runtime);
  if (target?.liveRelease == null || !candidate?.home || runtime?.lifecycle !== "provisioning" ||
      runtime.heartbeat.openclawProcess?.state !== "held") return prepared;
  const selected = { uid, toGatewayId, sourceSha, manifestDigest };
  const { scope, compatibility } = await readPreparedScope(deps, selected);
  if (!compatibility) return { ...prepared, status: "blocked", reason: "Target native compatibility preflight is unavailable" };
  if (compatibility.skippedSettings.length || compatibility.heldSchedules.length) {
    return { ...prepared, status: "review-required", skippedSettings: compatibility.skippedSettings, heldSchedules: compatibility.heldSchedules };
  }
  const queued = await enqueueRebuild(deps, req, selected, previewKey(scope, compatibility), wakeLease);
  return { ...queued, status: "queued", toGatewayId };
}

async function findEnvironmentRebuild(tx: Pick<PlatformStateTransaction, "journal">,
  request: Pick<CandidatePreparation, "uid" | "expectedSource" | "sourceSha" | "manifestDigest" | "sourcePayloadHash">) {
  const { uid, expectedSource, sourceSha, manifestDigest, sourcePayloadHash } = request;
  const operations = await tx.journal.operations.listForUid(uid, { kind: PLACEMENT_MIGRATION_KIND });
  return operations.find(operation => operation.input.environmentBuilderRollout === true &&
    operation.input.fromGatewayId === expectedSource?.gatewayId && operation.input.expectedSourceEpoch === expectedSource?.epoch &&
    operation.input.sourceSha === sourceSha && operation.input.manifestDigest === manifestDigest &&
    operation.input.sourcePayloadHash === sourcePayloadHash);
}

async function readEnvironmentBuilderDisposition(deps: AdminDurableRebuildDeps, request: ReturnType<typeof preparation>) {
  const resolved = await resolveImmutableGatewayRelease(deps, request.sourceSha);
  if ("error" in resolved) throw new RebuildRequestError(resolved.error.status, String(resolved.error.body.error));
  const { manifestDigest, openclawSourceSha, artifact } = resolved.ok;
  if (manifestDigest !== request.manifestDigest || !openclawSourceSha) {
    throw new RebuildRequestError(409, "The target environment release identity is unavailable");
  }
  return deps.store.transaction({ label: "environment.builder.rebuild.source", readOnly: true }, async tx => {
    await requireUnpinnedEnvironmentBuilder(tx, request.uid);
    const failure = "The active environment Builder source has changed";
    const { user, assignment } = await readServingOwner(tx, request.uid, failure);
    requireExpectedSource(request.expectedSource, assignment, failure);
    const source = await tx.gateways.roots.get(assignment.gatewayId);
    requireActiveBuilderOwner(user, assignment, source);
    const build = await verifyActiveOwnerBuild(tx, source, (deps.now ?? Date.now)());
    if (build.payloadHash !== request.sourcePayloadHash) throw new RebuildRequestError(409, failure);
    const differentCandidate = async () => {
      const { sizingKey, sizingTier } = candidateSizing(source?.sizingProfile, await tx.config.orchestrator.get());
      const { gatewayId } = await chooseCandidateGateway(tx, {
        identity: [request.uid, assignment.gatewayId, assignment.epoch, manifestDigest, sizingKey, build.payloadHash],
        lease: user.activationLease, slug: user.slug!, sizingTier, environment: true, now: (deps.now ?? Date.now)(),
      });
      return { status: "different" as const, toGatewayId: gatewayId };
    };
    if (build.openclawSourceSha !== openclawSourceSha) return differentCandidate();
    const targetImageDigest = immutableImageDigest(artifact.imageTag);
    const targetBuilderDigest = artifact.profileImages
      ? immutableImageDigest(dualReadIsolatedProfileImage(artifact.profileImages).imageTag)
      : undefined;
    if (!targetImageDigest || !targetBuilderDigest || !build.imageDigest || !build.isolatedImageDigest) {
      return { status: "blocked" as const };
    }
    if (targetImageDigest !== build.imageDigest || targetBuilderDigest !== build.isolatedImageDigest) {
      return differentCandidate();
    }
    await requireNoOtherPreparedDestination(tx, request.uid, assignment.gatewayId);
    return { status: "use-live-deploy" as const };
  });
}

function environmentPreparationBlocked(target: GatewayRoot, now: number): boolean {
  return target.desiredStatus !== "running" || durableRebuildPreparationExpired(target.createdAt, now);
}

async function environmentBuilderRebuild(deps: AdminDurableRebuildDeps, journal: ReturnType<typeof createAdminFleetMutationRunner>,
  req: Request, input: CandidatePreparation, toGatewayId: string) {
  const { uid, sourceSha, manifestDigest } = input;
  const target = await deps.store.gateways.roots.get(toGatewayId);
  if (target && environmentPreparationBlocked(target, (deps.now ?? Date.now)())) {
    return { status: "blocked" };
  }
  if (!target) {
    const prepared = await journal({
      req, what: "prepare environment Builder release", why: "the environment release requires a fresh Builder runtime",
      target: { uid, gatewayId: toGatewayId }, preActionStatus: { expectedSource: input.expectedSource },
      mutation: { kind: "environment-builder-prepare", ...input },
      action: () => prepareCandidate(deps, { ...input, environmentBuilderRollout: true }, req.uid!),
    });
    return { status: "preparing", toGatewayId: prepared.toGatewayId };
  }
  const runtime = await deps.store.fleetRegistry.get(toGatewayId);
  const candidate = readDurableRebuildCandidateHome(runtime);
  if (target.liveRelease === null || !candidate?.home || runtime?.lifecycle !== "provisioning" ||
      runtime.heartbeat.openclawProcess?.state !== "held") return { status: "preparing", toGatewayId };
  const selected: Selection = { uid, toGatewayId, sourceSha, manifestDigest, environmentBuilderRollout: true };
  const { scope, compatibility } = await readPreparedScope(deps, selected);
  if (!compatibility) return { status: "blocked", reason: "Exact target compatibility is unavailable" };
  if (compatibility.skippedSettings.length || compatibility.heldSchedules.length) {
    return { status: "review-required", toGatewayId };
  }
  const previewId = previewKey(scope, compatibility);
  const result = await journal({
    req, what: "queue environment Builder rebuild", why: "verified compatibility has no omissions or held schedules",
    target: { uid, gatewayId: toGatewayId }, preActionStatus: { previewId },
    mutation: { kind: "environment-builder-rebuild", ...selected, previewId },
    action: () => enqueueRebuild(deps, req, selected, previewId),
  });
  return { status: "queued", operationId: result.operationId };
}

export function addAdminDurableRebuildRoutes(router: Router, deps: AdminDurableRebuildDeps): void {
  const journal = createAdminFleetMutationRunner(deps.store);
  router.post(`${PATH}/environment`, admitAdminDryRunMarker, async (req, res, next) => {
    try {
      const selected = preparation(req, false, true);
      const previous = await findEnvironmentRebuild(deps.store, selected);
      if (previous) {
        res.set(NO_STORE).json({ status: "existing", operationId: previous.id, operationStatus: previous.status });
        return;
      }
      const disposition = await readEnvironmentBuilderDisposition(deps, selected);
      if (disposition.status !== "different") {
        res.set(NO_STORE).json(disposition);
        return;
      }
      const result = await environmentBuilderRebuild(deps, journal, req, selected, disposition.toGatewayId);
      res.set(NO_STORE).status(202).json(result);
    } catch (error) {
      respondError(error, req, res, next);
    }
  });
  router.post(`${PATH}/wake`, admitAdminDryRunMarker, async (req, res, next) => {
    try {
      const selected = pinnedWakeRequest(req);
      const result = await journal({
        req, what: "prepare or queue pinned gateway wake", why: "the owner requested a Builder with a durable release selection",
        target: { uid: selected.uid }, preActionStatus: { expectedSource: selected.expectedSource },
        mutation: { kind: "pinned-durable-rebuild-wake", ...selected },
        action: () => wakePinnedRebuild(deps, req, selected),
      });
      res.set(NO_STORE).status(202).json(result);
    } catch (error) {
      respondError(error, req, res, next);
    }
  });
  addDurableRebuildSelectionRoutes(router, deps, PATH, false);
}

export function addOwnerDurableRebuildRoutes(router: Router, deps: AdminDurableRebuildDeps): void {
  router.get("/source", async (req, res, next) => {
    try {
      res.set(NO_STORE).json(await readOwnerRebuildSource(deps, req.uid!));
    } catch (error) {
      respondError(error, req, res, next);
    }
  });
  addDurableRebuildSelectionRoutes(router, deps, "", true);
}

async function readSelectionOperation(store: PlatformStateStore, uid: string, id: unknown, owner: boolean) {
  if (owner) {
    const user = await store.users.records.get(uid);
    if (!user || !accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle })) {
      throw new RebuildRequestError(403, "Owner access is unavailable");
    }
  }
  const operation = typeof id === "string" && PREVIEW_ID.test(id) ? await store.journal.operations.get(id) : null;
  if (!operation || operation.kind !== PLACEMENT_MIGRATION_KIND || operation.inputUid !== uid ||
      operation.input.uid !== uid || operation.input.source !== SOURCE || operation.input.durableRebuild !== true ||
      (owner && (operation.input.ownerRequested !== true || operation.createdBy !== uid))) {
    throw new RebuildRequestError(404, "Rebuild operation not found");
  }
  return operation;
}

function addDurableRebuildSelectionRoutes(router: Router, deps: AdminDurableRebuildDeps, route: string, owner: boolean) {
  const journal = createAdminFleetMutationRunner(deps.store);
  router.post(`${route}/prepare`, admitAdminDryRunMarker, async (req, res, next) => {
    try {
      const selected = preparation(req, owner);
      const result = await journal({
        req,
        what: "prepare durable gateway rebuild candidate",
        why: owner ? "Builder owner selected a Product-approved destination release" : "operator selected an immutable destination release",
        target: { uid: selected.uid },
        preActionStatus: { expectedSource: selected.expectedSource },
        mutation: { kind: "prepare-durable-rebuild-target", ...selected },
        action: () => prepareCandidate(deps, selected, req.uid!),
      });
      res.status(202).json(result);
    } catch (error) {
      respondError(error, req, res, next);
    }
  });
  router.post(`${route}/preview`, async (req, res, next) => {
    try {
      const { scope, compatibility, openclawVersion } = await readPreparedScope(deps, selection(req, false, owner));
      res.set(NO_STORE).json({
        target: { sourceSha: scope.sourceSha, openclawVersion, ...scope.targetRelease },
        fromGatewayId: scope.fromGatewayId,
        sourceAssignmentEpoch: scope.expectedSourceEpoch,
        ...(owner ? { sourcePayloadHash: scope.sourcePayloadHash } : {}),
        ...(compatibility ? {
          status: "ready", previewId: previewKey(scope, compatibility),
          skippedSettings: compatibility.skippedSettings, heldSchedules: compatibility.heldSchedules,
          interruption: "Required while source turns are settled and the destination is restored",
        } : {
          status: "blocked", reason: "The exact-target compatibility and durable context preflight is unavailable",
        }),
      });
    } catch (error) {
      respondError(error, req, res, next);
    }
  });
  router.get(`${route}/operations/:id`, async (req: Request, res, next) => {
    try {
      const { id } = req.params;
      const uid = owner ? req.uid : req.params.uid;
      if (typeof uid !== "string") throw new RebuildRequestError(404, "Rebuild operation not found");
      const operation = await readSelectionOperation(deps.store, uid, id, owner);
      const { expectedSourceEpoch, sourceSha, manifestDigest, toGatewayId, openclawVersion, targetRelease } = operation.input;
      res.set(NO_STORE).json({
        operationId: operation.id, sourceAssignmentEpoch: expectedSourceEpoch,
        sourceSha, manifestDigest, toGatewayId, openclawVersion, targetRelease,
        status: operation.status, acceptedAt: operation.createdAt, acceptedBy: operation.createdBy, completedAt: operation.completedAt,
        steps: operation.steps.map(({ name, status }) => ({ name, status })),
        result: operation.output ? {
          configOmissions: operation.output.configOmissions,
          heldSchedules: operation.output.heldSchedules,
        } : null,
      });
    } catch (error) {
      respondError(error, req, res, next);
    }
  });
  router.post(`${route}/confirm`, admitAdminDryRunMarker, async (req, res, next) => {
    try {
      const selected = selection(req, true, owner);
      const previewId: unknown = req.body.previewId;
      if (typeof previewId !== "string" || !PREVIEW_ID.test(previewId)) throw new RebuildRequestError(400, "A valid rebuild preview is required");
      const result = await confirmRebuild(deps, journal, req, selected, previewId);
      res.status(202).json(result);
    } catch (error) {
      respondError(error, req, res, next);
    }
  });
}
