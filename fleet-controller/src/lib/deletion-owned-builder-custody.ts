import { readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import type { FleetRegistryRecord, PlatformStateStore, Revision } from "@octogee/core/platform-state";
import { retiredSourceScope } from "./rebuild-source-retirement.js";
import { userDeletionRetirementOperationId } from "./user-ops/user-gateway-retirement.js";

export async function isDeletionOwnedBuilderCustody(store: PlatformStateStore, runtime: FleetRegistryRecord, revision: Revision): Promise<boolean> {
  const { gatewayId, retiredAt, vm } = runtime;
  if (runtime.lifecycle !== "failed" || runtime.runtime !== "gce-vm" || !retiredAt || !Number.isSafeInteger(retiredAt) ||
      !vm?.instanceId || !/^\d+$/u.test(vm.instanceId) || (vm.status !== "SUSPENDED" && vm.status !== "TERMINATED")) return false;
  const candidate = readDurableRebuildCandidateHome(runtime);
  const retired = retiredSourceScope(runtime);
  const uid = candidate?.uid ?? retired?.uid;
  if (!uid ||
      (candidate && retired) || (candidate?.instanceId && candidate.instanceId !== vm.instanceId) ||
      (retired && retired.instanceId !== vm.instanceId)) return false;
  return store.transaction({ label: "fleet-inventory.deletion-owned-builder", readOnly: true }, async tx => {
    const [current, root, user, empty, assignments, mirrors] = await Promise.all([
      tx.fleetRegistry.get(gatewayId), tx.gateways.roots.get(gatewayId), tx.users.records.get(uid),
      tx.gateways.assignments.isEmpty(gatewayId), tx.gateways.assignments.listForUid(uid),
      tx.users.records.listByGateway(gatewayId, { limit: 1 }),
    ]);
    const lifecycle = user?.accountLifecycle;
    if (current?.revision !== revision || root || !empty || assignments.length || mirrors.length || !user ||
        user.gateway || user.fences.migration || user.fences.restoreFence || user.fences.sourceTransferFence ||
        !lifecycle?.deletionId || !["deletion_scheduled", "erasing"].includes(lifecycle.status)) return false;
    const job = await tx.jobs.deletions.get(lifecycle.deletionId);
    const proof = job?.retiredGatewayProofs?.[gatewayId];
    return job?.uid === uid && job.version === 1 && Boolean(job.requestedBy) &&
      ["suspending", "hibernating"].includes(job.status) && proof?.gatewayId === gatewayId &&
      proof.operationId === userDeletionRetirementOperationId(lifecycle.deletionId, gatewayId) &&
      typeof proof.version === "number" && Number.isSafeInteger(proof.version) && proof.version > 0 &&
      typeof proof.completedAt === "number" && Number.isSafeInteger(proof.completedAt) && proof.completedAt >= retiredAt;
  });
}
