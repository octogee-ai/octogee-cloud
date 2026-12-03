import { claimGatewayRetirementInStore } from "@octogee/core/gateway-retirement-claim";
import { completedDurableRebuildRollback, durableRebuildPreparationExpired, readDurableRebuildCandidateHome, readDurableRebuildRetiredHome } from "@octogee/core/durable-user-rebuild";
import type { FleetRegistryRecord, GatewayRoot, OperationRecord, PlatformStateStore, PlatformStateTransaction } from "@octogee/core/platform-state";

type RebuildRetirementScope = { uid: string; operationId: string; instanceId: string };

export function retiredSourceScope(runtime: Pick<FleetRegistryRecord, "vmHome"> | null | undefined): RebuildRetirementScope | null {
  if (!readDurableRebuildRetiredHome(runtime)) return null;
  const marker = runtime?.vmHome?.durableRebuildRetiredHome as Partial<RebuildRetirementScope>;
  if (typeof marker.uid !== "string" || !marker.uid || typeof marker.operationId !== "string" ||
      !marker.operationId || typeof marker.instanceId !== "string" || !/^\d+$/u.test(marker.instanceId)) {
    throw new Error("Retired rebuild source custody is incomplete");
  }
  return { uid: marker.uid, operationId: marker.operationId, instanceId: marker.instanceId };
}

function completedRebuildOwnsSource(op: OperationRecord | null, gatewayId: string, scope: RebuildRetirementScope): boolean {
  return [
    op?.kind === "migrate-user", op?.status === "succeeded", typeof op?.cutoverCommittedAt === "number",
    op?.restoreAttempt?.phase === "acknowledged",
    op?.input.durableRebuild === true, op?.input.uid === scope.uid, op?.input.fromGatewayId === gatewayId,
    op?.input.sourceInstanceId === scope.instanceId,
    op?.steps.some(step => step.name === "release-target-ingress" && step.status === "done"),
    op?.steps.some(step => step.name === "activate-scheduler" && step.status === "done"),
  ].every(Boolean);
}

function samePausedRebuildSource(
  root: Pick<GatewayRoot, "gatewayClass" | "ownerUid" | "desiredStatus">,
  runtime: Pick<FleetRegistryRecord, "vmHome" | "vm" | "runtime"> | null,
  scope: RebuildRetirementScope,
): boolean {
  const marker = retiredSourceScope(runtime);
  return [
    root.gatewayClass === "isolated", root.ownerUid === scope.uid, root.desiredStatus === "paused",
    runtime?.runtime === "gce-vm", marker?.uid === scope.uid, marker?.operationId === scope.operationId,
    marker?.instanceId === scope.instanceId, runtime?.vm?.instanceId === scope.instanceId,
  ].every(Boolean);
}

export async function scheduleRebuildSourceRetirement(
  store: PlatformStateStore, gateway: Pick<GatewayRoot, "gatewayClass" | "ownerUid" | "desiredStatus" | "gatewayId">, runtime: Pick<FleetRegistryRecord, "vmHome" | "vm" | "runtime"> | null,
  now: number,
): Promise<boolean> {
  if (gateway.gatewayClass !== "isolated" || gateway.desiredStatus !== "paused") return false;
  const scope = retiredSourceScope(runtime);
  if (!scope) return false;
  const { gatewayId } = gateway;
  const rebuild = await store.journal.operations.get(scope.operationId);
  if (!completedRebuildOwnsSource(rebuild, gatewayId, scope)) return false;
  if (!samePausedRebuildSource(gateway, runtime, scope)) throw new Error("Rebuild retirement source VM changed");
  const createdBy = "durable-rebuild-retirement";
  const retirementId = `rebuild-retire-${scope.operationId}`;
  const currentRoot = await store.gateways.roots.get(gatewayId);
  if (currentRoot?.desiredStatus === "retired" && currentRoot.retirementClaim?.operationId === retirementId) return true;
  await claimGatewayRetirementInStore({
    store, gatewayId, now, updatedBy: createdBy, operationId: retirementId,
    operation: {
      gatewayId, kind: "retire-gateway", origin: "automatic", status: "pending",
      createdBy, createdAt: now, startedAt: null, completedAt: null, steps: [],
      input: { gatewayId, uid: scope.uid, rebuildOperationId: scope.operationId },
    },
    claimGuard: async ({ transaction }) => {
      const [root, current, operation, empty] = await Promise.all([
        transaction.gateways.roots.get(gatewayId), transaction.fleetRegistry.get(gatewayId), transaction.journal.operations.get(scope.operationId),
        transaction.gateways.assignments.isEmpty(gatewayId),
      ]);
      if (!root || !empty || !samePausedRebuildSource(root, current, scope) ||
          !completedRebuildOwnsSource(operation, gatewayId, scope)) throw new Error("Rebuild retirement source custody changed");
    },
  });
  return true;
}

