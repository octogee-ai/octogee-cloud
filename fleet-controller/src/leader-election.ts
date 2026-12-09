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

export function createLeaseLeaderElector(deps: LeaseLeaderElectorDeps): LeaseLeaderElector {
  const leaseDurationSeconds = deps.leaseDurationSeconds ?? DEFAULT_LEASE_DURATION_SECONDS;
  const renewDeadlineSeconds = deps.renewDeadlineSeconds ?? DEFAULT_RENEW_DEADLINE_SECONDS;
  const retryPeriodMs = deps.retryPeriodMs ?? DEFAULT_RETRY_PERIOD_MS;
  const now = deps.now ?? Date.now;
  const collectionPath = leaseCollectionPath(deps.namespace);
  const objectPath = leaseObjectPath(deps.namespace, deps.leaseName);

  let stopped = false;
  let started = false;
  let isLeader = false;
  let leadershipTerm = 0;
  let holderIdentity: string | null = null;
  let transitions = 0;
  let currentLease: K8sLease | null = null;
  let lastRenewedAt = 0;
  let observedFingerprint = "";
  let observedAt = 0;
  let leadershipAbort: AbortController | null = null;
  let tickTimer: NodeJS.Timeout | null = null;
  let deadlineTimer: NodeJS.Timeout | null = null;
  let inFlight: Promise<void> | null = null;

  const clearTimers = () => {
    if (tickTimer !== null) {
      clearTimeout(tickTimer);
      tickTimer = null;
    }
    if (deadlineTimer !== null) {
      clearTimeout(deadlineTimer);
      deadlineTimer = null;
    }
  };

  const stepDown = (reason: string) => {
    if (!isLeader) return;
    isLeader = false;
    leadershipTerm += 1;
    if (deadlineTimer !== null) {
      clearTimeout(deadlineTimer);
      deadlineTimer = null;
    }
    const controller = leadershipAbort;
    leadershipAbort = null;
    if (controller && !controller.signal.aborted) {
      controller.abort(new Error(reason));
    }
    deps.log(`[leader-election] stepped down lease=${deps.leaseName} identity=${deps.identity}: ${reason}`);
    void Promise.resolve(deps.onStoppedLeading()).catch((error: unknown) => {
      deps.log(`[leader-election] onStoppedLeading error: ${error instanceof Error ? error.message : String(error)}`);
    });
  };

  const armRenewDeadline = () => {
    if (deadlineTimer !== null) {
      clearTimeout(deadlineTimer);
      deadlineTimer = null;
    }
    if (!isLeader || stopped) return;
    const remainingMs = Math.max(0, lastRenewedAt + renewDeadlineSeconds * 1_000 - now());
    deadlineTimer = setTimeout(() => {
      deadlineTimer = null;
      if (!isLeader || stopped) return;
      if (now() >= lastRenewedAt + renewDeadlineSeconds * 1_000) {
        stepDown(`lease renewal deadline (${renewDeadlineSeconds}s) exceeded`);
      } else {
        armRenewDeadline();
      }
    }, remainingMs);
  };

  const enterLeadership = (lease: K8sLease, acquiredAtMs: number) => {
    currentLease = lease;
    holderIdentity = lease.spec.holderIdentity ?? deps.identity;
    transitions = lease.spec.leaseTransitions ?? transitions;
    lastRenewedAt = acquiredAtMs;
    if (!isLeader) {
      isLeader = true;
      leadershipTerm += 1;
      leadershipAbort = new AbortController();
      deps.log(`[leader-election] acquired lease=${deps.leaseName} identity=${deps.identity} transitions=${transitions}`);
      void Promise.resolve(deps.onStartedLeading(leadershipAbort.signal)).catch((error: unknown) => {
        deps.log(`[leader-election] onStartedLeading error: ${error instanceof Error ? error.message : String(error)}`);
      });
    }
    armRenewDeadline();
  };

  const recordObservation = (lease: K8sLease, observedNow: number) => {
    currentLease = lease;
    holderIdentity = lease.spec.holderIdentity || null;
    transitions = lease.spec.leaseTransitions ?? 0;
    const fingerprint = `${lease.spec.holderIdentity ?? ""}|${lease.spec.renewTime ?? ""}|${lease.spec.leaseTransitions ?? 0}`;
    if (fingerprint !== observedFingerprint) {
      observedFingerprint = fingerprint;
      observedAt = observedNow;
    }
  };

  const isLeaseExpired = (lease: K8sLease, currentMs: number): boolean => {
    const holder = lease.spec.holderIdentity ?? "";
    if (holder.length === 0 || holder === deps.identity) return true;
    const durationMs = (lease.spec.leaseDurationSeconds ?? leaseDurationSeconds) * 1_000;
    if (currentMs >= observedAt + durationMs) return true;
    const renewMs = parseMicroTime(lease.spec.renewTime);
    if (renewMs !== null && currentMs >= renewMs + durationMs) return true;
    return false;
  };

  const tryAcquire = async (): Promise<void> => {
    const currentMs = now();
    const existing = await deps.client.get<K8sLease>(objectPath);
    if (stopped) return;

    const microNow = formatMicroTime(currentMs);
    if (existing === null) {
      const candidate: K8sLease = {
        apiVersion: "coordination.k8s.io/v1",
        kind: "Lease",
        metadata: { name: deps.leaseName, namespace: deps.namespace },
        spec: {
          holderIdentity: deps.identity,
          leaseDurationSeconds,
          acquireTime: microNow,
          renewTime: microNow,
          leaseTransitions: 0,
        },
      };
      try {
        const created = await deps.client.create<K8sLease>(collectionPath, candidate);
        currentLease = created;
        if (!stopped) enterLeadership(created, currentMs);
      } catch (error) {
        if (error instanceof K8sApiError && error.statusCode === 409) return;
        throw error;
      }
      return;
    }

    recordObservation(existing, currentMs);
    if (!isLeaseExpired(existing, currentMs)) return;

    const sameHolder = existing.spec.holderIdentity === deps.identity;
    const nextTransitions = sameHolder
      ? (existing.spec.leaseTransitions ?? 0)
      : (existing.spec.leaseTransitions ?? 0) + 1;
    const updated: K8sLease = {
      apiVersion: "coordination.k8s.io/v1",
      kind: "Lease",
      metadata: {
        name: deps.leaseName,
        namespace: deps.namespace,
        resourceVersion: existing.metadata.resourceVersion,
      },
      spec: {
        holderIdentity: deps.identity,
        leaseDurationSeconds,
        acquireTime: sameHolder ? (existing.spec.acquireTime ?? microNow) : microNow,
        renewTime: microNow,
        leaseTransitions: nextTransitions,
      },
    };
    try {
      const saved = await deps.client.replace<K8sLease>(objectPath, updated);
      currentLease = saved;
      if (!stopped) enterLeadership(saved, currentMs);
    } catch (error) {
      if (error instanceof K8sApiError && error.statusCode === 409) return;
      throw error;
    }
  };

  const tryRenew = async (): Promise<void> => {
    const currentMs = now();
    const deadlineAt = lastRenewedAt + renewDeadlineSeconds * 1_000;
    const remainingMs = deadlineAt - currentMs;
    if (remainingMs <= 0) {
      stepDown(`lease renewal deadline (${renewDeadlineSeconds}s) exceeded`);
      return;
    }

    const term = leadershipTerm;
    const termSignal = leadershipAbort?.signal;
    const renewAbort = new AbortController();
    const onTermAbort = () => renewAbort.abort(termSignal?.reason ?? new Error("leadership lost"));
    termSignal?.addEventListener("abort", onTermAbort, { once: true });
    const renewTimer = setTimeout(() => {
      renewAbort.abort(new Error(`lease renewal timed out after ${remainingMs}ms`));
    }, remainingMs);

    try {
      const active = currentLease ?? (await deps.client.get<K8sLease>(objectPath, renewAbort.signal));
      if (stopped || !isLeader || leadershipTerm !== term) return;
      if (active === null || active.spec.holderIdentity !== deps.identity) {
        holderIdentity = active?.spec.holderIdentity || null;
        stepDown(`lease holder changed to ${holderIdentity ?? "none"}`);
        return;
      }

      const microNow = formatMicroTime(currentMs);
      const renewedPayload: K8sLease = {
        apiVersion: "coordination.k8s.io/v1",
        kind: "Lease",
        metadata: {
          name: deps.leaseName,
          namespace: deps.namespace,
          resourceVersion: active.metadata.resourceVersion,
        },
        spec: {
          holderIdentity: deps.identity,
          leaseDurationSeconds,
          acquireTime: active.spec.acquireTime ?? microNow,
          renewTime: microNow,
          leaseTransitions: active.spec.leaseTransitions ?? transitions,
        },
      };

      const saved = await deps.client.replace<K8sLease>(objectPath, renewedPayload, renewAbort.signal);
      currentLease = saved;
      if (stopped || !isLeader || leadershipTerm !== term) return;
      if (now() >= deadlineAt) {
        stepDown(`lease renewal deadline (${renewDeadlineSeconds}s) exceeded`);
        return;
      }
      enterLeadership(saved, currentMs);
    } catch (error) {
      if (stopped || !isLeader || leadershipTerm !== term) return;
      if (error instanceof K8sApiError && (error.statusCode === 409 || error.statusCode === 404)) {
        const fresh = await deps.client.get<K8sLease>(objectPath).catch(() => null);
        if (fresh === null || fresh.spec.holderIdentity !== deps.identity) {
          holderIdentity = fresh?.spec.holderIdentity || null;
          currentLease = fresh;
          stepDown(`lease taken over by ${holderIdentity ?? "none"}`);
          return;
        }
        currentLease = fresh;
      }
      if (now() >= deadlineAt) {
        stepDown(`lease renewal failed past deadline: ${error instanceof Error ? error.message : String(error)}`);
        return;
      }
      throw error;
    } finally {
      clearTimeout(renewTimer);
      termSignal?.removeEventListener("abort", onTermAbort);
    }
  };

  const scheduleNext = () => {
    if (stopped) return;
    tickTimer = setTimeout(() => {
      tickTimer = null;
      void runTick();
    }, retryPeriodMs);
  };

  const runTick = async (): Promise<void> => {
    if (stopped) return;
    const work = (async () => {
      try {
        if (isLeader) await tryRenew();
        else await tryAcquire();
      } catch (error) {
        if (stopped) return;
        deps.log(`[leader-election] tick error lease=${deps.leaseName}: ${error instanceof Error ? error.message : String(error)}`);
        if (isLeader && now() >= lastRenewedAt + renewDeadlineSeconds * 1_000) {
          stepDown(`lease renewal deadline (${renewDeadlineSeconds}s) exceeded`);
        }
      } finally {
        scheduleNext();
      }
    })();
    inFlight = work;
    await work;
    if (inFlight === work) inFlight = null;
  };

  return {
    start() {
      if (started || stopped) return;
      started = true;
      void runTick();
    },

    async stop(): Promise<void> {
      if (stopped) return;
      stopped = true;
      const wasLeader = isLeader;
      clearTimers();
      if (wasLeader) {
        stepDown("controller shutting down");
      }
      if (inFlight) {
        await inFlight.catch(() => undefined);
      }
      const leaseToRelease = currentLease;
      if (leaseToRelease && leaseToRelease.spec.holderIdentity === deps.identity) {
        const microNow = formatMicroTime(now());
        const released: K8sLease = {
          apiVersion: "coordination.k8s.io/v1",
          kind: "Lease",
          metadata: {
            name: deps.leaseName,
            namespace: deps.namespace,
            resourceVersion: leaseToRelease.metadata.resourceVersion,
          },
          spec: {
            holderIdentity: "",
            leaseDurationSeconds: 1,
            acquireTime: leaseToRelease.spec.acquireTime ?? microNow,
            renewTime: microNow,
            leaseTransitions: leaseToRelease.spec.leaseTransitions ?? transitions,
          },
        };
        await deps.client.replace<K8sLease>(objectPath, released).catch(() => undefined);
      }
    },

    getStatus(): LeaderStatus {
      return {
        isLeader,
        identity: deps.identity,
        holderIdentity,
        leaseName: deps.leaseName,
        transitions,
      };
    },
  };
}
