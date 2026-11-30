import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { GLM_OPERATIONS_COLLECTION } from "@octogee/shared/types/glm";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";

import { addAdminFleetRoutes, createAdminFleetMutationRunner, respondToAdminFleetMutationError } from "./admin-fleet-router.js";
import { addAdminStrandedSourceRoutes } from "./admin-stranded-source-router.js";
import { MigrationRpcError, MigrationTransportError } from "./fleet-migration-client.js";
import type { ScheduleRestoreAnswer } from "./stranded-source-restore.js";
import { noUserAccounts } from "./user-account.js";

type Row = Record<string, unknown>;
type Records = Map<string, Row>;

const UID = "uid-ada", SLUG = "ada", SOURCE = "shared-a", TARGET = "shared-b", OP = "op-move-1";
const ASSIGNMENT = `gateways/${SOURCE}/assignments/${UID}`;
const USER = `users/${UID}`;
const OPERATION = `${GLM_OPERATIONS_COLLECTION}/${OP}`;
const PATH = `/users/${UID}/restore-serving`;
const ROOT = `gateways/${SOURCE}`;

function stranded(): Records {
  return new Map<string, Row>(Object.entries({
    "config/orchestrator": { defaultGatewayId: SOURCE, sharedGatewayIds: [SOURCE, TARGET] },
    [ROOT]: { gatewayId: SOURCE, desiredRelease: 1, latestRelease: 1, desiredStatus: "running" },
    [ASSIGNMENT]: {
      uid: UID, slug: SLUG, gatewayId: SOURCE, source: "onboarding", state: "quiescing", epoch: 3,
      createdAt: 1, updatedAt: 1_500, updatedByOperationId: OP,
    },
    [USER]: {
      username: SLUG,
      provisioning: { status: "complete", openclaw: {
        slug: SLUG, status: "complete", gatewayId: SOURCE,
        migration: { state: "moving", phase: "transferring", operationId: OP, startedAt: 1_000 },
      } },
    },
    [OPERATION]: {
      kind: "migrate-user", status: "failed", createdBy: "operator", createdAt: 1, startedAt: 1_000, completedAt: 2_000,
      error: "flush-source answered 500", input: { uid: UID, userSlug: SLUG, fromGatewayId: SOURCE, toGatewayId: TARGET },
      steps: [
        { name: "keys-sync-state", status: "done" }, { name: "pre-sync-state", status: "done" },
        { name: "wait-for-active-work", status: "done" }, { name: "quiesce-source", status: "done" },
        { name: "flush-source", status: "failed", error: "flush answered 500" },
        { name: "rollback:unmount-target", status: "done" },
        { name: "rollback:resume-ingress", status: "failed", error: "resume failed" },
      ],
      gatewayId: TARGET, inputUid: UID, rolledBack: false,
    },
  }));
}

function patch(records: Records, path: string, fields: Row): void {
  records.set(path, { ...records.get(path)!, ...fields });
}

function audits(records: Records): Row[] {
  return [...records.entries()].filter(([path]) => path.startsWith(`${GLM_OPERATIONS_COLLECTION}/audit-`))
    .map(([path, row]) => ({ ...row, id: path.slice(GLM_OPERATIONS_COLLECTION.length + 1) }));
}

function withoutAudits(records: Records): string {
  return JSON.stringify([...records.entries()].filter(([path]) => !path.startsWith(`${GLM_OPERATIONS_COLLECTION}/audit-`))
    .sort(([left], [right]) => left.localeCompare(right)));
}

interface Gateway {
  resume?: () => Promise<void>;
  schedules?: () => Promise<ScheduleRestoreAnswer>;
  beforeTransaction?: (label: string) => void;
}

