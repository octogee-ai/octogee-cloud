import { describe, expect, it, vi } from "vitest";
import { SCHEDULE_TRANSFERS_SUBCOLLECTION } from "@octogee/shared/types/fleet-controller";
import { GLM_OPERATIONS_COLLECTION } from "@octogee/shared/types/glm";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";

import { MigrationRpcError, MigrationTransportError, type MigrationClient } from "./fleet-migration-client.js";
import { runUserMigrationV2 } from "./user-migration-v2.js";
import { markAssignmentState, setWorkspaceMigrationPhase } from "./fleet-state.js";
import { PlacementPreconditionFailed } from "./placement-refusal.js";
import {
  StrandedSourceGatewayCallFailed,
  StrandedSourceResumeFailed,
  readScheduleRecovery,
  readScheduleRestoreRetry,
  releaseScheduleRestoreRetryFence,
  readStrandedSource,
  restoreStrandedSourceServing,
  retryScheduleRestore,
  scheduleRestoreRetryOutcome,
  strandedSourceGatewayCalls,
  strandedSourceRestoreOutcome,
  type ScheduleRestoreAnswer,
  type ScheduleTransferRestored,
  type SourceHome,
} from "./stranded-source-restore.js";

type Row = Record<string, unknown>;
type Records = Map<string, Row>;
type Step = [name: string, status: string];

const UID = "uid-ada", SLUG = "ada", SOURCE = "shared-a", TARGET = "shared-b", OP = "op-move-1", NOW = 5_000;
const ASSIGNMENT = `gateways/${SOURCE}/assignments/${UID}`;
const USER = `users/${UID}`;
const OPERATION = `${GLM_OPERATIONS_COLLECTION}/${OP}`;
const ROOT = `gateways/${SOURCE}`;
const TRANSFER = `users/${UID}/${SCHEDULE_TRANSFERS_SUBCOLLECTION}/mig-${OP}`;
const QUIESCED: Step[] = [["keys-sync-state", "done"], ["pre-sync-state", "done"], ["wait-for-active-work", "done"], ["quiesce-source", "done"]];

type Broken = "quiesce" | "flush" | "unmount" | "resume";

async function runnerRecordedSteps(broken: readonly Broken[]): Promise<Step[]> {
  const fail = (call: Broken) => async () => { throw new Error(`/${call}/gateway answered 500`); };
  let quiesces = 0;
  const client = {
    transferState: async ({ slug }: { slug: string }) => ({ migrationId: "m", slug, imported: true }),
    quiesce: async ({ slug }: { slug: string }) => {
      quiesces += 1;
      if (broken.includes("quiesce") && quiesces > 1) throw new Error("/quiesce/gateway answered 500");
      return { migrationId: "m", slug, drained: true, runningCount: 0 };
    },
    schedules: async ({ slug, op }: { slug: string; op: string }) => op === "snapshot"
      ? { migrationId: "m", slug, op, records: [], skipped: [] }
      : { migrationId: "m", slug, op, removed: 0, failed: [] },
    flushGateway: broken.includes("flush") ? fail("flush") : async ({ slug }: { slug: string }) => ({ migrationId: "m", slug, ok: true, durationMs: 1, steps: [] }),
    unmount: broken.includes("unmount") ? fail("unmount") : async ({ slug }: { slug: string }) => ({ migrationId: "m", slug, unmounted: true }),
    resume: broken.includes("resume") ? fail("resume") : async () => undefined,
  } as unknown as MigrationClient;
  const recorded = new Map<string, string>();
  await runUserMigrationV2({ migrationId: "m", uid: UID, slug: SLUG, fromGatewayId: SOURCE, toGatewayId: TARGET, gateAssignment: true }, {
    client,
    commitCutover: async () => undefined,
    setAssignmentState: async () => undefined,
    readScheduleTransfer: async () => null,
    saveScheduleTransfer: async () => undefined,
    recordScheduleRestore: async () => undefined,
    log: () => undefined,
    wait: async () => undefined,
    reportStep: (step) => { recorded.set(step.name, step.status); },
  });
  return [...recorded.entries()];
}

const INCIDENT: Step[] = await runnerRecordedSteps(["flush", "resume"]);
const ROLLBACK_LEFT_SOURCE_CLOSED: Step[] = INCIDENT.slice(-2);
const QUIESCE_FAILED_UNMOUNT_FAILED: Step[] = await runnerRecordedSteps(["quiesce", "unmount"]);
const FLUSH_FAILED_UNMOUNT_FAILED: Step[] = await runnerRecordedSteps(["flush", "unmount"]);

function steps(shape: readonly Step[]): Row[] {
  return shape.map(([name, status]) => ({ name, status, ...(status === "failed" ? { error: `${name} answered 500` } : {}) }));
}

function move(id: string, fields: Row = {}): Row {
  return {
    kind: "migrate-user", status: "failed", createdBy: "operator", createdAt: 1, startedAt: 1_000, completedAt: 2_000,
    error: "flush-source answered 500 — source ingress on shared-a not resumed: resume failed",
    input: { uid: UID, userSlug: SLUG, fromGatewayId: SOURCE, toGatewayId: TARGET },
    steps: steps(INCIDENT), gatewayId: TARGET, inputUid: UID, rolledBack: false, id, ...fields,
  };
}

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
    [OPERATION]: move(OP),
  }));
}

function patch(records: Records, path: string, fields: Row): void {
  records.set(path, { ...records.get(path)!, ...fields });
}

function patchOpenclaw(records: Records, fields: Row): void {
  const user = records.get(USER)!;
  const provisioning = user.provisioning as { openclaw: Row };
  records.set(USER, { ...user, provisioning: { ...provisioning, openclaw: { ...provisioning.openclaw, ...fields } } });
}

function openclaw(records: Records): Row {
  return (records.get(USER)!.provisioning as { openclaw: Row }).openclaw;
}

function harness(
  records: Records,
  resume: () => Promise<void> = async () => undefined,
  schedules: () => Promise<ScheduleRestoreAnswer> = async () => "none",
  sourceHome: () => Promise<SourceHome> = async () => "present",
  discardTarget: () => Promise<{ wasMounted: boolean }> = async () => ({ wasMounted: false }),
) {
  const resumeSourceIngress = vi.fn(resume);
  const restoreSourceSchedules = vi.fn(schedules);
  const readSourceHome = vi.fn(sourceHome);
  const discardTargetCopy = vi.fn(discardTarget);
  const settleSchedulesWithoutHome = vi.fn(async (): Promise<ScheduleTransferRestored> => "none");
  const log = vi.fn();
  const store = createDocumentFixtureStore(records, { serializeTransactions: true });
  const deps = {
    store, resumeSourceIngress, restoreSourceSchedules, readSourceHome, discardTargetCopy, settleSchedulesWithoutHome,
    log, now: () => new Date(NOW),
  };
  const restore = async () => restoreStrandedSourceServing(deps, await readStrandedSource(store, UID, NOW));
  return { deps, store, resumeSourceIngress, restoreSourceSchedules, readSourceHome, discardTargetCopy, settleSchedulesWithoutHome, log, restore };
}

function snapshot(records: Records): string {
  return JSON.stringify([...records.entries()].sort(([left], [right]) => left.localeCompare(right)));
}

async function refusal(run: Promise<unknown>): Promise<PlacementPreconditionFailed> {
  const error = await run.then(() => null, (caught: unknown) => caught);
  expect(error).toBeInstanceOf(PlacementPreconditionFailed);
  return error as PlacementPreconditionFailed;
}

describe("a source left closed by a move whose rollback could not resume its ingress", () => {
  it("starts from the steps the runner records when it cannot resume the source ingress", () => {
    expect(INCIDENT).toEqual([...QUIESCED, ["flush-source", "failed"], ["rollback:unmount-target", "done"], ["rollback:resume-ingress", "failed"]]);
  });

  it("resumes the ingress once, then serves the user again and clears the move's fence", async () => {
    const records = stranded();
    const h = harness(records);

    const restored = await h.restore();

    expect(h.resumeSourceIngress.mock.calls).toEqual([[{ operationId: OP, gatewayId: SOURCE, slug: SLUG }]]);
    expect(h.discardTargetCopy).not.toHaveBeenCalled();
    expect(h.readSourceHome).not.toHaveBeenCalled();
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving", epoch: 3, updatedByOperationId: OP, updatedAt: 5_000 });
    expect(openclaw(records).migration).toBeUndefined();
    expect(openclaw(records).gatewayId).toBe(SOURCE);
    expect(records.get(OPERATION)).toEqual(stranded().get(OPERATION));
    expect(restored).toEqual({
      uid: UID, slug: SLUG, gatewayId: SOURCE, operationId: OP, targetGatewayId: TARGET, state: "serving",
      schedulesRestored: "none", sourceDraining: false, newMoveEpoch: null, sourceIngress: "resumed", endedPendingMove: false,
    });
  });

  it("writes the serving state only after the ingress resumed", async () => {
    const records = stranded();
    const seen: unknown[] = [];
    const h = harness(records, async () => {
      seen.push(records.get(ASSIGNMENT)!.state, openclaw(records).migration !== undefined);
    });

    await h.restore();

    expect(seen).toEqual(["quiescing", true]);
  });

  it.each<[string, Step[]]>([
    ["the quiesce itself failed", [...QUIESCED.slice(0, 3), ["quiesce-source", "failed"], ...ROLLBACK_LEFT_SOURCE_CLOSED]],
    ["the ingress resumed but the serving write was lost", [...QUIESCED, ["flush-source", "failed"], ["rollback:unmount-target", "done"], ["rollback:resume-ingress", "done"]]],
  ])("also restores the source when %s", async (_name, shape) => {
    const records = stranded();
    patch(records, OPERATION, { steps: steps(shape) });
    const h = harness(records);

    await h.restore();

    expect(h.resumeSourceIngress).toHaveBeenCalledTimes(1);
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving" });
  });

  it.each<[string, Row]>([
    ["only its last attempt is recorded", { attempts: 1, attemptHistory: [{ attempt: 1, startedAt: 1_000, steps: steps(INCIDENT) }] }],
    ["an earlier attempt failed before it held the source", { attempts: 2, attemptHistory: [
      { attempt: 1, startedAt: 400, steps: steps([["keys-sync-state", "failed"], ["rollback:unmount-target", "done"]]) },
      { attempt: 2, startedAt: 1_000, steps: steps(INCIDENT) },
    ] }],
    ["an earlier attempt reached the final copy and finished its rollback", { attempts: 2, attemptHistory: [
      { attempt: 1, startedAt: 400, steps: steps([...QUIESCED, ["flush-source", "done"], ["final-sync-state", "failed"], ["rollback:unmount-target", "done"], ["rollback:resume-ingress", "done"]]) },
      { attempt: 2, startedAt: 1_000, steps: steps(INCIDENT) },
    ] }],
    ["its last attempt was reaped unrecorded after an attempt that finished its rollback", { attempts: 1, error: "reaped: controller restarted mid-op", attemptHistory: [
      { attempt: 1, startedAt: 400, steps: steps([...QUIESCED, ["flush-source", "done"], ["final-sync-state", "failed"], ["rollback:unmount-target", "done"], ["rollback:resume-ingress", "done"]]) },
    ] }],
  ])("also restores the source of a move when %s", async (_name, attempts) => {
    const records = stranded();
    patch(records, OPERATION, attempts);
    const h = harness(records);

    await h.restore();

    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving" });
  });

  it("restores the source when the move's fence is already gone", async () => {
    const records = stranded();
    patchOpenclaw(records, { migration: undefined });
    const h = harness(records);

    await h.restore();

    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving" });
    expect(openclaw(records).migration).toBeUndefined();
  });

  it("refuses a repeat after the source serves again: nothing is left to restore", async () => {
    const records = stranded();
    const h = harness(records);
    await h.restore();
    const after = snapshot(records);

    const refused = await refusal(h.restore());

    expect(refused.reasonCode).toBe("source-not-stranded");
    expect(h.resumeSourceIngress).toHaveBeenCalledTimes(1);
    expect(snapshot(records)).toBe(after);
  });
});

