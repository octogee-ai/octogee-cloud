import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const events = vi.hoisted(() => {
  process.env.GIT_API_URL ??= "http://gitea.invalid/api/v1";
  process.env.GIT_API_TOKEN ??= "gitea-token";
  process.env.MM_URL ??= "http://mattermost.invalid";
  process.env.MM_ADMIN_TOKEN ??= "mattermost-token";
  process.env.GATEWAY_COMPUTE_PROJECT_ID ??= "gateway-project";
  process.env.GITEA_GATEWAY_KEY_GC_MODE ??= "dry-run";
  return [] as string[];
});

function recordedLoop(name: string) {
  return (deps: { intervalMs?: number } = {}, pollMs?: number) => {
    events.push(`start:${name}${deps.intervalMs === undefined ? "" : ` intervalMs=${deps.intervalMs}`}${pollMs === undefined ? "" : ` pollMs=${pollMs}`}`);
    return () => events.push(`stop:${name}`);
  };
}

vi.mock("../fleet-informer.js", async (importOriginal) => ({
  ...await importOriginal<typeof import("../fleet-informer.js")>(),
  createFleetInformer: () => {
    events.push("start:informer");
    let subscriptions = 0;
    return {
      subscribe: (aggregate: string) => {
        const id = ++subscriptions;
        events.push(`subscribe:${aggregate}#${id}`);
        return () => events.push(`unsubscribe:${aggregate}#${id}`);
      },
      fleetRegistry: () => undefined,
      stop: () => events.push("stop:informer"),
    };
  },
}));
vi.mock("../gateway-heartbeat-poller.js", async (importOriginal) => ({
  ...await importOriginal<typeof import("../gateway-heartbeat-poller.js")>(),
  startGatewayHeartbeatPoller: (_deps: unknown, pollMs: number) => recordedLoop("heartbeat-poller")({}, pollMs),
}));
vi.mock("../stuck-op-reaper.js", async (importOriginal) => ({
  ...await importOriginal<typeof import("../stuck-op-reaper.js")>(),
  startStuckOpReaper: (deps: { intervalMs: number; stalenessMs: number }) => {
    events.push(`stuck-op-reaper stalenessMs=${deps.stalenessMs}`);
    return recordedLoop("stuck-op-reaper")(deps);
  },
}));
vi.mock("../operation-stall.js", async (importOriginal) => ({
  ...await importOriginal<typeof import("../operation-stall.js")>(),
  startStalledOperationObserver: recordedLoop("stalled-operation-observer"),
}));
vi.mock("../scheduler-handoff-release.js", async (importOriginal) => ({
  ...await importOriginal<typeof import("../scheduler-handoff-release.js")>(),
  startSchedulerHandoffRelease: recordedLoop("scheduler-handoff-release"),
}));
vi.mock("../native-return-hold-reaper.js", async (importOriginal) => ({
  ...await importOriginal<typeof import("../native-return-hold-reaper.js")>(),
  startNativeReturnHoldReaper: recordedLoop("native-return-hold-reaper"),
}));
vi.mock("../gitea-gateway-key-gc.js", async (importOriginal) => ({
  ...await importOriginal<typeof import("../gitea-gateway-key-gc.js")>(),
  startGiteaGatewayKeyGc: recordedLoop("gitea-gateway-key-gc"),
}));
vi.mock("../isolated-pod-home.js", async (importOriginal) => ({
  ...await importOriginal<typeof import("../isolated-pod-home.js")>(),
  startIsolatedPodBlockerObserver: recordedLoop("isolated-pod-blocker-observer"),
}));
vi.mock("../helm-recovery-sweeper.js", async (importOriginal) => ({
  ...await importOriginal<typeof import("../helm-recovery-sweeper.js")>(),
  startHelmRecoverySweeper: recordedLoop("helm-recovery-sweeper"),
}));
vi.mock("../placement-product.js", async (importOriginal) => ({
  ...await importOriginal<typeof import("../placement-product.js")>(),
  startPlacement: () => recordedLoop("placement")(),
}));
vi.mock("../http-server.js", async (importOriginal) => ({
  ...await importOriginal<typeof import("../http-server.js")>(),
  startHttpServer: (deps: { port: number }) => {
    events.push(`start:http port=${deps.port}`);
    return () => events.push("stop:http");
  },
}));

import { startControllerBackgroundTasks } from "../index";

type StartInput = Parameters<typeof startControllerBackgroundTasks>[0];

