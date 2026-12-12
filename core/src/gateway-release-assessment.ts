import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import { isGatewayVmImageObservation } from "@octogee/shared/types/glm";
import { isReleasePayload } from "@octogee/shared/types/gateway-releases";
import { isSharedPoolMemberRoot } from "@octogee/shared/types/shared-gateway-pool";
import type { ResolvedGatewayRelease } from "./artifact-registry.js";
import { builderHasDurableReleaseSelection } from "./environment-builder-rollout.js";
import { readDurableRebuildCandidateHome } from "./durable-rebuild-home.js";
import type { GatewayReleaseSummary, readGatewayReleaseRows } from "./fleet-state-sections.js";
import { isolatedRuntimeMutationFenced } from "./gateway-retirement-claim.js";
import { guestReleaseImagesMatch, guestReleaseInstalled, hasCompleteGuestRelease } from "./isolated-gateway-lifecycle/guest-release.js";
import { userAllowsInteractiveAccess } from "./isolated-gateway-lifecycle/lease.js";
import { PARKED_PREWARM_KIND } from "./isolated-gateway-lifecycle/prewarm.js";
import { parkedHomeUnderSnapshotCustody } from "./parked-home-archive.js";
import type { FleetRegistryRecord } from "./platform-state/fleet-registry.js";
import type { GatewayAssignment, GatewayRoot } from "./platform-state/gateways.js";
import type { OperationRecord } from "./platform-state/operations.js";
import type { PlatformStateTransaction, Stored } from "./platform-state/store.js";
import type { PlatformUserRecord } from "./platform-state/users.js";
import { observeGatewayRelease, projectRuntime } from "./release-status.js";

export type AssessmentTarget = Pick<ResolvedGatewayRelease, "sourceSha" | "payload" | "payloadHash">;

type ReleaseRow = Awaited<ReturnType<typeof readGatewayReleaseRows>>[number];
type Owner = Stored<PlatformUserRecord>;

type Disposition = {
  state: "current" | "pending" | "queued" | "upgrading" | "deferred" | "blocked" | "failed" | "superseded";
  action: "none" | "prewarm" | "reconcile-live";
  reason: string;
  since?: number;
};

function observe(state: Disposition["state"], reason: string, since?: number): Disposition {
  return { state, action: "none", reason, ...(since === undefined ? {} : { since }) };
}

function blocked(reason: string): Disposition {
  return observe("blocked", reason);
}

function sharedRelease(row: ReleaseRow, snapshot: Snapshot, installed: string | null | undefined): Disposition {
  const { root, summary } = row;
  const { target, now } = snapshot;
  const active = snapshot.work.gateways.get(root.gatewayId);
  if (active?.kind === "rollout") return activeDisposition(active, target);
  if (root.desiredStatus !== "running") return observe("deferred", "Shared gateway is not running");
  if (!row.live || !row.verified) return blocked("Shared release identity is unavailable");
  if (root.desiredRelease !== root.liveRelease || root.liveRelease !== root.latestRelease) {
    return observe("upgrading", "Shared desired release is not yet live", root.updatedAt);
  }
  if (summary.livePayloadHash !== target.payloadHash) return observe("pending", "Shared pool replacement required");
  if (installed !== target.payloadHash) return blocked("Shared installation is unverified or differs from the target");
  const record = snapshot.registry.get(root.gatewayId);
  const runtime = record && projectRuntime(record);
  if (runtime && runtime.lastHeartbeatAt > now) return blocked("Shared heartbeat is in the future");
  const observation = observeGatewayRelease({ ...root, desiredImageTag: row.live.imageTag, runtime: runtime ?? null }, now);
  if (observation !== "converged") return blocked(`Shared runtime is ${observation}`);
  return observe("current", "Shared release and installed software verified");
}

function activeWork(operations: readonly OperationRecord[]) {
  const gateways = new Map<unknown, OperationRecord>();
  const owners = new Map<unknown, OperationRecord>();
  for (const op of operations) {
    const input = op.input;
    for (const id of [op.gatewayId, input.gatewayId, input.fromGatewayId, input.toGatewayId, input.expectedGatewayId]) {
      if (id) gateways.set(id, op);
    }
    for (const uid of [op.inputUid, input.uid, input.ownerUid]) if (uid) owners.set(uid, op);
  }
  return { gateways, owners };
}