describe("a precondition that does not hold", () => {
  const another = "op-move-2";
  const cases: Array<[string, (records: Records) => void, string, string]> = [
    ["the user does not exist", (r) => { r.delete(USER); }, "user-missing", `user ${UID} does not exist`],
    ["the user serves", (r) => patch(r, ASSIGNMENT, { state: "serving" }), "source-not-stranded", "no quiescing assignment"],
    ["the assignment names no operation", (r) => patch(r, ASSIGNMENT, { updatedByOperationId: null }), "source-not-stranded", "names no operation"],
    ["the assignment is owned by an operation that is not a user move", (r) => patch(r, OPERATION, { kind: "rollout", input: { gatewayId: SOURCE } }),
      "source-not-stranded", "is not a user move"],
    ["the assignment is owned by an operation of another kind for the same user", (r) => patch(r, OPERATION, { kind: "restart-user" }),
      "source-not-stranded", "is not a user move"],
    ["the owning move names another user under the same slug", (r) => patch(r, OPERATION, { input: { uid: "uid-bo", userSlug: SLUG, fromGatewayId: SOURCE, toGatewayId: TARGET } }),
      "source-not-stranded", "is not a user move"],
    ["the assignment is owned by another user's move", (r) => patch(r, OPERATION, { input: { uid: "uid-bo", userSlug: "bo", fromGatewayId: SOURCE, toGatewayId: TARGET } }),
      "source-not-stranded", "is not a user move"],
    ["the owning move left another gateway", (r) => patch(r, OPERATION, { input: { uid: UID, userSlug: SLUG, fromGatewayId: "shared-c", toGatewayId: TARGET } }),
      "source-not-stranded", "is not a user move"],
    ["the owning move names another slug", (r) => patch(r, OPERATION, { input: { uid: UID, userSlug: "bo", fromGatewayId: SOURCE, toGatewayId: TARGET } }),
      "source-not-stranded", "is not a user move"],
    ["the owning move names no target", (r) => patch(r, OPERATION, { input: { uid: UID, userSlug: SLUG, fromGatewayId: SOURCE } }),
      "source-not-stranded", "is not a user move"],
    ["the owning move is running", (r) => patch(r, OPERATION, { status: "running", completedAt: null }), "migration-in-flight", `${OP} is running`],
    ["the owning move is pending again", (r) => patch(r, OPERATION, { status: "pending", startedAt: null, completedAt: null }), "migration-in-flight", `${OP} is pending`],
    ["another operation for the user is pending", (r) => r.set(`${GLM_OPERATIONS_COLLECTION}/${another}`, move(another, { status: "pending", startedAt: null, completedAt: null, steps: [] })),
      "migration-in-flight", `${another} is pending`],
    ["an operation on the source gateway is running", (r) => r.set(`${GLM_OPERATIONS_COLLECTION}/restart-1`, {
      kind: "restart-gateway", status: "running", createdBy: "operator", createdAt: 1, startedAt: 2, completedAt: null,
      input: { gatewayId: SOURCE }, steps: [], gatewayId: SOURCE, id: "restart-1",
    }), "migration-in-flight", "restart-1 is running"],
    ["the owning move is no longer in the journal", (r) => { r.delete(OPERATION); }, "rollback-not-proven", "is not in the journal"],
    ["the owning move did not fail", (r) => patch(r, OPERATION, { status: "succeeded" }), "rollback-not-proven", "is succeeded"],
    ["the cutover committed", (r) => patch(r, OPERATION, { cutoverCommittedAt: 1_900 }), "rollback-not-proven", "committed its cutover"],
    ["the move holds forward migration state", (r) => patch(r, OPERATION, { userMigrationV2: { phase: "sourceQuiesced" } }), "rollback-not-proven", "forward"],
    ["the move holds a forward recovery checkpoint", (r) => patch(r, OPERATION, {
      schedulerHandoff: { migrationId: `mig-${OP}:scheduler:1:claim:1000`, uid: UID, slug: SLUG, fromGatewayId: SOURCE, toGatewayId: TARGET,
        forwardRecovery: { schemaVersion: 1, phase: "source-flushed", sourceEpoch: 3 } },
    }), "rollback-not-proven", "forward"],
    ["the move holds a source transfer", (r) => patch(r, OPERATION, { sourceTransferExecution: { attempt: 1 } }), "rollback-not-proven", "holds a source transfer"],
    ["a cancellation is pending", (r) => patch(r, OPERATION, { cancellationRequestedAt: 1_800 }), "rollback-not-proven", "cancellation"],
    ["the move records no start", (r) => patch(r, OPERATION, { startedAt: null }), "rollback-not-proven", "records no start"],
    ["the move is a source-only recovery", (r) => patch(r, OPERATION, { input: { uid: UID, userSlug: SLUG, fromGatewayId: SOURCE, toGatewayId: TARGET, recoverSourceOnly: true } }),
      "rollback-not-proven", "source-only recovery"],
    ["the assignment carries a forward recovery marker", (r) => patch(r, ASSIGNMENT, { sharedSurgeForwardRecovery: { operationId: OP, targetPodUid: "pod-1", receivingPodUid: "pod-1" } }),
      "rollback-not-proven", "forward recovery marker"],
    ["a resume step follows a failed target unmount, which the runner never records", (r) => patch(r, OPERATION, {
      steps: steps([...FLUSH_FAILED_UNMOUNT_FAILED, ["rollback:resume-ingress", "failed"]]) }), "rollback-not-proven", "recorded steps"],
    ["the target unmount is still running", (r) => patch(r, OPERATION, { steps: steps([...QUIESCED, ["flush-source", "failed"], ["rollback:unmount-target", "running"]]) }),
      "rollback-not-proven", "recorded steps"],
    ["the target unmount failed after a failure at the final copy", (r) => patch(r, OPERATION, { steps: steps([...QUIESCED, ["flush-source", "done"],
      ["final-sync-state", "failed"], ["rollback:unmount-target", "failed"]]) }), "rollback-not-proven", "recorded steps"],
    ["an earlier attempt left its target unmount failed", (r) => patch(r, OPERATION, { attempts: 2, attemptHistory: [
      { attempt: 1, startedAt: 400, steps: steps(FLUSH_FAILED_UNMOUNT_FAILED) },
      { attempt: 2, startedAt: 1_000, steps: steps(INCIDENT) },
    ] }), "rollback-not-proven", "an earlier attempt"],
    ["no step failed before the rollback", (r) => patch(r, OPERATION, { steps: steps([...QUIESCED, ["flush-source", "done"], ...ROLLBACK_LEFT_SOURCE_CLOSED]) }),
      "rollback-not-proven", "recorded steps"],
    ["a step before the failed one did not finish", (r) => patch(r, OPERATION, { steps: steps([["keys-sync-state", "done"], ["pre-sync-state", "running"],
      ["wait-for-active-work", "done"], ["quiesce-source", "done"], ["flush-source", "failed"], ...ROLLBACK_LEFT_SOURCE_CLOSED]) }), "rollback-not-proven", "recorded steps"],
    ["a rollback step precedes the failed one", (r) => patch(r, OPERATION, { steps: steps([...QUIESCED, ["rollback:cutover-firestore", "done"],
      ["flush-source", "failed"], ...ROLLBACK_LEFT_SOURCE_CLOSED]) }), "rollback-not-proven", "recorded steps"],
    ["the flush failed with no quiesce recorded", (r) => patch(r, OPERATION, { steps: steps([...QUIESCED.slice(0, 3), ["flush-source", "failed"], ...ROLLBACK_LEFT_SOURCE_CLOSED]) }),
      "rollback-not-proven", "recorded steps"],
    ["an earlier step is recorded twice", (r) => patch(r, OPERATION, { steps: steps([["keys-sync-state", "done"], ...INCIDENT]) }), "rollback-not-proven", "recorded steps"],
    ["the final copy failed, after which the rollback hands the stores to the target", (r) => patch(r, OPERATION, { steps: steps([...QUIESCED, ["flush-source", "done"],
      ["final-sync-state", "failed"], ...ROLLBACK_LEFT_SOURCE_CLOSED]) }), "rollback-not-proven", "recorded steps"],
    ["the target check failed", (r) => patch(r, OPERATION, { steps: steps([...QUIESCED, ["flush-source", "done"], ["final-sync-state", "done"],
      ["verify-target", "failed"], ...ROLLBACK_LEFT_SOURCE_CLOSED]) }), "rollback-not-proven", "recorded steps"],
    ["an earlier attempt left a rollback step failed", (r) => patch(r, OPERATION, { attempts: 2, attemptHistory: [
      { attempt: 1, startedAt: 400, steps: steps([...QUIESCED, ["flush-source", "failed"], ["rollback:unmount-target", "done"], ["rollback:resume-ingress", "failed"]]) },
      { attempt: 2, startedAt: 1_000, steps: steps(INCIDENT) },
    ] }), "rollback-not-proven", "an earlier attempt"],
    ["its last attempt was reaped unrecorded after an attempt that reached the final copy and did not resume the source", (r) => patch(r, OPERATION, {
      attempts: 1, error: "reaped: controller restarted mid-op", attemptHistory: [
        { attempt: 1, startedAt: 400, steps: steps([...QUIESCED, ["flush-source", "done"], ["final-sync-state", "failed"], ["rollback:unmount-target", "done"], ["rollback:resume-ingress", "failed"]]) },
      ] }), "rollback-not-proven", "an earlier attempt"],
    ["an earlier attempt reached the final copy and never resumed the source", (r) => patch(r, OPERATION, { attempts: 2, attemptHistory: [
      { attempt: 1, startedAt: 400, steps: steps([...QUIESCED, ["flush-source", "done"], ["final-sync-state", "running"]]) },
      { attempt: 2, startedAt: 1_000, steps: steps(INCIDENT) },
    ] }), "rollback-not-proven", "an earlier attempt"],
    ["an earlier attempt is recorded without its steps", (r) => patch(r, OPERATION, { attempts: 2, attemptHistory: [
      { attempt: 1, startedAt: 400 }, { attempt: 2, startedAt: 1_000, steps: steps(INCIDENT) },
    ] }), "rollback-not-proven", "an earlier attempt"],
    ["the last recorded attempt is not the one that failed and its rollback is unfinished", (r) => patch(r, OPERATION, { attempts: 3, attemptHistory: [
      { attempt: 2, startedAt: 1_000, steps: steps(INCIDENT) },
    ] }), "rollback-not-proven", "an earlier attempt"],
    ["the rollback never reached the ingress", (r) => patch(r, OPERATION, { steps: steps([...QUIESCED, ["flush-source", "failed"], ["rollback:unmount-target", "done"]]) }),
      "rollback-not-proven", "recorded steps"],
    ["the ingress resume was still running", (r) => patch(r, OPERATION, { steps: steps([...QUIESCED, ["flush-source", "failed"], ["rollback:unmount-target", "done"], ["rollback:resume-ingress", "running"]]) }),
      "rollback-not-proven", "recorded steps"],
    ["the rollback reversed a cutover", (r) => patch(r, OPERATION, { steps: steps([...QUIESCED, ["flush-source", "done"], ["final-sync-state", "done"], ["verify-target", "done"],
      ["cutover-firestore", "done"], ["unmount-source", "failed"], ["rollback:cutover-firestore", "done"], ...ROLLBACK_LEFT_SOURCE_CLOSED]) }),
      "rollback-not-proven", "recorded steps"],
    ["the cutover write itself failed", (r) => patch(r, OPERATION, { steps: steps([...QUIESCED, ["flush-source", "done"], ["final-sync-state", "done"], ["verify-target", "done"],
      ["cutover-firestore", "failed"], ...ROLLBACK_LEFT_SOURCE_CLOSED]) }), "rollback-not-proven", "recorded steps"],
    ["the source was never quiesced", (r) => patch(r, OPERATION, { steps: steps([["keys-sync-state", "done"], ["pre-sync-state", "failed"], ...ROLLBACK_LEFT_SOURCE_CLOSED]) }),
      "rollback-not-proven", "recorded steps"],
    ["a step repeats", (r) => patch(r, OPERATION, { steps: steps([...INCIDENT, ["rollback:resume-ingress", "failed"]]) }), "rollback-not-proven", "recorded steps"],
    ["the steps are not recorded", (r) => patch(r, OPERATION, { steps: [] }), "rollback-not-proven", "recorded steps"],
    ["the source gateway has no root", (r) => { r.delete(ROOT); }, "source-gateway-retired", `gateway ${SOURCE} has no root`],
    ["the source gateway is retired", (r) => patch(r, ROOT, { desiredStatus: "retired" }), "source-gateway-retired", `gateway ${SOURCE} is retired`],
    ["the source gateway is paused", (r) => patch(r, ROOT, { desiredStatus: "paused" }), "source-gateway-paused", `gateway ${SOURCE} is paused`],
    ["the account is suspended", (r) => patch(r, USER, { accountLifecycle: { status: "suspended", suspendedAt: 1_700 } }), "account-not-active", "account is suspended"],
    ["the account is scheduled for deletion", (r) => patch(r, USER, { accountLifecycle: { status: "deletion_scheduled", deletionId: "del-1", eraseAfter: 9_000 } }),
      "account-not-active", "account is deletion_scheduled"],
    ["the account is being erased", (r) => patch(r, USER, { accountLifecycle: { status: "erasing", deletionId: "del-1" } }), "account-not-active", "account is erasing"],
    ["the user is quiescing on two gateways", (r) => r.set(`gateways/${TARGET}/assignments/${UID}`, {
      uid: UID, slug: SLUG, gatewayId: TARGET, source: "migrate-user", state: "quiescing", epoch: 4, createdAt: 1_900, updatedAt: 1_900, updatedByOperationId: OP,
    }), "fleet-state-changed", `is quiescing on ${SOURCE}, ${TARGET}`],
    ["the user moved to the target", (r) => patchOpenclaw(r, { gatewayId: TARGET }), "fleet-state-changed", `is assigned to ${TARGET}`],
    ["the user holds an assignment on the target", (r) => r.set(`gateways/${TARGET}/assignments/${UID}`, {
      uid: UID, slug: SLUG, gatewayId: TARGET, source: "migrate-user", state: "serving", epoch: 4, createdAt: 1_900, updatedAt: 1_900, updatedByOperationId: OP,
    }), "fleet-state-changed", `also holds an assignment on ${TARGET}`],
    ["the assignment is for another slug", (r) => patch(r, ASSIGNMENT, { slug: "bo" }), "source-not-stranded", "is not a user move"],
    ["the user's slug differs from the assignment and the move", (r) => {
      patch(r, ASSIGNMENT, { slug: "bo" });
      patch(r, OPERATION, { input: { uid: UID, userSlug: "bo", fromGatewayId: SOURCE, toGatewayId: TARGET } });
    }, "fleet-state-changed", "but its assignment"],
    ["a restore is unresolved", (r) => patchOpenclaw(r, { restoreFence: { operationId: "restore-1" } }), "fleet-state-changed", "restore outcome is unresolved"],
    ["a source transfer is unresolved", (r) => patchOpenclaw(r, { sourceTransferFence: { operationId: OP, sourceGatewayId: SOURCE, targetGatewayId: TARGET } }),
      "fleet-state-changed", "source transfer outcome is unresolved"],
    ["the user's migration fence names another operation", (r) => patchOpenclaw(r, { migration: { state: "moving", phase: "transferring", operationId: another, startedAt: 1_000 } }),
      "fleet-state-changed", `migration fence names ${another}`],
  ];

  it.each(cases)("refuses and changes nothing when %s", async (_name, violate, reasonCode, message) => {
    const records = stranded();
    violate(records);
    const before = snapshot(records);
    const h = harness(records);

    const refused = await refusal(h.restore());

    expect(refused).toMatchObject({ reasonCode });
    expect(refused.message).toContain(message);
    expect(h.resumeSourceIngress).not.toHaveBeenCalled();
    expect(snapshot(records)).toBe(before);
  });

  it.each(cases)("answers the read-only check the same way when %s", async (_name, violate, reasonCode) => {
    const records = stranded();
    violate(records);

    const refused = await refusal(readStrandedSource(createDocumentFixtureStore(records), UID, NOW));

    expect(refused.reasonCode).toBe(reasonCode);
  });

  it("names the stranded source in the read-only check without resuming or writing", async () => {
    const records = stranded();
    const before = snapshot(records);

    await expect(readStrandedSource(createDocumentFixtureStore(records), UID, NOW)).resolves.toEqual({
      uid: UID, slug: SLUG, gatewayId: SOURCE, epoch: 3, assignmentUpdatedAt: 1_500, operationId: OP, attemptStartedAt: 1_000, targetGatewayId: TARGET,
    });
    expect(snapshot(records)).toBe(before);
  });
});

