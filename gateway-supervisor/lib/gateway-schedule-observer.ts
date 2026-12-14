import { createHash } from "node:crypto";
import { parseScheduleCheckpoint } from "@octogee/core/fleet-state";
import { setTimeout as wait } from "node:timers/promises";
import { FleetBrokerHttpError, type FleetBrokerClient } from "./fleet-broker-client.js";
import type { GatewayInventoryEvent, GatewayRpcClient } from "./gateway-rpc.js";
import { schedulerHandoffAgentIds } from "./agent-roster-deletion.js";

type CheckpointInput = {
  rpc: Pick<GatewayRpcClient, "configGet" | "schedulerMigration" | "watchScheduleInventory">;
  broker: Pick<FleetBrokerClient, "assignmentRoster" | "assignedUsers" | "recordScheduleCheckpoint" | "recordedSchedules">;
  log(message: string): void;
  onConfigChange?(): void;
};

type ScheduleOwner = { uid: string; slug: string; assignmentEpoch: number; agentIds: string[] };

async function scheduleOwners(input: CheckpointInput): Promise<ScheduleOwner[]> {
  const [roster, users, { config }] = await Promise.all([
    input.broker.assignmentRoster(), input.broker.assignedUsers({ completeOnly: true }), input.rpc.configGet(),
  ]);
  const epochs = new Map(roster.filter(row => row.state === "serving").map(row => [row.uid, row.epoch]));
  return users.flatMap(({ uid, slug }) => {
    const assignmentEpoch = epochs.get(uid);
    if (assignmentEpoch === undefined) return [];
    const agentIds = schedulerHandoffAgentIds(config, slug, [], false);
    return agentIds.length ? [{ uid, slug, assignmentEpoch, agentIds }] : [];
  });
}

async function captureScheduleOwner(input: CheckpointInput, owner: ScheduleOwner, signal?: AbortSignal): Promise<boolean> {
  const { uid, assignmentEpoch, agentIds } = owner;
  const observedAt = Date.now();
  const operationId = `checkpoint-${createHash("sha256").update(uid).digest("hex").slice(0, 32)}`;
  const result = await input.rpc.schedulerMigration({ operationId, phase: "checkpoint", agentIds, retainNonportable: true });
  if (!result.drained || signal?.aborted) return false;
  const snapshot = parseScheduleCheckpoint(result.snapshot);
  if (!snapshot || snapshot.operationId !== operationId || JSON.stringify(snapshot.agentIds) !== JSON.stringify(agentIds)) {
    throw new Error("scheduler returned a mismatched checkpoint");
  }
  await input.broker.recordScheduleCheckpoint({ uid, assignmentEpoch, observedAt, snapshot });
  return true;
}

function missingRecordedJobs(error: unknown): boolean {
  return error instanceof FleetBrokerHttpError && error.status === 409 && error.message.includes("schedule_checkpoint_missing_jobs");
}

const SETTLED_OWNER_RECHECK_MS = 10 * 60_000;

type SettledOwners = {
  generation: number; owners: Map<string, { generation: number; at: number }>; logged: Set<string>; resolved: Set<string>;
};

export async function checkpointGatewaySchedules(
  input: CheckpointInput,
  options: { signal?: AbortSignal; requireSlug?: string; settled?: SettledOwners } = {},
): Promise<void> {
  const { signal, requireSlug, settled } = options;
  const owners = await scheduleOwners(input);
  if (requireSlug) {
    const owner = owners.find(user => user.slug === requireSlug);
    if (!owner) throw new Error("Schedule checkpoint owner or assignment is unavailable");
    if (!await captureScheduleOwner(input, owner, signal)) throw new Error("Schedule checkpoint is waiting for running jobs to settle");
    return;
  }
  for (const owner of owners) {
    if (signal?.aborted) return;
    await auditScheduleOwner(input, owner, signal, settled);
  }
}

function restoreOperationId(uid: string): string {
  return `restore-${createHash("sha256").update(uid).digest("hex").slice(0, 32)}`;
}

export const SCHEDULER_MISSING_OPERATION_MESSAGE = "Cron migration requires an exact nonempty agentIds scope";
export const SCHEDULER_ABORTED_OPERATION_MESSAGE = "Cron migration already aborted";

async function activateStagedRestore(input: CheckpointInput, owner: ScheduleOwner, settled: SettledOwners): Promise<boolean> {
  try {
    if ((await input.rpc.schedulerMigration({ operationId: restoreOperationId(owner.uid), phase: "activate" })).drained) return true;
    throw new Error("scheduler did not activate the staged restore");
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    if ([SCHEDULER_MISSING_OPERATION_MESSAGE, SCHEDULER_ABORTED_OPERATION_MESSAGE].some(text => message.includes(text))) return true;
    if (!settled.logged.has(`restore:${owner.uid}`)) input.log(`[gateway-schedules] staged restore unresolved for ${owner.slug}: ${message}`);
    settled.logged.add(`restore:${owner.uid}`);
    return false;
  }
}

