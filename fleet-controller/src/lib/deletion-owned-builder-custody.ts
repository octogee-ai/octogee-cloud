import { readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import type { FleetRegistryRecord, PlatformStateStore, PlatformUserRecord, Revision, UserDeletionJob } from "@octogee/core/platform-state";
import { PARKED_STATUSES } from "../vm-lifecycle.js";
import { deletionWriterFencesSettled } from "./native-scheduler-retirement.js";
import { expiredRebuildPreparationRetirementId, retiredSourceScope } from "./rebuild-source-retirement.js";
import { isUserGatewayRetirementProof, userDeletionRetirementOperationId } from "./user-ops/user-gateway-retirement.js";

function expiredPreparationIsParked(
  runtime: FleetRegistryRecord, vm: NonNullable<FleetRegistryRecord["vm"]>, candidate: ReturnType<typeof readDurableRebuildCandidateHome>,
): boolean {
  return [
    candidate?.phase === "preparing", candidate?.instanceId === vm.instanceId, candidate?.home,
    candidate?.sourceGatewayId !== runtime.gatewayId, candidate?.targetRelease.release === runtime.release,
    !!vm.instanceName, !!vm.zone, candidate?.home?.name === `${vm.instanceName}-home`, candidate?.home?.zone === vm.zone,
    runtime.vmInstance == null,
  ].every(Boolean);
}

type StoppedBuilderCustody = { uid: string; expiredPreparation: boolean };

function stoppedBuilderCustody(runtime: FleetRegistryRecord): StoppedBuilderCustody | undefined {
  const { vm } = runtime;
  if (!vm?.instanceId ||
      !/^\d+$/u.test(vm.instanceId) || !PARKED_STATUSES.has(vm.status ?? "")) return;
  try {
    const candidate = readDurableRebuildCandidateHome(runtime);
    const retired = retiredSourceScope(runtime);
    if (candidate && retired) return;
    const custody = candidate ?? retired;
    if (custody?.instanceId && custody.instanceId !== vm.instanceId) return;
    return custody?.uid ? { uid: custody.uid, expiredPreparation: expiredPreparationIsParked(runtime, vm, candidate) } : undefined;
  } catch {
    return undefined;
  }
}

function unassignedOwnerDeletion(user: PlatformUserRecord | null): string | undefined {
  if (!user || user.gateway) return;
  const lifecycle = user.accountLifecycle;
  if (lifecycle && ["deletion_scheduled", "erasing"].includes(lifecycle.status)) return lifecycle.deletionId;
}

function deletionRetiredGateway(
  job: UserDeletionJob | null, { uid, expiredPreparation }: StoppedBuilderCustody, gatewayId: string, retiredAt: number,
): boolean {
  if (!job || job.uid !== uid || job.version !== 1 || typeof job.requestedBy !== "string" || !job.requestedBy.length || !["suspending", "hibernating"].includes(job.status)) return false;
  const proof = job.retiredGatewayProofs?.[gatewayId];
  if (!isUserGatewayRetirementProof(proof) || proof.gatewayId !== gatewayId ||
      !Number.isSafeInteger(proof.completedAt) || proof.completedAt < retiredAt) return false;
  return proof.operationId === userDeletionRetirementOperationId(job.deletionId, gatewayId) ||
    (expiredPreparation && proof.runtime === "gce-vm" && proof.operationId === expiredRebuildPreparationRetirementId(gatewayId));
}

export async function isDeletionOwnedBuilderCustody(store: PlatformStateStore, runtime: FleetRegistryRecord, revision: Revision): Promise<boolean> {
  const { gatewayId, retiredAt } = runtime;
  if (runtime.lifecycle !== "failed" || runtime.runtime !== "gce-vm" ||
      !retiredAt || !Number.isSafeInteger(retiredAt) || retiredAt < 0) return false;
  const custody = stoppedBuilderCustody(runtime);
  if (!custody) return false;
  const { uid } = custody;
  return store.transaction({ label: "fleet-inventory.deletion-owned-builder", readOnly: true }, async tx => {
    const [current, root, user, empty, assignments, mirrors] = await Promise.all([
      tx.fleetRegistry.get(gatewayId), tx.gateways.roots.get(gatewayId), tx.users.records.get(uid),
      tx.gateways.assignments.isEmpty(gatewayId), tx.gateways.assignments.listForUid(uid),
      tx.users.records.listByGateway(gatewayId, { limit: 1 }),
    ]);
    const deletionId = unassignedOwnerDeletion(user);
    if (current?.revision !== revision || root || !empty || assignments.length || mirrors.length || !user || !deletionId ||
        !await deletionWriterFencesSettled(tx, user)) return false;
    return deletionRetiredGateway(await tx.jobs.deletions.get(deletionId), custody, gatewayId, retiredAt);
  });
}
