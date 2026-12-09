import { randomUUID } from "node:crypto";
import { hostname } from "node:os";
import { K8sApiError, type K8sApiClient } from "./k8s-api-client.js";

export const DEFAULT_LEASE_NAME = "glm-controller-leader";
export const DEFAULT_LEASE_DURATION_SECONDS = 15;
export const DEFAULT_RENEW_DEADLINE_SECONDS = 10;
export const DEFAULT_RETRY_PERIOD_MS = 2_000;

export interface K8sLeaseSpec {
  holderIdentity?: string;
  leaseDurationSeconds?: number;
  acquireTime?: string;
  renewTime?: string;
  leaseTransitions?: number;
}

export interface K8sLease {
  apiVersion: "coordination.k8s.io/v1";
  kind: "Lease";
  metadata: {
    name: string;
    namespace: string;
    resourceVersion?: string;
  };
  spec: K8sLeaseSpec;
}

export interface LeaderElectionConfig {
  readonly enabled: boolean;
  readonly namespace: string;
  readonly leaseName: string;
  readonly identity: string;
  readonly leaseDurationSeconds: number;
  readonly renewDeadlineSeconds: number;
  readonly retryPeriodMs: number;
}

export interface LeaderStatus {
  readonly isLeader: boolean;
  readonly identity: string;
  readonly holderIdentity: string | null;
  readonly leaseName: string;
  readonly transitions: number;
}

export interface LeaseLeaderElectorDeps {
  readonly client: K8sApiClient;
  readonly namespace: string;
  readonly leaseName: string;
  readonly identity: string;
  readonly leaseDurationSeconds?: number;
  readonly renewDeadlineSeconds?: number;
  readonly retryPeriodMs?: number;
  readonly now?: () => number;
  readonly log: (message: string) => void;
  readonly onStartedLeading: (signal: AbortSignal) => void | Promise<void>;
  readonly onStoppedLeading: () => void | Promise<void>;
}

export interface LeaseLeaderElector {
  start(): void;
  stop(): Promise<void>;
  getStatus(): LeaderStatus;
}

function parsePositiveInt(raw: string | undefined, fallback: number): number {
  if (!raw || raw.trim().length === 0) return fallback;
  const parsed = Number.parseInt(raw, 10);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : fallback;
}

export function createLeaderElectionConfigFromEnv(
  env: Readonly<Record<string, string | undefined>>,
  namespace: string,
): LeaderElectionConfig {
  const enabled = env.LEADER_ELECTION_ENABLED !== "false";
  const identity =
    env.POD_NAME?.trim() ||
    `${hostname()}-${randomUUID().slice(0, 8)}`;
  return {
    enabled,
    namespace,
    leaseName: env.LEADER_ELECTION_LEASE_NAME?.trim() || DEFAULT_LEASE_NAME,
    identity,
    leaseDurationSeconds: parsePositiveInt(
      env.LEADER_ELECTION_LEASE_DURATION_SECONDS,
      DEFAULT_LEASE_DURATION_SECONDS,
    ),
    renewDeadlineSeconds: parsePositiveInt(
      env.LEADER_ELECTION_RENEW_DEADLINE_SECONDS,
      DEFAULT_RENEW_DEADLINE_SECONDS,
    ),
    retryPeriodMs: parsePositiveInt(
      env.LEADER_ELECTION_RETRY_PERIOD_MS,
      DEFAULT_RETRY_PERIOD_MS,
    ),
  };
}

function formatMicroTime(epochMs: number): string {
  const iso = new Date(epochMs).toISOString();
  return iso.replace(/(\.\d{3})Z$/, "$1000Z");
}

function parseMicroTime(value: string | undefined): number | null {
  if (!value) return null;
  const ms = Date.parse(value);
  return Number.isFinite(ms) ? ms : null;
}

function leaseCollectionPath(namespace: string): string {
  return `/apis/coordination.k8s.io/v1/namespaces/${encodeURIComponent(namespace)}/leases`;
}

function leaseObjectPath(namespace: string, leaseName: string): string {
  return `${leaseCollectionPath(namespace)}/${encodeURIComponent(leaseName)}`;
}

function buildLeasePayload(
  deps: Pick<LeaseLeaderElectorDeps, "namespace" | "leaseName" | "identity">,
  opts: {
    leaseDurationSeconds: number;
    microNow: string;
    resourceVersion?: string;
    acquireTime?: string;
    leaseTransitions: number;
    holderIdentity?: string;
  },
): K8sLease {
  return {
    apiVersion: "coordination.k8s.io/v1",
    kind: "Lease",
    metadata: {
      name: deps.leaseName,
      namespace: deps.namespace,
      ...(opts.resourceVersion ? { resourceVersion: opts.resourceVersion } : {}),
    },
    spec: {
      holderIdentity: opts.holderIdentity ?? deps.identity,
      leaseDurationSeconds: opts.leaseDurationSeconds,
      acquireTime: opts.acquireTime ?? opts.microNow,
      renewTime: opts.microNow,
      leaseTransitions: opts.leaseTransitions,
    },
  };
}

