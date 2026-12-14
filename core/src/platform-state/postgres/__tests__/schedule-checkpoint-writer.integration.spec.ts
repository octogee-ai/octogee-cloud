import { createHash } from "node:crypto";
import { describe, expect, it } from "vitest";
import { readGatewayScheduleRestore, recordGatewayScheduleCheckpoint } from "../../../gateway-schedule-checkpoint.js";
import type { NativeScheduleCheckpoint } from "@octogee/shared/types/fleet-controller";
import { dsn } from "./fixtures/harness.js";
import { NOW, useUserFixture, type UserFixture } from "./fixtures/users.js";

const uid = "alice";
const gatewayId = "shared-blue";
const agentId = "octogee-alice-coach";
const first = { podUid: "pod-one", podName: "shared-blue-0" };
const replacement = { podUid: "pod-two", podName: "shared-blue-1" };
const daily = { id: "job-daily", agentId, name: "Daily report" };
const weekly = { id: "job-weekly", agentId, name: "Weekly review" };

function snapshot(...jobs: NativeScheduleCheckpoint["jobs"]): NativeScheduleCheckpoint {
  return { version: 1, operationId: "checkpoint-alice", agentIds: [agentId], jobs, scratch: [] };
}

function registry(pod: { podUid: string; podName: string }, observedAt: number) {
  return {
    gatewayId, release: 1, lifecycle: "serving" as const, createdAt: NOW, createdByOperationId: null,
    helm: {
      releaseName: gatewayId, deploymentName: gatewayId, gatewayServiceName: gatewayId,
      gatewayEdgeServiceName: `${gatewayId}-edge`, serviceAccountName: gatewayId,
      imageRepository: "registry.example/gateway", imageTag: "abc1234", replicas: 1,
      availableReplicas: 1, lastAppliedAt: NOW,
    },
    heartbeat: {
      status: "ready" as const, lastHeartbeatAt: NOW, version: null, openclawVersion: null,
      internalUrl: null, startedAt: NOW, mountedCustomers: [], migratingIn: [],
    },
    lastError: { message: null, at: null },
    kubernetes: {
      status: "ready" as const, totalPods: 1, readyPods: 1, observedAt,
      pods: [{ uid: pod.podUid, name: pod.podName, replicaSetUid: "rs", nodeName: "node", nodePool: "pool",
        providerId: "gce://project/zone/node", instanceId: "1" }],
    },
  };
}

async function seed({ store, records, place }: UserFixture): Promise<void> {
  await records.create({ uid, createdAt: NOW });
  await records.admit(uid, { slug: uid, persona: null, createdAt: NOW, provisioningStartedAt: NOW });
  await place(uid, gatewayId);
  await store.fleetRegistry.create(registry(first, NOW));
}

async function replacePod({ store }: UserFixture, at: number): Promise<void> {
  await store.fleetRegistry.patch(gatewayId, { kubernetes: registry(replacement, at).kubernetes });
}

function report(fixture: UserFixture, pod: typeof first, at: number, jobs: NativeScheduleCheckpoint["jobs"], assignmentEpoch = 0) {
  return recordGatewayScheduleCheckpoint({
    store: fixture.store, gatewayId, uid, pod, assignmentEpoch, observedAt: at, now: at, snapshot: snapshot(...jobs),
  });
}

async function stored(fixture: UserFixture) {
  return (await fixture.records.get(uid))?.scheduleCheckpoint;
}

