import { EventEmitter } from "node:events";
import type pg from "pg";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createPostgresPlatformStateStore } from "../store.js";
import { CHANGE_CHANNEL } from "../notifications.js";
import type { PostgresContext } from "../session.js";
import {
  DEFAULT_WATCH_TIMING,
  PostgresListenMultiplexer,
  watchPostgres,
} from "../watch.js";
import type { PostgresWatchSource } from "../watch-sources.js";

class FakeClient extends EventEmitter {
  readonly queries: string[] = [];
  released = false;
  releaseReason: Error | boolean | undefined;
  readonly isListen = { value: false };

  constructor(private readonly onQuery?: (sql: string) => Promise<{ rows: Record<string, unknown>[] }>) {
    super();
  }

  async query(input: string | { text: string; values?: unknown[] }): Promise<{ rows: Record<string, unknown>[] }> {
    const sql = typeof input === "string" ? input : input.text;
    this.queries.push(sql);
    if (sql.trim().toUpperCase().startsWith("LISTEN ")) {
      this.isListen.value = true;
      return { rows: [] };
    }
    if (this.onQuery) return this.onQuery(sql);
    return { rows: [] };
  }

  release(reason?: Error | boolean): void {
    this.released = true;
    this.releaseReason = reason;
  }

  emitNotification(channel: string, payload?: string): void {
    this.emit("notification", { channel, payload, processId: 1 });
  }
}

class FakePool {
  readonly clients: FakeClient[] = [];
  readonly listenClients: FakeClient[] = [];
  private connectFailuresRemaining = 0;

  constructor(private readonly onQuery?: (sql: string) => Promise<{ rows: Record<string, unknown>[] }>) {}

  failNextConnects(count: number): void {
    this.connectFailuresRemaining = count;
  }

  async connect(): Promise<pg.PoolClient> {
    if (this.connectFailuresRemaining > 0) {
      this.connectFailuresRemaining -= 1;
      throw new Error("connection refused");
    }
    const client = new FakeClient(async (sql) => {
      if (this.onQuery) return this.onQuery(sql);
      return { rows: [] };
    });
    const originalQuery = client.query.bind(client);
    client.query = async (input) => {
      const sql = typeof input === "string" ? input : input.text;
      if (sql.trim().toUpperCase().startsWith("LISTEN ") && !this.listenClients.includes(client)) {
        this.listenClients.push(client);
      }
      return originalQuery(input);
    };
    this.clients.push(client);
    return client as unknown as pg.PoolClient;
  }

  activeListenClients(): FakeClient[] {
    return this.listenClients.filter((client) => !client.released);
  }
}

function makeContext(pool: FakePool): { context: PostgresContext; warnings: string[] } {
  const warnings: string[] = [];
  return {
    warnings,
    context: {
      pool: pool as unknown as pg.Pool,
      schema: '"platform_state"',
      retry: { baseDelayMs: 5, maxDelayMs: 20, budgetMs: 100 },
      logger: {
        warn: (message) => warnings.push(message),
        error: () => undefined,
      },
    },
  };
}

function makeSnapshotQuery(horizon = "100"): (sql: string) => Promise<{ rows: Record<string, unknown>[] }> {
  return async (sql) => {
    if (sql.includes("AS horizon")) {
      return { rows: [{ horizon, regressed: false, expired: false, ahead: false }] };
    }
    return { rows: [] };
  };
}

function makeSource<A extends "gateways" | "fleetRegistry" | "assignments" | "builders">(
  aggregate: A,
): PostgresWatchSource<A> {
  return {
    aggregate,
    operation: `watch ${aggregate}`,
    selectAll: () => "SELECT * FROM mock",
    selectKeys: () => "SELECT * FROM mock WHERE id = ANY($1)",
    keyOf: (row) => String(row.id),
    decode: (row) => row as never,
    mayMatch: () => true,
  };
}

