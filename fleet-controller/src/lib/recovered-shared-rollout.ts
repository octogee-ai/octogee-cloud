import { isDeepStrictEqual } from "node:util";
import { immutableGuestImageRef } from "@octogee/core/isolated-gateway-lifecycle";
import type { GatewayRoot, OperationRecord, PlatformStateStore, PlatformStateTransaction } from "@octogee/core/platform-state";
import type { ReleasePayload } from "@octogee/shared/types/gateway-releases";
import type { SurgePod } from "../surge-user-handoff.js";

export function receiptFields(value: unknown): Readonly<Record<string, unknown>> {
  return value !== null && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {};
}

export function recoveredRolloutReceiptMatches(recovery: OperationRecord | null, rollout: OperationRecord): boolean {
  if (recovery?.kind !== "restart-gateway" || recovery.status !== "succeeded") return false;
  const receipt = recovery.sourceRuntimeRecovery;
  const { gatewayId, targetRelease } = rollout.input;
  if (!receipt || receipt.gatewayId !== gatewayId || recovery.input.gatewayId !== gatewayId ||
      typeof receipt.podUid !== "string" || !receipt.podUid) return false;
  const release = receiptFields(receipt.release);
  return release.operationId === rollout.id && release.release === targetRelease && receiptFields(receipt.managementHealth).health === true;
}

