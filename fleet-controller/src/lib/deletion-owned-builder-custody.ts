import { readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import { unsettledUserFences } from "@octogee/core/fleet-state";
import type { FleetRegistryRecord, PlatformStateStore, PlatformUserRecord, Revision, UserDeletionJob } from "@octogee/core/platform-state";
import { PARKED_STATUSES } from "../vm-lifecycle.js";
import { isUserGatewayRetirementProof } from "./user-ops/user-gateway-retirement.js";
import { retiredSourceScope } from "./rebuild-source-retirement.js";
import { userDeletionRetirementOperationId } from "./user-ops/user-gateway-retirement.js";

function stoppedBuilderOwner(runtime: FleetRegistryRecord): string | undefined {
  const { vm } = runtime;
  if (!vm?.instanceId ||
      !/^\d+$/u.test(vm.instanceId) || !PARKED_STATUSES.has(vm.status ?? "")) return;
  try {
    const candidate = readDurableRebuildCandidateHome(runtime);
    const retired = retiredSourceScope(runtime);
    if (candidate && retired) return;
    const custody = candidate ?? retired;
    if (custody?.instanceId && custody.instanceId !== vm.instanceId) return;
    return custody?.uid;
  } catch {
    return undefined;
  }
}

function unassignedOwnerDeletion(user: PlatformUserRecord | null): string | undefined {
  if (!user || user.gateway || unsettledUserFences(user.fences).length) return;
  const lifecycle = user.accountLifecycle;
  if (lifecycle && ["deletion_scheduled", "erasing"].includes(lifecycle.status)) return lifecycle.deletionId;
}

function deletionRetiredGateway(job: UserDeletionJob | null, uid: string, gatewayId: string, retiredAt: number): boolean {
  if (!job || job.uid !== uid || job.version !== 1 || typeof job.requestedBy !== "string" || !job.requestedBy.length || !["suspending", "hibernating"].includes(job.status)) return false;
  const proof = job.retiredGatewayProofs?.[gatewayId];
  if (!isUserGatewayRetirementProof(proof) || proof.gatewayId !== gatewayId || proof.operationId !== userDeletionRetirementOperationId(job.deletionId, gatewayId)) return false;
  return Number.isSafeInteger(proof.completedAt) && proof.completedAt >= retiredAt;
}

export async function isDeletionOwnedBuilderCustody(store: PlatformStateStore, runtime: FleetRegistryRecord, revision: Revision): Promise<boolean> {
  const { gatewayId, retiredAt } = runtime;
  if (runtime.lifecycle !== "failed" || runtime.runtime !== "gce-vm" ||
      !retiredAt || !Number.isSafeInteger(retiredAt) || retiredAt < 0) return false;
  const uid = stoppedBuilderOwner(runtime);
  if (!uid) return false;
  return store.transaction({ label: "fleet-inventory.deletion-owned-builder", readOnly: true }, async tx => {
    const [current, root, user, empty, assignments, mirrors] = await Promise.all([
      tx.fleetRegistry.get(gatewayId), tx.gateways.roots.get(gatewayId), tx.users.records.get(uid),
      tx.gateways.assignments.isEmpty(gatewayId), tx.gateways.assignments.listForUid(uid),
      tx.users.records.listByGateway(gatewayId, { limit: 1 }),
    ]);
    const deletionId = unassignedOwnerDeletion(user);
    if (current?.revision !== revision || root || !empty || assignments.length || mirrors.length || !deletionId) return false;
    return deletionRetiredGateway(await tx.jobs.deletions.get(deletionId), uid, gatewayId, retiredAt);
  });
}
