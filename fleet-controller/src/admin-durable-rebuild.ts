import { createHash } from "node:crypto";
import type { Request, Router } from "express";
import { resolveImmutableGatewayRelease, type CentralReleaseAuthority } from "@octogee/core/artifact-registry";
import { createAdminFleetMutationRunner, respondToAdminFleetMutationError } from "@octogee/core/admin-fleet-router";
import { durableRebuildCandidateRuntime, readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import { initialGatewayReleaseDocuments, writeInitialGatewayReleaseInTransaction } from "@octogee/core/gateway-live-release";
import { hasComputerShape, operatorIsolatedGatewayConfig } from "@octogee/core/operator-isolated-gateway";
import { admitAdminDryRunMarker } from "@octogee/core/admin-dry-run";
import { requireClientPlacementOwner } from "@octogee/core/placement-automation-owner";
import { PLACEMENT_MIGRATION_KIND } from "@octogee/core/placement-migrations";
import type { FleetRegistryRecord, GatewayAssignment, GatewayRoot, PlatformStateStore, PlatformStateTransaction, PlatformUserRecord } from "@octogee/core/platform-state";
import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import { isolatedGatewayId } from "@octogee/shared/types/isolated-gateway-id";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import { isValidGatewayId } from "@octogee/shared/types/glm";
import { provisioningRuntimeDoc } from "./converge-gateway.js";
import { readVerifiedGatewayOpenClawBuild, type VerifiedOpenClawBuild } from "./lib/verified-openclaw-build.js";

const PATH = "/users/:uid/durable-rebuild";
const SOURCE = "operator-durable-rebuild";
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
}

