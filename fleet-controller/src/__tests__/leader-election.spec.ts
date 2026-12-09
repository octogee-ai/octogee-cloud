import { afterEach, describe, expect, it, vi } from "vitest";
import {
  DEFAULT_LEASE_DURATION_SECONDS,
  DEFAULT_LEASE_NAME,
  DEFAULT_RENEW_DEADLINE_SECONDS,
  DEFAULT_RETRY_PERIOD_MS,
  createLeaderElectionConfigFromEnv,
  createLeaseLeaderElector,
  type K8sLease,
} from "../leader-election.js";
import { createK8sApiClient, type K8sHttpRequest, type K8sHttpResponse, type K8sTransport } from "../k8s-api-client.js";

class InMemoryLeaseServer {
  private leases = new Map<string, K8sLease>();
  private rv = 0;
  failRequests = false;
  requestCount = 0;

  transport(): K8sTransport {
    return {
      request: async (req: K8sHttpRequest): Promise<K8sHttpResponse> => {
        this.requestCount += 1;
        if (this.failRequests) {
          return { status: 503, headers: {}, body: JSON.stringify({ reason: "ServiceUnavailable" }) };
        }
        const match = /^\/apis\/coordination\.k8s\.io\/v1\/namespaces\/([^/]+)\/leases(?:\/([^/]+))?$/.exec(req.path);
        if (!match) {
          return { status: 404, headers: {}, body: JSON.stringify({ reason: "NotFound" }) };
        }
        const ns = decodeURIComponent(match[1]!);
        const name = match[2] ? decodeURIComponent(match[2]) : undefined;
        const key = (leaseName: string) => `${ns}/${leaseName}`;

        if (req.method === "GET" && name) {
          const found = this.leases.get(key(name));
          if (!found) return { status: 404, headers: {}, body: JSON.stringify({ reason: "NotFound" }) };
          return { status: 200, headers: {}, body: JSON.stringify(found) };
        }

        if (req.method === "POST" && !name) {
          const incoming = JSON.parse(req.body ?? "{}") as K8sLease;
          const leaseKey = key(incoming.metadata.name);
          if (this.leases.has(leaseKey)) {
            return { status: 409, headers: {}, body: JSON.stringify({ reason: "AlreadyExists" }) };
          }
          this.rv += 1;
          const created: K8sLease = {
            ...incoming,
            metadata: { ...incoming.metadata, namespace: ns, resourceVersion: String(this.rv) },
          };
          this.leases.set(leaseKey, created);
          return { status: 201, headers: {}, body: JSON.stringify(created) };
        }

        if (req.method === "PUT" && name) {
          const leaseKey = key(name);
          const existing = this.leases.get(leaseKey);
          if (!existing) {
            return { status: 404, headers: {}, body: JSON.stringify({ reason: "NotFound" }) };
          }
          const incoming = JSON.parse(req.body ?? "{}") as K8sLease;
          if (incoming.metadata.resourceVersion !== existing.metadata.resourceVersion) {
            return { status: 409, headers: {}, body: JSON.stringify({ reason: "Conflict" }) };
          }
          this.rv += 1;
          const updated: K8sLease = {
            ...incoming,
            metadata: { ...incoming.metadata, namespace: ns, name, resourceVersion: String(this.rv) },
          };
          this.leases.set(leaseKey, updated);
          return { status: 200, headers: {}, body: JSON.stringify(updated) };
        }

        return { status: 405, headers: {}, body: "" };
      },
      watch: async () => ({ lines: (async function* () {})(), close: () => {} }),
    };
  }

  getLease(ns: string, name: string): K8sLease | undefined {
    return this.leases.get(`${ns}/${name}`);
  }

  stealLease(ns: string, name: string, newHolder: string, nowIso: string): void {
    const existing = this.leases.get(`${ns}/${name}`);
    this.rv += 1;
    this.leases.set(`${ns}/${name}`, {
      apiVersion: "coordination.k8s.io/v1",
      kind: "Lease",
      metadata: { name, namespace: ns, resourceVersion: String(this.rv) },
      spec: {
        holderIdentity: newHolder,
        leaseDurationSeconds: existing?.spec.leaseDurationSeconds ?? 15,
        acquireTime: nowIso,
        renewTime: nowIso,
        leaseTransitions: (existing?.spec.leaseTransitions ?? 0) + 1,
      },
    });
  }
}

