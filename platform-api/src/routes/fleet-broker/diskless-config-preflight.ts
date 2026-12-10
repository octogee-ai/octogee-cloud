import { isDeepStrictEqual } from "node:util";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import type { Request, Response } from "express";
import { giteaApi } from "@octogee/core/git-host/gitea-client";
import { workspaceGiteaOrg, systemConfigRepoName } from "@octogee/core/gitea-naming";
import { readDisklessSharedFreshPreflight, unsettledUserFences, type DisklessSharedRecoveryInput } from "@octogee/core/fleet-state";
import { collectStoredProjectAgentStates } from "@octogee/core/user-snapshot-mapping";
import type { FleetRegistryRecord, PlatformStateStore, PlatformStateTransaction } from "@octogee/core/platform-state";
import { portableAgentPreferenceConfig } from "@octogee/shared/types/agent-import";
import { activeAgentProjectIds } from "@octogee/shared/types/fleet-broker";
import { isValidUsername, projectAgentId, workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { isRetargetedSharedRebuildAfterExclusion, readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import { readGatewayArtifactInStore } from "@octogee/core/gateway-live-release";
import { readNativeSchedulerRetirementCustody } from "@octogee/core/placement-migrations";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { gatewayVmPodName } from "@octogee/shared/types/glm";
import { FORBIDDEN, type GatewayBinding } from "./auth.js";

function record(value: unknown): Record<string, unknown> {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {};
}

async function readAcknowledgedPreferences(slug: string, expectedCommit: string, agentIds: readonly string[], includeDefaults = false) {
  const org = workspaceGiteaOrg(slug);
  const repo = systemConfigRepoName();
  const readHead = async () => record(record(await giteaApi(org, `${repo}/branches/main`, "GET", undefined, AbortSignal.timeout(10_000))).commit).id;
  if (await readHead() !== expectedCommit) throw new Error("Gitea durable config revision changed");
  const config = record(await giteaApi(org, `${repo}/contents/openclaw.json?ref=${expectedCommit}`, "GET", undefined, AbortSignal.timeout(10_000)));
  if (config.type !== "file" || config.encoding !== "base64" || typeof config.content !== "string" || config.content.length > 2 * 1024 * 1024 ||
      await readHead() !== expectedCommit) throw new Error("Gitea durable config readback did not match its required revision");
  const value = JSON.parse(Buffer.from(config.content, "base64").toString("utf8")) as unknown;
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("Gitea durable config is not an object");
  return portableAgentPreferenceConfig(value as Record<string, unknown>, agentIds, includeDefaults);
}

function targetReleaseScope(value: unknown) {
  const { release, payloadHash, openclawSourceSha } = record(value);
  if (typeof release !== "number" || !Number.isSafeInteger(release) ||
      typeof payloadHash !== "string" || !/^[a-f0-9]{64}$/.test(payloadHash) ||
      typeof openclawSourceSha !== "string" || !/^[a-f0-9]{40}$/.test(openclawSourceSha)) return null;
  return { release, payloadHash, openclawSourceSha };
}

function validSlug(value: unknown): value is string {
  return typeof value === "string" && isValidUsername(value);
}

function preflightScope(body: unknown, gatewayId: string): DisklessSharedRecoveryInput | null {
  const request = record(body);
  const { uid, slug, migrationId, fromGatewayId, claimStartedAt } = request;
  const targetRelease = targetReleaseScope(request.targetRelease);
  if (typeof uid !== "string" || !uid || uid.length > 128 || uid.includes("/") || !validSlug(slug) ||
      typeof migrationId !== "string" || !/^mig-[A-Za-z0-9_-]{1,180}$/.test(migrationId) ||
      typeof fromGatewayId !== "string" || !fromGatewayId || !Number.isSafeInteger(claimStartedAt) ||
      typeof claimStartedAt !== "number" || !targetRelease) return null;
  return { uid, slug, migrationId, operationId: migrationId.slice(4), fromGatewayId, toGatewayId: gatewayId,
    claimStartedAt, targetRelease };
}

export async function readBrokeredDisklessConfigPreflight(
  store: PlatformStateStore, bound: GatewayBinding, req: Request, res: Response,
): Promise<void> {
  const input = preflightScope(req.body.disklessConfigPreflight, bound.gatewayId);
  if (!input || !bound.podUid || bound.ownerUid !== undefined) {
    res.status(403).json(FORBIDDEN);
    return;
  }
  try {
    const scope = await readDisklessSharedFreshPreflight({ store }, input);
    if (!scope || scope.targetPodUid !== bound.podUid || scope.configRevision !== req.body.disklessConfigPreflight.expectedSystemConfigCommit) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const projects = await collectStoredProjectAgentStates(store, input.uid, input.slug);
    const agentIds = [workspaceDefaultAgentId(input.slug), ...[...activeAgentProjectIds(projects)].map(projectId => projectAgentId(input.slug, projectId))];
    const desired = await readAcknowledgedPreferences(input.slug, scope.configRevision, agentIds);
    const observed = await readDisklessSharedFreshPreflight({ store }, input);
    if (observed?.targetPodUid !== scope.targetPodUid || observed.configRevision !== scope.configRevision) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    res.json({ desired, agentIds, configRevision: scope.configRevision });
  } catch {
    res.status(409).json({ error: "diskless_config_preflight_unavailable" });
  }
}

function boundIsolatedInstance(bound: GatewayBinding, instanceId: unknown): instanceId is string {
  return Boolean(bound.podUid && typeof instanceId === "string" && /^\d+$/.test(instanceId) &&
    bound.podName === gatewayVmPodName(bound.gatewayId, instanceId));
}

function isolatedScope(body: unknown, bound: GatewayBinding) {
  const request = record(body);
  const { uid, slug, expectedSystemConfigCommit, fromGatewayId, sourceAssignmentEpoch, targetInstanceId } = request;
  const targetRelease = targetReleaseScope(request.targetRelease);
  if (typeof uid !== "string" || !uid || bound.ownerUid !== uid || !validSlug(slug) ||
      typeof expectedSystemConfigCommit !== "string" || !/^[a-f0-9]{40}$/.test(expectedSystemConfigCommit) ||
      typeof fromGatewayId !== "string" || !fromGatewayId || fromGatewayId === bound.gatewayId ||
      !Number.isSafeInteger(sourceAssignmentEpoch) || !boundIsolatedInstance(bound, targetInstanceId) || !targetRelease) return null;
  return { uid, slug, expectedSystemConfigCommit, fromGatewayId, sourceAssignmentEpoch, targetInstanceId, targetRelease, gatewayId: bound.gatewayId };
}

type IsolatedScope = NonNullable<ReturnType<typeof isolatedScope>>;

async function sourceAuthorizesPreflight(tx: PlatformStateTransaction, scope: IsolatedScope): Promise<boolean> {
  const { uid, slug, fromGatewayId, sourceAssignmentEpoch, expectedSystemConfigCommit } = scope;
  const [user, source, assignment] = await Promise.all([
    tx.users.records.get(uid), tx.fleetRegistry.get(fromGatewayId), tx.gateways.assignments.get(fromGatewayId, uid),
  ]);
  if (user?.slug !== slug || user.gateway?.gatewayId !== fromGatewayId || assignment?.slug !== slug ||
      assignment.state !== "serving" || assignment.epoch !== sourceAssignmentEpoch ||
      unsettledUserFences(user.fences).length > 0) return false;
  return sourceConfigMatches(source, expectedSystemConfigCommit);
}

function sourceConfigMatches(source: Awaited<ReturnType<PlatformStateTransaction["fleetRegistry"]["get"]>>, expectedCommit: string) {
  if (source?.runtime === "cluster") return true;
  const config = record(source?.heartbeat.configStatus);
  return source?.runtime === "gce-vm" && config.state === "clean" && config.acceptedCommit === expectedCommit;
}

async function candidateReleaseMatches(tx: PlatformStateTransaction, scope: IsolatedScope): Promise<boolean> {
  const { gatewayId, targetRelease: { release, openclawSourceSha, payloadHash }, uid, slug } = scope;
  const [root, empty, artifact] = await Promise.all([
    tx.gateways.roots.get(gatewayId), tx.gateways.assignments.isEmpty(gatewayId),
    readGatewayArtifactInStore(tx, gatewayId, release),
  ]);
  return root?.gatewayClass === "isolated" && root.ownerUid === uid && root.builderSlug === slug &&
    root.allocation?.claimedByUid === uid && empty && root.liveRelease === release && root.desiredRelease === release &&
    !root.runtimeRestartFence && !root.retirementClaim && artifact?.openclawSourceSha === openclawSourceSha &&
    releasePayloadHash(artifact) === payloadHash;
}

async function heldCandidateMatches(tx: PlatformStateTransaction, scope: IsolatedScope): Promise<boolean> {
  const { gatewayId, targetInstanceId, targetRelease } = scope;
  const runtime = await tx.fleetRegistry.get(gatewayId);
  if (runtime?.runtime !== "gce-vm" || runtime.vm?.instanceId !== targetInstanceId || runtime.release !== targetRelease.release ||
      runtime.heartbeat.openclawProcess?.state !== "held" || runtime.heartbeat.openclawProcess.migrationId !== null ||
      runtime.heartbeat.mountedCustomers.length !== 0) return false;
  return candidateCustodyMatches(readDurableRebuildCandidateHome(runtime), scope);
}

function candidateCustodyMatches(candidate: ReturnType<typeof readDurableRebuildCandidateHome>, scope: IsolatedScope): boolean {
  const { uid, targetInstanceId, fromGatewayId, sourceAssignmentEpoch, targetRelease } = scope;
  return candidate?.phase === "preparing" && candidate.uid === uid && candidate.instanceId === targetInstanceId &&
    candidate.sourceGatewayId === fromGatewayId && candidate.sourceAssignmentEpoch === sourceAssignmentEpoch &&
    sameRelease(candidate.targetRelease, targetRelease);
}

function sameRelease(a: IsolatedScope["targetRelease"], b: IsolatedScope["targetRelease"]): boolean {
  return a.release === b.release && a.openclawSourceSha === b.openclawSourceSha && a.payloadHash === b.payloadHash;
}

export async function readBrokeredIsolatedConfigPreflight(
  store: PlatformStateStore, bound: GatewayBinding, req: Request, res: Response,
): Promise<void> {
  const scope = isolatedScope(req.body?.isolatedConfigPreflight, bound);
  if (!scope) {
    res.status(403).json(FORBIDDEN);
    return;
  }
  const { uid, slug, expectedSystemConfigCommit } = scope;
  const authorized = () => store.transaction({ readOnly: true, label: "fleet-broker.isolated-preflight" }, async tx =>
    (await Promise.all([sourceAuthorizesPreflight(tx, scope), candidateReleaseMatches(tx, scope), heldCandidateMatches(tx, scope)])).every(Boolean));
  try {
    if (!await authorized()) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const projects = await collectStoredProjectAgentStates(store, uid, slug);
    const agentIds = [workspaceDefaultAgentId(slug), ...[...activeAgentProjectIds(projects)].map(projectId => projectAgentId(slug, projectId))];
    const desired = await readAcknowledgedPreferences(slug, expectedSystemConfigCommit, agentIds, true);
    if (!await authorized()) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    res.json({ desired, agentIds, configRevision: expectedSystemConfigCommit });
  } catch {
    res.status(409).json({ error: "isolated_config_preflight_unavailable" });
  }
}

type PlannedSharedPreflight = DisklessSharedRecoveryInput & { expectedSystemConfigCommit: string };

type SharedPreflightPod = { podName: string; podUid: string; release: number; build: string | undefined };

async function plannedSharedPod(
  tx: PlatformStateTransaction, gatewayId: string, now: number, role: "source" | "target",
): Promise<SharedPreflightPod | null> {
  const [root, runtime] = await Promise.all([tx.gateways.roots.get(gatewayId), tx.fleetRegistry.get(gatewayId)]);
  if (!root || !runtime || typeof root.liveRelease !== "number") return null;
  const pod = exactCurrentClusterPod(runtime.kubernetes, now);
  const writer = root.ephemeralWriter;
  const acceptsWork = root.desiredStatus === "running" || (role === "source" && root.desiredStatus === "draining");
  if (!pod || ![root.gatewayClass === "shared", acceptsWork, !root.retirementClaim, !root.runtimeRestartFence,
    !writer || (!writer.exclusion && pod.uid === writer.podUid && pod.name === writer.podName),
    runtime.runtime === "cluster", role === "source" || root.liveRelease === root.desiredRelease, runtime.release === root.liveRelease,
  ].every(Boolean)) return null;
  return { podName: pod.name, podUid: pod.uid, release: root.liveRelease, build: runtime.openclawHealthyBuild };
}

function exactCurrentClusterPod(observation: FleetRegistryRecord["kubernetes"], now: number) {
  const [pod] = observation?.pods ?? [];
  if (!observation || !pod?.uid || !pod.name || ![
    observation.status === "ready", observation.totalPods === 1, observation.readyPods === 1, observation.pods?.length === 1,
    observation.observedAt <= now, observation.observedAt >= now - GATEWAY_UNREACHABLE_AFTER_MS,
  ].every(Boolean)) return null;
  return { uid: pod.uid, name: pod.name };
}

function plannedSharedOperationMatches(
  operation: Awaited<ReturnType<PlatformStateTransaction["journal"]["operations"]["get"]>>,
  input: PlannedSharedPreflight,
  pods: { from: SharedPreflightPod | null; to: SharedPreflightPod; retargeted: boolean },
) {
  const { from, to, retargeted } = pods;
  const saved = record(operation?.sourceRuntimeRecovery);
  const journal = record(operation?.input);
  const sourcePodMatches = retargeted
    ? typeof journal.sourcePodUid === "string" && journal.sourcePodUid.length > 0 &&
      typeof journal.sourcePodName === "string" && journal.sourcePodName.length > 0
    : from !== null && journal.sourcePodUid === from.podUid && journal.sourcePodName === from.podName;
  const exclusionMatches = retargeted ||
    (saved.sharedSourceExclusionStarted === undefined && saved.sharedSourceExclusionConfirmed === undefined);
  return operation !== null && [
    operation.kind === "migrate-user", operation.origin === "automatic", operation.status === "running",
    operation.startedAt === input.claimStartedAt, operation.cutoverCommittedAt === undefined,
    journal.source === "continuous-placement-policy", journal.durableRebuild === true,
    journal.uid === input.uid, journal.userSlug === input.slug, journal.fromGatewayId === input.fromGatewayId,
    journal.toGatewayId === input.toGatewayId, sourcePodMatches,
    isDeepStrictEqual(journal.plannedSharedRestore, { targetPodUid: to.podUid, targetPodName: to.podName }),
    isDeepStrictEqual(journal.targetRelease, input.targetRelease), saved.kind === "durable-rebuild",
    saved.sharedSourceRollback === undefined, exclusionMatches, Number.isSafeInteger(saved.savedAt),
    Number(saved.savedAt) >= operation.createdAt, saved.expectedSystemConfigCommit === input.expectedSystemConfigCommit,
    saved.sourceEpoch === journal.expectedSourceEpoch,
  ].every(Boolean);
}

async function plannedSharedAuthorizesPreflight(tx: PlatformStateTransaction, bound: GatewayBinding, input: PlannedSharedPreflight) {
  const { uid, slug, fromGatewayId, toGatewayId, operationId, targetRelease, migrationId } = input;
  const now = Date.now();
  const [operation, user, source, destination, assignment, targetAssignment, transfer, artifact] = await Promise.all([
    tx.journal.operations.get(operationId), tx.users.records.get(uid), plannedSharedPod(tx, fromGatewayId, now, "source"),
    plannedSharedPod(tx, toGatewayId, now, "target"), tx.gateways.assignments.get(fromGatewayId, uid),
    tx.gateways.assignments.get(toGatewayId, uid), tx.users.scheduleTransfers.get(uid, migrationId),
    readGatewayArtifactInStore(tx, toGatewayId, targetRelease.release),
  ]);
  const retargeted = isRetargetedSharedRebuildAfterExclusion(operation);
  if (!destination || ![
    plannedSharedOperationMatches(operation, input, { from: source, to: destination, retargeted }),
    destination.podUid === bound.podUid, destination.podName === bound.podName,
  ].every(Boolean)) return false;
  if (!await sourceArtifactMatchesPreflight(tx, input, { source, recorded: operation?.input.sourceRelease, retargeted })) return false;
  const saved = record(operation?.sourceRuntimeRecovery);
  const workspace = user?.workspaceCheckpoint;
  if (!user || !assignment || !workspace || !transfer) return false;
  const { pendingNativeSchedulerRetirement: _retirement, ...fences } = user.fences;
  return [
    user.slug === slug, user.gateway?.gatewayId === fromGatewayId, user.fences.migration?.operationId === operationId,
    unsettledUserFences(fences).every(name => name === "migration"), Number(saved.savedAt) <= now, targetAssignment === null,
    assignment.state === "quiescing", assignment.slug === slug, assignment.epoch === saved.sourceEpoch,
    assignment.updatedByOperationId === operationId, workspace.gatewayId === fromGatewayId, workspace.assignmentEpoch === assignment.epoch,
    workspace.observedAt >= Number(saved.flushStartedAt), workspace.observedAt <= now,
    isDeepStrictEqual(saved.workspaceCommits, workspace.commits), transfer.migrationId === migrationId, transfer.slug === slug,
    transfer.sourceGatewayId === fromGatewayId, transfer.targetGatewayId === toGatewayId,
    transfer.nativeExport !== undefined, transfer.snapshotAt === saved.savedAt,
    destination.release === targetRelease.release, destination.build === targetRelease.openclawSourceSha,
    artifactMatchesPreflight(artifact, targetRelease),
  ].every(Boolean) && await readNativeSchedulerRetirementCustody(tx, user) === "confirmed";
}

async function sourceArtifactMatchesPreflight(
  tx: PlatformStateTransaction, input: PlannedSharedPreflight,
  scope: { source: SharedPreflightPod | null; recorded: unknown; retargeted: boolean },
): Promise<boolean> {
  const { source, recorded, retargeted } = scope;
  const release = targetReleaseScope(recorded);
  if (!release || release.payloadHash === input.targetRelease.payloadHash) return false;
  if (!retargeted && (!source || release.release !== source.release || release.openclawSourceSha !== source.build)) return false;
  return artifactMatchesPreflight(await readGatewayArtifactInStore(tx, input.fromGatewayId, release.release), release);
}

function artifactMatchesPreflight(artifact: Awaited<ReturnType<typeof readGatewayArtifactInStore>>, release: PlannedSharedPreflight["targetRelease"]): boolean {
  return artifact?.openclawSourceSha === release.openclawSourceSha && /@sha256:[a-f0-9]{64}$/.test(artifact.imageTag) &&
    releasePayloadHash(artifact) === release.payloadHash;
}

export async function readBrokeredPlannedSharedConfigPreflight(
  store: PlatformStateStore, bound: GatewayBinding, req: Request, res: Response,
): Promise<void> {
  const request = record(req.body?.plannedSharedConfigPreflight);
  const input = preflightScope(request, bound.gatewayId);
  const { expectedSystemConfigCommit } = request;
  if (!input || input.fromGatewayId === bound.gatewayId || !bound.podUid || bound.ownerUid !== undefined ||
      typeof expectedSystemConfigCommit !== "string" || !/^[a-f0-9]{40}$/.test(expectedSystemConfigCommit)) {
    res.status(403).json(FORBIDDEN);
    return;
  }
  const authorized = () => store.transaction({ readOnly: true, label: "fleet-broker.planned-shared-preflight" }, tx =>
    plannedSharedAuthorizesPreflight(tx, bound, { ...input, expectedSystemConfigCommit }));
  try {
    if (!await authorized()) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const projects = await collectStoredProjectAgentStates(store, input.uid, input.slug);
    const agentIds = [workspaceDefaultAgentId(input.slug), ...[...activeAgentProjectIds(projects)].map(projectId => projectAgentId(input.slug, projectId))];
    const desired = await readAcknowledgedPreferences(input.slug, expectedSystemConfigCommit, agentIds);
    if (!await authorized()) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    res.json({ desired, agentIds, configRevision: expectedSystemConfigCommit });
  } catch {
    res.status(409).json({ error: "planned_shared_config_preflight_unavailable" });
  }
}