function harness(records: Records, gateway: Gateway = {}) {
  const resumeSourceIngress = vi.fn(gateway.resume ?? (async () => undefined));
  const restoreSourceSchedules = vi.fn(gateway.schedules ?? (async () => "none" as const));
  const readSourceHome = vi.fn(async () => "present" as const);
  const discardTargetCopy = vi.fn(async () => ({ wasMounted: false }));
  const settleSchedulesWithoutHome = vi.fn(async () => "none" as const);
  const log = vi.fn();
  const store = createDocumentFixtureStore(records, { serializeTransactions: true, beforeTransaction: gateway.beforeTransaction });
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    (req as express.Request & { uid?: string }).uid = "operator@example.com";
    next();
  });
  addAdminStrandedSourceRoutes(app, {
    store, journal: createAdminFleetMutationRunner(store), resumeSourceIngress, restoreSourceSchedules, readSourceHome, discardTargetCopy, settleSchedulesWithoutHome, log, now: () => 5_000,
  });
  app.use(respondToAdminFleetMutationError);
  app.use((error: Error, _req: express.Request, res: express.Response, _next: express.NextFunction) => {
    res.status(500).json({ error: error.message });
  });
  return { app, resumeSourceIngress, restoreSourceSchedules, log };
}

describe("POST /users/:uid/restore-serving", () => {
  it("resumes the source, serves the user again and answers with the journal entry", async () => {
    const records = stranded();
    const h = harness(records);

    const res = await request(h.app).post(PATH).expect(200);

    expect(res.body).toEqual({
      uid: UID, slug: SLUG, gatewayId: SOURCE, state: "serving", failedMoveId: OP, targetGatewayId: TARGET,
      operationId: expect.stringMatching(/^audit-/), schedulesRestored: "none", sourceDraining: false, newMoveEpoch: null, sourceIngress: "resumed", endedPendingMove: false,
    });
    expect(Object.keys(res.body).filter((field) => field.endsWith("OperationId"))).toEqual([]);
    expect(h.resumeSourceIngress.mock.calls).toEqual([[{ operationId: OP, gatewayId: SOURCE, slug: SLUG }]]);
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving", updatedByOperationId: OP, updatedAt: 5_000 });
    expect((records.get(USER)!.provisioning as { openclaw: Row }).openclaw.migration).toBeUndefined();
  });

  it("journals the repair as its own entry, naming the user, the gateway and the failed move", async () => {
    const records = stranded();

    const res = await request(harness(records).app).post(PATH).expect(200);

    expect(audits(records)).toEqual([expect.objectContaining({
      id: res.body.operationId, status: "completed", outcome: "completed", actor: "operator@example.com",
      what: "restore stranded source to serving",
      target: { uid: UID, gatewayId: SOURCE },
      preActionStatus: { gatewayId: SOURCE, assignmentState: "quiescing", failedMoveId: OP },
      mutation: { kind: "restore-source-serving", uid: UID, gatewayId: SOURCE, failedMoveId: OP },
    })]);
  });

  it("answers 200 and journals a partial outcome when the schedules the move took off the source are not restored", async () => {
    const records = stranded();
    const h = harness(records, { schedules: async () => false });

    const res = await request(h.app).post(PATH).expect(200);

    expect(res.body).toMatchObject({ state: "serving", schedulesRestored: false });
    expect(h.restoreSourceSchedules.mock.calls).toEqual([[{ uid: UID, operationId: OP, gatewayId: SOURCE, slug: SLUG, attemptStartedAt: 1_000 }]]);
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving" });
    expect(audits(records)).toEqual([expect.objectContaining({
      id: res.body.operationId, status: "completed", outcome: "partial",
      partialOutcome: { summary: `${SLUG} serves again on ${SOURCE}; its schedules were not restored`, details: { schedulesRestored: false, sourceDraining: false, newMoveEpoch: null } },
    })]);
  });

  it("answers with the restored schedules", async () => {
    const res = await request(harness(stranded(), { schedules: async () => true }).app).post(PATH).expect(200);

    expect(res.body).toMatchObject({ schedulesRestored: true });
  });

  it("tells the caller when the user serves again on a gateway that is draining", async () => {
    const records = stranded();
    patch(records, ROOT, { desiredStatus: "draining" });

    const res = await request(harness(records).app).post(PATH).expect(200);

    expect(res.body).toMatchObject({ state: "serving", sourceDraining: true });
    expect(audits(records)).toEqual([expect.objectContaining({
      status: "completed", outcome: "partial",
      partialOutcome: {
        summary: `${SLUG} serves again on ${SOURCE}; the gateway is draining and the user needs an operator move`,
        details: { schedulesRestored: "none", sourceDraining: true, newMoveEpoch: null },
      },
    })]);
  });

  it("answers unknown schedules, journaled as a partial outcome, when the move failed at its quiesce and stored no transfer", async () => {
    const records = stranded();
    const steps = (records.get(OPERATION)!.steps as Row[]).filter((step) => step.name !== "flush-source")
      .map((step) => (step.name === "quiesce-source" ? { name: "quiesce-source", status: "failed", error: "snapshot answered 500" } : step));
    patch(records, OPERATION, { steps });

    const res = await request(harness(records).app).post(PATH).expect(200);

    expect(res.body).toMatchObject({ state: "serving", schedulesRestored: "unknown" });
    expect(audits(records)).toEqual([expect.objectContaining({
      outcome: "partial", partialOutcome: expect.objectContaining({ details: { schedulesRestored: "unknown", sourceDraining: false, newMoveEpoch: null } }),
    })]);
  });

  it("acts only on the source it journaled: a source that changed after the journal entry is refused without resuming", async () => {
    const records = stranded();
    const another = "op-move-2";
    const h = harness(records, {
      beforeTransaction: (label) => {
        if (label !== "operation-audit.claim") return;
        records.set(`${GLM_OPERATIONS_COLLECTION}/${another}`, { ...records.get(OPERATION)!, id: another });
        patch(records, ASSIGNMENT, { updatedByOperationId: another, updatedAt: 1_700 });
        const user = records.get(USER)!;
        const provisioning = user.provisioning as { openclaw: Row };
        records.set(USER, { ...user, provisioning: { ...provisioning, openclaw: {
          ...provisioning.openclaw, migration: { state: "moving", phase: "transferring", operationId: another, startedAt: 1_650 },
        } } });
      },
    });

    const res = await request(h.app).post(PATH).expect(409);

    expect(res.body).toMatchObject({ code: "precondition-failed", reasonCode: "fleet-state-changed" });
    expect(h.resumeSourceIngress).not.toHaveBeenCalled();
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "quiescing", updatedByOperationId: another });
    expect(audits(records)).toEqual([expect.objectContaining({
      status: "failed", mutation: { kind: "restore-source-serving", uid: UID, gatewayId: SOURCE, failedMoveId: OP },
    })]);
  });

  it("answers 404 for an unknown user without journaling or resuming", async () => {
    const records = stranded();
    records.delete(USER);
    const h = harness(records);

    const res = await request(h.app).post(PATH).expect(404);

    expect(res.body).toEqual({ error: "user not found", uid: UID });
    expect(audits(records)).toEqual([]);
    expect(h.resumeSourceIngress).not.toHaveBeenCalled();
  });

  it.each<[string, (records: Records) => void, string]>([
    ["the user already serves", (r) => patch(r, ASSIGNMENT, { state: "serving" }), "source-not-stranded"],
    ["the move is running again", (r) => patch(r, OPERATION, { status: "running", completedAt: null }), "migration-in-flight"],
    ["the cutover committed", (r) => patch(r, OPERATION, { cutoverCommittedAt: 1_900 }), "rollback-not-proven"],
    ["the user holds an assignment on the target", (r) => r.set(`gateways/${TARGET}/assignments/${UID}`, {
      uid: UID, slug: SLUG, gatewayId: TARGET, source: "migrate-user", state: "serving", epoch: 4, createdAt: 1_900, updatedAt: 1_900, updatedByOperationId: OP,
    }), "fleet-state-changed"],
    ["the account is suspended", (r) => patch(r, USER, { accountLifecycle: { status: "suspended", suspendedAt: 1_700 } }), "account-not-active"],
    ["the source gateway is retired", (r) => patch(r, ROOT, { desiredStatus: "retired" }), "source-gateway-retired"],
    ["the source gateway is paused", (r) => patch(r, ROOT, { desiredStatus: "paused" }), "source-gateway-paused"],
  ])("answers 409 with the reason and changes nothing when %s", async (_name, violate, reasonCode) => {
    const records = stranded();
    violate(records);
    const before = withoutAudits(records);
    const h = harness(records);

    const res = await request(h.app).post(PATH).expect(409);

    expect(res.body).toEqual({ code: "precondition-failed", reasonCode, error: expect.any(String), uid: UID });
    expect(h.resumeSourceIngress).not.toHaveBeenCalled();
    expect(withoutAudits(records)).toBe(before);
    expect(audits(records)).toEqual([]);
  });

  it("journals a refusal that only shows at the write", async () => {
    const records = stranded();
    const h = harness(records, { resume: async () => patch(records, OPERATION, { status: "pending", startedAt: null, completedAt: null }) });

    const res = await request(h.app).post(PATH).expect(409);

    expect(res.body).toMatchObject({ code: "precondition-failed", reasonCode: "migration-in-flight" });
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "quiescing" });
    expect(audits(records)).toEqual([expect.objectContaining({ status: "failed", error: `operation ${OP} is pending` })]);
  });

  it.each<[string, Error, number]>([
    ["502 when the source gateway answers the resume with an error", new MigrationRpcError("/resume/shared-a failed: 500 resume failed", { status: 500 }), 502],
    ["503 when the source gateway cannot be reached", new MigrationTransportError("/resume/shared-a transport failed: connect ECONNREFUSED"), 503],
  ])("answers %s, changes nothing and journals the failure", async (_name, cause, status) => {
    const records = stranded();
    const before = withoutAudits(records);
    const h = harness(records, { resume: async () => { throw cause; } });

    const res = await request(h.app).post(PATH).expect(status);

    expect(res.body).toEqual({
      code: "source-resume-failed", uid: UID, gatewayId: SOURCE, failedMoveId: OP,
      error: `source ingress on ${SOURCE} not resumed for ${SLUG}: ${cause.message}`,
    });
    expect(withoutAudits(records)).toBe(before);
    expect(audits(records)).toEqual([expect.objectContaining({ status: "failed", error: res.body.error })]);
  });

  it("answers a repeat after the repair with 409 source-not-stranded", async () => {
    const records = stranded();
    const h = harness(records);
    await request(h.app).post(PATH).expect(200);

    const res = await request(h.app).post(PATH).expect(409);

    expect(res.body).toMatchObject({ code: "precondition-failed", reasonCode: "source-not-stranded" });
    expect(h.resumeSourceIngress).toHaveBeenCalledTimes(1);
  });

  it("plans a dry run without resuming or writing", async () => {
    const records = stranded();
    const before = withoutAudits(records);
    const h = harness(records);

    const res = await request(h.app).post(`${PATH}?dryRun=true`).expect(200);

    expect(res.body).toMatchObject({ dryRun: true, plans: [{
      what: "restore stranded source to serving", kind: "restore-source-serving",
      target: { uid: UID, gatewayId: SOURCE },
      preActionStatus: { gatewayId: SOURCE, assignmentState: "quiescing", failedMoveId: OP },
    }] });
    expect(h.resumeSourceIngress).not.toHaveBeenCalled();
    expect(withoutAudits(records)).toBe(before);
    expect(audits(records)).toEqual([]);
  });

  it("answers a dry run of a refused repair with the same 409", async () => {
    const records = stranded();
    patch(records, OPERATION, { cutoverCommittedAt: 1_900 });

    const res = await request(harness(records).app).post(`${PATH}?dryRun=true`).expect(409);

    expect(res.body).toMatchObject({ code: "precondition-failed", reasonCode: "rollback-not-proven" });
  });

  it("answers a replay of a failed resume with the same Idempotency-Key with its audit instead of resuming twice", async () => {
    const records = stranded();
    const h = harness(records, { resume: async () => { throw new MigrationRpcError("/resume/shared-a failed: 500 resume failed", { status: 500 }); } });
    await request(h.app).post(PATH).set("Idempotency-Key", "repair-1").expect(502);

    const replay = await request(h.app).post(PATH).set("Idempotency-Key", "repair-1").expect(409);

    expect(replay.body).toMatchObject({ auditId: expect.stringMatching(/^audit-/), status: "failed" });
    expect(h.resumeSourceIngress).toHaveBeenCalledTimes(1);
    expect(audits(records)).toHaveLength(1);
  });

  it("repairs after a failed resume when the call is repeated under a new Idempotency-Key", async () => {
    const records = stranded();
    const gateway = { down: true };
    const h = harness(records, { resume: async () => {
      if (gateway.down) throw new MigrationRpcError("/resume/shared-a failed: 500 resume failed", { status: 500 });
    } });
    await request(h.app).post(PATH).set("Idempotency-Key", "repair-1").expect(502);
    gateway.down = false;

    await request(h.app).post(PATH).set("Idempotency-Key", "repair-1").expect(409);
    await request(h.app).post(PATH).set("Idempotency-Key", "repair-2").expect(200);

    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving" });
  });
});

