import type { SchedulerMigrationRequest } from "@octogee/shared/types/fleet-controller";
import { workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { expect, it, vi } from "vitest";
import type { GatewayInventoryEvent } from "../lib/gateway-rpc.js";
import { FleetBrokerHttpError } from "../lib/fleet-broker-client.js";
import {
  SCHEDULER_ABORTED_OPERATION_MESSAGE, SCHEDULER_MISSING_OPERATION_MESSAGE, startGatewayScheduleObserver,
} from "../lib/gateway-schedule-observer.js";

function withNoStagedRestore<R>(scheduler: (request: SchedulerMigrationRequest) => Promise<R>) {
  return async (request: SchedulerMigrationRequest): Promise<R> => {
    if (request.phase === "activate" && !request.agentIds) throw new Error(SCHEDULER_MISSING_OPERATION_MESSAGE);
    return scheduler(request);
  };
}

it("refreshes on connect, publishes changes and removals per owner, and never mutates live cron", async () => {
  const alice = workspaceDefaultAgentId("alice"), bob = workspaceDefaultAgentId("bob");
  let jobs = [
    { id: "a", agentId: alice, enabled: true, name: "Alice", schedule: { kind: "cron", expr: "* * * * *" } },
    { id: "b", agentId: bob, enabled: true, name: "Bob", schedule: { kind: "cron", expr: "* * * * *" } },
  ];
  const onConfigChange = vi.fn();
  let notify: ((event: GatewayInventoryEvent) => void) | undefined;
  const watchScheduleInventory = vi.fn(async (listener: (event: GatewayInventoryEvent) => void, signal: AbortSignal) => {
    notify = listener;
    listener("connected");
    await new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }));
  });
  const schedulerMigration = vi.fn(async ({ phase, operationId, agentIds = [] }: SchedulerMigrationRequest) => ({
    operationId, phase, agentIds, drained: true,
    snapshot: { version: 1, operationId, agentIds, jobs: jobs.filter(job => agentIds.includes(job.agentId)), scratch: [] },
  }));
  const recordScheduleCheckpoint = vi.fn(async () => {});
  const observer = startGatewayScheduleObserver({
    rpc: {
      schedulerMigration: withNoStagedRestore(schedulerMigration), watchScheduleInventory,
      configGet: async () => ({ config: { agents: { list: [{ id: alice }, { id: bob }] } }, hash: "hash", appliedConfigHash: "hash", configRevisionHash: "hash" }),
    },
    broker: {
      assignmentRoster: async () => [{ uid: "u-a", epoch: 2, state: "serving" }, { uid: "u-b", epoch: 4, state: "serving" }],
      assignedUsers: async () => [{ uid: "u-a", slug: "alice" }, { uid: "u-b", slug: "bob" }] as never,
      recordScheduleCheckpoint,
    },
    log: vi.fn(),
    onConfigChange,
  });
  try {
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenCalledTimes(2));
    expect(recordScheduleCheckpoint).toHaveBeenCalledWith(expect.objectContaining({
      uid: "u-a", assignmentEpoch: 2, snapshot: expect.objectContaining({ jobs: [expect.objectContaining({ agentId: alice })] }),
    }));

    jobs = jobs.filter(job => job.id !== "a");
    notify?.("cron.inventory.changed");
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenCalledTimes(4));
    expect(recordScheduleCheckpoint).toHaveBeenCalledWith(expect.objectContaining({ uid: "u-a", assignmentEpoch: 2, snapshot: expect.objectContaining({ jobs: [] }) }));
    expect(onConfigChange).toHaveBeenCalledTimes(1);
    notify?.("config.changed");
    expect(onConfigChange).toHaveBeenCalledTimes(2);
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenCalledTimes(6));
    observer.wake();
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenCalledTimes(8));
    expect(new Set(schedulerMigration.mock.calls.map(([request]) => request.phase))).toEqual(new Set(["checkpoint"]));
  } finally {
    observer.close();
  }
});