function fakeStore() {
  let watches = 0;
  return {
    watch: (request: { aggregate: string }) => {
      const id = ++watches;
      events.push(`watch:${request.aggregate}#${id}`);
      return { closed: Promise.resolve(), close: async () => { events.push(`close-watch:${request.aggregate}#${id}`); } };
    },
    journal: {
      operations: {
        listByStatus: async (statuses: string[]) => {
          events.push(`list-operations:${statuses.join(",")}`);
          return [];
        },
      },
    },
    fleetRegistry: { get: async () => null },
    secrets: {},
  };
}

function startInput(): StartInput {
  const deps = {
    store: fakeStore(),
    helm: {},
    kubeOps: { readGatewayPodDiagnostics: vi.fn(), readGatewayPodDiagnosticsBatch: vi.fn() },
    handlers: {},
    log: () => undefined,
    ensureGatewayAuthSecret: vi.fn(),
    reconcileSafetyRefreshMs: 600_000,
    startDisruptionObserver: () => recordedLoop("disruption-observer")(),
  };
  return {
    userAccounts: {},
    accounts: {},
    userDirectory: {},
    userSpend: null,
    adminIdentity: {},
    policyInputs: { stop: () => events.push("stop:policy-inputs") },
    sizing: { readSizingKey: vi.fn(), readHostedSizingKey: undefined },
    suspendSignIn: vi.fn(),
    deps,
    helm: deps.helm,
    fleetControllerPrivateKey: "private-key",
    platformArtifact: {},
    controllerStartedAt: 0,
    readInstalledSharedRelease: vi.fn(),
    provisioning: null,
  } as unknown as StartInput;
}

describe("startControllerBackgroundTasks", () => {
  beforeEach(() => {
    events.length = 0;
    vi.useFakeTimers();
    const clearInterval = globalThis.clearInterval;
    vi.spyOn(globalThis, "clearInterval").mockImplementation((timer) => {
      events.push("clear-interval");
      clearInterval(timer);
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  it("starts the background services in order and the admin HTTP server last", () => {
    const stoppers = startControllerBackgroundTasks(startInput());

    expect(events).toEqual([
      "start:informer",
      "subscribe:fleetRegistry#1",
      "subscribe:gateways#2",
      "subscribe:fleetRegistry#3",
      "watch:operations#1",
      "start:heartbeat-poller pollMs=5000",
      "stuck-op-reaper stalenessMs=900000",
      "start:stuck-op-reaper intervalMs=60000",
      "start:stalled-operation-observer intervalMs=60000",
      "start:scheduler-handoff-release intervalMs=60000",
      "start:native-return-hold-reaper intervalMs=60000",
      "start:gitea-gateway-key-gc intervalMs=60000",
      "start:isolated-pod-blocker-observer intervalMs=60000",
      "start:helm-recovery-sweeper intervalMs=180000",
      "start:placement",
      "start:disruption-observer",
      "start:http port=8080",
    ]);
    expect(stoppers).toHaveLength(16);
  });

  it("drains pending operations every five seconds beside the reconciler safety refresh timer", async () => {
    startControllerBackgroundTasks(startInput());
    events.length = 0;

    await vi.advanceTimersByTimeAsync(4_999);
    expect(events).toEqual([]);
    await vi.advanceTimersByTimeAsync(1);
    expect(events).toEqual(["list-operations:pending"]);
    expect(vi.getTimerCount()).toBe(2);
  });

  it("stops the services in the order of the returned stoppers", () => {
    const stoppers = startControllerBackgroundTasks(startInput());
    events.length = 0;

    for (const stop of stoppers) stop();

    expect(events).toEqual([
      "unsubscribe:fleetRegistry#1",
      "unsubscribe:gateways#2",
      "clear-interval",
      "unsubscribe:fleetRegistry#3",
      "close-watch:operations#1",
      "clear-interval",
      "stop:heartbeat-poller",
      "stop:stuck-op-reaper",
      "stop:stalled-operation-observer",
      "stop:scheduler-handoff-release",
      "stop:native-return-hold-reaper",
      "stop:gitea-gateway-key-gc",
      "stop:helm-recovery-sweeper",
      "stop:isolated-pod-blocker-observer",
      "stop:placement",
      "stop:disruption-observer",
      "stop:http",
      "stop:informer",
      "stop:policy-inputs",
    ]);
    expect(vi.getTimerCount()).toBe(0);
  });
});