interface ElectorRuntime {
  readonly deps: LeaseLeaderElectorDeps;
  readonly leaseDurationSeconds: number;
  readonly renewDeadlineSeconds: number;
  readonly retryPeriodMs: number;
  readonly now: () => number;
  readonly collectionPath: string;
  readonly objectPath: string;
  stopped: boolean;
  started: boolean;
  isLeader: boolean;
  leadershipTerm: number;
  holderIdentity: string | null;
  transitions: number;
  currentLease: K8sLease | null;
  lastRenewedAt: number;
  observedFingerprint: string;
  observedAt: number;
  leadershipAbort: AbortController | null;
  tickTimer: NodeJS.Timeout | null;
  deadlineTimer: NodeJS.Timeout | null;
  inFlight: Promise<void> | null;
}

function clearElectorTimers(state: ElectorRuntime): void {
  if (state.tickTimer !== null) {
    clearTimeout(state.tickTimer);
    state.tickTimer = null;
  }
  if (state.deadlineTimer !== null) {
    clearTimeout(state.deadlineTimer);
    state.deadlineTimer = null;
  }
}

function stepDownElector(state: ElectorRuntime, reason: string): void {
  if (!state.isLeader) return;
  state.isLeader = false;
  state.leadershipTerm += 1;
  if (state.deadlineTimer !== null) {
    clearTimeout(state.deadlineTimer);
    state.deadlineTimer = null;
  }
  const controller = state.leadershipAbort;
  state.leadershipAbort = null;
  if (controller && !controller.signal.aborted) {
    controller.abort(new Error(reason));
  }
  state.deps.log(`[leader-election] stepped down lease=${state.deps.leaseName} identity=${state.deps.identity}: ${reason}`);
  void Promise.resolve(state.deps.onStoppedLeading()).catch((error: unknown) => {
    state.deps.log(`[leader-election] onStoppedLeading error: ${error instanceof Error ? error.message : String(error)}`);
  });
}

function armElectorRenewDeadline(state: ElectorRuntime): void {
  if (state.deadlineTimer !== null) {
    clearTimeout(state.deadlineTimer);
    state.deadlineTimer = null;
  }
  if (!state.isLeader || state.stopped) return;
  const remainingMs = Math.max(0, state.lastRenewedAt + state.renewDeadlineSeconds * 1_000 - state.now());
  state.deadlineTimer = setTimeout(() => {
    state.deadlineTimer = null;
    if (!state.isLeader || state.stopped) return;
    if (state.now() >= state.lastRenewedAt + state.renewDeadlineSeconds * 1_000) {
      stepDownElector(state, `lease renewal deadline (${state.renewDeadlineSeconds}s) exceeded`);
    } else {
      armElectorRenewDeadline(state);
    }
  }, remainingMs);
}

function enterElectorLeadership(state: ElectorRuntime, lease: K8sLease, acquiredAtMs: number): void {
  state.currentLease = lease;
  state.holderIdentity = lease.spec.holderIdentity ?? state.deps.identity;
  state.transitions = lease.spec.leaseTransitions ?? state.transitions;
  state.lastRenewedAt = acquiredAtMs;
  if (!state.isLeader) {
    state.isLeader = true;
    state.leadershipTerm += 1;
    state.leadershipAbort = new AbortController();
    state.deps.log(`[leader-election] acquired lease=${state.deps.leaseName} identity=${state.deps.identity} transitions=${state.transitions}`);
    void Promise.resolve(state.deps.onStartedLeading(state.leadershipAbort.signal)).catch((error: unknown) => {
      state.deps.log(`[leader-election] onStartedLeading error: ${error instanceof Error ? error.message : String(error)}`);
    });
  }
  armElectorRenewDeadline(state);
}

function recordLeaseObservation(state: ElectorRuntime, lease: K8sLease, observedNow: number): void {
  state.currentLease = lease;
  state.holderIdentity = lease.spec.holderIdentity || null;
  state.transitions = lease.spec.leaseTransitions ?? 0;
  const fingerprint = `${lease.spec.holderIdentity ?? ""}|${lease.spec.renewTime ?? ""}|${lease.spec.leaseTransitions ?? 0}`;
  if (fingerprint !== state.observedFingerprint) {
    state.observedFingerprint = fingerprint;
    state.observedAt = observedNow;
  }
}

