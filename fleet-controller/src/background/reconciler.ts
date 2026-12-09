import type { WatchChange } from "@octogee/core/platform-state";
import { isGatewayVmImageObservation } from "@octogee/shared/types/glm";
import type { FleetInformer, MirrorDelivery } from "../fleet-informer.js";
import { applyVmDiskDelivery, type VmDiskSample } from "../lib/vm-disk-usage.js";
import { recordReconcile, recordVmDiskUsage } from "../metrics.js";

const RECONCILE_DEBOUNCE_MS = 1_000;
export const GATEWAY_RECHECK_MS = 5_000;

export interface ReconcileTickRequests {
  fire?: (gatewayId?: string) => void;
  fireImmediate?: (gatewayId: string) => void;
  recheck?: (gatewayId: string) => void;
}

export interface ReconcilerDeps {
  informer: Pick<FleetInformer, "subscribe">;
  log: (msg: string) => void;
  retryMs: number;
  safetyRefreshMs?: number;
  signal?: AbortSignal;
  tickRequests: ReconcileTickRequests;
  reconcileGateways: (gatewayIds: readonly string[], signal?: AbortSignal) => Promise<void>;
  reconcileAll: (dependenciesSyncedGatewayIds: ReadonlySet<string>, signal?: AbortSignal) => Promise<void>;
}

function clearTimer(timer: NodeJS.Timeout | null): null {
  if (timer) clearTimeout(timer);
  return null;
}

function compareFingerprintKeys(a: string, b: string): number {
  if (a < b) return -1;
  if (a > b) return 1;
  return 0;
}

function reconcileFingerprintStableStringify(v: unknown): string {
  if (v === null || typeof v !== "object") return JSON.stringify(v) ?? "null";
  if (Array.isArray(v)) return `[${v.map(reconcileFingerprintStableStringify).join(",")}]`;
  const entries = Object.entries(v as Record<string, unknown>).sort(([a], [b]) =>
    compareFingerprintKeys(a, b),
  );
  const parts = entries.map((entry) => {
    const key = JSON.stringify(entry[0]);
    const val = reconcileFingerprintStableStringify(entry[1]);
    return `${key}:${val}`;
  });
  return `{${parts.join(",")}}`;
}

function reconcileRelevantFingerprint(record: object): string {
  const { heartbeat, kubernetes, helm, revision: _revision, ...rest } = record as Record<string, unknown>;
  delete rest.podReplacements;
  delete rest.vmDisk;
  const vmImages = rest.vmImages;
  delete rest.vmImages;
  if (rest.runtime === "gce-vm" && isGatewayVmImageObservation(vmImages)) {
    rest.vmImages = { instanceId: vmImages.instanceId, containers: vmImages.containers };
  }
  delete rest.vmEgress;
  const heartbeatRecord =
    heartbeat !== null && typeof heartbeat === "object" && !Array.isArray(heartbeat)
      ? heartbeat as Record<string, unknown>
      : {};
  const kubernetesRecord =
    kubernetes !== null && typeof kubernetes === "object" && !Array.isArray(kubernetes)
      ? { ...kubernetes as Record<string, unknown> }
      : {};
  delete kubernetesRecord.observedAt;
  delete kubernetesRecord.pods;
  const helmRecord =
    helm !== null && typeof helm === "object" && !Array.isArray(helm)
      ? { ...helm as Record<string, unknown> }
      : {};
  delete helmRecord.lastAppliedAt;
  delete helmRecord.availableReplicas;
  return reconcileFingerprintStableStringify({
    ...rest,
    heartbeat: {
      status: heartbeatRecord.status,
      version: heartbeatRecord.version,
    },
    kubernetes: kubernetesRecord,
    helm: helmRecord,
  });
}

// Root lastError is a gateway pod's self-report, not desired state, and it churns
// for as long as a user mount keeps failing. updatedAt/updatedBy stay in the
// fingerprint: they are the durable migration fence (rootUpdatedAt).
function rootReconcileRelevantFingerprint(record: object): string {
  const { lastError: _lastError, ...rest } = record as Record<string, unknown>;
  return reconcileRelevantFingerprint(rest);
}

