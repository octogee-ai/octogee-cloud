import { isDeepStrictEqual } from "node:util";
import type { RetainedUserHome } from "@octogee/shared/types/glm";
import type { FleetRegistryRecord, PlatformStateTransaction, PlatformUserRecord, Stored } from "./platform-state/index.js";

const REBUILD_PREPARATION_TTL_MS = 30 * 60_000;

export function durableRebuildPreparationExpired(createdAt: number, now: number): boolean {
  return Number.isFinite(createdAt) && createdAt <= now - REBUILD_PREPARATION_TTL_MS;
}

type TargetRelease = { release: number; openclawSourceSha: string; payloadHash: string };

export interface DurableRebuildCandidateScope {
  uid: string;
  sourceGatewayId: string;
  sourceAssignmentEpoch: number;
  targetRelease: TargetRelease;
}

export interface DurableRebuildCandidateHome extends DurableRebuildCandidateScope {
  phase: "preparing" | "promoted";
  home?: RetainedUserHome;
  instanceId?: string;
}

function record(value: unknown): Record<string, unknown> | undefined {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : undefined;
}

export function readDurableRebuildHomeDisk(value: unknown): RetainedUserHome | null {
  if (value === undefined || value === null) return null;
  const disk = record(value) as Partial<RetainedUserHome> | undefined;
  if (!disk) throw new Error("durable rebuild home disk custody is malformed");
  const names = [disk.projectId, disk.zone, disk.name];
  if (!names.every(name => typeof name === "string" && /^[a-z][a-z0-9-]{0,62}$/.test(name)) ||
      typeof disk.id !== "string" || !/^\d+$/.test(disk.id) || disk.source !== `projects/${disk.projectId}/zones/${disk.zone}/disks/${disk.name}` ||
      !Number.isSafeInteger(disk.sizeGb) || (disk.sizeGb ?? 0) < 10 || !["pd-balanced", "pd-ssd"].includes(disk.diskType ?? "")) {
    throw new Error("durable rebuild home disk custody is malformed");
  }
  return disk as RetainedUserHome;
}

function candidateHomeScopeValid(candidate: Partial<DurableRebuildCandidateHome>): boolean {
  const target = candidate.targetRelease;
  return [
    candidate.phase === "preparing" || candidate.phase === "promoted",
    typeof candidate.uid === "string", candidate.uid,
    typeof candidate.sourceGatewayId === "string",
    Number.isSafeInteger(candidate.sourceAssignmentEpoch), (candidate.sourceAssignmentEpoch ?? -1) >= 0,
    target && Number.isSafeInteger(target.release), target && target.release > 0,
    /^[a-f0-9]{40}$/.test(target?.openclawSourceSha ?? ""),
    /^[a-f0-9]{64}$/.test(target?.payloadHash ?? ""),
  ].every(Boolean);
}

function candidateDiskScopeValid(candidate: Partial<DurableRebuildCandidateHome>): boolean {
  const allocationRecorded = candidate.home !== undefined || candidate.instanceId !== undefined || candidate.phase === "promoted";
  return !allocationRecorded || Boolean(readDurableRebuildHomeDisk(candidate.home) && /^\d+$/.test(candidate.instanceId ?? ""));
}

export function readDurableRebuildCandidateHome(runtime: Pick<FleetRegistryRecord, "vmHome"> | null | undefined): DurableRebuildCandidateHome | null {
  const value = runtime?.vmHome?.durableRebuildCandidate;
  if (value === undefined) return null;
  const candidate = record(value) as Partial<DurableRebuildCandidateHome> | undefined;
  if (!candidate || !candidateHomeScopeValid(candidate) || !candidateDiskScopeValid(candidate)) {
    throw new Error("durable rebuild candidate custody is malformed");
  }
  return candidate as DurableRebuildCandidateHome;
}

export function durableRebuildCandidateRuntime(
  initial: FleetRegistryRecord, scope: DurableRebuildCandidateScope,
): FleetRegistryRecord {
  if (initial.gatewayId === scope.sourceGatewayId || initial.lifecycle !== "provisioning" ||
      initial.release !== scope.targetRelease.release || initial.vm || initial.vmHome?.durableRebuildCandidate) {
    throw new Error("durable rebuild requires an unallocated candidate runtime");
  }
  const candidate: DurableRebuildCandidateHome = { ...scope, phase: "preparing" };
  const runtime = { ...initial, runtime: "gce-vm" as const, vmHome: { ...initial.vmHome, durableRebuildCandidate: candidate } };
  readDurableRebuildCandidateHome(runtime);
  return runtime;
}

export interface DurableRebuildHomePromotion {
  sourceHome: RetainedUserHome | null;
  targetHome: RetainedUserHome;
  sourceInstanceId?: string;
  sourcePodUid?: string;
  targetInstanceId: string;
}

type PromotionPlacement = {
  uid: string; fromGatewayId: string; gatewayId: string; operationId: string; assignmentEpoch: number;
};

function promotionTargetMatches(candidate: DurableRebuildCandidateHome, target: FleetRegistryRecord,
  user: PlatformUserRecord, input: PromotionPlacement, scope: DurableRebuildHomePromotion): boolean {
  return [
    candidate.uid === input.uid, candidate.sourceGatewayId === input.fromGatewayId,
    candidate.sourceAssignmentEpoch + 1 === input.assignmentEpoch,
    candidate.instanceId === scope.targetInstanceId, target.vm?.instanceId === scope.targetInstanceId,
    isDeepStrictEqual(candidate.home, scope.targetHome),
    isDeepStrictEqual(readDurableRebuildHomeDisk(user.home.homeDisk), scope.sourceHome),
    scope.sourceHome?.id !== scope.targetHome.id, scope.sourceHome?.source !== scope.targetHome.source,
  ].every(Boolean);
}