function activeDisposition(op: OperationRecord, target: AssessmentTarget): Disposition {
  if (op.kind !== PARKED_PREWARM_KIND && op.kind !== "rollout" && op.input.environmentBuilderRollout !== true) {
    return observe("deferred", "Another operation holds the owner or gateway", op.createdAt);
  }
  if (op.input.sourceSha && op.input.sourceSha !== target.sourceSha) {
    return observe("superseded", "Previous release operation is still active", op.createdAt);
  }
  return op.status === "running"
    ? observe("upgrading", "Release operation is running", op.startedAt ?? op.createdAt)
    : observe("queued", "Release operation is waiting to start", op.createdAt);
}

function servingGuestHealthy(row: ReleaseRow, runtime: FleetRegistryRecord, now: number) {
  const heartbeat = runtime.heartbeat;
  const at = heartbeat?.lastHeartbeatAt;
  return runtime.lifecycle === "serving" && heartbeat?.status === "ready" &&
    typeof at === "number" && at <= now && now - at <= GATEWAY_UNREACHABLE_AFTER_MS &&
    runtime.openclawHealthyBuild === row.live?.openclawSourceSha;
}

function installedOnVm(row: ReleaseRow, runtime: FleetRegistryRecord, now: number) {
  const { vm, vmImages } = runtime;
  if (!row.live || !vm?.instanceId || !isGatewayVmImageObservation(vmImages)) return false;
  if (row.root.desiredStatus === "running" &&
    (vm.status !== "RUNNING" || now - vmImages.observedAt > GATEWAY_UNREACHABLE_AFTER_MS ||
      !servingGuestHealthy(row, runtime, now))) return false;
  return guestReleaseInstalled(row.live, vm.instanceId, vmImages, vm.startedAt ?? 0);
}

type Snapshot = {
  target: AssessmentTarget;
  now: number;
  work: ReturnType<typeof activeWork>;
  assigned: Set<string>;
  serving: Map<string, GatewayAssignment[]>;
  shared: Set<string>;
  replacing: Set<string>;
  registry: Map<string, FleetRegistryRecord>;
};

function ownsActiveLease(root: GatewayRoot, owner: Owner) {
  const lease = owner.activationLease;
  return lease?.status === "active" && lease.targetGatewayId === root.gatewayId && lease.returnOperationId == null &&
    lease.returnRequestedAt == null && lease.leaseId === root.allocation?.leaseId && lease.generation === root.allocation?.generation;
}

function liveAction(root: GatewayRoot, owner: Owner, serving: GatewayAssignment | undefined, verified: boolean): Disposition {
  if (!serving || serving.gatewayId !== root.gatewayId || owner.gateway?.gatewayId !== root.gatewayId ||
      serving.slug !== root.builderSlug) return blocked("The isolated gateway has no unique serving owner");
  if (!ownsActiveLease(root, owner)) return observe("deferred", "Waiting for the active owner lease");
  if (!verified) return blocked("The running guest has no verified live installation");
  return { state: "pending", action: "reconcile-live", reason: "Serving guest requires a rollout or durable rebuild" };
}

function sharedSource(root: GatewayRoot, owner: Owner, snapshot: Snapshot) {
  const serving = snapshot.serving.get(owner.uid);
  const source = owner.gateway?.gatewayId;
  return source && snapshot.shared.has(source) && serving?.length === 1 &&
    serving[0].gatewayId === source && serving[0].slug === root.builderSlug ? source : undefined;
}

function parkedAction(root: GatewayRoot, owner: Owner, runtime: FleetRegistryRecord, snapshot: Snapshot): Disposition {
  if (snapshot.assigned.has(root.gatewayId)) return blocked("Parked gateway still has assignments");
  const source = sharedSource(root, owner, snapshot);
  if (!source) return blocked("Shared owner assignment is unverified");
  if (snapshot.replacing.has(source)) return observe("deferred", "Owner's Shared gateway is being replaced");
  const status = owner.activationLease?.status;
  if (status && status !== "parked" && status !== "failed") return observe("deferred", "Customer demand has priority");
  if (!owner.home.homeDisk?.id || !runtime.vm?.instanceId) return blocked("Retained VM or home disk identity is unavailable");
  return { state: "pending", action: "prewarm", reason: "Empty retained guest needs an in-place installation" };
}