describe("a repair started for a source that has changed since the caller read it", () => {
  it.each<[string, (records: Records) => void]>([
    ["the assignment was rewritten", (r) => patch(r, ASSIGNMENT, { updatedAt: 1_600 })],
    ["another failed move now holds the source", (r) => {
      patch(r, ASSIGNMENT, { updatedByOperationId: "op-move-2", updatedAt: 1_700 });
      patchOpenclaw(r, { migration: { state: "moving", phase: "transferring", operationId: "op-move-2", startedAt: 1_650 } });
      r.set(`${GLM_OPERATIONS_COLLECTION}/op-move-2`, move("op-move-2"));
    }],
  ])("refuses without resuming when %s", async (_name, change) => {
    const records = stranded();
    const h = harness(records);
    const journaled = await readStrandedSource(h.store, UID, NOW);
    change(records);
    const before = snapshot(records);

    const refused = await refusal(restoreStrandedSourceServing(h.deps, journaled));

    expect(refused.reasonCode).toBe("fleet-state-changed");
    expect(refused.message).toContain(`no longer the one on ${SOURCE} left by operation ${OP}`);
    expect(h.resumeSourceIngress).not.toHaveBeenCalled();
    expect(snapshot(records)).toBe(before);
  });
});

describe("the schedules the failed move took off the source", () => {
  it("are restored after the ingress resumed and before the user serves again", async () => {
    const records = stranded();
    const order: string[] = [];
    const h = harness(
      records,
      async () => { order.push("resume"); },
      async () => { order.push(`schedules while ${String(records.get(ASSIGNMENT)!.state)}`); return true; },
    );

    const restored = await h.restore();

    expect(order).toEqual(["resume", "schedules while quiescing"]);
    expect(h.restoreSourceSchedules.mock.calls).toEqual([[{ uid: UID, operationId: OP, gatewayId: SOURCE, slug: SLUG, attemptStartedAt: 1_000 }]]);
    expect(restored).toMatchObject({ state: "serving", schedulesRestored: true });
    expect(strandedSourceRestoreOutcome(restored)).toEqual({ outcome: "completed" });
  });

  it("are reported as none when the move got past its quiesce and stored no transfer", async () => {
    const h = harness(stranded());

    const restored = await h.restore();

    expect(restored.schedulesRestored).toBe("none");
    expect(strandedSourceRestoreOutcome(restored)).toEqual({ outcome: "completed" });
    expect(h.log).not.toHaveBeenCalledWith(expect.stringContaining("schedule"));
  });

  const QUIESCE_FAILED: Step[] = [...QUIESCED.slice(0, 3), ["quiesce-source", "failed"], ...ROLLBACK_LEFT_SOURCE_CLOSED];

  it("are reported as unknown when the quiesce itself failed and stored no transfer: its snapshot may have disabled them", async () => {
    const records = stranded();
    patch(records, OPERATION, { steps: steps(QUIESCE_FAILED) });
    const h = harness(records);

    const restored = await h.restore();

    expect(restored).toMatchObject({ state: "serving", schedulesRestored: "unknown" });
    expect(h.log).toHaveBeenCalledWith(
      `[stranded-source] ⚠ operation ${OP} failed at quiesce-source and stored no schedule transfer for uid=${UID} slug=${SLUG}; ` +
      `its schedule snapshot may have left schedules disabled on ${SOURCE}, and nothing records which`,
    );
    expect(strandedSourceRestoreOutcome(restored)).toEqual({
      outcome: "partial",
      partialOutcome: { summary: `${SLUG} serves again on ${SOURCE}; its schedules may be disabled there`, details: { schedulesRestored: "unknown", sourceDraining: false, newMoveEpoch: null } },
    });
  });

  it("are reported as restored when the failed quiesce did store its transfer", async () => {
    const records = stranded();
    patch(records, OPERATION, { steps: steps(QUIESCE_FAILED) });

    const restored = await harness(records, async () => undefined, async () => true).restore();

    expect(restored.schedulesRestored).toBe(true);
  });

  it.each<[string, () => Promise<ScheduleTransferRestored>, string]>([
    ["the gateway does not restore them", async () => false, "the gateway did not restore every schedule"],
    ["the restore throws", async () => { throw new Error("schedule transfer store unavailable"); }, "schedule transfer store unavailable"],
  ])("do not hold the repair back when %s: the user serves, and the loss is logged and reported", async (_name, schedules, reason) => {
    const records = stranded();
    const h = harness(records, async () => undefined, schedules);

    const restored = await h.restore();

    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving" });
    expect(openclaw(records).migration).toBeUndefined();
    expect(restored).toMatchObject({ state: "serving", schedulesRestored: false });
    expect(h.log).toHaveBeenCalledWith(
      `[stranded-source] ❌ the schedules operation ${OP} took off ${SOURCE} were not restored for uid=${UID} slug=${SLUG}: ${reason}; the source is restored without them`,
    );
    expect(strandedSourceRestoreOutcome(restored)).toEqual({
      outcome: "partial",
      partialOutcome: { summary: `${SLUG} serves again on ${SOURCE}; its schedules were not restored`, details: { schedulesRestored: false, sourceDraining: false, newMoveEpoch: null } },
    });
  });

  it("are reported as not restored when the gateway's answer to their restore is lost", async () => {
    const h = harness(stranded(), async () => undefined, async () => "outcome-unknown");

    const restored = await h.restore();

    expect(restored).toMatchObject({ state: "serving", schedulesRestored: false });
    expect(h.log).toHaveBeenCalledWith(expect.stringContaining("the gateway's answer to the restore was lost"));
  });

  it("are not touched when the ingress does not resume", async () => {
    const h = harness(stranded(), async () => { throw new MigrationTransportError("/resume/shared-a transport failed: connect ECONNREFUSED"); });

    await expect(h.restore()).rejects.toBeInstanceOf(StrandedSourceResumeFailed);

    expect(h.restoreSourceSchedules).not.toHaveBeenCalled();
  });
});

