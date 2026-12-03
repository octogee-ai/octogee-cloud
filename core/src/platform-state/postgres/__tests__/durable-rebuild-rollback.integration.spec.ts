import { describe, expect, it } from "vitest";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { acknowledgeUserRestore } from "../../../fleet-state.js";
import {
  advanceDurableRebuildRollback, durableScheduleApprovalHash, durableWorkspaceApprovalHash, readDurableRebuildRequest,
  requestDurableRebuildRollback, reserveDurableRebuild, saveDurableRebuild, setDurableRebuildSourceAdmission,
} from "../../../durable-user-rebuild.js";
import { initialGatewayReleaseDocuments } from "../../../gateway-live-release.js";
import { dsn } from "./fixtures/harness.js";
import { lease, NOW, useUserFixture, type UserFixture } from "./fixtures/users.js";

const uid = "alice";
const source = "builder-original";
const target = "builder-candidate";
const operationId = "rebuild-alice";
const config = "b".repeat(40);
const commits = { workspace: "a".repeat(40) };
const agentId = "octogee-alice-coach";
const schedule = { version: 1 as const, operationId: `mig-${operationId}`, agentIds: [agentId], jobs: [], scratch: [] };
const artifact = { imageRepository: "registry.example/gateway", imageTag: `abcdef0@sha256:${"b".repeat(64)}`, openclawSourceSha: "c".repeat(40) };
const targetRelease = { release: 1, payloadHash: releasePayloadHash(artifact), openclawSourceSha: artifact.openclawSourceSha };
const writers = { source: { name: "source", zone: "test", instanceId: "10" }, target: { name: "target", zone: "test", instanceId: "11" } };
const disks = { sourceHomeDiskId: "20", sourceBootDiskId: "21", targetHomeDiskId: "30", targetBootDiskId: "31" };
const home = (name: string, id: string) => ({ projectId: "project", zone: "test", name, id, sizeGb: 20,
  diskType: "pd-ssd" as const, source: `projects/project/zones/test/disks/${name}` });
const sourceHome = home("source-home", "20");
const candidateHome = home("target-home", "30");

async function seed({ store, records, place, admitted }: UserFixture) {
  await records.create({ uid, createdAt: NOW });
  await admitted(uid);
  for (const [gatewayId, writer] of [[source, writers.source], [target, writers.target]] as const) {
    const release = initialGatewayReleaseDocuments({ gatewayId, artifact, now: NOW, createdBy: "operator",
      desiredStatus: "running", config: {
        configSchemaVersion: 1, profile: null, gatewayClass: "isolated", imageProfile: "isolated", sizingTier: null,
        gcpProject: null, gatewayContainerSecurityContext: null, serviceAccountName: null, serviceAccount: null,
        builderAccess: null, ownerUid: uid, builderSlug: uid, modelBrokerLimits: null,
      } });
    await store.gateways.roots.create({ ...release.gatewayDoc, liveRelease: 1, allocation: {
      kind: "disposable-builder", schemaVersion: 1, leaseId: "lease-1", generation: 1, claimedByUid: uid,
    } });
    await store.gateways.releases.createInitial(release.releaseDoc);
    await store.fleetRegistry.create({
      gatewayId, release: 1, lifecycle: "serving", createdAt: NOW, createdByOperationId: null,
      runtime: "gce-vm", vm: { instanceName: writer.name, zone: writer.zone, instanceId: writer.instanceId, status: "RUNNING",
        internalIp: "10.40.0.1", startedAt: NOW, stopReason: null, provisioningModel: "STANDARD", updatedAt: NOW },
      helm: { releaseName: gatewayId, deploymentName: gatewayId, gatewayServiceName: gatewayId,
        gatewayEdgeServiceName: gatewayId, serviceAccountName: gatewayId, imageRepository: artifact.imageRepository,
        imageTag: artifact.imageTag, replicas: 1, availableReplicas: 1, lastAppliedAt: NOW },
      heartbeat: { status: "ready", lastHeartbeatAt: NOW, version: null, openclawVersion: null, internalUrl: null,
        startedAt: NOW, mountedCustomers: [], migratingIn: [],
        openclawProcess: { state: "held", migrationId: null } },
      lastError: { message: null, at: null },
      ...(gatewayId === target ? { vmHome: { durableRebuildCandidate: { uid, phase: "preparing", targetRelease,
        instanceId: writer.instanceId, sourceGatewayId: source, sourceAssignmentEpoch: 0, home: candidateHome } } } : {}),
    });
  }
  await place(uid, source);
  await records.patch(uid, { home: { homeDisk: sourceHome }, openclaw: { status: "complete" },
    workspaceCheckpoint: { gatewayId: source, assignmentEpoch: 0, observedAt: NOW + 3, commits } });
  await records.setActivationLease(uid, lease({ status: "active", targetGatewayId: source }), { leaseId: null, generation: null });
  await store.users.agentStores.put(uid, { kind: "agent", agentId, schema: "original", storeId: "original-store",
    gatewayId: source, assignmentEpoch: 0, generation: 1, recordedAt: NOW });
  const operation = { id: operationId, kind: "migrate-user" as const, status: "running" as const, origin: "operator" as const,
    createdAt: NOW, createdBy: "operator", startedAt: NOW + 1, completedAt: null, steps: [], inputUid: uid, gatewayId: target,
    input: { source: "operator-durable-rebuild", durableRebuild: true, uid, userSlug: uid, fromGatewayId: source, toGatewayId: target,
      expectedSourceEpoch: 0, targetRelease, sourceInstanceId: writers.source.instanceId, targetInstanceId: writers.target.instanceId,
      approvedDurableInputs: { configRevision: config, workspaceCheckpoint: durableWorkspaceApprovalHash(commits),
        scheduleCheckpoint: durableScheduleApprovalHash(schedule), configOmissions: [], heldScheduleIds: [] } } };
  await store.journal.operations.create(operation);
  const input = readDurableRebuildRequest(operation);
  await setDurableRebuildSourceAdmission(store, input, writers.source, "quiescing", NOW + 2);
  await saveDurableRebuild(store, input, { writers, disks, flushStartedAt: NOW + 3, systemConfigCommit: config,
    scheduleSnapshot: schedule }, NOW + 4);
  await reserveDurableRebuild(store, input, writers.source, NOW + 5);
  const parkedAt = NOW + 8;
  await store.journal.operations.patch(operationId, { status: "pending", startedAt: null,
    attemptHistory: [{ attempt: 1, startedAt: operation.startedAt, completedAt: NOW + 7, error: "timeout", classification: "transient", steps: [] }],
    stallPark: { parkedAt, reason: "repeated-failure", repeatedError: "timeout", lastError: "timeout", attempts: 1,
      consecutiveFailures: 1, stuckSince: NOW + 1, stalledSince: NOW + 7, queuedBehind: [], auditId: "park-audit" } });
}

