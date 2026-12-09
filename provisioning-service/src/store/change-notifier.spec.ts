import { describe, expect, it, vi } from "vitest";
import type { Logger } from "../logger.js";
import type { Database } from "./database.js";
import { ChangeNotifier } from "./change-notifier.js";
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