describe("the calls the repair makes to the source gateway", () => {
  const RECORDS = [{ sourceJobId: "job-1", agentId: `${SLUG}-main`, job: { name: "daily digest" } }];
  const transfer = (fields: Row = {}): Row => ({
    migrationId: `mig-${OP}`, slug: SLUG, sourceGatewayId: SOURCE, targetGatewayId: TARGET, records: RECORDS, skipped: [], snapshotAt: 1_400, ...fields,
  });

  type Listed = Array<{ cwd: string; path: string }>;
  const KEY: Listed = [{ cwd: "/home/node/.octogee", path: `customer-keys/${SLUG}` }];
  const HOME: Listed = [{ cwd: "/home/node/.openclaw", path: `agents/octogee-${SLUG}-coach` }, { cwd: "/home/node/.octogee", path: `customers/${SLUG}` }];

  function gateway(
    records: Records,
    restore: () => Promise<unknown> = async () => ({ created: 1, existing: 0, failed: [] }),
    listed: { keys?: Listed; pre?: Listed } = {},
    unmounted = false,
  ) {
    const resume = vi.fn(async () => undefined);
    const schedules = vi.fn(restore);
    const listExportPaths = vi.fn(async ({ mode }: { mode: "keys" | "pre" | "final" }) => (mode === "keys" ? listed.keys : listed.pre) ?? []);
    const abortImport = vi.fn(async () => undefined);
    const unmount = vi.fn(async () => ({ migrationId: `mig-${OP}`, slug: SLUG, unmounted }));
    const clientFor = vi.fn(async () => ({ resume, schedules, listExportPaths, abortImport, unmount }) as unknown as MigrationClient);
    const log = vi.fn();
    const calls = strandedSourceGatewayCalls({
      store: createDocumentFixtureStore(records), clientFor, migrationIdFor: (operationId) => `mig-${operationId}`, log, now: () => 5_000,
    });
    const restoreSchedules = () => calls.restoreSourceSchedules({ uid: UID, operationId: OP, gatewayId: SOURCE, slug: SLUG, attemptStartedAt: 1_000 });
    const settleWithoutHome = () => calls.settleSchedulesWithoutHome({ uid: UID, operationId: OP, gatewayId: SOURCE, slug: SLUG, attemptStartedAt: 1_000 });
    return { calls, resume, schedules, listExportPaths, abortImport, unmount, clientFor, log, restoreSchedules, settleWithoutHome };
  }

  it("resume the ingress under the failed move's migration id", async () => {
    const g = gateway(stranded());

    await g.calls.resumeSourceIngress({ operationId: OP, gatewayId: SOURCE, slug: SLUG });

    expect(g.clientFor.mock.calls).toEqual([[SOURCE]]);
    expect(g.resume.mock.calls).toEqual([[{ migrationId: `mig-${OP}`, gatewayId: SOURCE, slug: SLUG }]]);
  });

  it("answer none without calling the gateway when the move stored no schedule transfer", async () => {
    const g = gateway(stranded());

    await expect(g.restoreSchedules()).resolves.toBe("none");

    expect(g.clientFor).not.toHaveBeenCalled();
  });

  it("restore an unrestored transfer on the source and record it restored", async () => {
    const records = stranded();
    records.set(TRANSFER, transfer());
    const g = gateway(records);

    await expect(g.restoreSchedules()).resolves.toBe(true);

    expect(g.schedules.mock.calls).toEqual([[{ migrationId: `mig-${OP}`, slug: SLUG, gatewayId: SOURCE, op: "restore", records: RECORDS }]]);
    expect(records.get(TRANSFER)).toMatchObject({ restoredTo: SOURCE, restoredAt: 5_000, restoreAttemptedTo: SOURCE, restoreFailures: [] });
  });

  it("answer none, for restore and settle alike, when the transfer was snapshotted and restored before the latest attempt started", async () => {
    const records = stranded();
    records.set(TRANSFER, transfer({ snapshotAt: 400, restoreAttemptedTo: SOURCE, restoreAttemptedAt: 900, restoreFailures: [], restoredTo: SOURCE, restoredAt: 900 }));
    const g = gateway(records);

    await expect(g.restoreSchedules()).resolves.toBe("none");
    await expect(g.settleWithoutHome()).resolves.toBe("none");

    expect(g.clientFor).not.toHaveBeenCalled();
  });

  it("answer true for a transfer an earlier attempt snapshotted that was restored after the latest attempt started", async () => {
    const records = stranded();
    records.set(TRANSFER, transfer({ snapshotAt: 400, restoreAttemptedTo: SOURCE, restoreAttemptedAt: 1_500, restoreFailures: [], restoredTo: SOURCE, restoredAt: 1_500 }));
    const g = gateway(records);

    await expect(g.restoreSchedules()).resolves.toBe(true);
    await expect(g.settleWithoutHome()).resolves.toBe(true);

    expect(g.clientFor).not.toHaveBeenCalled();
  });

  it("report the latest attempt's failed snapshot as unknown, not an earlier attempt's restore of the same transfer", async () => {
    const records = stranded();
    patch(records, OPERATION, {
      attempts: 2,
      steps: steps([...QUIESCED.slice(0, 3), ["quiesce-source", "failed"], ...ROLLBACK_LEFT_SOURCE_CLOSED]),
      attemptHistory: [
        { attempt: 1, startedAt: 400, steps: steps([...QUIESCED, ["flush-source", "failed"], ["rollback:unmount-target", "done"], ["rollback:resume-ingress", "done"]]) },
      ],
    });
    records.set(TRANSFER, transfer({ snapshotAt: 450, restoreAttemptedTo: SOURCE, restoreAttemptedAt: 900, restoreFailures: [], restoredTo: SOURCE, restoredAt: 900 }));
    const g = gateway(records, undefined, { keys: KEY, pre: HOME });
    const store = createDocumentFixtureStore(records, { serializeTransactions: true });

    const restored = await restoreStrandedSourceServing({ ...g.calls, store, log: g.log, now: () => new Date(NOW) }, await readStrandedSource(store, UID, NOW));

    expect(restored).toMatchObject({ state: "serving", schedulesRestored: "unknown" });
    expect(g.schedules).not.toHaveBeenCalled();
  });

  it("answer true without calling the gateway when the rollback already restored the transfer", async () => {
    const records = stranded();
    records.set(TRANSFER, transfer({ restoreAttemptedTo: SOURCE, restoreAttemptedAt: 1_900, restoreFailures: [], restoredTo: SOURCE, restoredAt: 1_900 }));
    const g = gateway(records);

    await expect(g.restoreSchedules()).resolves.toBe(true);

    expect(g.clientFor).not.toHaveBeenCalled();
  });

  it.each<[string, () => Promise<unknown>, string]>([
    ["the gateway fails the restore call", async () => { throw new MigrationRpcError("/schedules/shared-a failed: 500 scheduler down", { status: 500 }); }, "500 scheduler down"],
    ["the gateway restores only some schedules", async () => ({
      created: 0, existing: 0, failed: [{ name: "daily digest", agentId: `${SLUG}-main`, sourceJobId: "job-1", error: "agent not loaded", retryable: true }],
    }), "agent not loaded"],
  ])("answer false and leave the transfer unrestored when %s", async (_name, restore, error) => {
    const records = stranded();
    records.set(TRANSFER, transfer());
    const g = gateway(records, restore);

    await expect(g.restoreSchedules()).resolves.toBe(false);

    const stored = records.get(TRANSFER)!;
    expect(stored.restoredTo).toBeUndefined();
    expect(stored).toMatchObject({ restoreAttemptedTo: SOURCE, restoreFailures: [expect.objectContaining({ name: "daily digest", error: expect.stringContaining(error) })] });
  });
  it.each<[string, { keys?: Listed; pre?: Listed }, string]>([
    ["its key and its home", { keys: KEY, pre: HOME }, "present"],
    ["nothing", {}, "absent"],
    ["its home without its key", { pre: HOME }, "partial"],
    ["its key without its home", { keys: KEY }, "partial"],
  ])("read the source home as the gateway lists it when it holds %s", async (_name, listed, home) => {
    const g = gateway(stranded(), undefined, listed);

    await expect(g.calls.readSourceHome({ operationId: OP, gatewayId: SOURCE, slug: SLUG })).resolves.toBe(home);

    expect(g.clientFor.mock.calls).toEqual([[SOURCE]]);
    expect(g.listExportPaths.mock.calls).toEqual([
      [{ migrationId: `mig-${OP}`, gatewayId: SOURCE, slug: SLUG, mode: "keys" }],
      [{ migrationId: `mig-${OP}`, gatewayId: SOURCE, slug: SLUG, mode: "pre" }],
    ]);
  });

  it.each([false, true])("discard the target copy by aborting every import mode, then unmounting (still mounted=%s)", async (mounted) => {
    const g = gateway(stranded(), undefined, {}, mounted);

    await expect(g.calls.discardTargetCopy({ operationId: OP, gatewayId: TARGET, slug: SLUG })).resolves.toEqual({ wasMounted: mounted });

    expect(g.clientFor.mock.calls).toEqual([[TARGET]]);
    expect(g.abortImport.mock.calls).toEqual(["keys", "pre", "final"].map((mode) => [{ migrationId: `mig-${OP}`, gatewayId: TARGET, slug: SLUG, mode }]));
    expect(g.unmount.mock.calls).toEqual([[{ migrationId: `mig-${OP}`, gatewayId: TARGET, slug: SLUG }]]);
    expect(g.unmount.mock.invocationCallOrder[0]).toBeGreaterThan(g.abortImport.mock.invocationCallOrder[2]);
  });

  it("answer outcome-unknown, and leave the transfer unrestored, when the gateway's answer to the restore is lost", async () => {
    const records = stranded();
    records.set(TRANSFER, transfer());
    const g = gateway(records, async () => { throw new MigrationTransportError("/schedules/shared-a timed out after 60000ms"); });

    await expect(g.restoreSchedules()).resolves.toBe("outcome-unknown");

    expect(records.get(TRANSFER)!.restoredTo).toBeUndefined();
  });

  it("record an empty transfer restored to the homeless source without calling the gateway", async () => {
    const records = stranded();
    records.set(TRANSFER, transfer({ records: [] }));
    const g = gateway(records);

    await expect(g.settleWithoutHome()).resolves.toBe(true);

    expect(g.clientFor).not.toHaveBeenCalled();
    expect(records.get(TRANSFER)).toMatchObject({ restoredTo: SOURCE, restoredAt: 5_000, restoreAttemptedTo: SOURCE, restoreFailures: [] });
  });

  it("leave a transfer that holds schedules unrestored when the source has no home for them", async () => {
    const records = stranded();
    records.set(TRANSFER, transfer());
    const g = gateway(records);

    await expect(g.settleWithoutHome()).resolves.toBe(false);

    expect(g.clientFor).not.toHaveBeenCalled();
    expect(records.get(TRANSFER)!.restoredTo).toBeUndefined();
    expect(g.log).toHaveBeenCalledWith(expect.stringContaining(`1 schedules of ${SLUG} held by mig-${OP} stay unrestored`));
  });

  it.each<[string, Row | null, ScheduleTransferRestored]>([
    ["stored no transfer", null, "none"],
    ["already restored the transfer", { restoredTo: SOURCE, restoredAt: 1_900 }, true],
  ])("settle without the gateway when the move %s", async (_name, fields, settled) => {
    const records = stranded();
    if (fields !== null) records.set(TRANSFER, transfer(fields));
    const g = gateway(records);

    await expect(g.settleWithoutHome()).resolves.toBe(settled);

    expect(g.clientFor).not.toHaveBeenCalled();
  });
});

