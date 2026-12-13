import { EventEmitter } from "node:events";
import type pg from "pg";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Logger } from "../logger.js";
import type { Database } from "./database.js";
import { ChangeNotifier, POLL_INTERVAL_MS } from "./change-notifier.js";
import { Worker } from "../worker/worker.js";

const noopLog: Logger = {
  debug: () => undefined,
  info: () => undefined,
  warn: () => undefined,
  error: () => undefined,
};

function stubDb(): Database {
  return {
    pool: {} as Database["pool"],
    connection: {},
    schema: "provisioning_test",
    table: (name) => `"provisioning_test"."${name}"`,
    write: async () => { throw new Error("unused"); },
    read: async () => { throw new Error("unused"); },
    close: async () => undefined,
  };
}

describe("ChangeNotifier event-driven wakeups", () => {
  it("returns immediately when a wakeup happened after epoch capture (zero lost-wakeup stall)", async () => {
    const notifier = new ChangeNotifier(stubDb(), noopLog);
    const epoch = notifier.epochFor("u1");
    notifier.wakeAll("u1");

    const started = performance.now();
    await notifier.waitSince(epoch, 5_000, undefined, "u1");
    expect(performance.now() - started).toBeLessThan(100);
  });

  it("wakes only waiters for the notified uid and wakes everyone on global wakeAll", async () => {
    const notifier = new ChangeNotifier(stubDb(), noopLog);
    const u1Epoch = notifier.epochFor("u1");
    const u2Epoch = notifier.epochFor("u2");
    let u1Done = false;
    let u2Done = false;

    const u1Wait = notifier.waitSince(u1Epoch, 5_000, undefined, "u1").then(() => { u1Done = true; });
    const u2Wait = notifier.waitSince(u2Epoch, 5_000, undefined, "u2").then(() => { u2Done = true; });

    notifier.wakeAll("u1");
    await u1Wait;
    expect(u1Done).toBe(true);
    expect(u2Done).toBe(false);

    notifier.wakeAll();
    await u2Wait;
    expect(u2Done).toBe(true);
  });

  it("wakes Worker immediately when new work arrives during tick without waiting for POLL_INTERVAL_MS", async () => {
    const notifier = new ChangeNotifier(stubDb(), noopLog);
    let claims = 0;
    let releaseFirstClaim!: () => void;
    const firstClaimStarted = new Promise<void>((resolve) => {
      releaseFirstClaim = resolve;
    });
    let resolveSecondClaim!: () => void;
    const secondClaimSeen = new Promise<void>((resolve) => {
      resolveSecondClaim = resolve;
    });

    const queue = {
      claim: vi.fn(async () => {
        claims += 1;
        if (claims === 1) {
          releaseFirstClaim();
          notifier.wakeAll("u-new");
          return [];
        }
        resolveSecondClaim();
        return [];
      }),
    };

    const worker = new Worker({
      db: stubDb(),
      queue: queue as never,
      credentials: {} as never,
      chat: {} as never,
      git: {} as never,
      metrics: { leaseExpiredSeen: () => undefined, setLeasesHeld: () => undefined } as never,
      log: noopLog,
      notifier,
      store: { changeRetentionMs: 60_000, pruneChangeLog: async () => 0 } as never,
    });

    const started = performance.now();
    worker.start();
    await firstClaimStarted;
    await secondClaimSeen;
    const elapsed = performance.now() - started;
    await worker.stop();

    expect(claims).toBeGreaterThanOrEqual(2);
    expect(elapsed).toBeLessThan(200);
  });

  it("preserves monotonic wakeups when uidEpochs evicts at capacity", async () => {
    const notifier = new ChangeNotifier(stubDb(), noopLog);
    const trackedEpoch = notifier.epochFor("u-early");
    for (let i = 0; i < 4_100; i += 1) {
      notifier.wakeAll(`u-fill-${i}`);
    }
    const started = performance.now();
    await notifier.waitSince(trackedEpoch, 5_000, undefined, "u-early");
    expect(performance.now() - started).toBeLessThan(100);
  });
});

class FakeListenClient extends EventEmitter {
  readonly queries: string[] = [];
  connectCalls = 0;
  endCalls = 0;
  connected = false;
  ended = false;
  private readonly onConnect?: (client: FakeListenClient) => Promise<void>;
  private readonly onQuery?: (sql: string, client: FakeListenClient) => Promise<void>;