it("retries an owner refused for missing recorded schedules only on an inventory event, and logs the refusal once", async () => {
  const alice = workspaceDefaultAgentId("alice");
  const refusal = new FleetBrokerHttpError(
    'fleet-broker POST /internal/fleet/schedule-checkpoint → 409 {"error":"schedule_checkpoint_writer_conflict","reason":"schedule_checkpoint_missing_jobs"}',
    409, null,
  );
  let refuse = true;
  let notify: ((event: GatewayInventoryEvent) => void) | undefined;
  const schedulerMigration = vi.fn(async ({ phase, operationId, agentIds = [] }: SchedulerMigrationRequest) => ({
    operationId, phase, agentIds, drained: true, snapshot: { version: 1, operationId, agentIds, jobs: [], scratch: [] },
  }));
  const recordScheduleCheckpoint = vi.fn(async () => { if (refuse) throw refusal; });
  const recordedSchedules = vi.fn(async (): Promise<never> => {
    throw new FleetBrokerHttpError('fleet-broker POST /internal/fleet/schedule-restore → 409 {"reason":"user_fenced"}', 409, null);
  });
  const assignedUsers = vi.fn(async () => [{ uid: "u-a", slug: "alice" }] as never);
  const log = vi.fn();
  const observer = startGatewayScheduleObserver({
    rpc: {
      schedulerMigration: withNoStagedRestore(schedulerMigration),
      watchScheduleInventory: async (listener: (event: GatewayInventoryEvent) => void, signal: AbortSignal) => {
        notify = listener;
        listener("connected");
        await new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }));
      },
      configGet: async () => ({ config: { agents: { list: [{ id: alice }] } }, hash: "hash", appliedConfigHash: "hash", configRevisionHash: "hash" }),
    },
    broker: {
      assignmentRoster: async () => [{ uid: "u-a", epoch: 2, state: "serving" }],
      assignedUsers,
      recordScheduleCheckpoint,
      recordedSchedules,
    },
    log,
  }, 5);
  const refusals = () => log.mock.calls.filter(([line]) => String(line).includes("schedule_checkpoint_missing_jobs")).length;
  try {
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenCalledTimes(1));
    const audits = assignedUsers.mock.calls.length;
    await vi.waitFor(() => expect(assignedUsers.mock.calls.length).toBeGreaterThan(audits + 3));
    expect(schedulerMigration).toHaveBeenCalledTimes(1);
    expect(recordScheduleCheckpoint).toHaveBeenCalledTimes(1);
    notify?.("cron.inventory.changed");
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenCalledTimes(2));
    expect(refusals()).toBe(1);
    refuse = false;
    observer.wake();
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenCalledTimes(3));
    refuse = true;
    notify?.("cron.inventory.changed");
    await vi.waitFor(() => expect(refusals()).toBe(2));
  } finally {
    observer.close();
  }
});

it("captures an unchanged owner only after a scheduler event, and a newly assigned owner on the next audit", async () => {
  const alice = workspaceDefaultAgentId("alice"), bob = workspaceDefaultAgentId("bob");
  let jobs = [{ id: "a", agentId: alice, enabled: true, name: "Alice" }];
  let users = [{ uid: "u-a", slug: "alice" }];
  let notify: ((event: GatewayInventoryEvent) => void) | undefined;
  const schedulerMigration = vi.fn(async ({ phase, operationId, agentIds = [] }: SchedulerMigrationRequest) => ({
    operationId, phase, agentIds, drained: true,
    snapshot: { version: 1, operationId, agentIds, jobs: jobs.filter(job => agentIds.includes(job.agentId)), scratch: [] },
  }));
  const recordScheduleCheckpoint = vi.fn(async (_report: { uid: string; snapshot: { jobs: unknown[] } }) => {});
  const assignedUsers = vi.fn(async () => users as never);
  const observer = startGatewayScheduleObserver({
    rpc: {
      schedulerMigration: withNoStagedRestore(schedulerMigration),
      watchScheduleInventory: async (listener: (event: GatewayInventoryEvent) => void, signal: AbortSignal) => {
        notify = listener;
        listener("connected");
        await new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }));
      },
      configGet: async () => ({ config: { agents: { list: [{ id: alice }, { id: bob }] } }, hash: "hash", appliedConfigHash: "hash", configRevisionHash: "hash" }),
    },
    broker: {
      assignmentRoster: async () => [{ uid: "u-a", epoch: 2, state: "serving" }, { uid: "u-b", epoch: 1, state: "serving" }],
      assignedUsers,
      recordScheduleCheckpoint,
    },
    log: vi.fn(),
  }, 5);
  const ticks = async (n: number) => {
    const seen = assignedUsers.mock.calls.length;
    await vi.waitFor(() => expect(assignedUsers.mock.calls.length).toBeGreaterThan(seen + n));
  };
  try {
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenCalledTimes(1));
    await ticks(10);
    expect(schedulerMigration).toHaveBeenCalledTimes(1);
    expect(recordScheduleCheckpoint).toHaveBeenCalledTimes(1);

    users = [...users, { uid: "u-b", slug: "bob" }];
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenCalledWith(expect.objectContaining({ uid: "u-b" })));
    await ticks(10);
    expect(schedulerMigration).toHaveBeenCalledTimes(2);

    jobs = [...jobs, { id: "b", agentId: alice, enabled: false, name: "Alice weekly" }];
    notify?.("cron.inventory.changed");
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenCalledTimes(4));
    expect(recordScheduleCheckpoint).toHaveBeenCalledWith(expect.objectContaining({ uid: "u-a", snapshot: expect.objectContaining({ jobs: jobs }) }));
    await ticks(10);
    expect(schedulerMigration).toHaveBeenCalledTimes(4);

    observer.wake();
    await vi.waitFor(() => expect(schedulerMigration).toHaveBeenCalledTimes(6));
  } finally {
    observer.close();
  }
});