describe("a source restored on a shared gateway that is draining", () => {
  const STORES = `users/${UID}/agentStores`;
  const bound = { gatewayId: SOURCE, assignmentEpoch: 3, observedAt: 1_200 };

  function drainingShared(): Records {
    const records = stranded();
    patch(records, ROOT, { desiredStatus: "draining", gatewayClass: "shared" });
    patch(records, USER, {
      workspaceCheckpoint: { ...bound, commits: { workspace: "abc" } },
      scheduleCheckpoint: { ...bound, snapshot: { agentIds: [`octogee-${SLUG}-coach`], jobs: [] } },
    });
    records.set(`${STORES}/octogee-${SLUG}-coach`, {
      agentId: `octogee-${SLUG}-coach`, storeId: "11111111-1111-4111-8111-111111111111", schema: "ada_coach",
      gatewayId: SOURCE, assignmentEpoch: 3, recordedAt: 1_100,
    });
    records.set(`${STORES}/octogee-${SLUG}-moved`, {
      agentId: `octogee-${SLUG}-moved`, storeId: "33333333-3333-4333-8333-333333333333", schema: "ada_moved",
      gatewayId: SOURCE, generation: 7, assignmentEpoch: 3, recordedAt: 1_150,
    });
    records.set(`${STORES}/octogee-${SLUG}-old`, {
      agentId: `octogee-${SLUG}-old`, storeId: "22222222-2222-4222-8222-222222222222", schema: "ada_old",
      gatewayId: SOURCE, assignmentEpoch: 2, recordedAt: 900,
    });
    return records;
  }

  it("serves the user at a new assignment epoch so a new move off the gateway gets a new operation", async () => {
    const records = drainingShared();
    const h = harness(records);

    const restored = await h.restore();

    expect(restored).toMatchObject({ state: "serving", sourceDraining: true, newMoveEpoch: 4 });
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving", epoch: 4, updatedByOperationId: OP });
    expect(strandedSourceRestoreOutcome(restored)).toEqual({
      outcome: "partial",
      partialOutcome: {
        summary: `${SLUG} serves again on ${SOURCE}; the gateway is draining, and a new move off it can be enqueued at assignment epoch 4`,
        details: { schedulesRestored: "none", sourceDraining: true, newMoveEpoch: 4 },
      },
    });
    expect(h.log).toHaveBeenCalledWith(
      `[stranded-source] ⚠ uid=${UID} slug=${SLUG} serves again on ${SOURCE}, which is draining; operation ${OP} stays failed, ` +
      `and the assignment advances to epoch 4 so placement can enqueue a new move off ${SOURCE}`,
    );
  });

  it("carries the checkpoints and agent stores bound to the old epoch to the new one, and leaves older ones alone", async () => {
    const records = drainingShared();

    await harness(records).restore();

    expect(records.get(USER)).toMatchObject({
      workspaceCheckpoint: { gatewayId: SOURCE, assignmentEpoch: 4, observedAt: 1_200, commits: { workspace: "abc" } },
      scheduleCheckpoint: { gatewayId: SOURCE, assignmentEpoch: 4, observedAt: 1_200 },
    });
    expect(records.get(`${STORES}/octogee-${SLUG}-coach`)).toMatchObject({ gatewayId: SOURCE, assignmentEpoch: 4, recordedAt: 1_100 });
    expect(records.get(`${STORES}/octogee-${SLUG}-moved`)).toMatchObject({ gatewayId: SOURCE, generation: 7, assignmentEpoch: 4 });
    expect(records.get(`${STORES}/octogee-${SLUG}-old`)).toMatchObject({ gatewayId: SOURCE, assignmentEpoch: 2 });
  });

  it("carries a provisioning activation lease bound to the old epoch so the new move's cutover still matches it", async () => {
    const records = drainingShared();
    const lease = { leaseId: "lease-1", generation: 2, status: "provisioning", sourceGatewayId: SOURCE, sourceAssignmentEpoch: 3,
      sizingKey: "xs", sizingTier: "xs", requestedAt: 1_000 };
    patchOpenclaw(records, { activationLease: lease });

    await harness(records).restore();

    expect(openclaw(records)).toMatchObject({ activationLease: { ...lease, sourceAssignmentEpoch: 4 } });
  });

  it("keeps the epoch when the gateway is running", async () => {
    const records = drainingShared();
    patch(records, ROOT, { desiredStatus: "running" });

    const restored = await harness(records).restore();

    expect(restored).toMatchObject({ sourceDraining: false, newMoveEpoch: null });
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving", epoch: 3 });
    expect(records.get(`${STORES}/octogee-${SLUG}-coach`)).toMatchObject({ assignmentEpoch: 3 });
  });
});

describe("a source restored on a gateway that is draining but not shared", () => {
  it("keeps the epoch, reports the drain and warns that an operator must move the user", async () => {
    const records = stranded();
    patch(records, ROOT, { desiredStatus: "draining" });
    const h = harness(records);

    const restored = await h.restore();

    expect(restored).toMatchObject({ state: "serving", sourceDraining: true });
    expect(strandedSourceRestoreOutcome(restored)).toEqual({
      outcome: "partial",
      partialOutcome: {
        summary: `${SLUG} serves again on ${SOURCE}; the gateway is draining and the user needs an operator move`,
        details: { schedulesRestored: "none", sourceDraining: true, newMoveEpoch: null },
      },
    });
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving", epoch: 3 });
    expect(h.log).toHaveBeenCalledWith(
      `[stranded-source] ⚠ uid=${UID} slug=${SLUG} serves again on ${SOURCE}, which is draining; ` +
      `operation ${OP} stays failed, so the user needs an operator move off ${SOURCE}`,
    );
  });

  it("does not warn on a gateway that is running", async () => {
    const h = harness(stranded());

    await h.restore();

    expect(h.log).not.toHaveBeenCalledWith(expect.stringContaining("draining"));
  });
});

describe("a move whose rollback did not confirm its target unmounted", () => {
  const TARGET_RUNTIME = `glmGateways/${TARGET}`;
  const heartbeat = (fields: Row = {}): Row => ({
    docKind: "runtime", gatewayId: TARGET, release: 1, lifecycle: "serving",
    heartbeat: { status: "ready", lastHeartbeatAt: 4_000, mountedCustomers: ["bo"], migratingIn: [], ...fields },
  });

  function unmountUnconfirmed(): Records {
    const records = stranded();
    patch(records, OPERATION, { steps: steps(FLUSH_FAILED_UNMOUNT_FAILED) });
    records.set(TARGET_RUNTIME, heartbeat());
    return records;
  }

  it("confirms the target unmounted before it resumes the source, then serves the user again", async () => {
    const records = unmountUnconfirmed();
    const before = records.get(OPERATION);
    const order: string[] = [];
    const h = harness(records, async () => { order.push("resume"); }, async () => "none", async () => "present", async () => {
      order.push("confirm unmount");
      return { wasMounted: false };
    });

    await h.restore();

    expect(order).toEqual(["confirm unmount", "resume"]);
    expect(h.discardTargetCopy.mock.calls).toEqual([[{ operationId: OP, gatewayId: TARGET, slug: SLUG }]]);
    expect(h.readSourceHome).not.toHaveBeenCalled();
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving", epoch: 3, updatedByOperationId: OP });
    expect(records.get(OPERATION)).toEqual(before);
    expect(h.log).toHaveBeenCalledWith(expect.stringContaining(`${TARGET} no longer serves ${SLUG}`));
  });

  it("starts from the steps the runner records when the target unmount of its rollback fails", () => {
    expect(FLUSH_FAILED_UNMOUNT_FAILED).toEqual([...QUIESCED, ["flush-source", "failed"], ["rollback:unmount-target", "failed"]]);
    expect(QUIESCE_FAILED_UNMOUNT_FAILED).toEqual([...QUIESCED.slice(0, 3), ["quiesce-source", "failed"], ["rollback:unmount-target", "failed"]]);
  });

  it("also confirms the target and restores the source when the quiesce itself failed", async () => {
    const records = unmountUnconfirmed();
    patch(records, OPERATION, { steps: steps(QUIESCE_FAILED_UNMOUNT_FAILED) });
    const h = harness(records);

    await h.restore();

    expect(h.discardTargetCopy).toHaveBeenCalledTimes(1);
    expect(h.resumeSourceIngress).toHaveBeenCalledTimes(1);
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving" });
  });

  it("serves the user again when the confirmation itself unmounted the target", async () => {
    const records = unmountUnconfirmed();
    const h = harness(records, async () => undefined, async () => "none", async () => "present", async () => ({ wasMounted: true }));

    await h.restore();

    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving" });
  });

  it.each<[string, Row, string, string]>([
    ["still reports the user mounted", { mountedCustomers: ["bo", SLUG] }, "fleet-state-changed", `${TARGET} reports ${SLUG} mounted`],
    ["still reports the user migrating in", { migratingIn: [SLUG] }, "fleet-state-changed", `${TARGET} reports ${SLUG} mounted`],
    ["last reported before the window that proves what it mounts", { lastHeartbeatAt: NOW - 3 * 60_000 - 1 }, "rollback-not-proven",
      `no current heartbeat from ${TARGET}`],
  ])("refuses and changes nothing when the target %s after the confirmation", async (_name, reported, reasonCode, message) => {
    const records = unmountUnconfirmed();
    records.set(TARGET_RUNTIME, heartbeat(reported));
    const before = snapshot(records);
    const h = harness(records);

    const refused = await refusal(h.restore());

    expect(refused).toMatchObject({ reasonCode });
    expect(refused.message).toContain(`target unmount of operation ${OP} is not confirmed`);
    expect(refused.message).toContain(message);
    expect(h.discardTargetCopy).toHaveBeenCalledTimes(1);
    expect(h.resumeSourceIngress).not.toHaveBeenCalled();
    expect(h.restoreSourceSchedules).not.toHaveBeenCalled();
    expect(snapshot(records)).toBe(before);
  });

  it("refuses and changes nothing when the target has no runtime record", async () => {
    const records = unmountUnconfirmed();
    records.delete(TARGET_RUNTIME);
    const before = snapshot(records);
    const h = harness(records);

    const refused = await refusal(h.restore());

    expect(refused).toMatchObject({ reasonCode: "rollback-not-proven" });
    expect(refused.message).toContain(`no current heartbeat from ${TARGET}`);
    expect(h.resumeSourceIngress).not.toHaveBeenCalled();
    expect(snapshot(records)).toBe(before);
  });

  it.each<[string, Error, boolean]>([
    ["cannot be reached", new MigrationTransportError(`/unmount/${TARGET} transport failed: connect ECONNREFUSED`), false],
    ["answers the unmount with an error", new MigrationRpcError(`/unmount/${TARGET} failed: 409 migration import is still in progress`, { status: 409 }), true],
  ])("changes nothing and reports the failure when the target %s", async (_name, cause, gatewayAnswered) => {
    const records = unmountUnconfirmed();
    const before = snapshot(records);
    const h = harness(records, async () => undefined, async () => "none", async () => "present", async () => { throw cause; });

    const error = await h.restore().then(() => null, (caught: unknown) => caught);

    expect(error).toBeInstanceOf(StrandedSourceGatewayCallFailed);
    expect(error).toMatchObject({ gatewayId: TARGET, operationId: OP, gatewayAnswered, code: "target-discard-failed" });
    expect(h.resumeSourceIngress).not.toHaveBeenCalled();
    expect(snapshot(records)).toBe(before);
  });

  it("repeats the confirmation until the target's heartbeat stops listing the user, then restores the source once", async () => {
    const records = unmountUnconfirmed();
    records.set(TARGET_RUNTIME, heartbeat({ mountedCustomers: ["bo", SLUG] }));
    const answers = [{ wasMounted: true }, { wasMounted: false }];
    const h = harness(records, async () => undefined, async () => "none", async () => "present", async () => answers.shift()!);

    const refused = await refusal(h.restore());
    expect(refused).toMatchObject({ reasonCode: "fleet-state-changed" });
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "quiescing" });

    records.set(TARGET_RUNTIME, heartbeat({ lastHeartbeatAt: 4_900 }));
    await h.restore();
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving" });

    const repeat = await refusal(h.restore());
    expect(repeat).toMatchObject({ reasonCode: "source-not-stranded" });
    expect(h.discardTargetCopy.mock.calls).toEqual([
      [{ operationId: OP, gatewayId: TARGET, slug: SLUG }],
      [{ operationId: OP, gatewayId: TARGET, slug: SLUG }],
    ]);
    expect(h.resumeSourceIngress).toHaveBeenCalledTimes(1);
  });
});

describe("a resume the source gateway does not complete", () => {
  it.each<[string, Error, boolean]>([
    ["answers with an error", new MigrationRpcError("/resume/shared-a failed: 500 resume failed", { status: 500 }), true],
    ["cannot be reached", new MigrationTransportError("/resume/shared-a transport failed: connect ECONNREFUSED"), false],
  ])("changes nothing and reports the failure when the gateway %s", async (_name, cause, gatewayAnswered) => {
    const records = stranded();
    const before = snapshot(records);
    const h = harness(records, async () => { throw cause; });

    const error = await h.restore().then(() => null, (caught: unknown) => caught);

    expect(error).toBeInstanceOf(StrandedSourceResumeFailed);
    expect(error).toMatchObject({ gatewayId: SOURCE, operationId: OP, gatewayAnswered, cause });
    expect((error as Error).message).toContain(cause.message);
    expect(h.resumeSourceIngress).toHaveBeenCalledTimes(1);
    expect(snapshot(records)).toBe(before);
    expect(h.log).toHaveBeenCalledWith(expect.stringContaining(`source ingress on ${SOURCE} not resumed`));
  });
});

