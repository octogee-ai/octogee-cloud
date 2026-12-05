import { immutableGuestImageRef } from "@octogee/core/isolated-gateway-lifecycle";
import { assertPairedSharedRecoveryRelease } from "@octogee/core/shared-source-recovery";
import type { GatewayRoot, OperationRecord, PlatformStateStore, PlatformStateTransaction } from "@octogee/core/platform-state";
import { isReleasePayload, releasePayloadHash, type ReleasePayload } from "@octogee/shared/types/gateway-releases";
import { listSurgePods, type SurgeKubectl } from "../surge-user-handoff-runtime.js";
import { receiptFields } from "./recovered-shared-rollout.js";
import { readSharedNativeRuntimeFingerprint } from "./shared-native-runtime-fingerprint.js";
import type { VerifiedOpenClawBuild } from "./verified-openclaw-build.js";

export interface PairedSharedRuntimeInput {
  fromGatewayId: string;
  toGatewayId: string;
  source: VerifiedOpenClawBuild;
  target: VerifiedOpenClawBuild;
}

export type ComparePairedSharedRuntime = (input: PairedSharedRuntimeInput) => Promise<"same" | "unknown" | "unavailable">;

function observedArtifactMatches(build: VerifiedOpenClawBuild, payload: ReleasePayload): boolean {
  return build.payloadHash === releasePayloadHash(payload) && build.openclawSourceSha === payload.openclawSourceSha &&
    build.observedImageReference === immutableGuestImageRef(`${payload.imageRepository}:${payload.imageTag}`);
}

function isDrainingOnRecoveredRelease(root: GatewayRoot | null, release: number): root is GatewayRoot {
  return root?.gatewayClass === "shared" && root.desiredStatus === "draining" && !root.runtimeRestartFence && !root.retirementClaim &&
    root.latestRelease === release && root.liveRelease === release && root.desiredRelease === release;
}

function pairedPayloadFromRecovery(recovery: OperationRecord | null, fromGatewayId: string, source: VerifiedOpenClawBuild): ReleasePayload | null {
  if (recovery?.kind !== "restart-gateway" || recovery.status !== "succeeded" || recovery.input.gatewayId !== fromGatewayId) return null;
  const record = recovery.sourceRuntimeRecovery;
  const adopted = receiptFields(record?.release);
  const request = receiptFields(recovery.input.sourceRecovery);
  if (record?.gatewayId !== fromGatewayId || adopted.release !== source.release || receiptFields(record.managementHealth).health !== true ||
      !isReleasePayload(request.payload) || releasePayloadHash(request.payload) !== source.payloadHash) return null;
  const paired = receiptFields(request.pairedRelease).payload;
  return isReleasePayload(paired) ? paired : null;
}

async function readRecoveryPairedPayload(tx: PlatformStateTransaction, fromGatewayId: string, source: VerifiedOpenClawBuild): Promise<ReleasePayload | null> {
  const release = await tx.gateways.releases.get(fromGatewayId, source.release);
  if (!release?.createdBy || !isReleasePayload(release.payload) || !observedArtifactMatches(source, release.payload)) return null;
  return pairedPayloadFromRecovery(await tx.journal.operations.get(release.createdBy), fromGatewayId, source);
}

export async function hasPairedSharedRuntimeAuthority(tx: PlatformStateTransaction, input: PairedSharedRuntimeInput, now: number): Promise<boolean> {
  const { fromGatewayId, toGatewayId, source, target } = input;
  const root = await tx.gateways.roots.get(fromGatewayId);
  if (!isDrainingOnRecoveredRelease(root, source.release)) return false;
  const scaler = await tx.controllerState.sharedPoolScaler.get();
  const replacements = scaler?.replacements.filter(row => row.sourceGatewayId === fromGatewayId);
  if (replacements?.length !== 1 || replacements[0]?.targetGatewayId !== toGatewayId) return false;
  const paired = await readRecoveryPairedPayload(tx, fromGatewayId, source);
  if (!paired || !observedArtifactMatches(target, paired) || paired.openclawSourceSha !== source.openclawSourceSha) return false;
  await assertPairedSharedRecoveryRelease(tx, root, paired, now);
  return true;
}

async function observesSameContainer(run: SurgeKubectl, namespace: string, gatewayId: string, build: VerifiedOpenClawBuild): Promise<boolean> {
  const snapshot = await listSurgePods(run, namespace, gatewayId);
  const pod = snapshot.pods[0];
  if (snapshot.observedPodUids.length !== 1 || snapshot.pods.length !== 1 || !pod?.ready || pod.terminating || pod.crashLooping) return false;
  const image = pod.observedGatewayImage?.replace(/^docker-pullable:\/\//, "");
  return pod.uid === build.observedSharedPod?.uid && pod.name === build.observedSharedPod?.name &&
    pod.gatewayContainerId === build.observedSharedContainerId && image === build.observedImageReference;
}

export function createPairedSharedRuntimeComparison({ store, runKubectl, namespace, log }: {
  store: Pick<PlatformStateStore, "transaction">; runKubectl: SurgeKubectl; namespace: string; log(message: string): void;
}): ComparePairedSharedRuntime {
  const matched = new Map<string, Promise<"same" | "unavailable">>();
  let measuring = false;

  async function measure(input: PairedSharedRuntimeInput): Promise<"same" | "unavailable"> {
    const { source, target, fromGatewayId, toGatewayId } = input;
    const [left, right] = await Promise.all([
      readSharedNativeRuntimeFingerprint(runKubectl, namespace, source.observedSharedPod!),
      readSharedNativeRuntimeFingerprint(runKubectl, namespace, target.observedSharedPod!),
    ]);
    if (!left || left !== right) return "unavailable";
    const [sourceUnchanged, targetUnchanged] = await Promise.all([
      observesSameContainer(runKubectl, namespace, fromGatewayId, source),
      observesSameContainer(runKubectl, namespace, toGatewayId, target),
    ]);
    return sourceUnchanged && targetUnchanged ? "same" : "unavailable";
  }

  return async input => {
    const { source, target } = input;
    if (!source.observedSharedPod || !target.observedSharedPod || !source.observedSharedContainerId || !target.observedSharedContainerId) return "unknown";
    try {
      const authorized = await store.transaction({ label: "placement.paired-shared-native-runtime", readOnly: true }, tx =>
        hasPairedSharedRuntimeAuthority(tx, input, Date.now()));
      if (!authorized) return "unknown";
    } catch {
      log("[openclaw-build] Paired Shared source no longer has exact recovery authority");
      return "unknown";
    }
    const key = JSON.stringify([source.observedSharedPod.uid, source.observedSharedContainerId, source.payloadHash,
      target.observedSharedPod.uid, target.observedSharedContainerId, target.payloadHash]);
    const cached = matched.get(key);
    if (cached) return cached;
    if (measuring) return "unavailable";
    measuring = true;
    const proof = measure(input).catch(() => "unavailable" as const).then(result => {
      measuring = false;
      if (result === "unavailable") {
        matched.delete(key);
        log("[openclaw-build] Paired Shared pods did not provide a matching Native runtime fingerprint");
      }
      return result;
    });
    if (matched.size >= 4) matched.delete(matched.keys().next().value!);
    matched.set(key, proof);
    return proof;
  };
}
