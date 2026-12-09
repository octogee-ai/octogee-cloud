import type { FleetRegistryRecord, OperationRecord, PlatformStateStore, Stored, WatchEvent } from "@octogee/core/platform-state";
import type { Operation } from "@octogee/shared/types/glm";
import type { FleetInformer } from "../fleet-informer.js";
import { rearmRemountedSharedSource, sharedSourceRemountedAfterFailure } from "../lib/queued-shared-migration.js";
import { MIGRATE_USER_KIND } from "../operation-kinds.js";
import { compareOperationQueueOrder, findSerialConflict, isSeriallyExclusiveKind, type OperationRef } from "../operation-queue.js";
import { WAITING_FOR_ISOLATED_GATEWAY, homeArchiveProviderDueAt } from "../operation-retry.js";
export interface OperationWorkerDeps {
  store: PlatformStateStore;
  informer?: Pick<FleetInformer, "subscribe" | "fleetRegistry">;
  signal?: AbortSignal;
  log: (msg: string) => void;
  claim: (operation: Operation) => Promise<Operation | undefined>;
  run: (operation: Operation) => Promise<void>;
}

export function operationFromRecord(record: Stored<OperationRecord>): Operation {
  const { revision: _revision, ...operation } = record;
  return operation;
}

function releasesOperationQueueScope(
  prior: Stored<OperationRecord> | undefined,
  next: Stored<OperationRecord> | null,
): prior is Stored<OperationRecord> {
  return prior !== undefined && isSeriallyExclusiveKind(prior.kind) &&
    (next === null || prior.status === "running" && next.status === "pending");
}

function addReleasedOperationWakeups(
  wakeups: Map<string, Stored<OperationRecord>>,
  active: ReadonlyMap<string, Stored<OperationRecord>>,
  released: readonly OperationRef[],
): void {
  if (released.length === 0) return;
  const now = Date.now();
  for (const candidate of active.values()) {
    if (candidate.status !== "pending" || (candidate.nextAttemptAt ?? now) > now) continue;
    if (findSerialConflict({ ...candidate, rolloutLane: undefined }, released)) wakeups.set(candidate.id, candidate);
  }
}

function isolatedGatewayWaitCleared(
  prior: Stored<OperationRecord> | undefined,
  next: Stored<OperationRecord>,
): boolean {
  return next.kind === MIGRATE_USER_KIND && next.output?.isolatedGatewayReadinessChecks !== undefined &&
    next.waitingOn == null && next.nextAttemptAt == null &&
    (prior === undefined || prior.waitingOn === WAITING_FOR_ISOLATED_GATEWAY);
}

function operationWatchWakeups(
  event: WatchEvent<"operations">,
  active: Map<string, Stored<OperationRecord>>,
): Stored<OperationRecord>[] {
  if (event.kind === "resync") {
    active.clear();
    return [];
  }
  if (event.kind === "snapshot") {
    active.clear();
    for (const record of event.records) active.set(record.id, record);
    return event.records.filter(record => record.status === "pending");
  }

  const wakeups = new Map<string, Stored<OperationRecord>>();
  const released: OperationRef[] = [];
  for (const change of event.changes) {
    const prior = active.get(change.key);
    const next = change.record;
    if (next) active.set(change.key, next);
    else active.delete(change.key);
    if (next?.status === "pending" &&
      (change.type === "added" || prior?.status === "running" || isolatedGatewayWaitCleared(prior, next))) {
      wakeups.set(next.id, next);
    }
    if (releasesOperationQueueScope(prior, next)) released.push({ ...prior, rolloutLane: undefined });
  }
  addReleasedOperationWakeups(wakeups, active, released);
  return [...wakeups.values()];
}

export function startOperationWorkerLoop(deps: OperationWorkerDeps): () => void {
  const { informer, signal } = deps;
  const active = new Map<string, Stored<OperationRecord>>();
  const queued = new Map<string, Stored<OperationRecord>>();
  const providerTimers = new Map<string, ReturnType<typeof setTimeout>>();
  let claiming = false;
  let stopped = signal?.aborted ?? false;
  const reportFailure = (err: unknown) =>
    deps.log(`[glm-controller] ⚠ pending operation run failed: ${err instanceof Error ? err.message : String(err)}`);
  const claimInOrder = async () => {
    while (queued.size > 0 && !stopped && !signal?.aborted) {
      const records = [...queued.values()].sort(compareOperationQueueOrder);
      queued.clear();
      for (const record of records) {
        if (stopped || signal?.aborted) return;
        const claimed = await deps.claim(operationFromRecord(record));
        if (claimed) void deps.run(claimed).catch(reportFailure);
      }
    }
  };
  const wake = () => {
    if (claiming || stopped || signal?.aborted || queued.size === 0) return;
    claiming = true;
    void claimInOrder().catch(reportFailure).finally(() => {
      claiming = false;
      wake();
    });
  };
  const queueRecord = (record: Stored<OperationRecord>) => {
    const due = homeArchiveProviderDueAt(record);
    if (due === undefined || due <= Date.now()) {
      queued.set(record.id, record);
      return;
    }
    const previous = providerTimers.get(record.id);
    if (previous) clearTimeout(previous);
    providerTimers.set(record.id, setTimeout(() => {
      providerTimers.delete(record.id);
      const current = active.get(record.id);
      if (stopped || !current || homeArchiveProviderDueAt(current) !== due) return;
      queued.set(current.id, current);
      wake();
    }, due - Date.now()));
  };
  const rearming = new Set<string>();
  const onMountedSource = (record: Stored<OperationRecord>, runtime: FleetRegistryRecord) => {
    const now = Date.now();
    if (rearming.has(record.id) || !sharedSourceRemountedAfterFailure(record, runtime, now)) return;
    rearming.add(record.id);
    void rearmRemountedSharedSource(deps.store, record, now).then(ready => {
      if (ready && !stopped) {
        queueRecord(ready);
        wake();
      }
    }).catch(reportFailure).finally(() => rearming.delete(record.id));
  };
  const stopMounts = informer?.subscribe("fleetRegistry", delivery => {
    if (stopped) return;
    const runtimes = delivery.kind === "reset" ? delivery.records : delivery.changes.flatMap(c => c.record ? [c.record] : []);
    for (const runtime of runtimes) {
      if (!runtime.gatewayId.startsWith("shared-")) continue;
      for (const record of active.values()) onMountedSource(record, runtime);
    }
  });
  const subscription = deps.store.watch({ aggregate: "operations", filter: { statuses: ["pending", "running"] } }, {
    onEvent: (event) => {
      if (stopped) return;
      for (const record of operationWatchWakeups(event, active)) {
        queueRecord(record);
        if (record.kind === MIGRATE_USER_KIND && record.nextAttemptAt && typeof record.input.fromGatewayId === "string" && record.input.fromGatewayId.startsWith("shared-")) {
          const runtime = informer?.fleetRegistry()?.find(r => r.gatewayId === record.input.fromGatewayId);
          if (runtime) onMountedSource(record, runtime);
        }
      }
      wake();
    },
    onError: (err) => deps.log(`[glm-controller] ⚠ operations snapshot error: ${String(err)}`),
  });
  const stop = () => {
    if (stopped) return;
    stopped = true;
    signal?.removeEventListener("abort", stop);
    stopMounts?.();
    active.clear();
    queued.clear();
    for (const timer of providerTimers.values()) clearTimeout(timer);
    providerTimers.clear();
    void subscription.close();
  };
  if (stopped) {
    stopMounts?.();
    void subscription.close();
  } else {
    signal?.addEventListener("abort", stop, { once: true });
  }
  return stop;
}