describe("createLeaderElectionConfigFromEnv", () => {
  it("uses HA defaults (15s lease, 10s renew deadline, 2000ms retry period)", () => {
    const config = createLeaderElectionConfigFromEnv(
      { POD_NAME: "glm-controller-abc" },
      "octogee",
    );
    expect(config).toEqual({
      enabled: true,
      namespace: "octogee",
      leaseName: DEFAULT_LEASE_NAME,
      identity: "glm-controller-abc",
      leaseDurationSeconds: DEFAULT_LEASE_DURATION_SECONDS,
      renewDeadlineSeconds: DEFAULT_RENEW_DEADLINE_SECONDS,
      retryPeriodMs: DEFAULT_RETRY_PERIOD_MS,
    });
    expect(DEFAULT_LEASE_DURATION_SECONDS).toBe(15);
    expect(DEFAULT_RENEW_DEADLINE_SECONDS).toBe(10);
    expect(DEFAULT_RETRY_PERIOD_MS).toBe(2000);
  });

  it("allows disabling leader election explicitly", () => {
    const config = createLeaderElectionConfigFromEnv(
      { LEADER_ELECTION_ENABLED: "false", POD_NAME: "local" },
      "octogee",
    );
    expect(config.enabled).toBe(false);
  });
});

describe("createLeaseLeaderElector", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it("creates a Lease, elects one leader among two contenders, and transfers leadership on graceful stop", async () => {
    vi.useFakeTimers();
    let clockMs = Date.parse("2026-12-09T18:00:00.000Z");
    const now = () => clockMs;
    const server = new InMemoryLeaseServer();
    const client = createK8sApiClient(server.transport());

    const leaderASignals: AbortSignal[] = [];
    const leaderBSignals: AbortSignal[] = [];
    const onStopA = vi.fn();
    const onStopB = vi.fn();

    const electorA = createLeaseLeaderElector({
      client,
      namespace: "octogee",
      leaseName: "glm-controller-leader",
      identity: "pod-a",
      leaseDurationSeconds: 15,
      renewDeadlineSeconds: 10,
      retryPeriodMs: 2_000,
      now,
      log: vi.fn(),
      onStartedLeading: (signal) => { leaderASignals.push(signal); },
      onStoppedLeading: onStopA,
    });
    const electorB = createLeaseLeaderElector({
      client,
      namespace: "octogee",
      leaseName: "glm-controller-leader",
      identity: "pod-b",
      leaseDurationSeconds: 15,
      renewDeadlineSeconds: 10,
      retryPeriodMs: 2_000,
      now,
      log: vi.fn(),
      onStartedLeading: (signal) => { leaderBSignals.push(signal); },
      onStoppedLeading: onStopB,
    });

    electorA.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(electorA.getStatus().isLeader).toBe(true);
    expect(electorA.getStatus().holderIdentity).toBe("pod-a");
    expect(leaderASignals[0]?.aborted).toBe(false);

    electorB.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(electorB.getStatus().isLeader).toBe(false);
    expect(electorB.getStatus().holderIdentity).toBe("pod-a");
    expect(leaderBSignals).toHaveLength(0);

    clockMs += 2_000;
    await vi.advanceTimersByTimeAsync(2_000);
    expect(electorA.getStatus().isLeader).toBe(true);
    expect(electorB.getStatus().isLeader).toBe(false);

    await electorA.stop();
    expect(leaderASignals[0]?.aborted).toBe(true);
    expect(onStopA).toHaveBeenCalledTimes(1);
    expect(electorA.getStatus().isLeader).toBe(false);

    clockMs += 2_000;
    await vi.advanceTimersByTimeAsync(2_000);
    expect(electorB.getStatus().isLeader).toBe(true);
    expect(electorB.getStatus().holderIdentity).toBe("pod-b");
    expect(leaderBSignals[0]?.aborted).toBe(false);

    await electorB.stop();
    expect(leaderBSignals[0]?.aborted).toBe(true);
    expect(onStopB).toHaveBeenCalledTimes(1);
  });

  it("aborts AbortSignal and steps down immediately when lease renewal fails past renewDeadlineSeconds", async () => {
    vi.useFakeTimers();
    let clockMs = Date.parse("2026-12-09T18:00:00.000Z");
    const now = () => clockMs;
    const server = new InMemoryLeaseServer();
    const client = createK8sApiClient(server.transport());

    const signals: AbortSignal[] = [];
    const stopped = vi.fn();

    const elector = createLeaseLeaderElector({
      client,
      namespace: "octogee",
      leaseName: "glm-controller-leader",
      identity: "pod-a",
      leaseDurationSeconds: 15,
      renewDeadlineSeconds: 10,
      retryPeriodMs: 2_000,
      now,
      log: vi.fn(),
      onStartedLeading: (signal) => { signals.push(signal); },
      onStoppedLeading: stopped,
    });

    elector.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(elector.getStatus().isLeader).toBe(true);
    expect(signals).toHaveLength(1);
    expect(signals[0]!.aborted).toBe(false);

    server.failRequests = true;

    for (let elapsed = 0; elapsed < 8_000; elapsed += 2_000) {
      clockMs += 2_000;
      await vi.advanceTimersByTimeAsync(2_000);
    }
    expect(elector.getStatus().isLeader).toBe(true);
    expect(signals[0]!.aborted).toBe(false);

    clockMs += 2_000;
    await vi.advanceTimersByTimeAsync(2_000);
    expect(elector.getStatus().isLeader).toBe(false);
    expect(signals[0]!.aborted).toBe(true);
    expect(stopped).toHaveBeenCalledTimes(1);

    server.failRequests = false;
    clockMs += 2_000;
    await vi.advanceTimersByTimeAsync(2_000);
    expect(elector.getStatus().isLeader).toBe(true);
    expect(signals).toHaveLength(2);
    expect(signals[1]!.aborted).toBe(false);

    await elector.stop();
  });

  it("immediately steps down when another replica takes over the Lease", async () => {
    vi.useFakeTimers();
    let clockMs = Date.parse("2026-12-09T18:00:00.000Z");
    const now = () => clockMs;
    const server = new InMemoryLeaseServer();
    const client = createK8sApiClient(server.transport());

    const activeSignals: AbortSignal[] = [];
    const stopped = vi.fn();

    const elector = createLeaseLeaderElector({
      client,
      namespace: "octogee",
      leaseName: "glm-controller-leader",
      identity: "pod-a",
      leaseDurationSeconds: 15,
      renewDeadlineSeconds: 10,
      retryPeriodMs: 2_000,
      now,
      log: vi.fn(),
      onStartedLeading: (signal) => { activeSignals.push(signal); },
      onStoppedLeading: stopped,
    });

    elector.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(elector.getStatus().isLeader).toBe(true);

    clockMs += 2_000;
    server.stealLease("octogee", "glm-controller-leader", "pod-b", new Date(clockMs).toISOString());
    await vi.advanceTimersByTimeAsync(2_000);

    expect(elector.getStatus().isLeader).toBe(false);
    expect(elector.getStatus().holderIdentity).toBe("pod-b");
    expect(activeSignals[0]?.aborted).toBe(true);
    expect(stopped).toHaveBeenCalledTimes(1);

    await elector.stop();
  });

  it("takes over an expired Lease after leaseDurationSeconds and increments leaseTransitions", async () => {
    vi.useFakeTimers();
    let clockMs = Date.parse("2026-12-09T18:00:00.000Z");
    const now = () => clockMs;
    const server = new InMemoryLeaseServer();
    server.stealLease("octogee", "glm-controller-leader", "crashed-pod", new Date(clockMs).toISOString());
    const client = createK8sApiClient(server.transport());

    const elector = createLeaseLeaderElector({
      client,
      namespace: "octogee",
      leaseName: "glm-controller-leader",
      identity: "pod-b",
      leaseDurationSeconds: 15,
      renewDeadlineSeconds: 10,
      retryPeriodMs: 2_000,
      now,
      log: vi.fn(),
      onStartedLeading: () => {},
      onStoppedLeading: () => {},
    });

    elector.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(elector.getStatus().isLeader).toBe(false);

    clockMs += 16_000;
    await vi.advanceTimersByTimeAsync(2_000);
    expect(elector.getStatus().isLeader).toBe(true);
    expect(server.getLease("octogee", "glm-controller-leader")?.spec.holderIdentity).toBe("pod-b");
    expect(server.getLease("octogee", "glm-controller-leader")?.spec.leaseTransitions).toBe(2);

    await elector.stop();
  });

  it("aborts startReconciler immediately when the leader AbortSignal fires on step-down", async () => {
    vi.useFakeTimers();
    const { startReconciler } = await import("../index.js");
    const { createDocumentFixtureStore } = await import("@octogee/core-testing/journal-store");
    const { createFleetInformer } = await import("../fleet-informer.js");
    const { createScriptedWatches, storeWithScriptedWatches } = await import("./fixtures/scripted-watches.js");

    const watches = createScriptedWatches();
    const store = storeWithScriptedWatches(createDocumentFixtureStore({}), watches);
    const informer = createFleetInformer({ store, log: vi.fn() });
    const convergeGateways = vi.fn(async () => {});
    const leaderAbort = new AbortController();

    const stop = startReconciler({
      store,
      helm: {
        readDeployedInstances: vi.fn(async () => ({})),
        readDeployedInstance: vi.fn(async () => null),
        upsertInstance: vi.fn(async () => {}),
        removeInstance: vi.fn(async () => {}),
        listPendingReleases: vi.fn(async () => []),
        recoverRelease: vi.fn(async () => "ok"),
      },
      handlers: {} as never,
      log: vi.fn(),
      convergeGateways,
      ensureGatewayAuthSecret: vi.fn(async () => {}),
      reconcileSafetyRefreshMs: 5_000,
      informer,
      signal: leaderAbort.signal,
    });

    leaderAbort.abort(new Error("lease lost"));
    await vi.advanceTimersByTimeAsync(15_000);

    expect(convergeGateways).not.toHaveBeenCalled();
    stop();
    informer.stop();
  });

  it("aborts mid-reconcile between phases so convergence and ingress never run after leader step-down", async () => {
    vi.useFakeTimers();
    const { startReconciler } = await import("../index.js");
    const { createDocumentFixtureStore } = await import("@octogee/core-testing/journal-store");
    const { createFleetInformer } = await import("../fleet-informer.js");
    const { createScriptedWatches, storeWithScriptedWatches } = await import("./fixtures/scripted-watches.js");

    const leaderAbort = new AbortController();
    const watches = createScriptedWatches();
    const baseStore = createDocumentFixtureStore({});
    let releasePhase1!: () => void;
    const phase1Started = new Promise<void>((resolve) => {
      releasePhase1 = resolve;
    });
    let resumePhase1!: () => void;
    const phase1Gate = new Promise<void>((resolve) => {
      resumePhase1 = resolve;
    });

    const store = storeWithScriptedWatches(
      new Proxy(baseStore, {
        get(target, prop) {
          if (prop === "gateways") {
            return {
              ...target.gateways,
              roots: {
                ...target.gateways.roots,
                list: async () => {
                  releasePhase1();
                  await phase1Gate;
                  return [];
                },
              },
            };
          }
          return Reflect.get(target, prop);
        },
      }),
      watches,
    );

    const informer = createFleetInformer({ store, log: vi.fn() });
    const convergeGateways = vi.fn(async () => {});
    const syncFleetIngress = vi.fn(async () => {});

    const stop = startReconciler({
      store,
      helm: {
        readDeployedInstances: vi.fn(async () => ({})),
        readDeployedInstance: vi.fn(async () => null),
        upsertInstance: vi.fn(async () => {}),
        removeInstance: vi.fn(async () => {}),
        listPendingReleases: vi.fn(async () => []),
        recoverRelease: vi.fn(async () => "ok"),
      },
      handlers: {} as never,
      log: vi.fn(),
      convergeGateways,
      syncFleetIngress,
      ensureGatewayAuthSecret: vi.fn(async () => {}),
      reconcileSafetyRefreshMs: 5_000,
      informer,
      signal: leaderAbort.signal,
    });

    await vi.advanceTimersByTimeAsync(6_000);
    await phase1Started;
    leaderAbort.abort(new Error("lease renewal lost mid-reconcile"));
    resumePhase1();
    await vi.advanceTimersByTimeAsync(100);

    expect(convergeGateways).not.toHaveBeenCalled();
    expect(syncFleetIngress).not.toHaveBeenCalled();
    stop();
    informer.stop();
  });

  it("does not re-enter leadership when a stalled renew replace() resolves after renewDeadlineSeconds", async () => {
    vi.useFakeTimers();
    let clockMs = Date.parse("2026-12-09T18:00:00.000Z");
    const now = () => clockMs;
    const server = new InMemoryLeaseServer();
    const baseTransport = server.transport();

    let stallNextPut = false;
    let releaseStalledPut!: () => void;
    const stalledPutGate = new Promise<void>((resolve) => {
      releaseStalledPut = resolve;
    });
    const stalledSignals: Array<AbortSignal | undefined> = [];

    const transport: K8sTransport = {
      watch: baseTransport.watch,
      request: async (req) => {
        if (req.method === "PUT" && stallNextPut) {
          stallNextPut = false;
          stalledSignals.push(req.signal);
          await stalledPutGate;
          return baseTransport.request(req);
        }
        return baseTransport.request(req);
      },
    };

    const started = vi.fn();
    const stopped = vi.fn();
    const elector = createLeaseLeaderElector({
      client: createK8sApiClient(transport),
      namespace: "octogee",
      leaseName: "glm-controller-leader",
      identity: "pod-a",
      leaseDurationSeconds: 15,
      renewDeadlineSeconds: 10,
      retryPeriodMs: 2_000,
      now,
      log: vi.fn(),
      onStartedLeading: started,
      onStoppedLeading: stopped,
    });

    elector.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(elector.getStatus().isLeader).toBe(true);
    expect(started).toHaveBeenCalledTimes(1);

    stallNextPut = true;
    clockMs += 2_000;
    await vi.advanceTimersByTimeAsync(2_000);

    clockMs += 9_000;
    await vi.advanceTimersByTimeAsync(9_000);
    expect(elector.getStatus().isLeader).toBe(false);
    expect(stopped).toHaveBeenCalledTimes(1);
    expect(stalledSignals[0]?.aborted).toBe(true);

    releaseStalledPut();
    await Promise.resolve();
    await Promise.resolve();
    expect(elector.getStatus().isLeader).toBe(false);
    expect(started).toHaveBeenCalledTimes(1);

    await elector.stop();
  });

  it("releases the Lease with the fresh resourceVersion when stop() runs during an in-flight renewal", async () => {
    vi.useFakeTimers();
    let clockMs = Date.parse("2026-12-09T18:00:00.000Z");
    const now = () => clockMs;
    const server = new InMemoryLeaseServer();
    const baseTransport = server.transport();

    let holdNextPut = false;
    let releasePut!: () => void;
    const putStarted = new Promise<void>((resolve) => {
      releasePut = resolve;
    });
    let resumePut!: () => void;
    const putGate = new Promise<void>((resolve) => {
      resumePut = resolve;
    });

    const transport: K8sTransport = {
      watch: baseTransport.watch,
      request: async (req) => {
        if (req.method === "PUT" && holdNextPut) {
          holdNextPut = false;
          releasePut();
          await putGate;
        }
        return baseTransport.request(req);
      },
    };

    const elector = createLeaseLeaderElector({
      client: createK8sApiClient(transport),
      namespace: "octogee",
      leaseName: "glm-controller-leader",
      identity: "pod-a",
      leaseDurationSeconds: 15,
      renewDeadlineSeconds: 10,
      retryPeriodMs: 2_000,
      now,
      log: vi.fn(),
      onStartedLeading: () => {},
      onStoppedLeading: () => {},
    });

    elector.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(elector.getStatus().isLeader).toBe(true);

    holdNextPut = true;
    clockMs += 2_000;
    await vi.advanceTimersByTimeAsync(2_000);
    await putStarted;

    const stopPromise = elector.stop();
    resumePut();
    await stopPromise;

    expect(server.getLease("octogee", "glm-controller-leader")?.spec.holderIdentity).toBe("");
  });
});
