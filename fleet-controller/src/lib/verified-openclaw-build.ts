import { readGatewayArtifactInStore, type GatewayStateReader } from "@octogee/core/gateway-live-release";
import { guestReleaseInstalled, immutableGuestImageRef } from "@octogee/core/isolated-gateway-lifecycle";
import { timestampMillis } from "@octogee/core/timestamps";
import type { FleetRegistryRecord } from "@octogee/core/platform-state";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import { dualReadIsolatedProfileImage, type ReleasePayload, releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { isGatewayVmImageObservation } from "@octogee/shared/types/glm";
import { gatewayHeartbeatMatchesImageTag } from "@octogee/shared/types/image-tag";
import { gatewayImageIn } from "../converge-gateway.js";
import type { SurgePodSnapshot } from "../surge-user-handoff.js";

export interface VerifiedOpenClawBuild {
  release: number;
  openclawSourceSha: string;
  payloadHash: string;
  imageDigest: string;
  isolatedImageDigest: string | null;
}

export function immutableImageDigest(reference: string | undefined): string | undefined {
  return reference?.match(/@(sha256:[a-f0-9]{64})$/)?.[1];
}

function observedVmGatewayImage(artifact: ReleasePayload, runtime: FleetRegistryRecord, now: number): string | null {
  const { vm, vmImages } = runtime;
  if (vm?.status !== "RUNNING" || !vm.instanceId || !isGatewayVmImageObservation(vmImages) ||
      vmImages.observedAt > now || now - vmImages.observedAt > GATEWAY_UNREACHABLE_AFTER_MS ||
      !guestReleaseInstalled(artifact, vm.instanceId, vmImages, vm.startedAt ?? 0)) return null;
  return vmImages.containers.find(container => container.name === "gateway")?.imageReference ?? null;
}

export async function readVerifiedGatewayOpenClawBuild(
  store: GatewayStateReader,
  gatewayId: string,
  release: number,
  proof: {
    listClusterPods(gatewayId: string): Promise<SurgePodSnapshot>;
    allowHeldTarget?: boolean;
    now?: number;
  },
): Promise<VerifiedOpenClawBuild | null> {
  const [root, runtime, artifact] = await Promise.all([
    store.gateways.roots.get(gatewayId),
    store.fleetRegistry.get(gatewayId),
    readGatewayArtifactInStore(store, gatewayId, release),
  ]);
  const now = proof.now ?? Date.now();
  const build = artifact?.openclawSourceSha;
  const imageDigest = immutableImageDigest(artifact?.imageTag);
  if (!artifact || !build || !imageDigest || root?.liveRelease !== release ||
      root.desiredRelease !== release || root.runtimeRestartFence || root.retirementClaim ||
      (root.desiredStatus !== "running" && root.desiredStatus !== "draining") || runtime?.release !== release || runtime.lifecycle !== "serving") return null;

  const held = proof.allowHeldTarget === true && root.gatewayClass === "isolated" &&
    (runtime.heartbeat.openclawProcess?.state === "held" || runtime.heartbeat.openclawProcess?.state === "hydrated");
  if (!held && (runtime.heartbeat.status !== "ready" || runtime.openclawHealthyBuild !== build)) return null;
  const heartbeatAt = timestampMillis(runtime.heartbeat.lastHeartbeatAt);
  if (heartbeatAt == null || heartbeatAt > now || now - heartbeatAt > GATEWAY_UNREACHABLE_AFTER_MS) return null;

  const image = gatewayImageIn(root, artifact);
  if (!image) return null;
  const expected = immutableGuestImageRef(`${image.imageRepository}:${image.imageTag}`);
  const observed = runtime.runtime === "gce-vm"
    ? observedVmGatewayImage(artifact, runtime, now)
    : await observeClusterGatewayImage(proof.listClusterPods, gatewayId, held);
  if (!observed || !expected || immutableGuestImageRef(observed) !== expected) return null;
  const observedTag = observed.startsWith(`${image.imageRepository}:`)
    ? observed.slice(image.imageRepository.length + 1)
    : image.imageTag;
  if (!gatewayHeartbeatMatchesImageTag(runtime.heartbeat.version, observedTag)) return null;
  const isolatedImageDigest = artifact.profileImages ? immutableImageDigest(dualReadIsolatedProfileImage(artifact.profileImages).imageTag) : null;
  if (isolatedImageDigest === undefined) return null;
  return { release, openclawSourceSha: build, imageDigest, isolatedImageDigest, payloadHash: releasePayloadHash(artifact) };
}

async function observeClusterGatewayImage(
  listClusterPods: (gatewayId: string) => Promise<SurgePodSnapshot>,
  gatewayId: string,
  held: boolean,
): Promise<string | null> {
  const snapshot = await listClusterPods(gatewayId);
  const active = snapshot.pods.filter(pod => !pod.terminating && !pod.crashLooping);
  if (active.length !== 1 || snapshot.observedPodUids.length !== 1) return null;
  const [pod] = active;
  return pod?.gatewayContainerRunning && (pod.ready || held) ? pod.image ?? null : null;
}