async function readyToCapture(input: CheckpointInput, owner: ScheduleOwner, settled: SettledOwners | undefined): Promise<boolean> {
  if (!settled || settled.resolved.has(owner.uid)) return true;
  if (!await activateStagedRestore(input, owner, settled)) return false;
  settled.resolved.add(owner.uid);
  settled.logged.delete(`restore:${owner.uid}`);
  return true;
}

async function restoreRecordedSchedules(input: CheckpointInput, owner: ScheduleOwner): Promise<void> {
  const recorded = (await input.broker.recordedSchedules({ uid: owner.uid, assignmentEpoch: owner.assignmentEpoch })).snapshot;
  const snapshot = { ...recorded, operationId: restoreOperationId(owner.uid) };
  const { operationId, agentIds } = snapshot;
  const staged = await input.rpc.schedulerMigration({ operationId, phase: "stage", agentIds, snapshot });
  if (!staged.drained) throw new Error("scheduler did not stage the recorded schedules");
  let failure: unknown = new Error("scheduler did not activate the recorded schedules");
  try {
    if ((await input.rpc.schedulerMigration({ operationId, phase: "activate", agentIds })).drained) return;
  } catch (error) {
    failure = error;
  }
  await input.rpc.schedulerMigration({ operationId, phase: "abort", agentIds });
  throw failure;
}

async function recoverRecordedSchedules(input: CheckpointInput, owner: ScheduleOwner, signal?: AbortSignal): Promise<boolean> {
  try {
    await restoreRecordedSchedules(input, owner);
    input.log(`[gateway-schedules] restored recorded schedules for ${owner.slug}`);
    return await captureScheduleOwner(input, owner, signal);
  } catch (error) {
    input.log(`[gateway-schedules] schedule restore failed for ${owner.slug}: ${error instanceof Error ? error.message : String(error)}`);
    return false;
  }
}

async function settleRefusedOwner(
  input: CheckpointInput, owner: ScheduleOwner, signal: AbortSignal | undefined, settled: SettledOwners, firstThisGeneration: boolean,
): Promise<boolean> {
  settled.owners.set(owner.uid, { generation: settled.generation, at: Date.now() });
  if (firstThisGeneration && await recoverRecordedSchedules(input, owner, signal)) {
    settled.logged.delete(owner.uid);
    return true;
  }
  if (settled.logged.has(owner.uid)) return true;
  settled.logged.add(owner.uid);
  return false;
}

function recentlySettled(last: { generation: number; at: number } | undefined, generation: number): boolean {
  return last?.generation === generation && Date.now() - last.at < SETTLED_OWNER_RECHECK_MS;
}

async function auditScheduleOwner(
  input: CheckpointInput, owner: ScheduleOwner, signal?: AbortSignal, settled?: SettledOwners,
): Promise<void> {
  const last = settled?.owners.get(owner.uid);
  const generation = settled?.generation ?? 0;
  if (recentlySettled(last, generation) || !await readyToCapture(input, owner, settled)) return;
  try {
    if (await captureScheduleOwner(input, owner, signal)) {
      settled?.owners.set(owner.uid, { generation, at: Date.now() });
      settled?.logged.delete(owner.uid);
    }
  } catch (error) {
    if (settled && missingRecordedJobs(error) && await settleRefusedOwner(input, owner, signal, settled, last?.generation !== generation)) return;
    input.log(`[gateway-schedules] checkpoint failed for ${owner.slug}: ${error instanceof Error ? error.message : String(error)}`);
  }
}

export function startGatewayScheduleObserver(input: CheckpointInput, auditMs = 30_000) {
  const subscribeInventory = input.rpc.watchScheduleInventory;
  if (!subscribeInventory) throw new Error("Schedule inventory notifications are unavailable");
  const watch = subscribeInventory.bind(input.rpc);
  const control = new AbortController();
  const { signal } = control;
  const settled: SettledOwners = { generation: 0, owners: new Map(), logged: new Set(), resolved: new Set() };
  let pending = false;
  let running = false;

  async function refresh(): Promise<void> {
    running = true;
    try {
      while (pending && !signal.aborted) {
        pending = false;
        await checkpointGatewaySchedules(input, { signal, settled });
      }
    } catch (error) {
      input.log(`[gateway-schedules] checkpoint failed: ${error instanceof Error ? error.message : String(error)}`);
    } finally {
      running = false;
    }
  }

  function notify(event?: GatewayInventoryEvent) {
    if (signal.aborted) return;
    if (event !== undefined) settled.generation += 1;
    if (event === "config.changed" || event === "connected") input.onConfigChange?.();
    pending = true;
    if (!running) void refresh();
  }

  async function subscribe() {
    while (!signal.aborted) {
      await watch(notify, signal).catch(error => {
        input.log(`[gateway-schedules] notification connection failed: ${error instanceof Error ? error.message : String(error)}`);
      });
      if (!signal.aborted) await wait(2_000, undefined, { signal, ref: false });
    }
  }

  const audit = setInterval(() => notify(), auditMs);
  audit.unref();
  void subscribe().catch(error => {
    if (!signal.aborted) input.log(`[gateway-schedules] observer stopped: ${error instanceof Error ? error.message : String(error)}`);
  });
  return {
    wake: () => {
      settled.generation += 1;
      notify();
    },
    close: () => { clearInterval(audit); control.abort(); },
  };
}