function observedImage(reference: string | undefined) {
  return reference ? immutableGuestImageRef(reference.replace(/^docker-pullable:\/\//, "")) : null;
}

function podRunsImage(pod: SurgePod, image: string): boolean {
  return pod.gatewayContainerRunning === true && !pod.terminating && !pod.crashLooping &&
    observedImage(pod.image) === image && observedImage(pod.observedGatewayImage) === image;
}

function evidenceMatchesPods(recovery: OperationRecord, sourcePod: SurgePod, target: ReleasePayload, image: string): boolean {
  const receipt = receiptFields(recovery.sourceRuntimeRecovery);
  const installed = receiptFields(receipt.installedImage);
  const management = receiptFields(receipt.managementHealth);
  const observed = typeof installed.gatewayImageId === "string" ? observedImage(installed.gatewayImageId) : null;
  return receipt.podUid === sourcePod.uid && installed.podUid === sourcePod.uid && observed === image &&
    management.attemptId === recovery.id && isDeepStrictEqual(receiptFields(recovery.input.sourceRecovery).payload, target);
}

function drainingRecoveredRoot(root: GatewayRoot | null): root is GatewayRoot {
  return root !== null && root.gatewayClass === "shared" && root.desiredStatus === "draining" &&
    !root.runtimeRestartFence && !root.retirementClaim && root.desiredRelease !== root.liveRelease;
}

function stillOwnsDesiredRelease(current: GatewayRoot | null, observed: GatewayRoot): current is GatewayRoot {
  return drainingRecoveredRoot(current) && current.desiredRelease === observed.desiredRelease &&
    current.latestRelease === observed.desiredRelease && current.liveRelease === observed.liveRelease;
}

type RecoveredSharedSurgeReader = Pick<PlatformStateStore, "journal" | "transaction">;

function matchesDesiredRollout(rollout: OperationRecord, root: GatewayRoot, target: ReleasePayload): boolean {
  return rollout.kind === "rollout" && rollout.origin === "operator" && rollout.input.gatewayId === root.gatewayId &&
    rollout.input.targetRelease === root.desiredRelease && rollout.input.imageRepository === target.imageRepository && rollout.input.imageTag === target.imageTag;
}

function recordedRolloutConvergenceTimeout(rollout: OperationRecord, root: GatewayRoot, target: ReleasePayload): boolean {
  const timeout = `roll of ${root.gatewayId} to ${target.imageTag} did not converge within 2700000ms`;
  return rollout.status === "failed" && rollout.rolledBack !== true && typeof rollout.completedAt === "number" &&
    (rollout.error === timeout || rollout.error?.startsWith(timeout + " — ") === true) &&
    rollout.steps.some(step => step.name === "release-roll" && step.status === "failed" && step.error === rollout.error);
}

async function ownsForwardSurge(tx: PlatformStateTransaction, gatewayId: string, targetPodUid: string): Promise<boolean> {
  const migrationId = `surge-${gatewayId}-${targetPodUid}`;
  const assignments = await tx.gateways.assignments.list(gatewayId);
  const custody = assignments.find(row => row.state === "quiescing" && row.updatedByOperationId === migrationId &&
    row.sharedSurgeForwardRecovery?.operationId === migrationId && row.sharedSurgeForwardRecovery.targetPodUid === targetPodUid &&
    row.sharedSurgeForwardRecovery.receivingPodUid === targetPodUid);
  if (!custody) return false;
  const user = await tx.users.records.get(custody.uid);
  const fences = user?.fences;
  return user?.slug === custody.slug && user?.gateway?.gatewayId === gatewayId && !fences?.restoreFence &&
    !fences?.sourceTransferFence && fences?.migration?.state === "moving" && fences.migration.operationId === migrationId;
}

async function existingForwardSurgeRecovery(
  store: RecoveredSharedSurgeReader, root: GatewayRoot, target: ReleasePayload, targetPod: SurgePod,
): Promise<OperationRecord | null> {
  const { gatewayId, desiredRelease } = root;
  if (typeof desiredRelease !== "number") return null;
  return store.transaction({ label: "surge.recovered-shared-forward-authority", readOnly: true }, async tx => {
    const current = await tx.gateways.roots.get(gatewayId);
    if (!stillOwnsDesiredRelease(current, root)) return null;
    const [active, owned, release] = await Promise.all([
      tx.journal.operations.listByKind("rollout", ["pending", "running"]),
      ownsForwardSurge(tx, gatewayId, targetPod.uid), tx.gateways.releases.get(gatewayId, desiredRelease),
    ]);
    if (!owned || !release?.createdBy || active.some(rollout => rollout.input.gatewayId === gatewayId)) return null;
    const recovery = await tx.journal.operations.get(release.createdBy);
    const rolloutId = receiptFields(recovery?.sourceRuntimeRecovery?.release).operationId;
    if (!recovery || typeof rolloutId !== "string") return null;
    const rollout = await tx.journal.operations.get(rolloutId);
    return rollout && rollout.createdBy === recovery.id && matchesDesiredRollout(rollout, current, target) &&
      recordedRolloutConvergenceTimeout(rollout, current, target) && recoveredRolloutReceiptMatches(recovery, rollout) ? recovery : null;
  });
}

export async function recoveredSharedSurgeBuildMatches(
  store: RecoveredSharedSurgeReader,
  { root, target, healthyBuild, sourcePod, targetPod }: {
    root: GatewayRoot | null; target: ReleasePayload | null; healthyBuild: string | null | undefined; sourcePod: SurgePod; targetPod: SurgePod;
  },
): Promise<boolean> {
  if (!drainingRecoveredRoot(root)) return false;
  if (!target?.openclawSourceSha || healthyBuild !== target.openclawSourceSha || !sourcePod.ready || sourcePod.uid === targetPod.uid) return false;
  const image = immutableGuestImageRef(`${target.imageRepository}:${target.imageTag}`);
  if (!image || !podRunsImage(sourcePod, image) || !podRunsImage(targetPod, image)) return false;
  const rollouts = (await store.journal.operations.listByKind("rollout", ["running"])).filter(rollout =>
    matchesDesiredRollout(rollout, root, target));
  if (rollouts.length > 1) return false;
  const rollout = rollouts[0];
  if (!rollout) {
    const recovery = await existingForwardSurgeRecovery(store, root, target, targetPod);
    return recovery !== null && evidenceMatchesPods(recovery, sourcePod, target, image);
  }
  const recovery = await store.journal.operations.get(rollout.createdBy);
  return recovery !== null && recoveredRolloutReceiptMatches(recovery, rollout) && evidenceMatchesPods(recovery, sourcePod, target, image);
}