function candidateHold(runtime: FleetRegistryRecord | undefined): Disposition | undefined {
  try {
    if (readDurableRebuildCandidateHome(runtime)?.phase === "preparing") {
      return observe("deferred", "Preparing a durable rebuild candidate");
    }
  } catch {
    return blocked("Durable rebuild candidate custody is malformed");
  }
}

function isolatedRelease(row: ReleaseRow, owner: Owner | undefined, snapshot: Snapshot): Disposition {
  const { root } = row;
  const runtime = snapshot.registry.get(root.gatewayId);
  const candidate = candidateHold(runtime);
  if (candidate) return candidate;
  if (!owner || !userAllowsInteractiveAccess(owner)) return blocked("Interactive owner is unavailable");
  if (parkedHomeUnderSnapshotCustody(owner)) return observe("deferred", "Home is under snapshot custody");
  if (isolatedRuntimeMutationFenced(owner) || owner.fences.computerRecovery) return blocked("Owner transfer or recovery is unresolved");
  const active = snapshot.work.gateways.get(root.gatewayId) ?? snapshot.work.owners.get(owner.uid);
  if (active) return activeDisposition(active, snapshot.target);
  if (!row.verified || !runtime) return blocked("Live release or runtime is unverified");
  if (root.liveRelease !== root.desiredRelease) return observe("upgrading", "Waiting for the desired release", root.updatedAt);
  return guestDisposition(row, owner, runtime, snapshot);
}

function runtimeHold(root: GatewayRoot, runtime: FleetRegistryRecord, now: number): Disposition | undefined {
  if (runtime.runtime !== "gce-vm") return observe("deferred", "Pod guest follows its own lifecycle");
  if (root.desiredStatus !== "running" && root.desiredStatus !== "paused") return observe("deferred", "Waiting for a stable gateway state");
  if (root.desiredStatus === "paused" && runtime.vm?.status !== "SUSPENDED") return blocked("Retained VM is not suspended");
  if (runtime.release !== root.liveRelease) return blocked("Runtime and live release disagree");
  const { vm, vmImages } = runtime;
  if (isGatewayVmImageObservation(vmImages) && vm?.instanceId === vmImages.instanceId &&
      (vmImages.observedAt > now || vmImages.observedAt < (vm.startedAt ?? 0))) return blocked("Guest image receipt is outside the current boot");
}

// The scoped customer read and the fleet assessment require the same live guest evidence.
export function verifiedLiveGuest(row: ReleaseRow, runtime: FleetRegistryRecord | null | undefined, now: number): boolean {
  return row.root.gatewayClass === "isolated" && row.verified && row.live !== null &&
    row.root.liveRelease === row.root.desiredRelease && !!runtime && !runtimeHold(row.root, runtime, now) &&
    installedOnVm(row, runtime, now);
}

function guestDisposition(row: ReleaseRow, owner: Owner, runtime: FleetRegistryRecord, snapshot: Snapshot): Disposition {
  const { root, live } = row;
  if (!live) return blocked("Live release identity is unavailable");
  if (!hasCompleteGuestRelease(snapshot.target.payload)) return blocked("Target guest identity is incomplete");
  const hold = runtimeHold(root, runtime, snapshot.now);
  if (hold) return hold;
  const verified = verifiedLiveGuest(row, runtime, snapshot.now);
  if (verified && guestReleaseImagesMatch(live, snapshot.target.payload)) return observe("current", "Installed guest and live release verified");
  if (root.allocation?.kind !== "disposable-builder" || root.allocation.claimedByUid !== owner.uid ||
    owner.slug !== root.builderSlug) return blocked("Isolated allocation ownership is unverified");
  if (root.desiredStatus === "paused") return parkedAction(root, owner, runtime, snapshot);
  const serving = snapshot.serving.get(owner.uid);
  return liveAction(root, owner, serving?.length === 1 ? serving[0] : undefined, verified);
}

function sameGuestAttempt(op: OperationRecord | undefined, root: GatewayRoot, owner: Owner, target: AssessmentTarget): op is OperationRecord {
  return op?.kind === PARKED_PREWARM_KIND && op.input.generation === root.allocation?.generation &&
    op.input.uid === owner.uid && isReleasePayload(op.input.payload) && guestReleaseImagesMatch(op.input.payload, target.payload);
}