function isLeaseExpiredForElector(state: ElectorRuntime, lease: K8sLease, currentMs: number): boolean {
  const holder = lease.spec.holderIdentity ?? "";
  if (holder.length === 0 || holder === state.deps.identity) return true;
  const durationMs = (lease.spec.leaseDurationSeconds ?? state.leaseDurationSeconds) * 1_000;
  if (currentMs >= state.observedAt + durationMs) return true;
  const renewMs = parseMicroTime(lease.spec.renewTime);
  return renewMs !== null && currentMs >= renewMs + durationMs;
}

async function createOrReplaceLeaseAcquire(
  state: ElectorRuntime,
  existing: K8sLease | null,
  currentMs: number,
): Promise<void> {
  const microNow = formatMicroTime(currentMs);
  try {
    if (existing === null) {
      const candidate = buildLeasePayload(state.deps, {
        leaseDurationSeconds: state.leaseDurationSeconds,
        microNow,
        leaseTransitions: 0,
      });
      const created = await state.deps.client.create<K8sLease>(state.collectionPath, candidate);
      state.currentLease = created;
      if (!state.stopped) enterElectorLeadership(state, created, currentMs);
      return;
    }
    const sameHolder = existing.spec.holderIdentity === state.deps.identity;
    const baseTransitions = existing.spec.leaseTransitions ?? 0;
    const updated = buildLeasePayload(state.deps, {
      leaseDurationSeconds: state.leaseDurationSeconds,
      microNow,
      resourceVersion: existing.metadata.resourceVersion,
      acquireTime: sameHolder ? (existing.spec.acquireTime ?? microNow) : microNow,
      leaseTransitions: sameHolder ? baseTransitions : baseTransitions + 1,
    });
    const saved = await state.deps.client.replace<K8sLease>(state.objectPath, updated);
    state.currentLease = saved;
    if (!state.stopped) enterElectorLeadership(state, saved, currentMs);
  } catch (error) {
    if (error instanceof K8sApiError && error.statusCode === 409) return;
    throw error;
  }
}

async function tryAcquireLease(state: ElectorRuntime): Promise<void> {
  const currentMs = state.now();
  const existing = await state.deps.client.get<K8sLease>(state.objectPath);
  if (state.stopped) return;
  if (existing !== null) {
    recordLeaseObservation(state, existing, currentMs);
    if (!isLeaseExpiredForElector(state, existing, currentMs)) return;
  }
  await createOrReplaceLeaseAcquire(state, existing, currentMs);
}

async function handleLeaseRenewConflict(state: ElectorRuntime, error: unknown, deadlineAt: number): Promise<void> {
  if (error instanceof K8sApiError && (error.statusCode === 409 || error.statusCode === 404)) {
    const fresh = await state.deps.client.get<K8sLease>(state.objectPath).catch(() => null);
    if (fresh === null || fresh.spec.holderIdentity !== state.deps.identity) {
      state.holderIdentity = fresh?.spec.holderIdentity || null;
      state.currentLease = fresh;
      stepDownElector(state, `lease taken over by ${state.holderIdentity ?? "none"}`);
      return;
    }
    state.currentLease = fresh;
  }
  if (state.now() >= deadlineAt) {
    stepDownElector(state, `lease renewal failed past deadline: ${error instanceof Error ? error.message : String(error)}`);
    return;
  }
  throw error;
}

function isSameLeaderTerm(state: ElectorRuntime, term: number): boolean {
  return !state.stopped && state.isLeader && state.leadershipTerm === term;
}

async function replaceActiveLease(
  state: ElectorRuntime,
  term: number,
  currentMs: number,
  deadlineAt: number,
  signal: AbortSignal,
): Promise<void> {
  const active = state.currentLease ?? (await state.deps.client.get<K8sLease>(state.objectPath, signal));
  if (!isSameLeaderTerm(state, term)) return;
  if (active === null || active.spec.holderIdentity !== state.deps.identity) {
    state.holderIdentity = active?.spec.holderIdentity || null;
    stepDownElector(state, `lease holder changed to ${state.holderIdentity ?? "none"}`);
    return;
  }
  const microNow = formatMicroTime(currentMs);
  const renewedPayload = buildLeasePayload(state.deps, {
    leaseDurationSeconds: state.leaseDurationSeconds,
    microNow,
    resourceVersion: active.metadata.resourceVersion,
    acquireTime: active.spec.acquireTime ?? microNow,
    leaseTransitions: active.spec.leaseTransitions ?? state.transitions,
  });
  const saved = await state.deps.client.replace<K8sLease>(state.objectPath, renewedPayload, signal);
  state.currentLease = saved;
  if (!isSameLeaderTerm(state, term)) return;
  if (state.now() >= deadlineAt) {
    stepDownElector(state, `lease renewal deadline (${state.renewDeadlineSeconds}s) exceeded`);
    return;
  }
  enterElectorLeadership(state, saved, currentMs);
}