describe("the schedule restore of a failed move whose source serves again", () => {
  const TRANSFER = `users/${UID}/scheduleTransfers/mig-${OP}`;
  const RECOVERY = `/users/${UID}/schedule-restore`;
  const RETRY = `${RECOVERY}/retry`;
  const RELEASE = `${RECOVERY}/release`;
  const restoreFenceOf = (records: Records) => (records.get(USER)!.provisioning as { openclaw: Row }).openclaw.restoreFence;
  const FAILURE = { name: "daily digest", agentId: `${SLUG}-main`, sourceJobId: "job-1", error: "scheduler answered 503" };

  async function servingAfterRestore(transfer: boolean) {
    const records = stranded();
    if (transfer) {
      records.set(TRANSFER, {
        migrationId: `mig-${OP}`, slug: SLUG, sourceGatewayId: SOURCE, targetGatewayId: TARGET, snapshotAt: 1_400, skipped: [],
        records: [{ sourceJobId: "job-1", agentId: `${SLUG}-main`, job: { name: "daily digest" } }],
        restoreAttemptedTo: SOURCE, restoreAttemptedAt: 4_000, restoreFailures: [FAILURE],
      });
    }
    const gateway = { restores: false };
    const h = harness(records, { schedules: async () => {
      if (!gateway.restores) return false;
      patch(records, TRANSFER, { restoredTo: SOURCE, restoredAt: 5_000, restoreAttemptedAt: 5_000, restoreFailures: [] });
      return true;
    } });
    await request(h.app).post(PATH).expect(200);
    h.restoreSourceSchedules.mockClear();
    return { records, h, gateway };
  }

  const retryAudits = (records: Records) => audits(records).filter((audit) => (audit.mutation as Row).kind === "retry-schedule-restore");

  it("inspects the unresolved transfer of an incomplete restore", async () => {
    const { h } = await servingAfterRestore(true);

    const res = await request(h.app).get(RECOVERY).expect(200);

    expect(res.body).toEqual({
      uid: UID, slug: SLUG, gatewayId: SOURCE, epoch: 3, failedMoveId: OP, migrationId: `mig-${OP}`, attemptStartedAt: 1_000,
      transfer: "unresolved", schedules: 1, restoreAttemptedAt: 4_000, restoreFailures: [FAILURE], retryFence: null,
    });
    expect(h.restoreSourceSchedules).not.toHaveBeenCalled();
  });

  it("holds the user's restore fence, named by the retry's audit, through the gateway call and releases it after", async () => {
    const { records, h, gateway } = await servingAfterRestore(true);
    gateway.restores = true;
    const fences: unknown[] = [];
    h.restoreSourceSchedules.mockImplementationOnce(async () => {
      fences.push((records.get(USER)!.provisioning as { openclaw: Row }).openclaw.restoreFence);
      return true;
    });

    const res = await request(h.app).post(RETRY).expect(200);

    expect(fences).toEqual([{ kind: "schedule-restore-retry", auditId: res.body.operationId, uid: UID, gatewayId: SOURCE, failedMoveId: OP, takenAt: 5_000, outcome: "pending" }]);
    expect((records.get(USER)!.provisioning as { openclaw: Row }).openclaw.restoreFence).toBeUndefined();
  });

  it("retries an incomplete restore on the serving source and journals it", async () => {
    const { records, h, gateway } = await servingAfterRestore(true);
    gateway.restores = true;

    const res = await request(h.app).post(RETRY).expect(200);

    expect(res.body).toEqual({
      uid: UID, slug: SLUG, gatewayId: SOURCE, failedMoveId: OP, operationId: expect.stringMatching(/^audit-/), schedulesRestored: true, alreadyRestored: false, fence: "released",
    });
    expect(h.restoreSourceSchedules.mock.calls).toEqual([[{ uid: UID, operationId: OP, gatewayId: SOURCE, slug: SLUG, attemptStartedAt: 1_000 }]]);
    expect(retryAudits(records)).toEqual([expect.objectContaining({
      id: res.body.operationId, status: "completed", outcome: "completed", actor: "operator@example.com",
      what: "retry the schedule restore of a failed move",
      target: { uid: UID, gatewayId: SOURCE },
      preActionStatus: { gatewayId: SOURCE, failedMoveId: OP, transfer: "unresolved", restoreAttemptedAt: 4_000 },
      mutation: { kind: "retry-schedule-restore", uid: UID, gatewayId: SOURCE, failedMoveId: OP },
    })]);
    await request(h.app).get(RECOVERY).expect(200).expect((check) => expect(check.body).toMatchObject({ transfer: "restored" }));
  });

  it("answers a repeat from the recorded restore without calling the gateway again", async () => {
    const { records, h, gateway } = await servingAfterRestore(true);
    gateway.restores = true;
    await request(h.app).post(RETRY).expect(200);

    const res = await request(h.app).post(RETRY).expect(200);

    expect(res.body).toMatchObject({ schedulesRestored: true, alreadyRestored: true });
    expect(h.restoreSourceSchedules).toHaveBeenCalledTimes(1);
    expect(retryAudits(records)).toHaveLength(2);
  });

  it("journals a retry the gateway fails again as a partial outcome", async () => {
    const { records, h } = await servingAfterRestore(true);

    const res = await request(h.app).post(RETRY).expect(200);

    expect(res.body).toMatchObject({ schedulesRestored: false, alreadyRestored: false });
    expect(retryAudits(records)).toEqual([expect.objectContaining({
      status: "completed", outcome: "partial",
      partialOutcome: { summary: `the schedules operation ${OP} took off ${SOURCE} are still not restored for ${SLUG}`, details: { schedulesRestored: false } },
    })]);
  });

  it("inspects a move that stored no schedule snapshot as none and refuses a retry without journaling it", async () => {
    const { records, h } = await servingAfterRestore(false);

    const inspected = await request(h.app).get(RECOVERY).expect(200);
    const res = await request(h.app).post(RETRY).expect(409);

    expect(inspected.body).toMatchObject({ transfer: "none", schedules: 0, restoreAttemptedAt: null, restoreFailures: [] });
    expect(res.body).toEqual({ code: "precondition-failed", reasonCode: "schedule-transfer-missing", error: expect.any(String), uid: UID });
    expect(h.restoreSourceSchedules).not.toHaveBeenCalled();
    expect(retryAudits(records)).toEqual([]);
  });

  it("refuses to inspect or retry a source that is still stranded", async () => {
    const h = harness(stranded());

    await request(h.app).get(RECOVERY).expect(409).expect((res) => expect(res.body).toMatchObject({ reasonCode: "fleet-state-changed" }));
    await request(h.app).post(RETRY).expect(409).expect((res) => expect(res.body).toMatchObject({ reasonCode: "fleet-state-changed" }));
  });

  it("answers 404 for an unknown user", async () => {
    const records = stranded();
    records.delete(USER);
    const h = harness(records);

    await request(h.app).get(RECOVERY).expect(404, { error: "user not found", uid: UID });
    await request(h.app).post(RETRY).expect(404, { error: "user not found", uid: UID });
    expect(audits(records)).toEqual([]);
  });

  async function answerLost() {
    const served = await servingAfterRestore(true);
    served.h.restoreSourceSchedules.mockImplementationOnce(async () => "outcome-unknown");
    const lost = await request(served.h.app).post(RETRY).expect(200);
    return { ...served, lostAuditId: lost.body.operationId as string, lost: lost.body as Row };
  }

  it("keeps the fence after a lost gateway answer, reports it, and refuses a plain retry until an operator releases it", async () => {
    const { records, h, lost, lostAuditId } = await answerLost();

    const inspected = await request(h.app).get(RECOVERY).expect(200);
    const refused = await request(h.app).post(RETRY).expect(409);

    expect(lost).toMatchObject({ schedulesRestored: "unknown", fence: "held-outcome-unknown" });
    expect(retryAudits(records)).toEqual([expect.objectContaining({
      id: lostAuditId, outcome: "partial", partialOutcome: expect.objectContaining({ details: { schedulesRestored: "unknown", fence: "held-outcome-unknown" } }),
    })]);
    expect(inspected.body.retryFence).toEqual({ auditId: lostAuditId, takenAt: 5_000, outcome: "unknown" });
    expect(refused.body).toMatchObject({ code: "precondition-failed", reasonCode: "fleet-state-changed" });
    expect(refused.body.error).toContain(`release it with POST /users/${UID}/schedule-restore/release`);
    expect(h.restoreSourceSchedules).toHaveBeenCalledTimes(1);
  });

  it("releases the fence naming its retry, journaled, after which a retry completes the restore", async () => {
    const { records, h, gateway, lostAuditId } = await answerLost();

    const released = await request(h.app).post(RELEASE).send({ expectedAuditId: lostAuditId }).expect(200);
    gateway.restores = true;
    const retried = await request(h.app).post(RETRY).expect(200);

    expect(released.body).toEqual({
      uid: UID, releasedAuditId: lostAuditId, outcome: "unknown", takenAt: 5_000, operationId: expect.stringMatching(/^audit-/),
    });
    expect(audits(records).filter((audit) => (audit.mutation as Row).kind === "release-schedule-restore-fence")).toEqual([expect.objectContaining({
      id: released.body.operationId, status: "completed", outcome: "completed", actor: "operator@example.com",
      what: "release the restore fence of a schedule restore retry",
      target: { uid: UID, gatewayId: SOURCE },
      preActionStatus: { gatewayId: SOURCE, failedMoveId: OP, auditId: lostAuditId, takenAt: 5_000, outcome: "unknown" },
      mutation: { kind: "release-schedule-restore-fence", uid: UID, gatewayId: SOURCE, expectedAuditId: lostAuditId },
    })]);
    expect(retried.body).toMatchObject({ schedulesRestored: true, fence: "released" });
    expect(restoreFenceOf(records)).toBeUndefined();
  });

  it("refuses a release that names another retry, without journaling it or touching the fence", async () => {
    const { records, h } = await answerLost();
    const before = restoreFenceOf(records);

    const res = await request(h.app).post(RELEASE).send({ expectedAuditId: "audit-other" }).expect(409);

    expect(res.body).toMatchObject({ code: "precondition-failed", reasonCode: "fleet-state-changed" });
    expect(res.body.error).toContain("not audit-other");
    expect(restoreFenceOf(records)).toEqual(before);
    expect(audits(records).filter((audit) => (audit.mutation as Row).kind === "release-schedule-restore-fence")).toEqual([]);
  });

  it("plans a dry run of a release without writing anything", async () => {
    const { records, h, lostAuditId } = await answerLost();
    const before = withoutAudits(records);
    const auditCount = audits(records).length;

    const res = await request(h.app).post(`${RELEASE}?dryRun=true`).send({ expectedAuditId: lostAuditId }).expect(200);

    expect(res.body).toMatchObject({ dryRun: true, plans: [{ kind: "release-schedule-restore-fence", target: { uid: UID, gatewayId: SOURCE } }] });
    expect(withoutAudits(records)).toBe(before);
    expect(audits(records)).toHaveLength(auditCount);
  });

  it("answers 400 for a release without expectedAuditId", async () => {
    const { records, h } = await answerLost();

    const res = await request(h.app).post(RELEASE).send({}).expect(400);

    expect(res.body).toEqual({ error: "expectedAuditId is required", uid: UID });
    expect(restoreFenceOf(records)).toMatchObject({ outcome: "unknown" });
  });

  it("answers a replay with the same Idempotency-Key with its audit instead of retrying twice", async () => {
    const { records, h } = await servingAfterRestore(true);
    await request(h.app).post(RETRY).set("Idempotency-Key", "schedules-1").expect(200);

    const replay = await request(h.app).post(RETRY).set("Idempotency-Key", "schedules-1").expect(409);

    expect(replay.body).toMatchObject({ auditId: expect.stringMatching(/^audit-/) });
    expect(h.restoreSourceSchedules).toHaveBeenCalledTimes(1);
    expect(retryAudits(records)).toHaveLength(1);
  });
});

