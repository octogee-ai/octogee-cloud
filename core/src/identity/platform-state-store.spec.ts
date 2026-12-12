import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { verifiedIdentityDeploymentTarget, withSubscriptionOwner } from "./platform-state-store.js";

const { query, release } = vi.hoisted(() => ({ query: vi.fn(), release: vi.fn() }));
vi.mock("../platform-state/index.js", () => ({
  DEFAULT_PLATFORM_STATE_SCHEMA: "platform",
  platformDatabaseSettingsFromEnvironment: () => ({}),
  createPlatformStatePool: () => ({ query, connect: async () => ({ query, release }) }),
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

afterEach(() => vi.unstubAllEnvs());

it("requires the configured deployment and the database identity to agree", async () => {
  vi.stubEnv("DEPLOYMENT_TARGET_ID", undefined);
  await expect(verifiedIdentityDeploymentTarget()).rejects.toThrow("DEPLOYMENT_TARGET_ID");
  expect(query).not.toHaveBeenCalled();
  vi.stubEnv("DEPLOYMENT_TARGET_ID", "test-central");
  query.mockResolvedValueOnce({ rows: [{ target_id: "prod-central" }] });
  await expect(verifiedIdentityDeploymentTarget()).rejects.toThrow("prod-central");
  query.mockResolvedValueOnce({ rows: [{ target_id: "test-central" }] });
  await expect(verifiedIdentityDeploymentTarget()).resolves.toBe("test-central");
});
