import { readGatewayArtifactInStore, type GatewayStateReader } from "@octogee/core/gateway-live-release";
import { guestReleaseInstalled, immutableGuestImageRef } from "@octogee/core/isolated-gateway-lifecycle";
import { timestampMillis } from "@octogee/core/timestamps";
import { PARKED_DURABLE_REBUILD_ROLLBACK_FENCE, readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import type { FleetRegistryRecord, GatewayRoot } from "@octogee/core/platform-state";
import type { FleetBrokerUserRestoreAuthority } from "@octogee/shared/types/fleet-broker";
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
  observedImageReference?: string;
  observedSharedPod?: { name: string; uid: string };
  observedSharedContainerId?: string;
}

export type OpenClawBuildComparison = "same" | "different" | "unknown" | "unavailable" | "budget-exceeded";
export type CompareInstalledOpenClaw = (sourceImage: string, targetImage: string) => Promise<OpenClawBuildComparison>;

export function compareOpenClawRevisions(
  source: VerifiedOpenClawBuild | null, target: VerifiedOpenClawBuild | null,
): "same" | "different" | "unknown" {
  if (!source || !target || ![source, target].every(build => /^[a-f0-9]{40}$/.test(build.openclawSourceSha))) return "unknown";
  return source.openclawSourceSha === target.openclawSourceSha ? "same" : "different";
}