describe("a change between the check and the write", () => {
  it("refuses when the owning move was re-armed while the ingress resumed", async () => {
    const records = stranded();
    const h = harness(records, async () => patch(records, OPERATION, { status: "pending", startedAt: null, completedAt: null }));

    const refused = await refusal(h.restore());

    expect(refused.reasonCode).toBe("migration-in-flight");
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "quiescing", updatedAt: 1_500 });
    expect(openclaw(records).migration).toMatchObject({ operationId: OP });
    expect(h.log).toHaveBeenCalledWith(expect.stringContaining("resumed but the assignment was not restored"));
  });

  it("refuses when the assignment was rewritten while the ingress resumed", async () => {
    const records = stranded();
    const h = harness(records, async () => patch(records, ASSIGNMENT, { updatedAt: 1_600 }));

    const refused = await refusal(h.restore());

    expect(refused.reasonCode).toBe("fleet-state-changed");
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "quiescing", updatedAt: 1_600 });
    expect(openclaw(records).migration).toMatchObject({ operationId: OP });
  });
});

describe("the next move of a user whose source was stranded", () => {
  const next = "op-move-2";
  const startNextMove = (records: Records) => {
    records.set(`${GLM_OPERATIONS_COLLECTION}/${next}`, move(next, { status: "running", startedAt: 6_000, completedAt: null, steps: [] }));
    return setWorkspaceMigrationPhase({ store: createDocumentFixtureStore(records), now: () => new Date(6_100) }, {
      uid: UID, sourceGatewayId: SOURCE, operationId: next, phase: "preparing",
    });
  };

  it("is refused while the failed move still holds the fence", async () => {
    await expect(startNextMove(stranded())).rejects.toThrow("workspace migration phase authority changed");
  });

  it("takes the fence after the source is restored", async () => {
    const records = stranded();
    await harness(records).restore();

    await expect(startNextMove(records)).resolves.toBeUndefined();
    expect(openclaw(records).migration).toMatchObject({ state: "preparing", phase: "preparing", operationId: next });
  });
});

describe("a move between shared gateways that failed at its final copy after the source flushed", () => {
  const TARGET_ROOT = `gateways/${TARGET}`;
  const TARGET_RUNTIME = `glmGateways/${TARGET}`;
  const TARGET_ASSIGNMENT = `gateways/${TARGET}/assignments/${UID}`;
  const FLUSHED: Step[] = [...QUIESCED, ["flush-source", "done"]];
  const FINAL_COPY_FAILED: Step[] = [...FLUSHED, ["final-sync-state", "failed"]];
  const FORWARD_RETRY: Step[] = [["keys-sync-state", "failed"]];
  const handoff = (fields: Row = {}): Row => ({
    schedulerHandoff: {
      migrationId: `mig-${OP}:scheduler:1:claim:1000`, uid: UID, slug: SLUG, fromGatewayId: SOURCE, toGatewayId: TARGET, scheduleTransfer: true,
      forwardRecovery: { schemaVersion: 1, phase: "source-flushed", sourceEpoch: 3 }, ...fields,
    },
    schedulerHandoffReleased: false,
  });

  function sharedGateways(records: Records): Records {
    patch(records, ROOT, { gatewayClass: "shared" });
    records.set(TARGET_ROOT, { gatewayId: TARGET, desiredRelease: 1, latestRelease: 1, desiredStatus: "running", gatewayClass: "shared" });
    records.set(TARGET_RUNTIME, {
      docKind: "runtime", gatewayId: TARGET, release: 1, lifecycle: "serving",
      heartbeat: { status: "ready", lastHeartbeatAt: 4_000, mountedCustomers: ["bo"], migratingIn: [] },
    });
    return records;
  }

  function failedAtFinalCopy(): Records {
    const records = sharedGateways(stranded());
    records.set(OPERATION, move(OP, {
      ...handoff(), steps: steps(FINAL_COPY_FAILED), attempts: 1,
      attemptHistory: [{ attempt: 1, startedAt: 1_000, steps: steps(FINAL_COPY_FAILED) }],
      error: `migration forward recovery pending: status 503: /finish-rsync-import/${TARGET}: 500 import failed`,
    }));
    return records;
  }

  function retryingWithoutSourceHome(): Records {
    const records = sharedGateways(stranded());
    const { rolledBack: _rolledBack, ...failed } = move(OP);
    records.set(OPERATION, {
      ...failed, ...handoff(), status: "pending", startedAt: null, completedAt: null, steps: [], attempts: 3, nextAttemptAt: 9_000,
      error: `attempt 3 failed (transient): migration forward recovery pending: status 503: /push-rsync-state/${SOURCE}: 404 no export paths`,
      attemptHistory: [
        { attempt: 1, startedAt: 1_000, steps: steps(FINAL_COPY_FAILED) },
        { attempt: 2, startedAt: 2_000, steps: steps(FORWARD_RETRY) },
        { attempt: 3, startedAt: 3_000, steps: steps(FORWARD_RETRY) },
      ],
    });
    return records;
  }

  it("ends a pending retry, discards the target's copy and lets the source mount the user from durable state when the source has no home for it", async () => {
    const records = retryingWithoutSourceHome();
    const order: string[] = [];
    const h = harness(records, async () => undefined, async () => "none", async () => {
      order.push(`home read while the move is ${String(records.get(OPERATION)!.status)}`);
      return "absent";
    }, async () => {
      order.push(`target discarded while the move is ${String(records.get(OPERATION)!.status)}`);
      return { wasMounted: false };
    });

    const restored = await h.restore();

    expect(order).toEqual(["home read while the move is pending", "target discarded while the move is failed"]);
    expect(h.discardTargetCopy.mock.calls).toEqual([[{ operationId: OP, gatewayId: TARGET, slug: SLUG }]]);
    expect(h.readSourceHome.mock.calls).toEqual([[{ operationId: OP, gatewayId: SOURCE, slug: SLUG }]]);
    expect(h.resumeSourceIngress).not.toHaveBeenCalled();
    expect(h.restoreSourceSchedules).not.toHaveBeenCalled();
    expect(h.settleSchedulesWithoutHome.mock.calls).toEqual([[{ uid: UID, operationId: OP, gatewayId: SOURCE, slug: SLUG, attemptStartedAt: 3_000 }]]);
    const ended = records.get(OPERATION)!;
    expect(ended).toMatchObject({ status: "failed", completedAt: NOW, rolledBack: false });
    expect(ended.nextAttemptAt).toBeUndefined();
    expect(ended.error).toContain("ended by restore-serving");
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving", epoch: 3, updatedByOperationId: OP, updatedAt: NOW });
    expect(openclaw(records).migration).toBeUndefined();
    expect(restored).toEqual({
      uid: UID, slug: SLUG, gatewayId: SOURCE, operationId: OP, targetGatewayId: TARGET, state: "serving",
      schedulesRestored: "none", sourceDraining: false, newMoveEpoch: null, sourceIngress: "remounts-from-durable-state", endedPendingMove: true,
    });
  });

  it("resumes the source's ingress under the failed move when the source still holds the user's home", async () => {
    const records = failedAtFinalCopy();
    const before = records.get(OPERATION);
    const order: string[] = [];
    const h = harness(
      records,
      async () => { order.push("resume"); },
      async () => { order.push("schedules"); return true; },
      async () => { order.push("home"); return "present"; },
      async () => { order.push("discard target"); return { wasMounted: false }; },
    );

    const restored = await h.restore();

    expect(order).toEqual(["home", "discard target", "resume", "schedules"]);
    expect(h.resumeSourceIngress.mock.calls).toEqual([[{ operationId: OP, gatewayId: SOURCE, slug: SLUG }]]);
    expect(h.restoreSourceSchedules.mock.calls).toEqual([[{ uid: UID, operationId: OP, gatewayId: SOURCE, slug: SLUG, attemptStartedAt: 1_000 }]]);
    expect(h.settleSchedulesWithoutHome).not.toHaveBeenCalled();
    expect(records.get(OPERATION)).toEqual(before);
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving", updatedByOperationId: OP });
    expect(openclaw(records).migration).toBeUndefined();
    expect(restored).toMatchObject({ state: "serving", schedulesRestored: true, sourceIngress: "resumed", endedPendingMove: false });
  });

  it("leaves the user quiescing under the ended move when the target copy cannot be discarded, so a repeat can finish it", async () => {
    const records = retryingWithoutSourceHome();
    const h = harness(records, async () => undefined, async () => "none", async () => "absent", async () => {
      throw new MigrationTransportError(`/unmount/${TARGET} transport failed: connect ECONNREFUSED`);
    });

    const error = await h.restore().then(() => null, (caught: unknown) => caught);

    expect(error).toBeInstanceOf(StrandedSourceGatewayCallFailed);
    expect(error).toMatchObject({ gatewayId: TARGET, operationId: OP, gatewayAnswered: false, code: "target-discard-failed" });
    expect(h.readSourceHome).toHaveBeenCalledTimes(1);
    expect(records.get(OPERATION)).toMatchObject({ status: "failed" });
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "quiescing" });

    const repeat = harness(records, async () => undefined, async () => "none", async () => "absent");
    await repeat.restore();
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving" });
  });

  it("refuses a source that holds part of the user's home before it ends the move or touches the target", async () => {
    const records = retryingWithoutSourceHome();
    const before = snapshot(records);
    const h = harness(records, async () => undefined, async () => "none", async () => "partial");

    const refused = await refusal(h.restore());

    expect(refused).toMatchObject({ reasonCode: "fleet-state-changed" });
    expect(refused.message).toContain("part of the home");
    expect(h.discardTargetCopy).not.toHaveBeenCalled();
    expect(h.resumeSourceIngress).not.toHaveBeenCalled();
    expect(h.settleSchedulesWithoutHome).not.toHaveBeenCalled();
    expect(snapshot(records)).toBe(before);
  });

  const refusals: Array<[string, () => Records, (records: Records) => void, string, string]> = [
    ["the target is not a shared gateway", failedAtFinalCopy, (r) => patch(r, TARGET_ROOT, { gatewayClass: "isolated" }), "rollback-not-proven", `${TARGET} is not a shared gateway`],
    ["the source is not a shared gateway", failedAtFinalCopy, (r) => patch(r, ROOT, { gatewayClass: "isolated" }), "rollback-not-proven", `${SOURCE} is not a shared gateway`],
    ["the target has no root", failedAtFinalCopy, (r) => { r.delete(TARGET_ROOT); }, "rollback-not-proven", `${TARGET} is not a shared gateway`],
    ["the target holds an assignment for the user", failedAtFinalCopy, (r) => r.set(TARGET_ASSIGNMENT, {
      uid: UID, slug: SLUG, gatewayId: TARGET, source: "migrate-user", state: "serving", epoch: 4, createdAt: 1_900, updatedAt: 1_900, updatedByOperationId: OP,
    }), "fleet-state-changed", `also holds an assignment on ${TARGET}`],
    ["the target reports the user mounted", failedAtFinalCopy, (r) => patch(r, TARGET_RUNTIME, {
      heartbeat: { status: "ready", lastHeartbeatAt: 4_000, mountedCustomers: ["bo", SLUG], migratingIn: [] },
    }), "fleet-state-changed", `${TARGET} reports ${SLUG} mounted`],
    ["the target reports the user migrating in", failedAtFinalCopy, (r) => patch(r, TARGET_RUNTIME, {
      heartbeat: { status: "ready", lastHeartbeatAt: 4_000, mountedCustomers: ["bo"], migratingIn: [SLUG] },
    }), "fleet-state-changed", `${TARGET} reports ${SLUG} mounted`],
    ["the target's last heartbeat is too old to show what it mounts", failedAtFinalCopy, (r) => patch(r, TARGET_RUNTIME, {
      heartbeat: { status: "ready", lastHeartbeatAt: NOW - 3 * 60_000 - 1, mountedCustomers: ["bo"], migratingIn: [] },
    }), "rollback-not-proven", `no current heartbeat from ${TARGET}`],
    ["the target has no runtime record", failedAtFinalCopy, (r) => { r.delete(TARGET_RUNTIME); }, "rollback-not-proven", `no current heartbeat from ${TARGET}`],
    ["the move is running", retryingWithoutSourceHome, (r) => patch(r, OPERATION, { status: "running", startedAt: 4_000 }), "migration-in-flight", `${OP} is running`],
    ["the pending move has been claimed", retryingWithoutSourceHome, (r) => patch(r, OPERATION, { startedAt: 4_000 }), "migration-in-flight", `${OP} is pending`],
    ["the checkpoint names another source epoch", failedAtFinalCopy, (r) => patch(r, OPERATION, handoff({
      forwardRecovery: { schemaVersion: 1, phase: "source-flushed", sourceEpoch: 2 },
    })), "rollback-not-proven", "forward recovery checkpoint"],
    ["the checkpoint carries a held return repair", failedAtFinalCopy, (r) => patch(r, OPERATION, handoff({
      forwardRecovery: { schemaVersion: 1, phase: "source-flushed", sourceEpoch: 3, sharedTargetImportHold: { gatewayId: TARGET, maintenanceAttemptId: "m-1" } },
    })), "rollback-not-proven", "forward recovery checkpoint"],
    ["the scheduler handoff names another target", failedAtFinalCopy, (r) => patch(r, OPERATION, handoff({ toGatewayId: "shared-c" })), "rollback-not-proven", "forward recovery checkpoint"],
    ["the scheduler handoff was released to the target", failedAtFinalCopy, (r) => patch(r, OPERATION, { schedulerHandoffReleased: true }), "rollback-not-proven", "forward recovery checkpoint"],
    ["the final copy completed", failedAtFinalCopy, (r) => {
      const shape = steps([...FLUSHED, ["final-sync-state", "done"], ["verify-target", "failed"]]);
      patch(r, OPERATION, { steps: shape, attemptHistory: [{ attempt: 1, startedAt: 1_000, steps: shape }] });
    }, "rollback-not-proven", "final copy"],
    ["the cutover committed", failedAtFinalCopy, (r) => patch(r, OPERATION, { cutoverCommittedAt: 1_900 }), "rollback-not-proven", "committed its cutover"],
    ["the flush never finished", failedAtFinalCopy, (r) => {
      const shape = steps([...QUIESCED, ["flush-source", "failed"], ["final-sync-state", "failed"]]);
      patch(r, OPERATION, { steps: shape, attemptHistory: [{ attempt: 1, startedAt: 1_000, steps: shape }] });
    }, "rollback-not-proven", "final copy"],
    ["a retry after the final copy got past the key sync", retryingWithoutSourceHome, (r) => patch(r, OPERATION, { attemptHistory: [
      { attempt: 1, startedAt: 1_000, steps: steps(FINAL_COPY_FAILED) },
      { attempt: 2, startedAt: 2_000, steps: steps([["keys-sync-state", "done"], ["cutover-firestore", "failed"]]) },
    ] }), "rollback-not-proven", "final copy"],
    ["the final copy was tried twice", retryingWithoutSourceHome, (r) => patch(r, OPERATION, { attemptHistory: [
      { attempt: 1, startedAt: 1_000, steps: steps(FINAL_COPY_FAILED) },
      { attempt: 2, startedAt: 2_000, steps: steps(FINAL_COPY_FAILED) },
    ] }), "rollback-not-proven", "final copy"],
  ];

  it.each(refusals)("refuses and changes nothing when %s", async (_name, shape, violate, reasonCode, message) => {
    const records = shape();
    violate(records);
    const before = snapshot(records);
    const h = harness(records);

    const refused = await refusal(h.restore());

    expect(refused).toMatchObject({ reasonCode });
    expect(refused.message).toContain(message);
    expect(h.discardTargetCopy).not.toHaveBeenCalled();
    expect(h.readSourceHome).not.toHaveBeenCalled();
    expect(h.resumeSourceIngress).not.toHaveBeenCalled();
    expect(snapshot(records)).toBe(before);
  });

  it("refuses a pending move whose recorded steps show the older rollback shape", async () => {
    const records = sharedGateways(stranded());
    patch(records, OPERATION, { status: "pending", startedAt: null, completedAt: null });

    const refused = await refusal(harness(records).restore());

    expect(refused).toMatchObject({ reasonCode: "migration-in-flight" });
  });
});