describe("the fleet routes", () => {
  function fleetApp(records: Records, resumeSourceIngress?: () => Promise<void>) {
    const restoreSourceSchedules = async () => "none" as const;
    const app = express();
    app.use(express.json());
    addAdminFleetRoutes(app, {
      accounts: noUserAccounts,
      store: createDocumentFixtureStore(records, { serializeTransactions: true }),
      logger: { info: vi.fn(), warn: vi.fn() },
      provisionGatewayAuthSecret: async () => undefined,
      listGatewayBuilds: async () => [],
      suspendAuthUser: async () => undefined,
      revokeConnectorGrantsForUser: async () => undefined,
      ...(resumeSourceIngress ? { strandedSource: {
        resumeSourceIngress, restoreSourceSchedules, readSourceHome: async () => "present" as const,
        discardTargetCopy: async () => ({ wasMounted: false }), settleSchedulesWithoutHome: restoreSourceSchedules,
      } } : {}),
    });
    return app;
  }

  it("serve the repair when the host can resume a gateway's ingress", async () => {
    const records = stranded();
    const resume = vi.fn(async () => undefined);

    await request(fleetApp(records, resume)).post(PATH).expect(200);

    expect(resume).toHaveBeenCalledTimes(1);
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving" });
  });

  it("do not serve it on a host that cannot", async () => {
    const records = stranded();

    await request(fleetApp(records)).post(PATH).expect(404);

    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "quiescing" });
  });
});