function changedGatewayIds<A extends "gateways" | "fleetRegistry">(
  changes: readonly WatchChange<A>[],
  fingerprints: Map<string, string>,
  fingerprint: (record: object) => string,
): string[] {
  const gatewayIds = new Set<string>();
  for (const change of changes) {
    if (change.record === null) {
      fingerprints.delete(change.key);
      gatewayIds.add(change.key);
      continue;
    }
    const fp = fingerprint(change.record);
    if (fingerprints.get(change.key) !== fp) gatewayIds.add(change.key);
    fingerprints.set(change.key, fp);
  }
  return [...gatewayIds].sort(compareFingerprintKeys);
}

function deliveryChanges<A extends "gateways" | "fleetRegistry">(
  delivery: MirrorDelivery<A>,
  fingerprints: ReadonlyMap<string, string>,
): WatchChange<A>[] {
  if (delivery.kind === "changes") return [...delivery.changes];
  const present = new Set(delivery.records.map((record) => record.gatewayId));
  return [
    ...delivery.records.map((record): WatchChange<A> => ({ type: "added", key: record.gatewayId, record })),
    ...[...fingerprints.keys()]
      .filter((gatewayId) => !present.has(gatewayId))
      .map((gatewayId): WatchChange<A> => ({ type: "removed", key: gatewayId, record: null })),
  ];
}

export function reconcileRelevantDeliveryGatewayIds(
  delivery: MirrorDelivery<"fleetRegistry">,
  fingerprints: Map<string, string>,
): string[] {
  return changedGatewayIds(deliveryChanges(delivery, fingerprints), fingerprints, reconcileRelevantFingerprint);
}

export function reconcileRelevantRootDeliveryGatewayIds(
  delivery: MirrorDelivery<"gateways">,
  fingerprints: Map<string, string>,
): string[] {
  return changedGatewayIds(deliveryChanges(delivery, fingerprints), fingerprints, rootReconcileRelevantFingerprint);
}