it("restores the recorded schedules once per scheduler event when the replacement pod is refused for missing them", async () => {
  const alice = workspaceDefaultAgentId("alice");
  const recorded = { id: "job-daily", agentId: alice, enabled: true, name: "Daily", state: { nextRunAtMs: 1 } };
  const refusal = new FleetBrokerHttpError(
    'fleet-broker POST /internal/fleet/schedule-checkpoint → 409 {"error":"schedule_checkpoint_writer_conflict","reason":"schedule_checkpoint_missing_jobs"}',
    409, null,
  );
  let live: typeof recorded[] = [];
  let conflict = true;
  let notify: ((event: GatewayInventoryEvent) => void) | undefined;
  const phases: string[] = [];
  const schedulerMigration = vi.fn(async ({ phase, operationId, agentIds = [], snapshot }: SchedulerMigrationRequest) => {
    phases.push(phase);
    if (phase === "stage") {
      if (conflict) throw new Error("Cron migration target job conflict");
      expect(snapshot).toEqual({ version: 1, operationId, agentIds, jobs: [recorded], scratch: [] });
    }
    if (phase === "activate") live = [recorded];
    return { operationId, phase, agentIds, drained: true, snapshot: { version: 1, operationId, agentIds, jobs: live, scratch: [] } };
  });
  const recordScheduleCheckpoint = vi.fn(async ({ snapshot }: { snapshot: { jobs: unknown[] } }) => {
    if (!snapshot.jobs.length) throw refusal;
  });
  const recordedSchedules = vi.fn(async () => ({
    snapshot: { version: 1 as const, operationId: "restore-op", agentIds: [alice], jobs: [recorded], scratch: [] },
  }));
  const assignedUsers = vi.fn(async () => [{ uid: "u-a", slug: "alice" }] as never);
  const log = vi.fn();
  const observer = startGatewayScheduleObserver({
    rpc: {
      schedulerMigration: withNoStagedRestore(schedulerMigration),
      watchScheduleInventory: async (listener: (event: GatewayInventoryEvent) => void, signal: AbortSignal) => {
        notify = listener;
        listener("connected");
        await new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }));
      },
      configGet: async () => ({ config: { agents: { list: [{ id: alice }] } }, hash: "hash", appliedConfigHash: "hash", configRevisionHash: "hash" }),
    },
    broker: { assignmentRoster: async () => [{ uid: "u-a", epoch: 2, state: "serving" }], assignedUsers, recordScheduleCheckpoint, recordedSchedules },
    log,
  }, 5);
  const ticks = async (n: number) => {
    const seen = assignedUsers.mock.calls.length;
    await vi.waitFor(() => expect(assignedUsers.mock.calls.length).toBeGreaterThan(seen + n));
  };
  vi.useFakeTimers({ toFake: ["Date"] });
  try {
    await vi.waitFor(() => expect(recordedSchedules).toHaveBeenCalledTimes(1));
    await ticks(10);
    expect(recordedSchedules).toHaveBeenCalledWith({ uid: "u-a", assignmentEpoch: 2 });
    expect(phases).toEqual(["checkpoint", "stage"]);
    expect(log).toHaveBeenCalledWith(expect.stringContaining("schedule restore failed for alice: Cron migration target job conflict"));

    vi.setSystemTime(Date.now() + 11 * 60_000);
    await vi.waitFor(() => expect(phases).toEqual(["checkpoint", "stage", "checkpoint"]));
    await ticks(10);
    expect(recordedSchedules).toHaveBeenCalledTimes(1);

    conflict = false;
    notify?.("cron.inventory.changed");
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenLastCalledWith(expect.objectContaining({
      uid: "u-a", snapshot: expect.objectContaining({ jobs: [recorded] }),
    })));
    expect(phases).toEqual(["checkpoint", "stage", "checkpoint", "checkpoint", "stage", "activate", "checkpoint"]);
    await ticks(10);
    expect(recordedSchedules).toHaveBeenCalledTimes(2);
  } finally {
    vi.useRealTimers();
    observer.close();
  }
});