const FAILURE_BACKOFF_MS = 5 * 60_000;
const REFUSAL_BACKOFF_MS = 15 * 60_000;

function recentRefusal(op: OperationRecord | undefined, root: GatewayRoot, owner: Owner, snapshot: Snapshot): Disposition | undefined {
  if (!sameGuestAttempt(op, root, owner, snapshot.target)) return;
  const since = op.completedAt ?? op.createdAt;
  const age = snapshot.now - since;
  if (op.status === "failed" || op.status === "rolled-back") {
    if (age < FAILURE_BACKOFF_MS) return observe("failed", "Previous guest installation failed", since);
    return;
  }
  if (op.output?.prewarmState !== "ineligible" || age >= REFUSAL_BACKOFF_MS || root.updatedAt > since || owner.updatedAt > since) return;
  const reason = op.output.ineligibleReason;
  if (typeof reason === "string" && reason && op.input.environmentRollout === true) return observe("blocked", reason, since);
  if (age < FAILURE_BACKOFF_MS) return observe("blocked", "Previous prewarm was ineligible", since);
}

interface AssessmentReaders {
  runtimes(): Promise<readonly FleetRegistryRecord[]>;
  assignments(): Promise<readonly GatewayAssignment[]>;
  active(): Promise<readonly OperationRecord[]>;
  users?: () => Promise<readonly Owner[]>;
}

async function readOwners(tx: PlatformStateTransaction, rows: readonly ReleaseRow[], readers: AssessmentReaders) {
  if (readers.users) return new Map((await readers.users()).map(user => [user.uid, user]));
  return tx.users.records.getMany(rows.flatMap(({ root }) => root.ownerUid ? [root.ownerUid] : []));
}

export async function readReleaseAssessment(tx: PlatformStateTransaction, rows: readonly ReleaseRow[], target: AssessmentTarget,
  now: number, readers: AssessmentReaders) {
  const [owners, runtimes, assignments, operations, scaler] = await Promise.all([
    readOwners(tx, rows, readers), readers.runtimes(), readers.assignments(), readers.active(), tx.controllerState.sharedPoolScaler.get(),
  ]);
  const registry = new Map(runtimes.map(runtime => [runtime.gatewayId, runtime]));
  const serving = new Map<string, GatewayAssignment[]>();
  for (const assignment of assignments) {
    if (assignment.state === "serving") serving.set(assignment.uid, [...(serving.get(assignment.uid) ?? []), assignment]);
  }
  const snapshot: Snapshot = {
    target, now, registry, work: activeWork(operations), serving, assigned: new Set(assignments.map(a => a.gatewayId)),
    shared: new Set(rows.filter(row => isSharedPoolMemberRoot(row.root)).map(row => row.root.gatewayId)),
    replacing: new Set(scaler?.replacements.map(replacement => replacement.sourceGatewayId)),
  };
  const decisions = new Map<string, Disposition>();
  await Promise.all(rows.map(async row => {
    const { root } = row;
    if (root.retirementClaim || root.runtimeRestartFence) {
      decisions.set(root.gatewayId, blocked("Gateway retirement or restart is unresolved"));
    } else if (root.gatewayClass === "isolated") {
      const owner = root.ownerUid ? owners.get(root.ownerUid) : undefined;
      let decision = isolatedRelease(row, owner, snapshot);
      if (decision.action !== "none" && owner && await builderHasDurableReleaseSelection(tx, owner.uid)) {
        decision = observe("deferred", "Builder has an accepted durable release selection");
      } else if (decision.action === "prewarm" && owner) {
        const [op] = await tx.journal.operations.listByGateway(root.gatewayId, 1);
        decision = recentRefusal(op, root, owner, snapshot) ?? decision;
      }
      decisions.set(root.gatewayId, decision);
    }
  }));
  return (summaries: Record<string, GatewayReleaseSummary>) => ({
    sourceSha: target.sourceSha, payloadHash: target.payloadHash,
    gateways: Object.fromEntries(rows.map(row => {
      const id = row.root.gatewayId;
      return [id, decisions.get(id) ?? sharedRelease(row, snapshot, summaries[id]?.installedPayloadHash)];
    })),
  });
}
