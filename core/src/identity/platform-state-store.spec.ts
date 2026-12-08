import { beforeEach, expect, it, vi } from "vitest";
import { withSubscriptionOwner } from "./platform-state-store.js";

const { query, release } = vi.hoisted(() => ({ query: vi.fn(), release: vi.fn() }));
vi.mock("../platform-state/index.js", () => ({
  platformDatabaseSettingsFromEnvironment: () => ({}),
  createPlatformStatePool: () => ({ connect: async () => ({ query, release }) }),
}));

beforeEach(() => { vi.resetAllMocks(); query.mockResolvedValue({ rows: [{ acquired: true }] }); });

it("holds the same owner lock across the work and releases its database connection", async () => {
  await expect(withSubscriptionOwner("ada", async () => {
    expect(query).toHaveBeenCalledExactlyOnceWith(expect.stringContaining("pg_try_advisory_lock("), ["subscription:ada"]);
    return 12;
  })).resolves.toBe(12);
  expect(query).toHaveBeenLastCalledWith(expect.stringContaining("pg_advisory_unlock("), ["subscription:ada"]);
  expect(release).toHaveBeenCalledExactlyOnceWith(false);
});

it("refuses work when it cannot acquire the lock and discards the failed connection", async () => {
  query.mockRejectedValueOnce(new Error("lock timeout"));
  const work = vi.fn();
  await expect(withSubscriptionOwner("ada", work)).rejects.toThrow("lock timeout");
  expect(work).not.toHaveBeenCalled();
  expect(release).toHaveBeenCalledExactlyOnceWith(true);
});

it("reports contention immediately and returns the connection to the pool", async () => {
  query.mockResolvedValueOnce({ rows: [{ acquired: false }] });
  const work = vi.fn();
  await expect(withSubscriptionOwner("ada", work)).rejects.toMatchObject({ statusCode: 409 });
  expect(work).not.toHaveBeenCalled();
  expect(release).toHaveBeenCalledExactlyOnceWith(false);
});
