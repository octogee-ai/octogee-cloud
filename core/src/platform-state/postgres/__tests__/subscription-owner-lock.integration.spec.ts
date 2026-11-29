import { randomUUID } from "node:crypto";
import { expect, it, vi } from "vitest";
import { subscriptionOwnerLock } from "../../../identity/platform-state-store.js";
import { dsn, newPool } from "./fixtures/harness.js";

it.skipIf(!dsn)("serializes a waiting gateway writer across pools while another owner can proceed", async () => {
  const pools = [newPool(), newPool()] as const;
  const first = subscriptionOwnerLock(pools[0]);
  const second = subscriptionOwnerLock(pools[1]);
  const uid = randomUUID();
  let enter!: () => void;
  let release!: () => void;
  const entered = new Promise<void>(resolve => { enter = resolve; });
  const resume = new Promise<void>(resolve => { release = resolve; });
  const holding = first(uid, () => { enter(); return resume; });
  try {
    await Promise.race([entered, holding]);
    const write = vi.fn(async () => "saved");
    await expect(second(uid, write)).rejects.toMatchObject({ statusCode: 409 });
    const waiting = second(uid, write, "wait");
    await expect(second(randomUUID(), async () => "independent")).resolves.toBe("independent");
    expect(write).not.toHaveBeenCalled();
    release();
    await holding;
    await expect(waiting).resolves.toBe("saved");
    expect(write).toHaveBeenCalledOnce();
  } finally {
    release();
    try { await holding; } finally { await Promise.all(pools.map(pool => pool.end())); }
  }
});
