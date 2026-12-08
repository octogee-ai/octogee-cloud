import type { GatewayRoot, OperationRecord, PlatformStateStore, Stored } from "@octogee/core/platform-state";
import type { KubeOps } from "../kube-ops.js";

export async function isRetiredSharedGateway(
  store: PlatformStateStore,
  gatewayId: string,
  readRuntimeAbsent: (gatewayId: string) => Promise<boolean>,
): Promise<boolean> {
  return verifyRetirement(store, gatewayId, readRuntimeAbsent, false);
}

export async function isRetiredSharedGatewayForDeletion(
  store: PlatformStateStore,
  gatewayId: string,
  readRuntimeAbsent: (gatewayId: string) => Promise<boolean>,
): Promise<boolean> {
  return verifyRetirement(store, gatewayId, readRuntimeAbsent, true);
}

async function verifyRetirement(
  store: PlatformStateStore,
  gatewayId: string,
  readRuntimeAbsent: (gatewayId: string) => Promise<boolean>,
  allowOperatorRetirement: boolean,
): Promise<boolean> {
  if (!/^shared-[a-z0-9]+$/.test(gatewayId)) return false;
  const proof = await readRetirementProof(store, gatewayId, allowOperatorRetirement);
  if (!proof || !(await readRuntimeAbsent(gatewayId))) return false;
  return await readRetirementProof(store, gatewayId, allowOperatorRetirement) === proof;
}

async function readRetirementProof(
  store: PlatformStateStore, gatewayId: string, allowOperatorRetirement: boolean,
): Promise<string | null> {
  const poolOperationId = `shared-pool-retire-${gatewayId}`;
  return store.transaction({ label: "retired-shared-gateway.proof", readOnly: true }, async (transaction) => {
    const [root, runtime, poolOperation, assignmentsEmpty, users, operations] = await Promise.all([
      transaction.gateways.roots.get(gatewayId),
      transaction.fleetRegistry.get(gatewayId),
      transaction.journal.operations.get(poolOperationId),
      transaction.gateways.assignments.isEmpty(gatewayId),
      transaction.users.records.listByGateway(gatewayId, { limit: 1 }),
      transaction.journal.operations.listByGateway(gatewayId),
    ]);
    if (runtime !== null || !assignmentsEmpty || users.length > 0) return null;
    if (poolOperation) {
      if (poolOperation.input?.source !== "shared-pool-scaler") return null;
      return completedRetirementProof(poolOperation, gatewayId, root, operations);
    }
    if (!allowOperatorRetirement) return null;
    for (const operation of operations.filter(isOperatorRetirement)) {
      const proof = completedRetirementProof(operation, gatewayId, root, operations);
      if (proof) return proof;
    }
    return null;
  });
}

function completedRetirementProof(
  operation: OperationRecord, gatewayId: string, root: GatewayRoot | null, operations: readonly Stored<OperationRecord>[],
): string | null {
  if (retirementOperationIdentityMismatch(operation, gatewayId)) return null;
  const version = operation.input.retirementClaimVersion;
  if (!isRetirementClaimVersion(version) || retirementOperationRetainedResources(operation) ||
      retirementOperationTimingMismatch(operation)) return null;
  if (root !== null && sharedRootRetirementMismatch(root, operation.id, version)) return null;
  if (gatewayRecreationObserved(operations, operation)) return null;
  return JSON.stringify([operation.id, version, operation.createdAt, operation.completedAt]);
}

function retirementOperationIdentityMismatch(operation: OperationRecord, gatewayId: string): boolean {
  return operation.kind !== "retire-gateway" || operation.status !== "succeeded" ||
    operation.gatewayId !== gatewayId || operation.input?.gatewayId !== gatewayId;
}

function isOperatorRetirement(operation: OperationRecord): boolean {
  return operation.input?.source == null && Boolean(operation.createdBy?.trim()) &&
    ["helm-uninstall", "revoke-agent-store-credentials", "delete-pvc"].every(name =>
      operation.steps?.some(step => step.name === name && step.status === "done"));
}

function retirementOperationRetainedResources(operation: OperationRecord): boolean {
  return operation.input?.retainData === true || operation.input?.retainServiceAccount === true;
}

function isRetirementClaimVersion(value: unknown): value is number {
  return Number.isInteger(value) && (value as number) > 0;
}

function retirementOperationTimingMismatch(operation: OperationRecord): boolean {
  return typeof operation.createdAt !== "number" || !Number.isFinite(operation.createdAt) ||
    typeof operation.completedAt !== "number" || !Number.isFinite(operation.completedAt) ||
    operation.completedAt < operation.createdAt;
}

function sharedRootRetirementMismatch(root: GatewayRoot, operationId: string, version: number): boolean {
  return root.gatewayClass !== "shared" || root.ownerUid != null ||
    root.desiredStatus !== "retired" || root.retirementVersion !== version ||
    root.retirementClaim?.operationId !== operationId || root.retirementClaim.version !== version ||
    root.retirementClaim.phase !== "claimed";
}

function gatewayRecreationObserved(operations: readonly Stored<OperationRecord>[], operation: OperationRecord): boolean {
  return operations.some((candidate) => {
    return candidate.kind === "add-gateway" && (
      (candidate.status !== "succeeded" && candidate.status !== "failed") ||
      typeof candidate.createdAt !== "number" || !Number.isFinite(candidate.createdAt) ||
      candidate.createdAt >= operation.createdAt);
  });
}

export async function retiredSharedGatewayRuntimeAbsent(
  kubeOps: Pick<KubeOps, "readAvailableReplicas" | "readGatewayPodDiagnostics">,
  namespace: string,
  gatewayId: string,
  deploymentName: string,
): Promise<boolean> {
  if (await kubeOps.readAvailableReplicas({ namespace, name: deploymentName }) !== null) return false;
  const pods = await kubeOps.readGatewayPodDiagnostics({ namespace, gatewayId });
  if (pods.status !== "missing" || pods.totalPods !== 0 || pods.pods.length !== 0) return false;
  return await kubeOps.readAvailableReplicas({ namespace, name: deploymentName }) === null;
}