describe.skipIf(!dsn)("PostgreSQL schedule checkpoint writer", () => {
  const fixture = useUserFixture();

  it("keeps the recorded schedules when a replacement pod's first report is missing them", async () => {
    const f = fixture();
    await seed(f);
    await expect(report(f, first, NOW + 1_000, [daily])).resolves.toBe("accepted");
    await replacePod(f, NOW + 2_000);
    await expect(report(f, replacement, NOW + 2_000, [])).resolves.toBe("schedule_checkpoint_missing_jobs");
    expect(await stored(f)).toMatchObject({ podUid: first.podUid, observedAt: NOW + 1_000, snapshot: snapshot(daily) });
  });

  it("lets the recording pod update and delete its own schedules", async () => {
    const f = fixture();
    await seed(f);
    await expect(report(f, first, NOW + 1_000, [daily, weekly])).resolves.toBe("accepted");
    await expect(report(f, first, NOW + 2_000, [weekly])).resolves.toBe("accepted");
    await expect(report(f, first, NOW + 3_000, [])).resolves.toBe("accepted");
    expect(await stored(f)).toMatchObject({ podUid: first.podUid, observedAt: NOW + 3_000, snapshot: snapshot() });
  });

  it("makes a replacement pod the writer once it reports every recorded schedule", async () => {
    const f = fixture();
    await seed(f);
    await expect(report(f, first, NOW + 1_000, [daily])).resolves.toBe("accepted");
    await replacePod(f, NOW + 2_000);
    await expect(report(f, replacement, NOW + 2_000, [daily, weekly])).resolves.toBe("accepted");
    await expect(report(f, replacement, NOW + 3_000, [weekly])).resolves.toBe("accepted");
    expect(await stored(f)).toMatchObject({ podUid: replacement.podUid, snapshot: snapshot(weekly) });
  });

  it("matches a restored schedule by its transfer declaration and a carried declaration by its key", async () => {
    const f = fixture();
    await seed(f);
    const monitor = { id: "job-monitor", agentId, declarationKey: `octogee:coach-monitor:${agentId}` };
    await expect(report(f, first, NOW + 1_000, [daily, monitor])).resolves.toBe("accepted");
    await replacePod(f, NOW + 2_000);
    const transferred = "octogee:transfer:" + createHash("sha256").update(JSON.stringify([agentId, daily.id])).digest("hex");
    const restored = [{ id: "new-daily", agentId, declarationKey: transferred }, { ...monitor, id: "new-monitor" }];
    await expect(report(f, replacement, NOW + 2_000, restored)).resolves.toBe("accepted");
    expect(await stored(f)).toMatchObject({ podUid: replacement.podUid, snapshot: snapshot(...restored) });
  });

  it("does not count a schedule of another agent with the same id", async () => {
    const f = fixture();
    await seed(f);
    const project = "octogee-alice-proj-p1-coach";
    await expect(recordGatewayScheduleCheckpoint({
      store: f.store, gatewayId, uid, pod: first, assignmentEpoch: 0, observedAt: NOW + 1_000, now: NOW + 1_000,
      snapshot: { ...snapshot(daily), agentIds: [agentId, project] },
    })).resolves.toBe("accepted");
    await replacePod(f, NOW + 2_000);
    await expect(recordGatewayScheduleCheckpoint({
      store: f.store, gatewayId, uid, pod: replacement, assignmentEpoch: 0, observedAt: NOW + 2_000, now: NOW + 2_000,
      snapshot: { ...snapshot({ ...daily, agentId: project }), agentIds: [agentId, project] },
    })).resolves.toBe("schedule_checkpoint_missing_jobs");
  });

  it("replaces a checkpoint from another assignment epoch or gateway", async () => {
    const f = fixture();
    await seed(f);
    await f.records.patch(uid, { scheduleCheckpoint: {
      gatewayId, assignmentEpoch: 0, observedAt: NOW, podUid: first.podUid, snapshot: snapshot(daily),
    } });
    await f.harness.query("UPDATE $schema.gateway_assignments SET epoch = 1 WHERE uid = $1", [uid]);
    await replacePod(f, NOW + 2_000);
    await expect(report(f, replacement, NOW + 2_000, [], 1)).resolves.toBe("accepted");
    await f.records.patch(uid, { scheduleCheckpoint: {
      gatewayId: "shared-green", assignmentEpoch: 1, observedAt: NOW + 2_000, podUid: first.podUid, snapshot: snapshot(daily),
    } });
    await expect(report(f, replacement, NOW + 3_000, [], 1)).resolves.toBe("accepted");
    expect(await stored(f)).toMatchObject({ gatewayId, assignmentEpoch: 1, podUid: replacement.podUid, snapshot: snapshot() });
  });

  it("accepts a report that drops a job from a checkpoint with no recorded pod, and records the reporting pod", async () => {
    const f = fixture();
    await seed(f);
    await f.records.patch(uid, { scheduleCheckpoint: { gatewayId, assignmentEpoch: 0, observedAt: NOW, snapshot: snapshot(daily, weekly) } });
    await expect(report(f, first, NOW + 1_000, [daily])).resolves.toBe("accepted");
    expect(await stored(f)).toMatchObject({ podUid: first.podUid, snapshot: snapshot(daily) });
    await replacePod(f, NOW + 2_000);
    await expect(report(f, replacement, NOW + 2_000, [])).resolves.toBe("schedule_checkpoint_missing_jobs");
    expect(await stored(f)).toMatchObject({ podUid: first.podUid, snapshot: snapshot(daily) });
  });

  it("treats a malformed stored checkpoint as nothing recorded", async () => {
    const f = fixture();
    await seed(f);
    await f.harness.query(
      `UPDATE $schema.users SET schedule_checkpoint = $2::jsonb WHERE uid = $1`,
      [uid, JSON.stringify({ gatewayId, assignmentEpoch: 0, observedAt: NOW, podUid: first.podUid, snapshot: { ...snapshot(), jobs: [{ id: 7, agentId }] } })],
    );
    await replacePod(f, NOW + 2_000);
    await expect(report(f, replacement, NOW + 2_000, [])).resolves.toBe("accepted");
    expect(await stored(f)).toMatchObject({ podUid: replacement.podUid });
  });

  it("writes the user record only when the recording pod's snapshot changes", async () => {
    const f = fixture();
    await seed(f);
    const writes = async () => (await f.harness.query(
      "SELECT count(*)::int AS n FROM $schema.change_log WHERE aggregate = 'builders'"))[0].n as number;
    const ticking = { ...daily, enabled: true, state: { nextRunAtMs: NOW + 86_400_000 } };
    await expect(report(f, first, NOW + 1_000, [ticking])).resolves.toBe("accepted");
    const before = await writes();
    for (let tick = 1; tick <= 20; tick++) {
      const at = NOW + 1_000 + tick * 30_000;
      await f.store.fleetRegistry.patch(gatewayId, { kubernetes: registry(first, at).kubernetes });
      await expect(report(f, first, at, [ticking])).resolves.toBe("accepted");
    }
    expect(await writes()).toBe(before);
    const at = NOW + 1_000 + 21 * 30_000;
    await f.store.fleetRegistry.patch(gatewayId, { kubernetes: registry(first, at).kubernetes });
    await expect(report(f, first, at, [ticking, weekly])).resolves.toBe("accepted");
    expect(await writes()).toBe(before + 1);
    expect(await stored(f)).toMatchObject({ observedAt: at, snapshot: snapshot(ticking, weekly) });
  });

  it("lets any eligible pod replace a checkpoint without schedules", async () => {
    const f = fixture();
    await seed(f);
    await expect(report(f, first, NOW + 1_000, [])).resolves.toBe("accepted");
    await replacePod(f, NOW + 2_000);
    await expect(report(f, replacement, NOW + 2_000, [])).resolves.toBe("accepted");
    expect(await stored(f)).toMatchObject({ podUid: replacement.podUid });
  });
});

