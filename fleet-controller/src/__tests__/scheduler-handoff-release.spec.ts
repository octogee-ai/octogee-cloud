import { describe, expect, it, vi } from "vitest";
import { SCHEDULE_TRANSFERS_SUBCOLLECTION } from "@octogee/shared/types/fleet-controller";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { releaseAbandonedSchedulerHandoffs } from "../scheduler-handoff-release.js";

describe("abandoned forward migration fences", () => {
  it.each(["legacy", "v2"])("never resumes the old writer or aborts the target for a failed %s upgrade", async kind => {
    const schedulerHandoff = {
      migrationId: "stable", fromGatewayId: "old-native", toGatewayId: "new-shared", uid: "alice", slug: "alice",
      ...(kind === "legacy" ? { forwardRecovery: { schemaVersion: 1, phase: "source-flushed", sourceEpoch: 4 } } : {}),
    };
    const operation = {
      kind: "migrate-user", status: "failed", schedulerHandoff, schedulerHandoffReleased: false,
      input: { uid: "alice", fromGatewayId: "old-native", toGatewayId: "new-shared" },
      ...(kind === "v2" ? { userMigrationV2: { phase: "sourceQuiesced" } } : {}),
      steps: [{ name: "quiesce-source", status: "done" }, { name: "final-sync-state", status: "failed" }],
    };
    const records = { "glmOperations/upgrade": operation };
    const store = createDocumentFixtureStore(records);
    const scheduler = vi.fn();
    const transaction = vi.spyOn(store, "transaction");
    expect(await releaseAbandonedSchedulerHandoffs({
      store, gatewayExists: vi.fn(async () => true), migrationIdForOperation: id => `mig-${id}`, scheduler, log: vi.fn(), now: () => 1000,
    })).toEqual({ released: 0 });
    expect(scheduler).not.toHaveBeenCalled();
    expect(transaction).not.toHaveBeenCalled();
    expect(records["glmOperations/upgrade"]).toBe(operation);
  });

  describe("a failed forward migration whose user left both gateways", () => {
    const failedForward = (extra: Record<string, unknown> = {}) => ({
      kind: "migrate-user", status: "failed", schedulerHandoffReleased: false,
      schedulerHandoff: { migrationId: "stuck", fromGatewayId: "shared-old", toGatewayId: "shared-new", uid: "alice", slug: "alice",
        forwardRecovery: { schemaVersion: 1, phase: "source-flushed", sourceEpoch: 15 } },
      input: { uid: "alice", fromGatewayId: "shared-old", toGatewayId: "shared-new" },
      steps: [{ name: "quiesce-source", status: "done" }, { name: "final-sync-state", status: "failed" }],
      ...extra,
    });
    const run = async (records: Record<string, Record<string, unknown>>, liveGateways: readonly string[]) => {
      const scheduler = vi.fn();
      const log = vi.fn();
      const result = await releaseAbandonedSchedulerHandoffs({
        store: createDocumentFixtureStore(records), gatewayExists: async id => liveGateways.includes(id), migrationIdForOperation: id => `mig-${id}`, scheduler, log, now: () => 2000,
      });
      return { result, scheduler, log };
    };

    it("closes the fence once the source is retired and the user holds no gateway", async () => {
      const records: Record<string, Record<string, unknown>> = { "glmOperations/stuck": failedForward(), "users/alice": {} };
      const { result, scheduler, log } = await run(records, ["shared-new"]);
      expect(result).toEqual({ released: 1 });
      expect(records["glmOperations/stuck"]).toMatchObject({ status: "failed", schedulerHandoffReleased: true, schedulerHandoffReleasedAt: 2000 });
      expect(scheduler).not.toHaveBeenCalled();
      expect(log).toHaveBeenCalledWith(expect.stringContaining("closed stuck forward recovery"));
    });

    it.each([
      ["the source still runs", ["shared-old", "shared-new"], {}, {}],
      ["the user still holds a gateway", ["shared-new"], { provisioning: { openclaw: { gatewayId: "shared-new" } } }, {}],
      ["the cutover was committed", ["shared-new"], {}, { cutoverCommittedAt: 1500 }],
      ["the user is served on a shared gateway", ["shared-new"], {}, {}, {
        "gateways/shared-other/assignments/alice": { uid: "alice", slug: "alice", gatewayId: "shared-other", source: "onboarding", state: "serving", epoch: 3 },
      }],
    ])("keeps the fence while %s", async (_case, live, user, extra, assignments: Record<string, Record<string, unknown>> = {}) => {
      const records: Record<string, Record<string, unknown>> = { "glmOperations/stuck": failedForward(extra), "users/alice": user, ...assignments };
      const { result } = await run(records, live);
      expect(result).toEqual({ released: 0 });
      expect(records["glmOperations/stuck"]).toMatchObject({ schedulerHandoffReleased: false });
    });
  });

  describe("a failed shared move restored to serving on the original source", () => {
    const operationPath = "glmOperations/move";
    const sourcePath = "gateways/shared-old/assignments/alice";
    const receiptPath = `users/alice/${SCHEDULE_TRANSFERS_SUBCOLLECTION}/mig-move`;
    const restoredRecords = (): Record<string, Record<string, unknown>> => ({
      [operationPath]: {
        kind: "migrate-user", status: "failed", completedAt: 1200, schedulerHandoffReleased: false,
        schedulerHandoff: {
          migrationId: "mig-move:scheduler:1:claim:500", uid: "alice", slug: "alice", scheduleTransfer: true,
          fromGatewayId: "shared-old", toGatewayId: "shared-new",
          forwardRecovery: { schemaVersion: 1, phase: "source-flushed", sourceEpoch: 15 },
        },
        input: { uid: "alice", userSlug: "alice", fromGatewayId: "shared-old", toGatewayId: "shared-new" },
      },
      "gateways/shared-old": { gatewayId: "shared-old", gatewayClass: "shared", desiredRelease: 1, latestRelease: 1, desiredStatus: "running" },
      "users/alice": { provisioning: { openclaw: { slug: "alice", gatewayId: "shared-old" } } },
      [receiptPath]: {
        migrationId: "mig-move", slug: "alice", sourceGatewayId: "shared-old", targetGatewayId: "shared-new",
        records: [], skipped: [], snapshotAt: 900, restoredTo: "shared-old", restoredAt: 1250,
      },
      [sourcePath]: {
        uid: "alice", slug: "alice", gatewayId: "shared-old", source: "onboarding", epoch: 15,
        state: "serving", updatedByOperationId: "move", updatedAt: 1300,
      },
    });
    const reconcile = async (records: Record<string, Record<string, unknown>>) => {
      const scheduler = vi.fn();
      const result = await releaseAbandonedSchedulerHandoffs({
        store: createDocumentFixtureStore(records), gatewayExists: async id => id === "shared-old",
        migrationIdForOperation: id => `mig-${id}`, scheduler, log: vi.fn(), now: () => 2000,
      });
      expect(scheduler).not.toHaveBeenCalled();
      return result;
    };

    it("acknowledges only the handoff and can repeat without changing history", async () => {
      const records = restoredRecords();
      const before = structuredClone(records);
      expect(await reconcile(records)).toEqual({ released: 1 });
      expect(records).toEqual({
        ...before, [operationPath]: { ...before[operationPath], schedulerHandoffReleased: true, schedulerHandoffReleasedAt: 2000 },
      });
      expect(await reconcile(records)).toEqual({ released: 0 });
    });

    it.each([
      ["source still quiescing", { state: "quiescing" }],
      ["another operation owns the serving assignment", { updatedByOperationId: "other" }],
      ["serving assignment belongs to a different epoch", { epoch: 16 }],
      ["source assignment predates failure", { updatedAt: 1199 }],
    ])("keeps the handoff pending when %s", async (_description, assignment) => {
      const records = restoredRecords();
      Object.assign(records[sourcePath], assignment);
      expect(await reconcile(records)).toEqual({ released: 0 });
      expect(records[operationPath].schedulerHandoffReleased).toBe(false);
    });

    it("leaves the handoff pending when the canonical schedule receipt is missing", async () => {
      const records = restoredRecords();
      delete records[receiptPath];
      expect(await reconcile(records)).toEqual({ released: 0 });
      expect(records[operationPath].schedulerHandoffReleased).toBe(false);
    });

    it.each([
      ["awaiting restore", undefined, 0],
      ["restored to the target", "shared-new", 0],
      ["restored to the source", "shared-old", 1],
    ])("checks the canonical schedule receipt when it is %s", async (_description, restoredTo, released) => {
      const records = restoredRecords();
      records[receiptPath] = {
        migrationId: "mig-move", slug: "alice", sourceGatewayId: "shared-old", targetGatewayId: "shared-new",
        records: [], skipped: [], snapshotAt: 900, ...(restoredTo ? { restoredTo, restoredAt: 1250 } : {}),
      };
      expect(await reconcile(records)).toEqual({ released });
      expect(records[operationPath].schedulerHandoffReleased).toBe(released === 1);
    });
  });

  it("keeps releasing other handoffs when one operation's records are malformed", async () => {
    const handoff = (uid: string) => ({ migrationId: `mig-${uid}`, fromGatewayId: "shared-a", toGatewayId: "shared-b", uid, slug: uid });
    const records: Record<string, Record<string, unknown>> = {
      "glmOperations/committed": { kind: "migrate-user", status: "failed", schedulerHandoffReleased: false, cutoverCommittedAt: 900,
        schedulerHandoff: handoff("alice"), input: { uid: "alice", fromGatewayId: "shared-a", toGatewayId: "shared-b" },
        steps: [{ name: "quiesce-source", status: "done" }] },
      "users/alice": { provisioning: { openclaw: { gatewayId: 7 } } },
      "glmOperations/never-held": { kind: "migrate-user", status: "failed", schedulerHandoffReleased: false,
        schedulerHandoff: handoff("bob"), input: { uid: "bob", fromGatewayId: "shared-a", toGatewayId: "shared-b" },
        steps: [{ name: "keys-sync-state", status: "failed" }] },
    };
    const log = vi.fn();
    expect(await releaseAbandonedSchedulerHandoffs({
      store: createDocumentFixtureStore(records), gatewayExists: async () => true, migrationIdForOperation: id => `mig-${id}`, scheduler: vi.fn(), log, now: () => 1000,
    })).toEqual({ released: 1 });
    expect(records["glmOperations/never-held"]).toMatchObject({ schedulerHandoffReleased: true, schedulerHandoffReleasedAt: 1000 });
    expect(records["glmOperations/committed"]).toMatchObject({ status: "failed", schedulerHandoffReleased: false });
    expect(log).toHaveBeenCalledWith(expect.stringContaining("committed release failed"));
  });
});