export interface DurableRebuildPreflightScope extends Selection {
  userSlug: string;
  fromGatewayId: string;
  expectedSourceEpoch: number;
  sourceInstanceId?: string;
  sourcePodUid?: string;
  sourceConfigRevision?: string;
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

function selection(req: Request, confirmation: boolean): Selection {
  const uid = req.params.uid;
  const body: unknown = req.body;
  if (typeof uid !== "string" || !uid || uid.length > 128 || uid.includes("/") ||
      body === null || typeof body !== "object" || Array.isArray(body)) {
    throw new RebuildRequestError(400, "An exact owner and target selection are required");
  }
  const { toGatewayId, sourceSha, manifestDigest } = body as Record<string, unknown>;
  if (Object.keys(body).length !== (confirmation ? 4 : 3) ||
      !isValidGatewayId(toGatewayId) || typeof sourceSha !== "string" || !SOURCE_SHA.test(sourceSha) ||
      typeof manifestDigest !== "string" || !IMMUTABLE_DIGEST.test(manifestDigest)) {
    throw new RebuildRequestError(400, "An exact target and immutable manifest digest are required");
  }
  return { uid, toGatewayId, sourceSha, manifestDigest };
}

function preparation(req: Pick<Request, "params" | "body">) {
  const uid = req.params.uid;
  const body: unknown = req.body;
  if (typeof uid !== "string" || !uid || uid.length > 128 || uid.includes("/") ||
      body === null || typeof body !== "object" || Array.isArray(body)) {
    throw new RebuildRequestError(400, "An exact owner and release are required");
  }
  const { sourceSha, manifestDigest, sourceGatewayId, sourceAssignmentEpoch, sizingProfile } = body as Record<string, unknown>;
  const exactSource = sourceGatewayId !== undefined || sourceAssignmentEpoch !== undefined;
  if (Object.keys(body).length !== (exactSource ? 4 : 2) + (sizingProfile === undefined ? 0 : 1) ||
      (sizingProfile !== undefined && (typeof sizingProfile !== "string" || !/^[a-z0-9_-]{1,64}$/.test(sizingProfile))) || typeof sourceSha !== "string" || !SOURCE_SHA.test(sourceSha) ||
      typeof manifestDigest !== "string" || !IMMUTABLE_DIGEST.test(manifestDigest) ||
      (exactSource && (!isValidGatewayId(sourceGatewayId) || typeof sourceAssignmentEpoch !== "number" ||
        !Number.isSafeInteger(sourceAssignmentEpoch) || sourceAssignmentEpoch < 0))) {
    throw new RebuildRequestError(400, "An exact source assignment and immutable release are required");
  }
  return {
    uid, sourceSha, manifestDigest,
    ...(sizingProfile === undefined ? {} : { sizingProfile }),
    expectedSource: exactSource ? { gatewayId: sourceGatewayId as string, epoch: sourceAssignmentEpoch as number } : null,
  };
}

async function readSourceIdentity(tx: PlatformStateTransaction, user: PlatformUserRecord, assignment: GatewayAssignment,
  source: GatewayRoot | null, runtime: FleetRegistryRecord | null, now: number) {
  if (source?.desiredStatus !== "running" || source.retirementClaim || source.runtimeRestartFence) {
    throw new RebuildRequestError(409, "Source gateway changed before destination preparation");
  }
  if (source.gatewayClass === "isolated" && source.ownerUid === user.uid && runtime?.runtime === "gce-vm" &&
      runtime.vm?.status === "RUNNING" && runtime.vm.instanceId) return { sourceInstanceId: runtime.vm.instanceId };
  const observed = runtime?.kubernetes;
  const lease = user.activationLease;
  if (source.gatewayClass !== "shared" || runtime?.runtime !== "cluster" || observed?.status !== "ready" ||
      observed.totalPods !== 1 || observed.readyPods !== 1 || observed.pods?.length !== 1 ||
      observed.observedAt > now || now - observed.observedAt > GATEWAY_UNREACHABLE_AFTER_MS ||
      user.home.homeDisk || user.home.computer || user.home.homeArchive || user.home.homeStorage || user.home.homeMigration ||
      !lease || !["parked", "requested", "provisioning"].includes(lease.status)) {
    throw new RebuildRequestError(409, "The Shared source has no eligible activation or has retained native home custody");
  }
  const last = assignment.updatedByOperationId ? await tx.journal.operations.get(assignment.updatedByOperationId) : null;
  const attempt = last?.restoreAttempt;
  const checkpoint = attempt?.sourceConfigCheckpoint as { commit?: string } | undefined;
  const revision = attempt?.expectedSystemConfigCommit ?? checkpoint?.commit;
  if (last?.kind !== PLACEMENT_MIGRATION_KIND || last.status !== "succeeded" || last.input.durableRecovery !== true ||
      last.input.uid !== user.uid || last.input.userSlug !== user.slug || last.input.toGatewayId !== assignment.gatewayId ||
      attempt?.phase !== "acknowledged" || attempt.assignmentEpoch !== assignment.epoch ||
      typeof revision !== "string" || !SOURCE_SHA.test(revision)) {
    throw new RebuildRequestError(409, "The Shared source has no acknowledged owner-specific durable configuration revision");
  }
  return { sourcePodUid: observed.pods[0].uid, sourceConfigRevision: revision };
}

async function prepareCandidate(deps: AdminDurableRebuildDeps, request: ReturnType<typeof preparation>, actor: string, wakeLease?: WakeLease) {
  const { uid, sourceSha, manifestDigest, expectedSource } = request;
  const resolved = await resolveImmutableGatewayRelease(deps, sourceSha);
  if ("error" in resolved) throw new RebuildRequestError(resolved.error.status, String(resolved.error.body.error));
  const { artifact, openclawSourceSha, openclawUpstreamRef, payloadHash } = resolved.ok;
  if (resolved.ok.manifestDigest !== manifestDigest || !openclawSourceSha || !openclawUpstreamRef) {
    throw new RebuildRequestError(409, "The target release manifest or upstream provenance cannot be verified");
  }
  return deps.store.transaction({ label: "operator.rebuild.prepare-candidate" }, async tx => {
    if (wakeLease) await requireClientPlacementOwner(tx);
    const [user, assignments, config] = await Promise.all([
      tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid), tx.config.orchestrator.get(),
    ]);
    const serving = assignments.filter(assignment => assignment.state === "serving");
    const assignment = serving.length === 1 ? serving[0] : undefined;
    if (!user?.slug || user.openclaw.status !== "complete" || user.openclaw.managedBy === "operator" ||
        !accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle }) ||
        !assignment || user.gateway?.gatewayId !== assignment.gatewayId || assignment.slug !== user.slug ||
        user.fences.restoreFence || user.fences.sourceTransferFence ||
        (expectedSource && (assignment.gatewayId !== expectedSource.gatewayId || assignment.epoch !== expectedSource.epoch))) {
      throw new RebuildRequestError(409, "Source assignment changed before destination preparation");
    }
    const { gatewayId: sourceGatewayId, epoch: sourceAssignmentEpoch } = assignment;
    const [source, sourceRuntime] = await Promise.all([tx.gateways.roots.get(sourceGatewayId), tx.fleetRegistry.get(sourceGatewayId)]);
    const identity = await readSourceIdentity(tx, user, assignment, source, sourceRuntime, (deps.now ?? Date.now)());
    if (wakeLease && !identity.sourcePodUid) throw new RebuildRequestError(409, "Pinned wake requires a Shared source");
    if (wakeLease) assertWakeLease(user, wakeLease);
    const sizingKey = identity.sourcePodUid ? request.sizingProfile : source?.sizingProfile;
    const sizing = typeof sizingKey === "string" ? config?.sizingProfiles?.[sizingKey] : null;
    if (typeof sizingKey !== "string" || !sizingKey || sizing?.isolation !== "isolated" || sizing.computer.runtime !== "gce-vm" || !hasComputerShape(sizing)) {
      throw new RebuildRequestError(409, "No supported destination sizing profile is available");
    }
    const { sizingTier } = sizing;
    const digest = createHash("sha256").update(JSON.stringify([uid, sourceGatewayId, sourceAssignmentEpoch, manifestDigest, sizingKey, ...(wakeLease ? [wakeLease] : [])])).digest("hex");
    const allocationId = `operator-rebuild-${digest}`;
    const gatewayId = isolatedGatewayId(user.slug, 1, allocationId, sizingTier);
    const targetRelease = { release: 1, openclawSourceSha, payloadHash };
    const [existing, existingRelease, existingRuntime, active] = await Promise.all([
      tx.gateways.roots.get(gatewayId), tx.gateways.releases.get(gatewayId, 1), tx.fleetRegistry.get(gatewayId),
      tx.journal.operations.listForUid(uid, { kind: PLACEMENT_MIGRATION_KIND, statuses: ["pending", "running"] }),
    ]);
    if (existing) {
      const marker = readDurableRebuildCandidateHome(existingRuntime);
      if (existing.ownerUid !== uid || existing.allocation?.leaseId !== allocationId || existing.desiredStatus !== "running" ||
          existingRelease?.payloadHash !== payloadHash || marker?.phase !== "preparing" || marker.uid !== uid ||
          marker.sourceGatewayId !== sourceGatewayId || marker.sourceAssignmentEpoch !== sourceAssignmentEpoch ||
          marker.targetRelease.payloadHash !== payloadHash) {
        throw new RebuildRequestError(409, "The recorded destination no longer matches this preparation");
      }
      return { status: "preparing", toGatewayId: gatewayId, sourceAssignmentEpoch };
    }
    if (existingRuntime) throw new RebuildRequestError(409, "Orphaned destination runtime custody blocks preparation");
    if (active.length) throw new RebuildRequestError(409, "The owner already has an active migration");
    const owned = await tx.gateways.roots.list({ gatewayClass: "isolated", ownerUid: uid });
    const otherRoots = owned.filter(root => root.gatewayId !== sourceGatewayId && root.desiredStatus !== "retired");
    const otherRuntimes = await tx.fleetRegistry.getMany(otherRoots.map(root => root.gatewayId));
    const other = [...otherRuntimes.values()].some(runtime => readDurableRebuildCandidateHome(runtime)?.phase === "preparing");
    if (other) throw new RebuildRequestError(409, "The owner already has another prepared rebuild destination");
    const now = (deps.now ?? Date.now)();
    const initial = {
      gatewayId, artifact, config: operatorIsolatedGatewayConfig({ gatewayId, uid, slug: user.slug, sizingKey, sizingTier, allocationId }),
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

async function readScope(transaction: PlatformStateTransaction, selected: Selection, now: number): Promise<DurableRebuildPreflightScope> {
  const { uid, toGatewayId } = selected;
  const [user, assignments, target, targetRuntime, targetEmpty] = await Promise.all([
    transaction.users.records.get(uid),
    transaction.gateways.assignments.listForUid(uid),
    transaction.gateways.roots.get(toGatewayId),
    transaction.fleetRegistry.get(toGatewayId),
    transaction.gateways.assignments.isEmpty(toGatewayId),
  ]);
  const active = assignments.filter(assignment => assignment.state === "serving");
  const sourceAssignment = active.length === 1 ? active[0] : undefined;
  if (!user?.slug || user.openclaw.status !== "complete" || user.openclaw.managedBy === "operator" ||
      !accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle }) || !sourceAssignment ||
      user.gateway?.gatewayId !== sourceAssignment.gatewayId || sourceAssignment.slug !== user.slug ||
      user.fences.restoreFence || user.fences.sourceTransferFence || sourceAssignment.gatewayId === toGatewayId) {
    throw new RebuildRequestError(409, "The source assignment is unavailable for durable rebuild");
  }
  const fromGatewayId = sourceAssignment.gatewayId;
  const [source, sourceRuntime] = await Promise.all([
    transaction.gateways.roots.get(fromGatewayId), transaction.fleetRegistry.get(fromGatewayId),
  ]);
  const sourceIdentity = await readSourceIdentity(transaction, user, sourceAssignment, source, sourceRuntime, now);
  if (target?.gatewayClass !== "isolated" || target.ownerUid !== uid || target.builderSlug !== user.slug ||
      target.allocation?.claimedByUid !== uid || !targetEmpty || target.liveRelease === null ||
      targetRuntime?.runtime !== "gce-vm" || !targetRuntime.vm?.instanceId || targetRuntime.vm.instanceId === sourceIdentity.sourceInstanceId ||
      targetRuntime.heartbeat.openclawProcess?.state !== "held" || targetRuntime.heartbeat.openclawProcess.migrationId !== null ||
      targetRuntime.heartbeat.mountedCustomers.length !== 0) {
    throw new RebuildRequestError(409, "The destination must be a fresh owned isolated VM with effects held");
  }
  const build = await readVerifiedGatewayOpenClawBuild(transaction, toGatewayId, target.liveRelease, {
    allowHeldTarget: true,
    listClusterPods: async () => { throw new Error("Expected an isolated VM"); }, now,
  });
  const candidate = readDurableRebuildCandidateHome(targetRuntime);
  if (!build || candidate?.phase !== "preparing" || candidate.uid !== uid || candidate.sourceGatewayId !== fromGatewayId ||
      candidate.sourceAssignmentEpoch !== sourceAssignment.epoch || candidate.instanceId !== targetRuntime.vm.instanceId ||
      candidate.targetRelease.release !== build.release || candidate.targetRelease.payloadHash !== build.payloadHash ||
      candidate.targetRelease.openclawSourceSha !== build.openclawSourceSha) {
    throw new RebuildRequestError(409, "The destination runtime has no verified fresh candidate custody");
  }
  const { release, openclawSourceSha, payloadHash } = build;
  return {
    ...selected,
    userSlug: user.slug,
    fromGatewayId,
    expectedSourceEpoch: sourceAssignment.epoch,
    ...sourceIdentity,
    targetInstanceId: targetRuntime.vm.instanceId,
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
    input.manifestDigest === selected.manifestDigest;
}

async function enqueueRebuild(deps: AdminDurableRebuildDeps, req: Request, selected: Selection, operationId: string, wakeLease?: WakeLease) {
  const existing = await deps.store.journal.operations.get(operationId);
  if (existing) {
    if (existing.kind !== PLACEMENT_MIGRATION_KIND || !matchingOperationSelection(existing.input, selected)) {
      throw new RebuildRequestError(409, "The confirmation does not match the recorded rebuild");
    }
    return { operationId, sourceAssignmentEpoch: existing.input.expectedSourceEpoch, acceptedAt: existing.createdAt };
  }
  const { scope, compatibility, openclawVersion } = await readPreparedScope(deps, selected);
  if (!compatibility) throw new RebuildRequestError(409, "The exact-target compatibility and durable context preflight is unavailable");
  if (previewKey(scope, compatibility) !== operationId) throw new RebuildRequestError(409, "The rebuild preview has changed");
  if (wakeLease && (compatibility.skippedSettings.length || compatibility.heldSchedules.length)) {
    throw new RebuildRequestError(409, "The pinned rebuild requires operator review");
  }
  return deps.store.transaction({ label: "operator.rebuild.enqueue" }, async tx => {
    if (wakeLease) {
      await requireClientPlacementOwner(tx);
      assertWakeLease(await tx.users.records.get(selected.uid), wakeLease);
    }
    const replay = await tx.journal.operations.get(operationId);
    if (replay) {
      if (replay.kind !== PLACEMENT_MIGRATION_KIND || !matchingOperationSelection(replay.input, selected)) {
        throw new RebuildRequestError(409, "The confirmation does not match the recorded rebuild");
      }
      return { operationId, sourceAssignmentEpoch: replay.input.expectedSourceEpoch, acceptedAt: replay.createdAt };
    }
    const current = await readScope(tx, selected, (deps.now ?? Date.now)());
    if (previewKey(current, compatibility) !== operationId) throw new RebuildRequestError(409, "The source or destination has changed");
    const active = await tx.journal.operations.listForUid(selected.uid, { kind: PLACEMENT_MIGRATION_KIND, statuses: ["pending", "running"] });
    if (active.some(operation => operation.id !== operationId)) throw new RebuildRequestError(409, "The owner already has an active migration");
    const acceptedAt = (deps.now ?? Date.now)();
    if (!active.some(operation => operation.id === operationId)) {
      await tx.journal.operations.create({
        id: operationId, kind: PLACEMENT_MIGRATION_KIND, status: "pending", origin: wakeLease ? "automatic" : "operator",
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
  if (target?.liveRelease == null || !candidate?.home || runtime?.lifecycle !== "serving" ||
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

export function addAdminDurableRebuildRoutes(router: Router, deps: AdminDurableRebuildDeps): void {
  const journal = createAdminFleetMutationRunner(deps.store);
  router.post(`${PATH}/wake`, admitAdminDryRunMarker, async (req, res, next) => {
    try {
      const selected = pinnedWakeRequest(req);
      const result = await journal({
        req, what: "prepare or queue pinned gateway wake", why: "the owner requested a Builder with a durable release selection",
        target: { uid: selected.uid }, preActionStatus: { expectedSource: selected.expectedSource },
        mutation: { kind: "pinned-durable-rebuild-wake", ...selected },
        action: () => wakePinnedRebuild(deps, req, selected),
      });
      res.set("Cache-Control", "no-store").status(202).json(result);
    } catch (error) {
      respondError(error, req, res, next);
    }
  });
  router.post(`${PATH}/prepare`, admitAdminDryRunMarker, async (req, res, next) => {
    try {
      const selected = preparation(req);
      const result = await journal({
        req,
        what: "prepare durable gateway rebuild candidate",
        why: "operator selected an immutable destination release",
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
  router.post(`${PATH}/preview`, async (req, res, next) => {
    try {
      const { scope, compatibility, openclawVersion } = await readPreparedScope(deps, selection(req, false));
      res.set("Cache-Control", "no-store").json({
        target: { sourceSha: scope.sourceSha, openclawVersion, ...scope.targetRelease },
        fromGatewayId: scope.fromGatewayId,
        sourceAssignmentEpoch: scope.expectedSourceEpoch,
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
  router.get(`${PATH}/operations/:id`, async (req, res, next) => {
    try {
      const { uid, id } = req.params;
      const operation = PREVIEW_ID.test(id) ? await deps.store.journal.operations.get(id) : null;
      if (!operation || operation.kind !== PLACEMENT_MIGRATION_KIND || operation.inputUid !== uid ||
          operation.input.uid !== uid || operation.input.source !== SOURCE || operation.input.durableRebuild !== true) {
        res.status(404).json({ error: "Rebuild operation not found" });
        return;
      }
      const { expectedSourceEpoch, sourceSha, manifestDigest, toGatewayId, openclawVersion, targetRelease } = operation.input;
      res.set("Cache-Control", "no-store").json({
        operationId: operation.id, sourceAssignmentEpoch: expectedSourceEpoch,
        sourceSha, manifestDigest, toGatewayId, openclawVersion, targetRelease,
        status: operation.status, acceptedAt: operation.createdAt, completedAt: operation.completedAt,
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
  router.post(`${PATH}/confirm`, admitAdminDryRunMarker, async (req, res, next) => {
    try {
      const selected = selection(req, true);
      const previewId: unknown = req.body.previewId;
      if (typeof previewId !== "string" || !PREVIEW_ID.test(previewId)) throw new RebuildRequestError(400, "A valid rebuild preview is required");
      const result = await journal({
        req,
        what: "queue durable gateway rebuild",
        why: "operator confirmed the destination and compatibility preview",
        target: { uid: selected.uid, gatewayId: selected.toGatewayId },
        preActionStatus: { previewId },
        mutation: { kind: PLACEMENT_MIGRATION_KIND, source: SOURCE, previewId, ...selected },
        action: () => enqueueRebuild(deps, req, selected, previewId),
      });
      res.status(202).json(result);
    } catch (error) {
      respondError(error, req, res, next);
    }
  });
}