describe.skipIf(!dsn)("PostgreSQL schedule restore for a replacement pod", () => {
  const fixture = useUserFixture();
  const missed = { ...daily, enabled: true, state: { nextRunAtMs: NOW - 3_600_000 } };
  const restore = (f: UserFixture, pod: typeof first, at: number) =>
    readGatewayScheduleRestore({ store: f.store, gatewayId, uid, assignmentEpoch: 0, pod, now: at });

  async function replaced(): Promise<UserFixture> {
    const f = fixture();
    await seed(f);
    await expect(report(f, first, NOW + 1_000, [missed])).resolves.toBe("accepted");
    await replacePod(f, NOW + 2_000);
    await expect(report(f, replacement, NOW + 2_000, [])).resolves.toBe("schedule_checkpoint_missing_jobs");
    return f;
  }

  it("hands the replacement pod the recorded schedules with their ids and state, once", async () => {
    const f = await replaced();
    await expect(restore(f, first, NOW + 2_000)).resolves.toBe("kubernetes_writer_mismatch");
    await expect(restore(f, replacement, NOW + 2_000)).resolves.toEqual({
      snapshot: snapshot(missed),
    });
    await expect(report(f, replacement, NOW + 3_000, [missed])).resolves.toBe("accepted");
    await expect(restore(f, replacement, NOW + 3_000)).resolves.toBe("nothing_to_restore");
  });

  it("refuses while a schedule transfer is unresolved", async () => {
    const f = await replaced();
    await f.store.users.scheduleTransfers.put(uid, {
      migrationId: "move-1", slug: uid, sourceGatewayId: "shared-green", targetGatewayId: gatewayId, records: [], skipped: [], snapshotAt: NOW,
    });
    await expect(restore(f, replacement, NOW + 2_000)).resolves.toBe("schedule_transfer_unresolved");
    await f.store.users.scheduleTransfers.patch(uid, "move-1", { restoredTo: gatewayId, restoredAt: NOW + 1 });
    await expect(restore(f, replacement, NOW + 2_000)).resolves.toMatchObject({ snapshot: { jobs: [missed] } });
  });

  it("never restores a checkpoint with no recorded pod", async () => {
    const f = fixture();
    await seed(f);
    await f.records.patch(uid, { scheduleCheckpoint: { gatewayId, assignmentEpoch: 0, observedAt: NOW, snapshot: snapshot(missed) } });
    await replacePod(f, NOW + 2_000);
    await expect(restore(f, replacement, NOW + 2_000)).resolves.toBe("nothing_to_restore");
  });

  it("refuses during a planned handoff", async () => {
    const f = await replaced();
    await f.store.gateways.assignments.patch(gatewayId, uid, { state: "quiescing" });
    await expect(restore(f, replacement, NOW + 2_000)).resolves.toBe("assignment_not_serving");
  });
});