async function tryRenewLease(state: ElectorRuntime): Promise<void> {
  const currentMs = state.now();
  const deadlineAt = state.lastRenewedAt + state.renewDeadlineSeconds * 1_000;
  const remainingMs = deadlineAt - currentMs;
  if (remainingMs <= 0) {
    stepDownElector(state, `lease renewal deadline (${state.renewDeadlineSeconds}s) exceeded`);
    return;
  }
  const term = state.leadershipTerm;
  const termSignal = state.leadershipAbort?.signal;
  const renewAbort = new AbortController();
  const onTermAbort = () => renewAbort.abort(termSignal?.reason ?? new Error("leadership lost"));
  termSignal?.addEventListener("abort", onTermAbort, { once: true });
  const renewTimer = setTimeout(() => {
    renewAbort.abort(new Error(`lease renewal timed out after ${remainingMs}ms`));
  }, remainingMs);

  try {
    await replaceActiveLease(state, term, currentMs, deadlineAt, renewAbort.signal);
  } catch (error) {
    if (!isSameLeaderTerm(state, term)) return;
    await handleLeaseRenewConflict(state, error, deadlineAt);
  } finally {
    clearTimeout(renewTimer);
    termSignal?.removeEventListener("abort", onTermAbort);
  }
}

export function createLeaseLeaderElector(deps: LeaseLeaderElectorDeps): LeaseLeaderElector {
  const state: ElectorRuntime = {
    deps,
    leaseDurationSeconds: deps.leaseDurationSeconds ?? DEFAULT_LEASE_DURATION_SECONDS,
    renewDeadlineSeconds: deps.renewDeadlineSeconds ?? DEFAULT_RENEW_DEADLINE_SECONDS,
    retryPeriodMs: deps.retryPeriodMs ?? DEFAULT_RETRY_PERIOD_MS,
    now: deps.now ?? Date.now,
    collectionPath: leaseCollectionPath(deps.namespace),
    objectPath: leaseObjectPath(deps.namespace, deps.leaseName),
    stopped: false,
    started: false,
    isLeader: false,
    leadershipTerm: 0,
    holderIdentity: null,
    transitions: 0,
    currentLease: null,
    lastRenewedAt: 0,
    observedFingerprint: "",
    observedAt: 0,
    leadershipAbort: null,
    tickTimer: null,
    deadlineTimer: null,
    inFlight: null,
  };

  const scheduleNext = () => {
    if (state.stopped) return;
    state.tickTimer = setTimeout(() => {
      state.tickTimer = null;
      void runTick();
    }, state.retryPeriodMs);
  };

  const runTick = async (): Promise<void> => {
    if (state.stopped) return;
    const work = (async () => {
      try {
        if (state.isLeader) await tryRenewLease(state);
        else await tryAcquireLease(state);
      } catch (error) {
        if (state.stopped) return;
        deps.log(`[leader-election] tick error lease=${deps.leaseName}: ${error instanceof Error ? error.message : String(error)}`);
        if (state.isLeader && state.now() >= state.lastRenewedAt + state.renewDeadlineSeconds * 1_000) {
          stepDownElector(state, `lease renewal deadline (${state.renewDeadlineSeconds}s) exceeded`);
        }
      } finally {
        scheduleNext();
      }
    })();
    state.inFlight = work;
    await work;
    if (state.inFlight === work) state.inFlight = null;
  };

  return {
    start() {
      if (state.started || state.stopped) return;
      state.started = true;
      void runTick();
    },

    async stop(): Promise<void> {
      if (state.stopped) return;
      state.stopped = true;
      const wasLeader = state.isLeader;
      clearElectorTimers(state);
      if (wasLeader) stepDownElector(state, "controller shutting down");
      if (state.inFlight) await state.inFlight.catch(() => undefined);
      const leaseToRelease = state.currentLease;
      if (leaseToRelease && leaseToRelease.spec.holderIdentity === deps.identity) {
        const microNow = formatMicroTime(state.now());
        const released = buildLeasePayload(deps, {
          holderIdentity: "",
          leaseDurationSeconds: 1,
          microNow,
          resourceVersion: leaseToRelease.metadata.resourceVersion,
          acquireTime: leaseToRelease.spec.acquireTime ?? microNow,
          leaseTransitions: leaseToRelease.spec.leaseTransitions ?? state.transitions,
        });
        await deps.client.replace<K8sLease>(state.objectPath, released).catch(() => undefined);
      }
    },

    getStatus(): LeaderStatus {
      return {
        isLeader: state.isLeader,
        identity: deps.identity,
        holderIdentity: state.holderIdentity,
        leaseName: deps.leaseName,
        transitions: state.transitions,
      };
    },
  };
}