export async function compareVerifiedOpenClawBuilds(
  source: VerifiedOpenClawBuild | null,
  target: VerifiedOpenClawBuild | null,
  compareInstalled?: CompareInstalledOpenClaw,
): Promise<OpenClawBuildComparison> {
  const revision = compareOpenClawRevisions(source, target);
  if (revision !== "same" || !source || !target) return revision;
  if (source.imageDigest === target.imageDigest && source.isolatedImageDigest === target.isolatedImageDigest) return "same";
  if (!compareInstalled || !source.observedImageReference || !target.observedImageReference) return "unknown";
  return compareInstalled(source.observedImageReference, target.observedImageReference);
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

function freshStartedHeartbeat(runtime: FleetRegistryRecord, now: number): boolean {
  const heartbeatAt = timestampMillis(runtime.heartbeat.lastHeartbeatAt);
  const startedAt = timestampMillis(runtime.heartbeat.startedAt);
  return heartbeatAt != null && heartbeatAt <= now && now - heartbeatAt <= GATEWAY_UNREACHABLE_AFTER_MS &&
    startedAt != null && startedAt <= heartbeatAt && startedAt >= (runtime.vm?.startedAt ?? 0);
}

type ReservedRebuildProof = { phase: "resuming"; authority: FleetBrokerUserRestoreAuthority; targetInstanceId: string;
  boundFreshStores?: boolean; requireRestoredProcess?: true };
type AcknowledgedRebuildProof = { phase: "acknowledged"; migrationId: string; uid: string; targetInstanceId: string };
export type RebuildProof = { phase: "held" | "restoring"; migrationId?: string } | ReservedRebuildProof | AcknowledgedRebuildProof;

function candidateMatchesRelease(
  root: GatewayRoot, runtime: FleetRegistryRecord,
  candidate: NonNullable<ReturnType<typeof readDurableRebuildCandidateHome>>,
  build: VerifiedOpenClawBuild,
): boolean {
  return [
    candidate.home, root.gatewayClass === "isolated", root.desiredStatus === "running", root.builderSlug,
    root.ownerUid === candidate.uid, !root.runtimeRestartFence, !root.retirementClaim,
    runtime.runtime === "gce-vm", candidate.instanceId === runtime.vm?.instanceId,
    runtime.release === build.release, candidate.targetRelease.release === build.release,
    candidate.targetRelease.payloadHash === build.payloadHash,
    candidate.targetRelease.openclawSourceSha === build.openclawSourceSha,
    runtime.heartbeat.configuredBuilder?.generation === root.allocation?.generation,
    runtime.heartbeat.configuredBuilder?.state === "claimed",
  ].every(Boolean);
}

function reservedUnmountedCandidateMatches(
  root: GatewayRoot, runtime: FleetRegistryRecord, build: VerifiedOpenClawBuild,
  candidate: NonNullable<ReturnType<typeof readDurableRebuildCandidateHome>>, options: ReservedRebuildProof,
): boolean {
  const { authority, targetInstanceId } = options;
  const { heartbeat } = runtime;
  const process = heartbeat.openclawProcess;
  const privateProcess = process == null ? options.requireRestoredProcess !== true :
    options.boundFreshStores === true && heartbeat.status === "ready" &&
      process.state === "serving" && process.migrationId === authority.migrationId;
  return [
    candidate.phase === "preparing", candidate.instanceId === targetInstanceId,
    root.allocation?.claimedByUid === authority.uid, root.builderSlug === authority.slug,
    candidate.sourceGatewayId === authority.fromGatewayId, candidate.sourceAssignmentEpoch + 1 === authority.assignmentEpoch,
    root.gatewayId === authority.gatewayId, authority.phase === "dispatched", authority.freshRuntimeStores === true,
    authority.migrationId === `mig-${authority.operationId}`,
    heartbeat.status === "booting" || heartbeat.status === "ready",
    privateProcess, heartbeat.configStatus?.runtimeReady === true,
    runtime.openclawHealthyBuild === build.openclawSourceSha,
    heartbeat.mountedCustomers.length === 0, !heartbeat.migratingIn?.length,
  ].every(Boolean);
}

function candidateProcessMatches(
  root: GatewayRoot, runtime: FleetRegistryRecord, build: VerifiedOpenClawBuild,
  candidate: NonNullable<ReturnType<typeof readDurableRebuildCandidateHome>>, options: RebuildProof,
): boolean {
  if (options.phase === "resuming") return reservedUnmountedCandidateMatches(root, runtime, build, candidate, options);
  if (options.phase === "acknowledged") return acknowledgedCandidateMatches(root, runtime, build, candidate, options);
  const process = runtime.heartbeat.openclawProcess;
  const users = runtime.heartbeat.mountedCustomers;
  if (options.phase === "restoring") {
    return process?.state === "serving" && runtime.openclawHealthyBuild === build.openclawSourceSha &&
      users.length === 1 && users[0] === root.builderSlug;
  }
  if (candidate.phase !== "preparing" || (process?.state !== "held" && process?.state !== "hydrated")) return false;
  if (process.migrationId === null) return users.length === 0;
  return process.migrationId === options.migrationId && users.every(slug => slug === root.builderSlug);
}

function acknowledgedCandidateMatches(root: GatewayRoot, runtime: FleetRegistryRecord, build: VerifiedOpenClawBuild,
  candidate: NonNullable<ReturnType<typeof readDurableRebuildCandidateHome>>, options: AcknowledgedRebuildProof): boolean {
  const { mountedCustomers: users, openclawProcess: process, migratingIn, status } = runtime.heartbeat;
  const privateProcess = users.length === 0 && process?.migrationId === options.migrationId && !migratingIn?.length;
  const mountedOwner = users.length === 1 && users[0] === root.builderSlug;
  return candidate.phase === "promoted" && candidate.uid === options.uid && candidate.instanceId === options.targetInstanceId &&
    status === "ready" && process?.state === "serving" && runtime.openclawHealthyBuild === build.openclawSourceSha && (privateProcess || mountedOwner);
}

function artifactIdentity(artifact: ReleasePayload, release: number): VerifiedOpenClawBuild | null {
  const openclawSourceSha = artifact.openclawSourceSha;
  const imageDigest = immutableImageDigest(artifact.imageTag);
  const isolatedImageDigest = artifact.profileImages ? immutableImageDigest(dualReadIsolatedProfileImage(artifact.profileImages).imageTag) : null;
  if (!openclawSourceSha || !imageDigest || isolatedImageDigest === undefined) return null;
  return { release, openclawSourceSha, imageDigest, isolatedImageDigest, payloadHash: releasePayloadHash(artifact) };
}

function observationMatchesImage(root: GatewayRoot, artifact: ReleasePayload, observed: string | null, runtime: FleetRegistryRecord): boolean {
  const image = gatewayImageIn(root, artifact);
  if (!image || !observed) return false;
  const expected = immutableGuestImageRef(`${image.imageRepository}:${image.imageTag}`);
  const prefix = `${image.imageRepository}:`;
  const observedTag = observed.startsWith(prefix) ? observed.slice(prefix.length) : image.imageTag;
  return expected !== null && immutableGuestImageRef(observed) === expected &&
    gatewayHeartbeatMatchesImageTag(runtime.heartbeat.version, observedTag);
}

export function observedRebuildCandidateBuild(
  root: GatewayRoot, runtime: FleetRegistryRecord, artifact: ReleasePayload, now: number, options: RebuildProof,
): VerifiedOpenClawBuild | null {
  const candidate = readDurableRebuildCandidateHome(runtime);
  const build = root.desiredRelease === null ? null : artifactIdentity(artifact, root.desiredRelease);
  if (!candidate || !build?.isolatedImageDigest || !candidateMatchesRelease(root, runtime, candidate, build) ||
      !freshStartedHeartbeat(runtime, now) || !candidateProcessMatches(root, runtime, build, candidate, options)) return null;
  const observed = observedVmGatewayImage(artifact, runtime, now);
  return observationMatchesImage(root, artifact, observed, runtime) ? build : null;
}

interface BuildProof {
  listClusterPods(gatewayId: string): Promise<SurgePodSnapshot>;
  allowHeldTarget?: boolean;
  rebuildTarget?: RebuildProof;
  now?: number;
}

function servingReleaseMatches(root: GatewayRoot, runtime: FleetRegistryRecord, release: number): boolean {
  return runtime.lifecycle === "serving" && runtime.release === release && root.desiredRelease === release &&
    !root.runtimeRestartFence && !root.retirementClaim && ["running", "draining"].includes(root.desiredStatus);
}

async function verifiedServingGateway(
  root: GatewayRoot, runtime: FleetRegistryRecord, artifact: ReleasePayload,
  build: VerifiedOpenClawBuild, proof: BuildProof,
): Promise<VerifiedOpenClawBuild | null> {
  const now = proof.now ?? Date.now();
  if (!servingReleaseMatches(root, runtime, build.release)) return null;
  const held = proof.allowHeldTarget === true && root.gatewayClass === "isolated" &&
    (runtime.heartbeat.openclawProcess?.state === "held" || runtime.heartbeat.openclawProcess?.state === "hydrated");
  if (!servingHeartbeatMatches(runtime, build.openclawSourceSha, held, now)) return null;
  if (runtime.runtime === "gce-vm") {
    const observed = observedVmGatewayImage(artifact, runtime, now);
    return observationMatchesImage(root, artifact, observed, runtime) ? build : null;
  }
  const pod = await observeClusterGatewayPod(proof.listClusterPods, root.gatewayId, held);
  return verifyClusterBuild(pod, root, artifact, runtime, build);
}

function verifyClusterBuild(
  pod: SurgePodSnapshot["pods"][number] | null, root: GatewayRoot, artifact: ReleasePayload,
  runtime: FleetRegistryRecord, build: VerifiedOpenClawBuild,
): VerifiedOpenClawBuild | null {
  if (!pod?.image || !observationMatchesImage(root, artifact, pod.image, runtime)) return null;
  const reported = pod.observedGatewayImage?.replace(/^docker-pullable:\/\//, "");
  const measured = reported ? immutableGuestImageRef(reported) : null;
  if (!measured) return build;
  if (measured !== immutableGuestImageRef(pod.image)) return null;
  if (root.gatewayClass !== "shared") return build;
  return { ...build, observedImageReference: measured, observedSharedPod: { name: pod.name, uid: pod.uid },
    ...(pod.gatewayContainerId ? { observedSharedContainerId: pod.gatewayContainerId } : {}) };
}

function servingHeartbeatMatches(runtime: FleetRegistryRecord, build: string, held: boolean, now: number): boolean {
  const heartbeatAt = timestampMillis(runtime.heartbeat.lastHeartbeatAt);
  return heartbeatAt != null && heartbeatAt <= now && now - heartbeatAt <= GATEWAY_UNREACHABLE_AFTER_MS &&
    (held || runtime.heartbeat.status === "ready" && runtime.openclawHealthyBuild === build);
}

const PAUSED_VM_STATUSES: ReadonlySet<string> = new Set(["SUSPENDED", "STOPPED", "TERMINATED"]);

function pausedIsolatedRootMatches(root: GatewayRoot, runtime: FleetRegistryRecord, release: number): boolean {
  return [
    root.gatewayClass === "isolated", root.desiredStatus === "paused",
    root.liveRelease === release, root.desiredRelease === release,
    !root.runtimeRestartFence, !root.retirementClaim,
    readDurableRebuildCandidateHome(runtime)?.phase !== "preparing",
    runtime.release === release,
  ].every(Boolean);
}

function pausedIsolatedRuntimeMatchesImage(
  runtime: FleetRegistryRecord,
  image: { imageRepository: string; imageTag: string },
): boolean {
  if (runtime.runtime === "gce-vm") {
    const parked = typeof runtime.vm?.status === "string" && PAUSED_VM_STATUSES.has(runtime.vm.status);
    const observed = runtime.vmInstance?.image as { repository?: unknown; tag?: unknown } | undefined;
    return parked && observed?.repository === image.imageRepository && observed?.tag === image.imageTag;
  }
  return runtime.helm.replicas === 0 &&
    runtime.helm.imageRepository === image.imageRepository &&
    runtime.helm.imageTag === image.imageTag;
}

export async function readVerifiedPausedIsolatedOpenClawBuild(
  store: GatewayStateReader, gatewayId: string, release: number,
): Promise<VerifiedOpenClawBuild | null> {
  const [root, runtime, artifact] = await Promise.all([
    store.gateways.roots.get(gatewayId),
    store.fleetRegistry.get(gatewayId),
    readGatewayArtifactInStore(store, gatewayId, release),
  ]);
  if (!root || !runtime || !artifact || !pausedIsolatedRootMatches(root, runtime, release)) return null;
  const image = gatewayImageIn(root, artifact);
  const build = artifactIdentity(artifact, release);
  if (!image || !build || !/^[a-f0-9]{40}$/.test(build.openclawSourceSha)) return null;
  return pausedIsolatedRuntimeMatchesImage(runtime, image) ? build : null;
}

export async function readVerifiedGatewayOpenClawBuild(
  store: GatewayStateReader, gatewayId: string, release: number, proof: BuildProof,
): Promise<VerifiedOpenClawBuild | null> {
  const [root, runtime, artifact] = await Promise.all([
    store.gateways.roots.get(gatewayId),
    store.fleetRegistry.get(gatewayId),
    readGatewayArtifactInStore(store, gatewayId, release),
  ]);
  if (!root || !runtime || !artifact || root.liveRelease !== release) return null;
  const candidate = readDurableRebuildCandidateHome(runtime);
  const rebuildTarget = proof.rebuildTarget ?? (proof.allowHeldTarget === true ? { phase: "held" as const } : undefined);
  if (candidate && rebuildTarget) {
    return observedRebuildCandidateBuild(root, runtime, artifact, proof.now ?? Date.now(), rebuildTarget);
  }
  if (candidate?.phase === "preparing" || proof.rebuildTarget) return null;
  const build = artifactIdentity(artifact, release);
  return build ? verifiedServingGateway(root, runtime, artifact, build, proof) : null;
}

async function observeClusterGatewayPod(
  listClusterPods: (gatewayId: string) => Promise<SurgePodSnapshot>,
  gatewayId: string,
  held: boolean,
): Promise<SurgePodSnapshot["pods"][number] | null> {
  const snapshot = await listClusterPods(gatewayId);
  const active = snapshot.pods.filter(pod => !pod.terminating && !pod.crashLooping);
  if (active.length !== 1 || snapshot.observedPodUids.length !== 1) return null;
  const [pod] = active;
  return pod?.gatewayContainerRunning && (pod.ready || held) ? pod : null;
}

export async function readVerifiedRollbackSource(
  store: GatewayStateReader, gatewayId: string, expected: {
    operationId: string; ownerSlug: string; instanceId: string; lastStartedAt: number;
    release: number; payloadHash: string; openclawSourceSha: string;
  }, now: number,
): Promise<boolean> {
  const [root, runtime, artifact] = await Promise.all([
    store.gateways.roots.get(gatewayId), store.fleetRegistry.get(gatewayId),
    readGatewayArtifactInStore(store, gatewayId, expected.release),
  ]);
  if (!root || !runtime || !artifact || !runtime.vm) return false;
  if (![
    root.gatewayClass === "isolated", runtime.runtime === "gce-vm",
    root.runtimeRestartFence?.kind === PARKED_DURABLE_REBUILD_ROLLBACK_FENCE, root.runtimeRestartFence?.attemptId === expected.operationId,
    root.desiredStatus === "running", root.desiredRelease === expected.release, root.liveRelease === expected.release,
    runtime.release === expected.release, runtime.vm.instanceId === expected.instanceId,
    (runtime.vm.startedAt ?? 0) >= expected.lastStartedAt,
    artifact.openclawSourceSha === expected.openclawSourceSha, releasePayloadHash(artifact) === expected.payloadHash,
    servingHeartbeatMatches(runtime, expected.openclawSourceSha, false, now), freshStartedHeartbeat(runtime, now),
    runtime.heartbeat.mountedCustomers.length === 1, runtime.heartbeat.mountedCustomers[0] === expected.ownerSlug,
  ].every(Boolean)) return false;
  return observationMatchesImage(root, artifact, observedVmGatewayImage(artifact, runtime, now), runtime);
}