describe("PostgresListenMultiplexer", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it("shares one dedicated LISTEN connection across many aggregates and fans out selectively", async () => {
    const pool = new FakePool();
    const { context } = makeContext(pool);
    const mux = new PostgresListenMultiplexer(context, {
      initialReconnectDelayMs: 10,
      maxReconnectDelayMs: 100,
    });

    const gatewayWake = vi.fn();
    const userWakeA = vi.fn();
    const userWakeB = vi.fn();
    const opWake = vi.fn();

    const unsub1 = mux.subscribe("gateways", gatewayWake);
    const unsub2 = mux.subscribe("builders", userWakeA);
    const unsub3 = mux.subscribe("builders", userWakeB);
    const unsub4 = mux.subscribe("operations", opWake);

    await vi.waitFor(() => expect(pool.activeListenClients()).toHaveLength(1));
    expect(pool.clients).toHaveLength(1);
    expect(pool.listenClients[0]!.queries).toEqual([`LISTEN ${CHANGE_CHANNEL}`]);

    gatewayWake.mockClear();
    userWakeA.mockClear();
    userWakeB.mockClear();
    opWake.mockClear();

    pool.listenClients[0]!.emitNotification(CHANGE_CHANNEL, "builders");
    expect(userWakeA).toHaveBeenCalledTimes(1);
    expect(userWakeB).toHaveBeenCalledTimes(1);
    expect(gatewayWake).not.toHaveBeenCalled();
    expect(opWake).not.toHaveBeenCalled();

    pool.listenClients[0]!.emitNotification(CHANGE_CHANNEL, "gateways");
    expect(gatewayWake).toHaveBeenCalledTimes(1);
    expect(opWake).not.toHaveBeenCalled();

    unsub1();
    unsub2();
    unsub3();
    expect(pool.activeListenClients()).toHaveLength(1);

    unsub4();
    expect(pool.activeListenClients()).toHaveLength(0);
    expect(pool.listenClients[0]!.released).toBe(true);
    await mux.close();
  });

  it("supports multiple channels on the same dedicated connection", async () => {
    const pool = new FakePool();
    const { context } = makeContext(pool);
    const mux = new PostgresListenMultiplexer(context, {
      initialReconnectDelayMs: 10,
      maxReconnectDelayMs: 100,
    });

    const defaultWake = vi.fn();
    const customWake = vi.fn();
    const unsub1 = mux.subscribe("gateways", defaultWake);
    await vi.waitFor(() => expect(pool.activeListenClients()).toHaveLength(1));

    const unsub2 = mux.subscribe("custom_agg", customWake, "custom_channel");
    await vi.waitFor(() =>
      expect(pool.listenClients[0]!.queries).toContain("LISTEN custom_channel"),
    );

    defaultWake.mockClear();
    customWake.mockClear();

    pool.listenClients[0]!.emitNotification("custom_channel", "custom_agg");
    expect(customWake).toHaveBeenCalledTimes(1);
    expect(defaultWake).not.toHaveBeenCalled();

    expect(pool.clients).toHaveLength(1);
    unsub1();
    unsub2();
    await mux.close();
  });

  it("wakes dynamic channel subscribers after LISTEN completes and UNLISTENs if unsubscribed in flight", async () => {
    let releaseListen!: () => void;
    const listenGate = new Promise<void>((resolve) => {
      releaseListen = resolve;
    });
    const pool = new FakePool();
    const originalConnect = pool.connect.bind(pool);
    pool.connect = async () => {
      const client = (await originalConnect()) as unknown as FakeClient;
      const origQuery = client.query.bind(client);
      client.query = async (input) => {
        const sql = typeof input === "string" ? input : input.text;
        if (sql === "LISTEN race_channel") {
          await listenGate;
        }
        return origQuery(input);
      };
      return client as unknown as pg.PoolClient;
    };

    const { context } = makeContext(pool);
    const mux = new PostgresListenMultiplexer(context, {
      initialReconnectDelayMs: 10,
      maxReconnectDelayMs: 100,
    });

    const unsubDefault = mux.subscribe("gateways", vi.fn());
    await vi.waitFor(() => expect(pool.activeListenClients()).toHaveLength(1));

    const dynamicWake = vi.fn();
    const unsubDynamic = mux.subscribe("agg1", dynamicWake, "dyn_channel");
    await vi.waitFor(() => expect(dynamicWake).toHaveBeenCalledTimes(1));

    const unsubRace = mux.subscribe("agg2", vi.fn(), "race_channel");
    unsubRace();
    releaseListen();
    await vi.waitFor(() =>
      expect(pool.listenClients[0]!.queries).toContain("UNLISTEN race_channel"),
    );

    unsubDynamic();
    unsubDefault();
    await mux.close();
  });

  it("triggers catch-up polls on disconnect and reconnects automatically with backoff", async () => {
    vi.useFakeTimers();
    const pool = new FakePool();
    const { context, warnings } = makeContext(pool);
    const mux = new PostgresListenMultiplexer(context, {
      initialReconnectDelayMs: 50,
      maxReconnectDelayMs: 200,
    });

    const wakeA = vi.fn();
    const wakeB = vi.fn();
    const unsubA = mux.subscribe("gateways", wakeA);
    const unsubB = mux.subscribe("operations", wakeB);

    await vi.advanceTimersByTimeAsync(0);
    expect(pool.activeListenClients()).toHaveLength(1);
    expect(wakeA).toHaveBeenCalledTimes(1);
    expect(wakeB).toHaveBeenCalledTimes(1);

    wakeA.mockClear();
    wakeB.mockClear();

    pool.failNextConnects(1);
    pool.listenClients[0]!.emit("error", new Error("connection terminated"));

    expect(pool.activeListenClients()).toHaveLength(0);
    expect(wakeA).toHaveBeenCalledTimes(1);
    expect(wakeB).toHaveBeenCalledTimes(1);
    expect(warnings.some((w) => w.includes("connection lost"))).toBe(true);

    await vi.advanceTimersByTimeAsync(50);
    expect(pool.activeListenClients()).toHaveLength(0);

    await vi.advanceTimersByTimeAsync(100);
    expect(pool.activeListenClients()).toHaveLength(1);
    expect(wakeA).toHaveBeenCalledTimes(2);
    expect(wakeB).toHaveBeenCalledTimes(2);

    unsubA();
    unsubB();
    await mux.close();
  });
});