it("aborts a staged restore that the scheduler cannot activate", async () => {
  const alice = workspaceDefaultAgentId("alice");
  const phases: string[] = [];
  const schedulerMigration = vi.fn(async ({ phase, operationId, agentIds = [] }: SchedulerMigrationRequest) => {
    phases.push(phase);
    return { operationId, phase, agentIds, drained: phase !== "activate", snapshot: { version: 1, operationId, agentIds, jobs: [], scratch: [] } };
  });
  const log = vi.fn();
  const observer = startGatewayScheduleObserver({
    rpc: {
      schedulerMigration: withNoStagedRestore(schedulerMigration),
      watchScheduleInventory: async (listener: (event: GatewayInventoryEvent) => void, signal: AbortSignal) => {
        listener("connected");
        await new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }));
      },
      configGet: async () => ({ config: { agents: { list: [{ id: alice }] } }, hash: "hash", appliedConfigHash: "hash", configRevisionHash: "hash" }),
    },
    broker: {
      assignmentRoster: async () => [{ uid: "u-a", epoch: 2, state: "serving" }],
      assignedUsers: async () => [{ uid: "u-a", slug: "alice" }] as never,
      recordScheduleCheckpoint: async () => {
        throw new FleetBrokerHttpError("409 schedule_checkpoint_missing_jobs", 409, null);
      },
      recordedSchedules: async () => ({ snapshot: { version: 1 as const, operationId: "restore-op", agentIds: [alice], jobs: [{ id: "j", agentId: alice }], scratch: [] } }),
    },
    log,
  }, 5);
  try {
    await vi.waitFor(() => expect(phases).toEqual(["checkpoint", "stage", "activate", "abort"]));
    expect(log).toHaveBeenCalledWith(expect.stringContaining("schedule restore failed for alice: scheduler did not activate the recorded schedules"));
  } finally {
    observer.close();
  }
});