async function retirePromotionSource(tx: PlatformStateTransaction, { source, fence, input, scope }: {
  source: Stored<FleetRegistryRecord>; fence: PlatformUserRecord["fences"]["computerRecovery"];
  input: PromotionPlacement; scope: DurableRebuildHomePromotion;
}): Promise<void> {
  if (scope.sourcePodUid) {
    if (source.runtime !== "cluster" || scope.sourceHome !== null || fence) {
      throw new Error("durable rebuild Shared source unexpectedly owns a native home");
    }
    return;
  }
  const { operationId, uid, fromGatewayId, assignmentEpoch } = input;
  if (!scope.sourceHome || !scope.sourceInstanceId || source.vm?.instanceId !== scope.sourceInstanceId || !fence ||
      fence.operationId !== operationId || fence.gatewayId !== fromGatewayId || fence.instanceId !== scope.sourceInstanceId ||
      (fence.assignmentEpoch ?? -1) + 1 !== assignmentEpoch) {
    throw new Error("durable rebuild native source home lost its retirement fence");
  }
  const retained = { operationId, uid, instanceId: scope.sourceInstanceId, home: scope.sourceHome };
  await tx.fleetRegistry.patch(fromGatewayId, { vmHome: { ...source.vmHome, durableRebuildRetiredHome: retained } }, { revision: source.revision });
}

function matchesHomePreparation(value: unknown, lease: NonNullable<PlatformUserRecord["activationLease"]>): boolean {
  const prepared = record(value);
  if (!prepared || Object.keys(prepared).length !== 3) return false;
  return [
    typeof lease.leaseId === "string", lease.leaseId, Number.isSafeInteger(lease.generation), lease.generation > 0,
    typeof lease.entitlementTier === "string", lease.entitlementTier,
    prepared.leaseId === lease.leaseId, prepared.generation === lease.generation, prepared.sizingKey === lease.entitlementTier,
  ].every(Boolean);
}

export function durableRebuildAllowsSourceHome(user: PlatformUserRecord, sourceGatewayId: string): boolean {
  const { home, activationLease: lease } = user;
  if (home.homeArchive || home.homeStorage || home.homeErasure) return false;
  const marker = home.homeMigration;
  if (marker === undefined || marker === null) return true;
  if (marker.phase !== "complete" || Object.keys(marker).length !== 2 ||
      lease?.status !== "active" || lease.targetGatewayId !== sourceGatewayId || !readDurableRebuildHomeDisk(home.homeDisk)) return false;
  return matchesHomePreparation(marker.preparedFor, lease);
}

export async function promoteDurableRebuildHomeInTransaction(tx: PlatformStateTransaction, input: PromotionPlacement, scope: DurableRebuildHomePromotion): Promise<void> {
  const { uid, gatewayId, fromGatewayId, operationId, assignmentEpoch } = input;
  const [source, target, user, assignment] = await Promise.all([
    tx.fleetRegistry.get(fromGatewayId), tx.fleetRegistry.get(gatewayId),
    tx.users.records.get(uid), tx.gateways.assignments.get(gatewayId, uid),
  ]);
  const candidate = readDurableRebuildCandidateHome(target);
  if (!user || !source || !target || !candidate || !assignment ||
      user.gateway?.gatewayId !== fromGatewayId || assignment.state !== "migrating" ||
      assignment.epoch !== assignmentEpoch || assignment.updatedByOperationId !== operationId ||
      !promotionTargetMatches(candidate, target, user, input, scope)) {
    throw new Error("durable rebuild home promotion lost source or candidate custody");
  }
  if (candidate.phase !== "preparing" || !durableRebuildAllowsSourceHome(user, fromGatewayId)) {
    throw new Error("durable rebuild home promotion lost source preparation custody");
  }
  const fence = user.fences.computerRecovery;
  await retirePromotionSource(tx, { source, fence, input, scope });
  await tx.fleetRegistry.patch(gatewayId, { vmHome: { ...target.vmHome, durableRebuildCandidate: { ...candidate, phase: "promoted" } } },
    { revision: target.revision });
  await tx.users.records.patch(uid, { home: {
    homeDisk: { ...scope.targetHome }, computer: { clear: true }, homeCheckpoint: { clear: true }, homeMigration: { clear: true },
  } }, { revision: user.revision, gatewayId: fromGatewayId });
  if (fence) await tx.users.records.setFence(uid, "computerRecovery", { clear: true }, fence);
}

export function readDurableRebuildRetiredHome(runtime: Pick<FleetRegistryRecord, "vmHome"> | null | undefined): RetainedUserHome | null {
  const vmHome = runtime?.vmHome;
  if (!vmHome || !Object.hasOwn(vmHome, "durableRebuildRetiredHome")) return null;
  const retained = record(vmHome.durableRebuildRetiredHome);
  if (!retained || typeof retained.uid !== "string" || !retained.uid.trim() ||
      typeof retained.operationId !== "string" || !retained.operationId.trim() ||
      typeof retained.instanceId !== "string" || !/^\d+$/.test(retained.instanceId)) {
    throw new Error("durable rebuild retired home custody identity is malformed");
  }
  const home = readDurableRebuildHomeDisk(retained.home);
  if (!home) throw new Error("durable rebuild retired home custody has no disk");
  return home;
}