export function startReconcileLoop(deps: ReconcilerDeps): () => void {
  const signal = deps.signal;
  let debounceTimer: NodeJS.Timeout | null = null;
  let retryTimer: NodeJS.Timeout | null = null;
  let refreshTimer: NodeJS.Timeout | null = null;
  let inFlight = false;
  let immediateRequested = false;
  let pendingFullReconcile = false;
  const pendingGatewayIds = new Set<string>();
  let stopped = signal?.aborted ?? false;
  const retryMs = deps.retryMs;

  const scheduleRetryTick = () => {
    if (stopped || signal?.aborted || retryTimer) return;
    retryTimer = setTimeout(() => void tick(), retryMs);
  };

  const armDebouncedTick = () => {
    if (stopped || signal?.aborted) return;
    if (debounceTimer) clearTimeout(debounceTimer);
    debounceTimer = setTimeout(() => void tick(), RECONCILE_DEBOUNCE_MS);
  };
  const scheduleDebouncedTick = (gatewayId?: string) => {
    if (stopped || signal?.aborted) return;
    if (gatewayId) pendingGatewayIds.add(gatewayId);
    else pendingFullReconcile = true;
    armDebouncedTick();
  };
  const scheduleImmediateTick = (gatewayId: string) => {
    if (stopped || signal?.aborted) return;
    pendingGatewayIds.add(gatewayId);
    if (inFlight) {
      immediateRequested = true;
      return;
    }
    if (retryTimer) return;
    debounceTimer = clearTimer(debounceTimer);
    queueMicrotask(() => {
      if (!stopped && !signal?.aborted) void tick();
    });
  };
  deps.tickRequests.fire = scheduleDebouncedTick;
  deps.tickRequests.fireImmediate = scheduleImmediateTick;

  const recheckTimers = new Map<string, NodeJS.Timeout>();
  const scheduleGatewayRecheck = (gatewayId: string) => {
    if (stopped || signal?.aborted || recheckTimers.has(gatewayId)) return;
    recheckTimers.set(gatewayId, setTimeout(() => {
      recheckTimers.delete(gatewayId);
      scheduleDebouncedTick(gatewayId);
    }, GATEWAY_RECHECK_MS));
  };
  deps.tickRequests.recheck = scheduleGatewayRecheck;

  const scheduleChangedGateways = (gatewayIds: readonly string[], firstDelivery: boolean) => {
    if (gatewayIds.length === 0) return;
    if (firstDelivery) {
      scheduleDebouncedTick();
      return;
    }
    for (const gatewayId of gatewayIds) scheduleDebouncedTick(gatewayId);
  };

  const requeueReconcile = (fullReconcile: boolean, gatewayIds: readonly string[]) => {
    if (fullReconcile) pendingFullReconcile = true;
    for (const gatewayId of gatewayIds) pendingGatewayIds.add(gatewayId);
  };

  const hasPendingReconcile = () =>
    pendingFullReconcile || pendingGatewayIds.size > 0;
  const isActive = () => !stopped && !signal?.aborted;

  const scheduleAfterTick = () => {
    const runImmediate = immediateRequested;
    immediateRequested = false;
    if (!isActive() || !hasPendingReconcile() || retryTimer) return;
    if (runImmediate) {
      queueMicrotask(() => {
        if (isActive()) void tick();
      });
      return;
    }
    armDebouncedTick();
  };

  const handleTickFailure = (err: unknown, fullReconcile: boolean, gatewayIds: readonly string[]) => {
    if (!isActive()) return;
    requeueReconcile(fullReconcile, gatewayIds);
    recordReconcile("fail");
    const message = err instanceof Error ? err.message : String(err);
    const source = message.startsWith("(source=") ? "" : "(source=helm) ";
    deps.log(
      `[glm-controller] ⚠ reconcile tick failed: ${source}${message} — retry in ${retryMs}ms`,
    );
    immediateRequested = false;
    scheduleRetryTick();
  };

  const tick = async () => {
    if (inFlight || !isActive()) return;
    debounceTimer = clearTimer(debounceTimer);
    retryTimer = clearTimer(retryTimer);
    immediateRequested = false;
    const fullReconcile = pendingFullReconcile;
    const gatewayIds = [...pendingGatewayIds].sort(compareFingerprintKeys);
    if (!fullReconcile && gatewayIds.length === 0) return;
    pendingFullReconcile = false;
    pendingGatewayIds.clear();
    inFlight = true;
    try {
      if (gatewayIds.length > 0 && isActive()) await deps.reconcileGateways(gatewayIds, signal);
      if (fullReconcile && isActive()) await deps.reconcileAll(new Set(gatewayIds), signal);
      if (isActive()) recordReconcile("ok");
    } catch (err) {
      handleTickFailure(err, fullReconcile, gatewayIds);
    } finally {
      inFlight = false;
      scheduleAfterTick();
    }
  };

  const reconcileFingerprints = new Map<string, string>();
  const rootFingerprints = new Map<string, string>();
  const vmDiskSamples = new Map<string, VmDiskSample>();

  const unsubscribeRuntimes = deps.informer.subscribe("fleetRegistry", (delivery) => {
    if (stopped || signal?.aborted) return;
    recordVmDiskUsage(applyVmDiskDelivery(vmDiskSamples, delivery));
    scheduleChangedGateways(
      reconcileRelevantDeliveryGatewayIds(delivery, reconcileFingerprints),
      delivery.kind === "reset",
    );
  });

  const unsubscribeRoots = deps.informer.subscribe("gateways", (delivery) => {
    if (stopped || signal?.aborted) return;
    const changedGatewayIds = reconcileRelevantRootDeliveryGatewayIds(delivery, rootFingerprints);
    scheduleChangedGateways(changedGatewayIds, delivery.kind === "reset");
    if (changedGatewayIds.length > 0) scheduleDebouncedTick();
  });

  if (deps.safetyRefreshMs && deps.safetyRefreshMs > 0 && !stopped) {
    refreshTimer = setInterval(
      () => scheduleDebouncedTick(),
      deps.safetyRefreshMs,
    );
  }

  const stop = () => {
    if (stopped) return;
    stopped = true;
    signal?.removeEventListener("abort", stop);
    unsubscribeRuntimes();
    unsubscribeRoots();
    if (deps.tickRequests.fire === scheduleDebouncedTick) {
      deps.tickRequests.fire = undefined;
    }
    if (deps.tickRequests.fireImmediate === scheduleImmediateTick) {
      deps.tickRequests.fireImmediate = undefined;
    }
    if (deps.tickRequests.recheck === scheduleGatewayRecheck) {
      deps.tickRequests.recheck = undefined;
    }
    for (const timer of recheckTimers.values()) clearTimeout(timer);
    recheckTimers.clear();
    if (debounceTimer) clearTimeout(debounceTimer);
    if (retryTimer) clearTimeout(retryTimer);
    if (refreshTimer) clearInterval(refreshTimer);
    immediateRequested = false;
    pendingFullReconcile = false;
    pendingGatewayIds.clear();
  };
  if (stopped) {
    unsubscribeRuntimes();
    unsubscribeRoots();
  } else {
    signal?.addEventListener("abort", stop, { once: true });
  }
  return stop;
}