  constructor(
    readonly config: pg.ClientConfig,
    hooks?: {
      onConnect?: (client: FakeListenClient) => Promise<void>;
      onQuery?: (sql: string, client: FakeListenClient) => Promise<void>;
    },
  ) {
    super();
    this.onConnect = hooks?.onConnect;
    this.onQuery = hooks?.onQuery;
  }

  async connect(): Promise<void> {
    this.connectCalls += 1;
    if (this.onConnect) await this.onConnect(this);
    this.connected = true;
  }

  async query(sql: string): Promise<void> {
    this.queries.push(sql);
    if (this.onQuery) await this.onQuery(sql, this);
  }

  async end(): Promise<void> {
    this.endCalls += 1;
    if (this.ended) return;
    this.ended = true;
    const wasConnected = this.connected;
    this.connected = false;
    if (wasConnected) this.emit("end");
  }
}

function spyLog() {
  return {
    debug: vi.fn(),
    info: vi.fn(),
    warn: vi.fn(),
    error: vi.fn(),
  } satisfies Logger;
}

describe("ChangeNotifier connection resilience", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it("configures TCP keepAlive and connectionTimeoutMillis on the LISTEN client", async () => {
    const configs: pg.ClientConfig[] = [];
    const notifier = new ChangeNotifier(stubDb(), noopLog, (config) => {
      configs.push(config);
      return new FakeListenClient(config) as unknown as pg.Client;
    });

    await notifier.start();
    await notifier.stop();

    expect(configs).toHaveLength(1);
    expect(configs[0]).toMatchObject({
      application_name: "provisioning-service-listen",
      keepAlive: true,
      keepAliveInitialDelayMillis: 30_000,
      connectionTimeoutMillis: 5_000,
    });
  });

  it("reconnects on unexpected client end, clears active client so waitSince uses POLL_INTERVAL_MS, and recovers", async () => {
    vi.useFakeTimers();
    const clients: FakeListenClient[] = [];
    const log = spyLog();
    const notifier = new ChangeNotifier(stubDb(), log, (config) => {
      const client = new FakeListenClient(config);
      clients.push(client);
      return client as unknown as pg.Client;
    });

    await notifier.start();
    expect(clients).toHaveLength(1);
    expect(clients[0].queries).toEqual(["LISTEN provisioning_service_changes"]);

    const connectedEpoch = notifier.epoch;
    let connectedWaitDone = false;
    const connectedWait = notifier.waitSince(connectedEpoch, 20_000).then(() => { connectedWaitDone = true; });
    await vi.advanceTimersByTimeAsync(POLL_INTERVAL_MS + 100);
    expect(connectedWaitDone).toBe(false);

    clients[0].emit("end");
    expect(connectedWaitDone).toBe(false);

    await vi.advanceTimersByTimeAsync(500);
    await connectedWait;
    expect(connectedWaitDone).toBe(true);
    expect(clients.length).toBe(2);
    expect(clients[1].queries).toEqual(["LISTEN provisioning_service_changes"]);
    await notifier.stop();
  });

  it("uses POLL_INTERVAL_MS cap in waitSince while disconnected after an unexpected end", async () => {
    vi.useFakeTimers();
    let connectCount = 0;
    const clients: FakeListenClient[] = [];
    const notifier = new ChangeNotifier(stubDb(), noopLog, (config) => {
      connectCount += 1;
      const client = new FakeListenClient(config, {
        onConnect: connectCount > 1 ? async () => { throw new Error("still down"); } : undefined,
      });
      clients.push(client);
      return client as unknown as pg.Client;
    });

    await notifier.start();
    clients[0].emit("end");

    const epoch = notifier.epoch;
    let resolved = false;
    const wait = notifier.waitSince(epoch, 20_000).then(() => { resolved = true; });

    await vi.advanceTimersByTimeAsync(POLL_INTERVAL_MS - 1);
    expect(resolved).toBe(false);
    await vi.advanceTimersByTimeAsync(1);
    await wait;
    expect(resolved).toBe(true);

    await notifier.stop();
  });

  it("cleans up client.end() if LISTEN fails and deduplicates concurrent start() calls", async () => {
    const clients: FakeListenClient[] = [];
    let releaseConnect!: () => void;
    const connectGate = new Promise<void>((resolve) => {
      releaseConnect = resolve;
    });

    const notifier = new ChangeNotifier(stubDb(), noopLog, (config) => {
      const client = new FakeListenClient(config, {
        onConnect: async () => connectGate,
        onQuery: async () => { throw new Error("LISTEN failed"); },
      });
      clients.push(client);
      return client as unknown as pg.Client;
    });

    const first = notifier.start();
    const second = notifier.start();
    expect(clients).toHaveLength(1);
    releaseConnect();

    await expect(first).rejects.toThrow("LISTEN failed");
    await expect(second).rejects.toThrow("LISTEN failed");
    expect(clients[0].endCalls).toBe(1);
    await notifier.stop();
  });

  it("cleans up partially opened client if stop() races with start()", async () => {
    const clients: FakeListenClient[] = [];
    let releaseConnect!: () => void;
    const connectGate = new Promise<void>((resolve) => {
      releaseConnect = resolve;
    });

    const notifier = new ChangeNotifier(stubDb(), noopLog, (config) => {
      const client = new FakeListenClient(config, {
        onConnect: async () => connectGate,
      });
      clients.push(client);
      return client as unknown as pg.Client;
    });

    const startPromise = notifier.start();
    const stopPromise = notifier.stop();
    releaseConnect();

    await Promise.all([startPromise, stopPromise]);
    expect(clients).toHaveLength(1);
    expect(clients[0].endCalls).toBeGreaterThanOrEqual(1);
    expect(clients[0].queries).toEqual([]);
  });

  it("applies exponential backoff with jitter capped at 30_000ms, escalates warn->error at >= 3 failures, and resets on LISTEN", async () => {
    vi.useFakeTimers();
    const setTimeoutSpy = vi.spyOn(globalThis, "setTimeout");
    const log = spyLog();
    let shouldFail = true;
    const clients: FakeListenClient[] = [];

    const notifier = new ChangeNotifier(stubDb(), log, (config) => {
      const client = new FakeListenClient(config, {
        onConnect: clients.length > 0 && shouldFail ? async () => { throw new Error("proxy restarting"); } : undefined,
      });
      clients.push(client);
      return client as unknown as pg.Client;
    });

    await notifier.start();
    setTimeoutSpy.mockClear();

    clients[0].emit("error", new Error("socket reset"));
    for (let i = 0; i < 8; i += 1) {
      await vi.advanceTimersToNextTimerAsync();
    }
    const delays = setTimeoutSpy.mock.calls.map(([, delay]) => delay as number);

    expect(delays[0]).toBeGreaterThanOrEqual(250);
    expect(delays[0]).toBeLessThanOrEqual(500);
    expect(delays[1]).toBeGreaterThanOrEqual(500);
    expect(delays[1]).toBeLessThanOrEqual(1_000);
    expect(delays[2]).toBeGreaterThanOrEqual(1_000);
    expect(delays[2]).toBeLessThanOrEqual(2_000);
    expect(Math.max(...delays)).toBeLessThanOrEqual(30_000);
    expect(delays[7]).toBeGreaterThanOrEqual(15_000);

    const warnReconnects = log.warn.mock.calls.filter(([msg]) => msg === "change listener reconnect failed");
    const errorReconnects = log.error.mock.calls.filter(([msg]) => msg === "change listener reconnect failed");
    expect(warnReconnects).toHaveLength(2);
    expect(errorReconnects.length).toBeGreaterThanOrEqual(6);

    shouldFail = false;
    await vi.advanceTimersByTimeAsync(30_000);
    expect(clients.at(-1)?.queries).toEqual(["LISTEN provisioning_service_changes"]);

    log.warn.mockClear();
    log.error.mockClear();
    setTimeoutSpy.mockClear();
    shouldFail = true;

    clients.at(-1)!.emit("end");
    const resetDelay = setTimeoutSpy.mock.calls.at(-1)?.[1];
    expect(resetDelay).toBeGreaterThanOrEqual(250);
    expect(resetDelay).toBeLessThanOrEqual(500);

    await vi.advanceTimersByTimeAsync(500);
    expect(log.warn.mock.calls.filter(([msg]) => msg === "change listener reconnect failed")).toHaveLength(1);
    expect(log.error.mock.calls.filter(([msg]) => msg === "change listener reconnect failed")).toHaveLength(0);

    await notifier.stop();
  });
});