describe("the schedule restore of a failed move whose source serves again", () => {
  const RECORDS = [{ sourceJobId: "job-1", agentId: `${SLUG}-main`, job: { name: "daily digest" } }];
  const FAILURE = { name: "daily digest", agentId: `${SLUG}-main`, sourceJobId: "job-1", error: "scheduler answered 503" };
  const INCOMPLETE: Row = { restoreAttemptedTo: SOURCE, restoreAttemptedAt: 4_000, restoreFailures: [FAILURE] };

  async function servingAfterRestore(transfer: Row | null): Promise<Records> {
    const records = stranded();
    if (transfer !== null) {
      records.set(TRANSFER, {
        migrationId: `mig-${OP}`, slug: SLUG, sourceGatewayId: SOURCE, targetGatewayId: TARGET, records: RECORDS, skipped: [], snapshotAt: 1_400, ...transfer,
      });
    }
    await harness(records, async () => undefined, async () => false).restore();
    return records;
  }

  const AUDIT = "audit-retry-1";
  const RETRY_NOW = 6_000;

  function retrier(records: Records, restore: () => Promise<unknown> = async () => ({ created: 1, existing: 0, failed: [] }), now = RETRY_NOW) {
    const schedules = vi.fn(restore);
    const clientFor = vi.fn(async () => ({ schedules }) as unknown as MigrationClient);
    const log = vi.fn();
    const store = createDocumentFixtureStore(records, { serializeTransactions: true });
    const calls = strandedSourceGatewayCalls({ store, clientFor, migrationIdFor: (operationId) => `mig-${operationId}`, log, now: () => 6_000 });
    const deps = { store, restoreSourceSchedules: vi.fn(calls.restoreSourceSchedules), log, now: () => now };
    return {
      store, schedules, clientFor, deps, log,
      read: () => readScheduleRecovery(store, UID),
      retry: async () => retryScheduleRestore(deps, await readScheduleRestoreRetry(store, UID), AUDIT),
      release: (expectedAuditId: string) => releaseScheduleRestoreRetryFence({ store, log }, UID, expectedAuditId),
    };
  }

  const retryFence = (fields: Row = {}): Row => ({
    kind: "schedule-restore-retry", auditId: AUDIT, uid: UID, gatewayId: SOURCE, failedMoveId: OP, takenAt: RETRY_NOW,
    outcome: "pending", ...fields,
  });

  it("is reported unresolved after an incomplete restore, with the failures its last attempt recorded", async () => {
    const r = retrier(await servingAfterRestore(INCOMPLETE));

    await expect(r.read()).resolves.toEqual({
      uid: UID, slug: SLUG, gatewayId: SOURCE, epoch: 3, failedMoveId: OP, migrationId: `mig-${OP}`, attemptStartedAt: 1_000,
      transfer: "unresolved", schedules: 1, restoreAttemptedAt: 4_000, restoreFailures: [FAILURE], retryFence: null,
    });
    expect(r.clientFor).not.toHaveBeenCalled();
  });

  it("is retried on the serving source after an incomplete restore and recorded restored", async () => {
    const records = await servingAfterRestore(INCOMPLETE);
    const r = retrier(records);

    const retried = await r.retry();

    expect(retried).toEqual({ uid: UID, slug: SLUG, gatewayId: SOURCE, failedMoveId: OP, schedulesRestored: true, alreadyRestored: false, fence: "released" });
    expect(r.schedules.mock.calls).toEqual([[{ migrationId: `mig-${OP}`, slug: SLUG, gatewayId: SOURCE, op: "restore", records: RECORDS }]]);
    expect(records.get(TRANSFER)).toMatchObject({ restoredTo: SOURCE, restoredAt: 6_000, restoreFailures: [] });
    expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving", updatedByOperationId: OP });
    await expect(r.read()).resolves.toMatchObject({ transfer: "restored", restoreFailures: [] });
    expect(scheduleRestoreRetryOutcome(retried)).toEqual({ outcome: "completed" });
  });

  it("answers a repeat from the recorded restore without calling the gateway again", async () => {
    const r = retrier(await servingAfterRestore(INCOMPLETE));
    await r.retry();

    const repeated = await r.retry();

    expect(repeated).toEqual({ uid: UID, slug: SLUG, gatewayId: SOURCE, failedMoveId: OP, schedulesRestored: true, alreadyRestored: true, fence: "none" });
    expect(r.schedules).toHaveBeenCalledTimes(1);
    expect(r.deps.restoreSourceSchedules).toHaveBeenCalledTimes(1);
  });

  it("stays unresolved and is reported partial when the gateway fails the retry too", async () => {
    const records = await servingAfterRestore(INCOMPLETE);
    const r = retrier(records, async () => { throw new MigrationRpcError("/schedules/shared-a failed: 503 scheduler down", { status: 503 }); });

    const retried = await r.retry();

    expect(retried).toMatchObject({ schedulesRestored: false, alreadyRestored: false, fence: "released" });
    expect(records.get(TRANSFER)!.restoredTo).toBeUndefined();
    await expect(r.read()).resolves.toMatchObject({ transfer: "unresolved", restoreAttemptedAt: 6_000 });
    expect(r.log).toHaveBeenCalledWith(
      `[stranded-source] ❌ the schedules operation ${OP} took off ${SOURCE} are still not restored for uid=${UID} slug=${SLUG}: the gateway did not restore every schedule`,
    );
    expect(scheduleRestoreRetryOutcome(retried)).toEqual({
      outcome: "partial",
      partialOutcome: { summary: `the schedules operation ${OP} took off ${SOURCE} are still not restored for ${SLUG}`, details: { schedulesRestored: false } },
    });
  });

  it("is reported as none when the move stored no schedule snapshot, and a retry is refused without calling the gateway", async () => {
    const r = retrier(await servingAfterRestore(null));

    await expect(r.read()).resolves.toMatchObject({ transfer: "none", schedules: 0, restoreAttemptedAt: null, restoreFailures: [] });
    const refused = await refusal(r.retry());

    expect(refused.reasonCode).toBe("schedule-transfer-missing");
    expect(refused.message).toBe(`operation ${OP} stored no schedule transfer for its latest attempt; there is nothing to restore on ${SOURCE}`);
    expect(r.clientFor).not.toHaveBeenCalled();
  });

  it("treats a transfer restored before the latest attempt started as no snapshot of that attempt", async () => {
    const r = retrier(await servingAfterRestore({ snapshotAt: 400, restoredTo: SOURCE, restoredAt: 900 }));

    await expect(r.read()).resolves.toMatchObject({ transfer: "none" });
  });

  it.each<[string, (records: Records) => void, string]>([
    ["the user is still stranded", (r) => patch(r, ASSIGNMENT, { state: "quiescing" }), "fleet-state-changed"],
    ["another operation rewrote the serving assignment", (r) => patch(r, ASSIGNMENT, { updatedByOperationId: "op-move-2" }), "fleet-state-changed"],
    ["the move is running again", (r) => patch(r, OPERATION, { status: "running", completedAt: null }), "migration-in-flight"],
    ["the move completed", (r) => patch(r, OPERATION, { status: "completed" }), "fleet-state-changed"],
    ["the user is assigned elsewhere", (r) => patchOpenclaw(r, { gatewayId: TARGET }), "fleet-state-changed"],
  ])("is neither inspected nor retried when %s", async (_name, violate, reasonCode) => {
    const records = await servingAfterRestore(INCOMPLETE);
    violate(records);
    const r = retrier(records);

    expect(await refusal(r.read())).toMatchObject({ reasonCode });
    expect(await refusal(r.retry())).toMatchObject({ reasonCode });
    expect(r.clientFor).not.toHaveBeenCalled();
  });

  it.each<[string, (records: Records) => void, string]>([
    ["the source gateway is paused", (r) => patch(r, ROOT, { desiredStatus: "paused" }), "source-gateway-paused"],
    ["the source gateway is retired", (r) => patch(r, ROOT, { desiredStatus: "retired" }), "source-gateway-retired"],
    ["the account is suspended", (r) => patch(r, USER, { accountLifecycle: { status: "suspended", suspendedAt: 5_500 } }), "account-not-active"],
    ["another move of the user is running", (r) => r.set(`${GLM_OPERATIONS_COLLECTION}/op-move-2`, move("op-move-2", { status: "running", completedAt: null })), "migration-in-flight"],
  ])("is inspected but not retried when %s", async (_name, violate, reasonCode) => {
    const records = await servingAfterRestore(INCOMPLETE);
    violate(records);
    const r = retrier(records);

    await expect(r.read()).resolves.toMatchObject({ transfer: "unresolved" });
    expect(await refusal(r.retry())).toMatchObject({ reasonCode });
    expect(r.clientFor).not.toHaveBeenCalled();
  });

  it("refuses a retry for a serving source that changed since the caller read it, without calling the gateway", async () => {
    const records = await servingAfterRestore(INCOMPLETE);
    const r = retrier(records);
    const expected = await readScheduleRestoreRetry(r.store, UID);
    patch(records, ASSIGNMENT, { epoch: 4 });

    const refused = await refusal(retryScheduleRestore(r.deps, expected, AUDIT));

    expect(refused.reasonCode).toBe("fleet-state-changed");
    expect(r.clientFor).not.toHaveBeenCalled();
  });

  describe("its fence", () => {
    const NEXT = "op-move-2";
    const startNextMove = (records: Records) => {
      records.set(`${GLM_OPERATIONS_COLLECTION}/${NEXT}`, move(NEXT, { status: "running", startedAt: 6_000, completedAt: null, steps: [] }));
      return setWorkspaceMigrationPhase({ store: createDocumentFixtureStore(records), now: () => new Date(6_100) }, {
        uid: UID, sourceGatewayId: SOURCE, operationId: NEXT, phase: "preparing",
      });
    };
    const quiesceSource = (records: Records) => markAssignmentState({ store: createDocumentFixtureStore(records), now: () => new Date(6_100) }, {
      gatewayId: SOURCE, uid: UID, state: "quiescing",
    });

    it("is the user's restore fence, held through the gateway call, so a move that starts meanwhile is refused", async () => {
      const records = await servingAfterRestore(INCOMPLETE);
      const during: Row = {};
      const r = retrier(records, async () => {
        during.fence = openclaw(records).restoreFence;
        during.phase = await startNextMove(records).then(() => "taken", (error: Error) => error.message);
        during.quiesce = await quiesceSource(records).then(() => "taken", (error: Error) => error.message);
        records.delete(`${GLM_OPERATIONS_COLLECTION}/${NEXT}`);
        return { created: 1, existing: 0, failed: [] };
      });

      await expect(r.retry()).resolves.toMatchObject({ schedulesRestored: true });

      expect(during).toEqual({
        fence: retryFence(), phase: "user restore outcome is unresolved", quiesce: "user restore outcome is unresolved",
      });
      expect(openclaw(records).restoreFence).toBeUndefined();
      expect(openclaw(records).migration).toBeUndefined();
      expect(records.get(ASSIGNMENT)).toMatchObject({ state: "serving", updatedByOperationId: OP });
    });

    it("is released after a gateway call that fails", async () => {
      const records = await servingAfterRestore(INCOMPLETE);
      const r = retrier(records, async () => { throw new MigrationRpcError("/schedules/shared-a failed: 503 scheduler down", { status: 503 }); });

      await expect(r.retry()).resolves.toMatchObject({ schedulesRestored: false });

      expect(openclaw(records).restoreFence).toBeUndefined();
      await expect(startNextMove(records)).resolves.toBeUndefined();
    });

    it("is released when the restore throws", async () => {
      const records = await servingAfterRestore(INCOMPLETE);
      const r = retrier(records);
      r.deps.restoreSourceSchedules.mockRejectedValueOnce(new Error("schedule transfer store unavailable"));

      await expect(r.retry()).resolves.toMatchObject({ schedulesRestored: false });

      expect(openclaw(records).restoreFence).toBeUndefined();
    });

    const RELEASE_HINT = `an operator must confirm the gateway finished restoring and release it with POST /users/${UID}/schedule-restore/release`;
    const lostAnswer = async () => { throw new MigrationTransportError("/schedules/shared-a timed out after 60000ms"); };

    it("is shown by the inspect answer while a retry holds it, with no expiry", async () => {
      const records = await servingAfterRestore(INCOMPLETE);
      patchOpenclaw(records, { restoreFence: retryFence() });

      await expect(retrier(records).read()).resolves.toMatchObject({ retryFence: { auditId: AUDIT, takenAt: RETRY_NOW, outcome: "pending" } });
    });

    it("stays held with no expiry when the gateway's answer is lost, and the retry reports the outcome unknown", async () => {
      const records = await servingAfterRestore(INCOMPLETE);
      const r = retrier(records, lostAnswer);

      const retried = await r.retry();

      expect(retried).toEqual({
        uid: UID, slug: SLUG, gatewayId: SOURCE, failedMoveId: OP, schedulesRestored: "unknown", alreadyRestored: false, fence: "held-outcome-unknown",
      });
      expect(openclaw(records).restoreFence).toEqual(retryFence({ outcome: "unknown" }));
      await expect(r.read()).resolves.toMatchObject({
        transfer: "unresolved", retryFence: { auditId: AUDIT, takenAt: RETRY_NOW, outcome: "unknown" },
      });
      await expect(startNextMove(records)).rejects.toThrow("user restore outcome is unresolved");
      expect(r.log).toHaveBeenCalledWith(expect.stringContaining(`keeps the restore fence of uid=${UID} until an operator releases it`));
      expect(scheduleRestoreRetryOutcome(retried)).toEqual({
        outcome: "partial",
        partialOutcome: {
          summary: `the gateway's answer to the schedule restore of operation ${OP} on ${SOURCE} was lost for ${SLUG}; ` +
            `the restore fence stays held until an operator releases it`,
          details: { schedulesRestored: "unknown", fence: "held-outcome-unknown" },
        },
      });
    });

    it.each([0, 365 * 24 * 60 * 60_000])("refuses a retry while a fence held with an unknown outcome stays, %i ms later", async (later) => {
      const records = await servingAfterRestore(INCOMPLETE);
      await retrier(records, lostAnswer).retry();
      const r = retrier(records, undefined, RETRY_NOW + later);

      const refused = await refusal(r.retry());

      expect(refused.reasonCode).toBe("fleet-state-changed");
      expect(refused.message).toBe(
        `schedule restore retry ${AUDIT} holds the restore fence of ${UID} since ${RETRY_NOW}, its outcome unknown; ${RELEASE_HINT}`,
      );
      expect(r.clientFor).not.toHaveBeenCalled();
    });

    it("refuses a retry while a fence a stopped retry left behind is held, and inspect shows it", async () => {
      const records = await servingAfterRestore(INCOMPLETE);
      patchOpenclaw(records, { restoreFence: retryFence({ auditId: "audit-crashed" }) });
      const r = retrier(records);

      await expect(r.read()).resolves.toMatchObject({ retryFence: { auditId: "audit-crashed", outcome: "pending" } });
      expect((await refusal(r.retry())).message).toContain(`schedule restore retry audit-crashed holds the restore fence of ${UID} since ${RETRY_NOW}, its outcome pending`);
      expect(r.clientFor).not.toHaveBeenCalled();
    });

    it("is cleared by an operator release naming its retry, after which a retry completes the restore", async () => {
      const records = await servingAfterRestore(INCOMPLETE);
      await retrier(records, lostAnswer).retry();
      const r = retrier(records);

      await expect(r.release(AUDIT)).resolves.toEqual({ uid: UID, releasedAuditId: AUDIT, outcome: "unknown", takenAt: RETRY_NOW });

      expect(openclaw(records).restoreFence).toBeUndefined();
      await expect(r.retry()).resolves.toMatchObject({ schedulesRestored: true, fence: "released" });
      expect(records.get(TRANSFER)).toMatchObject({ restoredTo: SOURCE });
      expect(openclaw(records).restoreFence).toBeUndefined();
      await expect(startNextMove(records)).resolves.toBeUndefined();
    });

    it.each<[string, Row | undefined, string]>([
      ["names another retry", retryFence({ auditId: "audit-other", outcome: "unknown" }),
        `the restore fence of ${UID} is held by schedule restore retry audit-other, not ${AUDIT}`],
      ["finds a restore fence of another kind", { operationId: "op-restore-1", phase: "dispatched" },
        `the restore fence of ${UID} is not held by a schedule restore retry`],
      ["finds no restore fence", undefined, `user ${UID} holds no restore fence`],
    ])("refuses a release that %s and keeps the fence", async (_name, fence, message) => {
      const records = await servingAfterRestore(INCOMPLETE);
      if (fence !== undefined) patchOpenclaw(records, { restoreFence: fence });

      const refused = await refusal(retrier(records).release(AUDIT));

      expect(refused).toMatchObject({ reasonCode: "fleet-state-changed", message });
      expect(openclaw(records).restoreFence).toEqual(fence);
    });

    it("is reported and kept, not cleared, by a retry that finds the transfer already restored", async () => {
      const records = await servingAfterRestore({ ...INCOMPLETE, restoredTo: SOURCE, restoredAt: 4_500, restoreFailures: [] });
      patchOpenclaw(records, { restoreFence: retryFence({ auditId: "audit-crashed", outcome: "unknown" }) });
      const r = retrier(records);

      await expect(r.read()).resolves.toMatchObject({ transfer: "restored", retryFence: { auditId: "audit-crashed", outcome: "unknown" } });
      expect((await refusal(r.retry())).message).toContain("schedule restore retry audit-crashed holds the restore fence");

      expect(openclaw(records).restoreFence).toEqual(retryFence({ auditId: "audit-crashed", outcome: "unknown" }));
      expect(r.clientFor).not.toHaveBeenCalled();
    });

    it("refuses a retry while a restore fence of another kind is held, however old", async () => {
      const records = await servingAfterRestore(INCOMPLETE);
      patchOpenclaw(records, { restoreFence: { operationId: "op-restore-1", phase: "dispatched", dispatchedAt: 1 } });
      const r = retrier(records);

      expect(await refusal(r.retry())).toMatchObject({ reasonCode: "fleet-state-changed" });
      expect(r.clientFor).not.toHaveBeenCalled();
    });

    it("refuses a retry while a move of the user is active or the user is quiescing", async () => {
      const active = await servingAfterRestore(INCOMPLETE);
      active.set(`${GLM_OPERATIONS_COLLECTION}/${NEXT}`, move(NEXT, { status: "pending", startedAt: null, completedAt: null, steps: [] }));
      const quiescing = await servingAfterRestore(INCOMPLETE);
      await quiesceSource(quiescing);

      expect(await refusal(retrier(active).retry())).toMatchObject({ reasonCode: "migration-in-flight" });
      expect(await refusal(retrier(quiescing).retry())).toMatchObject({ reasonCode: "fleet-state-changed" });
      expect(openclaw(active).restoreFence).toBeUndefined();
      expect(openclaw(quiescing).restoreFence).toBeUndefined();
    });
  });
});