describe("watchPostgres pool-level LISTEN multiplexing", () => {
  it("uses exactly 1 LISTEN connection across multiple PlatformStateStores sharing one pool", async () => {
    const pool = new FakePool(makeSnapshotQuery("100"));
    const storeA = createPostgresPlatformStateStore({
      pool: pool as unknown as pg.Pool,
      watchTiming: { pollIntervalMs: 60_000, initialRetryDelayMs: 50, maxRetryDelayMs: 200 },
    });
    const storeB = createPostgresPlatformStateStore({
      pool: pool as unknown as pg.Pool,
      watchTiming: { pollIntervalMs: 60_000, initialRetryDelayMs: 50, maxRetryDelayMs: 200 },
    });

    const eventsA: unknown[] = [];
    const eventsB: unknown[] = [];

    const subs = [
      storeA.watch({ aggregate: "gateways", filter: {} }, { onEvent: (e) => { eventsA.push(e); }, onError: () => {} }),
      storeA.watch({ aggregate: "fleetRegistry", filter: {} }, { onEvent: (e) => { eventsA.push(e); }, onError: () => {} }),
      storeA.watch({ aggregate: "assignments", filter: {} }, { onEvent: (e) => { eventsA.push(e); }, onError: () => {} }),
      storeB.watch({ aggregate: "builders", filter: {} }, { onEvent: (e) => { eventsB.push(e); }, onError: () => {} }),
      storeB.watch({ aggregate: "operations", filter: { statuses: ["pending"] } }, { onEvent: (e) => { eventsB.push(e); }, onError: () => {} }),
    ];

    await vi.waitFor(() => expect(eventsA.length).toBeGreaterThanOrEqual(3));
    await vi.waitFor(() => expect(eventsB.length).toBeGreaterThanOrEqual(2));
    await vi.waitFor(() => expect(pool.activeListenClients()).toHaveLength(1));
    expect(pool.listenClients).toHaveLength(1);

    await Promise.all(subs.map((s) => s.close()));
    await storeA.close();
    await storeB.close();
    expect(pool.activeListenClients()).toHaveLength(0);
  });

  it("multiplexes direct watchPostgres calls without explicit notifications over 1 LISTEN client", async () => {
    const pool = new FakePool(makeSnapshotQuery("200"));
    const { context } = makeContext(pool);

    const events: unknown[] = [];
    const sub1 = watchPostgres(makeSource("gateways"), { onEvent: (e) => { events.push(e); }, onError: () => {} }, {
      context,
      timing: { ...DEFAULT_WATCH_TIMING, pollIntervalMs: 60_000 },
      onSettled: () => {},
    });
    const sub2 = watchPostgres(makeSource("builders"), { onEvent: (e) => { events.push(e); }, onError: () => {} }, {
      context,
      timing: { ...DEFAULT_WATCH_TIMING, pollIntervalMs: 60_000 },
      onSettled: () => {},
    });

    await vi.waitFor(() => expect(events.length).toBeGreaterThanOrEqual(2));
    await vi.waitFor(() => expect(pool.activeListenClients()).toHaveLength(1));
    expect(pool.listenClients).toHaveLength(1);

    await Promise.all([sub1.close(), sub2.close()]);
    expect(pool.activeListenClients()).toHaveLength(0);
  });
});