describe.skipIf(!dsn)("PostgreSQL parked durable rebuild rollback", () => {
  const fixture = useUserFixture();

  it("allows one audited arming action and cannot acquire destination authority after rollback starts", async () => {
    const { store, records } = fixture();
    await seed(fixture());
    const plan = await store.transaction({ label: "rollback-preview", readOnly: true }, tx =>
      requestDurableRebuildRollback(tx, { operationId, now: NOW + 10 }));
    const approve = () => store.transaction({ label: "rollback-arm" }, tx => requestDurableRebuildRollback(tx, {
      operationId, now: NOW + 10, approval: { ...plan, actor: "admin", reason: "recover", auditId: "rollback-audit" },
    }));
    const op = (await store.journal.operations.get(operationId))!;
    const oldAck = () => acknowledgeUserRestore({ store, now: () => new Date(NOW + 10) }, {
      uid, slug: uid, gatewayId: target, fromGatewayId: source, assignmentEpoch: 1, operationId,
      claimStartedAt: Number(op.restoreAttempt?.claimStartedAt), attemptId: String(op.restoreAttempt?.attemptId),
    });
    const outcomes = await Promise.allSettled([approve(), approve(), oldAck()]);
    expect(outcomes.filter(outcome => outcome.status === "fulfilled"),
      outcomes.map(outcome => outcome.status === "rejected" ? String(outcome.reason) : "applied").join("\n")).toHaveLength(1);
    expect(outcomes[2].status).toBe("rejected");
    expect((await records.get(uid))?.fences.restoreFence).toBeUndefined();
    expect(await store.gateways.assignments.get(source, uid)).toMatchObject({ state: "quiescing" });
    expect(await store.gateways.assignments.get(target, uid)).toMatchObject({ state: "migrating" });
    const claim = NOW + 11;
    await store.journal.operations.patch(operationId, { status: "running", startedAt: claim });
    await expect(advanceDurableRebuildRollback(store, { operationId, claimStartedAt: claim, observedPhase: "armed", now: NOW + 12 })).rejects.toThrow("physical target exclusion");
    await advanceDurableRebuildRollback(store, { operationId, claimStartedAt: claim, observedPhase: "armed", now: NOW + 13,
      targetExclusion: { instanceId: writers.target.instanceId, status: "TERMINATED", homeDiskId: disks.targetHomeDiskId,
        bootDiskId: disks.targetBootDiskId, observedAt: NOW + 12 } });
    expect(await store.gateways.assignments.listForUid(uid)).toMatchObject([{ gatewayId: source, epoch: 0, state: "serving" }]);
    expect(await store.journal.operations.get(operationId)).toMatchObject({ sourceRuntimeRecovery: { parkedRollback: { auditId: "rollback-audit" } } });
    await expect(oldAck()).rejects.toThrow();
  });
});