it("activates a restore left staged by a stopped observer before reporting, and leaves other staged operations alone", async () => {
  const alice = workspaceDefaultAgentId("alice"), bob = workspaceDefaultAgentId("bob");
  const recorded = { id: "job-daily", agentId: alice, enabled: true, name: "Daily" };
  type Row = { status: string; agentIds: string[]; jobs: typeof recorded[] };
  const rows = new Map<string, Row>([["handoff-bob", { status: "staged", agentIds: [bob], jobs: [] }]]);
  let live: typeof recorded[] = [];
  let crash = true;
  const touched: string[] = [];
  const held = () => [...rows.values()].filter(row => row.status === "staged").flatMap(row => row.agentIds);
  const schedulerMigration = vi.fn(async ({ phase, operationId, agentIds, snapshot }: SchedulerMigrationRequest) => {
    if (phase !== "checkpoint") touched.push(`${phase}:${operationId}`);
    const row = rows.get(operationId);
    if (phase === "stage") rows.set(operationId, { status: "staged", agentIds: agentIds!, jobs: (snapshot as { jobs: typeof recorded[] }).jobs });
    if (phase === "activate") {
      if (!row && !agentIds) throw new Error("Cron migration requires an exact nonempty agentIds scope");
      if (!row) throw new Error("Cron migration must acquire hold before this phase");
      if (crash) return new Promise<never>(() => {});
      row.status = "activated";
      live = [...live, ...row.jobs];
    }
    const staged = [...rows.values()].filter(r => r.status === "staged").flatMap(r => r.jobs);
    const ids = agentIds ?? row?.agentIds ?? [];
    return { operationId, phase, agentIds: ids, drained: true,
      snapshot: { version: 1, operationId, agentIds: ids, jobs: [...live, ...staged].filter(job => ids.includes(job.agentId)), scratch: [] } };
  });
  const acceptedWhileHeld: string[][] = [];
  const recordScheduleCheckpoint = vi.fn(async ({ snapshot }: { snapshot: { jobs: unknown[] } }) => {
    if (!snapshot.jobs.length) throw new FleetBrokerHttpError("409 schedule_checkpoint_missing_jobs", 409, null);
    if (held().includes(alice)) acceptedWhileHeld.push(held());
  });
  const recordedSchedules = vi.fn(async () => ({
    snapshot: { version: 1 as const, operationId: "checkpoint-alice", agentIds: [alice], jobs: [recorded], scratch: [] },
  }));
  const start = () => startGatewayScheduleObserver({
    rpc: {
      schedulerMigration,
      watchScheduleInventory: async (listener: (event: GatewayInventoryEvent) => void, signal: AbortSignal) => {
        listener("connected");
        await new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }));
      },
      configGet: async () => ({ config: { agents: { list: [{ id: alice }] } }, hash: "hash", appliedConfigHash: "hash", configRevisionHash: "hash" }),
    },
    broker: {
      assignmentRoster: async () => [{ uid: "u-a", epoch: 2, state: "serving" }],
      assignedUsers: async () => [{ uid: "u-a", slug: "alice" }] as never,
      recordScheduleCheckpoint, recordedSchedules,
    },
    log: vi.fn(),
  }, 5);
  const first = start();
  await vi.waitFor(() => expect(touched.filter(call => call.startsWith("activate:restore-"))).toHaveLength(2));
  first.close();
  expect(held()).toEqual([bob, alice]);
  crash = false;
  const second = start();
  try {
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenLastCalledWith(expect.objectContaining({
      snapshot: expect.objectContaining({ jobs: [recorded] }),
    })));
    expect(live).toEqual([recorded]);
    expect(held()).toEqual([bob]);
    expect(acceptedWhileHeld).toEqual([]);
    expect(recordedSchedules).toHaveBeenCalledTimes(1);
    expect(touched.filter(call => call.startsWith("stage:"))).toHaveLength(1);
    expect(touched.filter(call => call.endsWith(":handoff-bob"))).toEqual([]);
  } finally {
    second.close();
  }
});

it("reports nothing for an owner while a staged restore does not activate, and reports once it is aborted", async () => {
  const alice = workspaceDefaultAgentId("alice");
  let aborted = false;
  const schedulerMigration = vi.fn(async ({ phase, operationId, agentIds = [alice] }: SchedulerMigrationRequest) => {
    if (phase === "activate" && aborted) throw new Error(`gateway rpc cron.migration failed: ${SCHEDULER_ABORTED_OPERATION_MESSAGE}`);
    return {
      operationId, phase, agentIds, drained: phase !== "activate",
      snapshot: { version: 1, operationId, agentIds, jobs: [{ id: "job-daily", agentId: alice }], scratch: [] },
    };
  });
  const recordScheduleCheckpoint = vi.fn(async () => {});
  const log = vi.fn();
  const observer = startGatewayScheduleObserver({
    rpc: {
      schedulerMigration,
      watchScheduleInventory: async (listener: (event: GatewayInventoryEvent) => void, signal: AbortSignal) => {
        listener("connected");
        await new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }));
      },
      configGet: async () => ({ config: { agents: { list: [{ id: alice }] } }, hash: "hash", appliedConfigHash: "hash", configRevisionHash: "hash" }),
    },
    broker: {
      assignmentRoster: async () => [{ uid: "u-a", epoch: 2, state: "serving" }],
      assignedUsers: async () => [{ uid: "u-a", slug: "alice" }] as never,
      recordScheduleCheckpoint,
      recordedSchedules: vi.fn(),
    },
    log,
  }, 5);
  try {
    await vi.waitFor(() => expect(schedulerMigration.mock.calls.length).toBeGreaterThan(5));
    expect(schedulerMigration.mock.calls.every(([request]) => request.phase === "activate")).toBe(true);
    expect(recordScheduleCheckpoint).not.toHaveBeenCalled();
    expect(log.mock.calls.filter(([line]) => String(line).includes("staged restore unresolved for alice"))).toHaveLength(1);
    aborted = true;
    await vi.waitFor(() => expect(recordScheduleCheckpoint).toHaveBeenCalledTimes(1));
  } finally {
    observer.close();
  }
});