type CandidateRoot = Pick<GatewayRoot, "gatewayClass" | "ownerUid" | "desiredStatus" | "gatewayId" | "createdAt">;

function expiredCandidate(root: CandidateRoot, runtime: Pick<FleetRegistryRecord, "vmHome"> | null, now: number) {
  if (root.gatewayClass !== "isolated" || root.desiredStatus === "retired" ||
      !durableRebuildPreparationExpired(root.createdAt, now)) return null;
  const candidate = readDurableRebuildCandidateHome(runtime);
  return candidate?.phase === "preparing" && candidate.uid === root.ownerUid ? candidate : null;
}

async function retirableCandidate(transaction: Pick<PlatformStateTransaction, "gateways" | "journal">,
  gatewayId: string, candidate: NonNullable<ReturnType<typeof readDurableRebuildCandidateHome>>): Promise<boolean> {
  const [empty, operations] = await Promise.all([
    transaction.gateways.assignments.isEmpty(gatewayId),
    transaction.journal.operations.listForUid(candidate.uid, { kind: "migrate-user" }),
  ]);
  return empty && !operations.some(operation => operation.input.toGatewayId === gatewayId &&
    !completedDurableRebuildRollback(operation, gatewayId, candidate));
}

export function expiredRebuildPreparationRetirementId(gatewayId: string): string {
  return `expired-rebuild-preparation-${gatewayId}`;
}

export async function scheduleExpiredRebuildCandidateRetirement(store: PlatformStateStore, gateway: CandidateRoot,
  runtime: Pick<FleetRegistryRecord, "vmHome"> | null, now: number): Promise<boolean> {
  const candidate = expiredCandidate(gateway, runtime, now);
  const { gatewayId } = gateway;
  if (!candidate || !await retirableCandidate(store, gatewayId, candidate)) return false;
  const { uid } = candidate;
  const operationId = expiredRebuildPreparationRetirementId(gatewayId);
  const createdBy = "durable-rebuild-preparation-expiry";
  await claimGatewayRetirementInStore({
    store, gatewayId, now, updatedBy: createdBy, operationId,
    operation: {
      gatewayId, kind: "retire-gateway", origin: "automatic", status: "pending",
      createdBy, createdAt: now, startedAt: null, completedAt: null, steps: [],
      input: { gatewayId, uid, expiredDurableRebuildPreparation: true },
    },
    claimGuard: async ({ transaction }) => {
      const [root, current] = await Promise.all([transaction.gateways.roots.get(gatewayId), transaction.fleetRegistry.get(gatewayId)]);
      const actual = root && expiredCandidate(root, current, now);
      if (!actual || actual.uid !== uid || actual.instanceId !== candidate.instanceId ||
          !await retirableCandidate(transaction, gatewayId, actual)) {
        throw new Error("Rebuild preparation retirement no longer owns an expired or rolled-back candidate");
      }
    },
  });
  return true;
}

function rebuildRuntimeOwner(runtime: Pick<FleetRegistryRecord, "vmHome"> | null | undefined): string | undefined {
  return retiredSourceScope(runtime)?.uid ?? readDurableRebuildCandidateHome(runtime)?.uid;
}

export function hasRebuildRetirementCustody(runtime: Pick<FleetRegistryRecord, "vmHome"> | undefined): boolean {
  return rebuildRuntimeOwner(runtime) !== undefined;
}

export function isRetainedRebuildRetirement(
  runtime: FleetRegistryRecord | null, uid: string,
): boolean {
  if (runtime?.runtime !== "gce-vm" || !runtime.retiredAt) return false;
  return rebuildRuntimeOwner(runtime) === uid;
}

export async function finishRebuildAwareRetirement(
  store: PlatformStateStore, gatewayId: string, claim: { operationId: string; version: number }, now: number,
): Promise<void> {
  await store.transaction({ label: "retire-gateway.rebuild-custody" }, async transaction => {
    const runtime = await transaction.fleetRegistry.get(gatewayId);
    if (!runtime) return;
    const owner = rebuildRuntimeOwner(runtime);
    if (!owner) {
      await transaction.fleetRegistry.delete(gatewayId);
      return;
    }
    const root = await transaction.gateways.roots.get(gatewayId);
    if (root?.desiredStatus !== "retired" || root.ownerUid !== owner ||
        root.retirementClaim?.operationId !== claim.operationId || root.retirementClaim.version !== claim.version ||
        !await transaction.gateways.assignments.isEmpty(gatewayId)) {
      throw new Error("Retired rebuild source still has placement authority");
    }
    await transaction.fleetRegistry.patch(gatewayId, { retiredAt: runtime.retiredAt ?? now, lifecycle: "failed" }, { revision: runtime.revision });
  });
}
