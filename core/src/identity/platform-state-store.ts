import { setTimeout as delay } from "node:timers/promises";
import type pg from "pg";
import { lazyInstance } from "../lazy-instance.js";
import { assertPlatformDatabaseTarget } from "../platform-state/postgres/deployment-target.js";
import { createPlatformStatePool, DEFAULT_PLATFORM_STATE_SCHEMA, platformDatabaseSettingsFromEnvironment, platformStateStoreFromEnvironment } from "../platform-state/index.js";
import { ApiError } from "../http/errors.js";
import { logger } from "../http/logging.js";

export const platformStateStore = lazyInstance(() => platformStateStoreFromEnvironment({
  applicationName: "octogee-api",
  logger: {
    warn: (message, detail) => logger.warn(message, detail),
    error: (message, detail) => logger.error(message, detail),
  },
}));

const identityPool = lazyInstance(() => createPlatformStatePool(platformDatabaseSettingsFromEnvironment(), {
  applicationName: "subscription-controls",
  logger,
}));

export async function verifiedIdentityDeploymentTarget(): Promise<string> {
  const targetId = process.env.DEPLOYMENT_TARGET_ID;
  if (!targetId) throw new Error("DEPLOYMENT_TARGET_ID is required to verify the operator deployment");
  await assertPlatformDatabaseTarget(identityPool, targetId, DEFAULT_PLATFORM_STATE_SCHEMA);
  return targetId;
}

async function acquireOwner(pool: pg.Pool, key: string[]) {
  const client = await pool.connect().catch((error: unknown) => {
    logger.error("Subscription lock pool unavailable", { message: error instanceof Error ? error.message : String(error) });
    throw new ApiError(503, "Subscription storage is busy. Try again.");
  });
  try {
    const result = await client.query("SELECT pg_try_advisory_lock(hashtextextended($1, 0)) AS acquired", key);
    if (result.rows[0]?.acquired) return client;
  } catch (error) {
    client.release(true);
    throw error;
  }
  client.release(false);
  return null;
}

export function subscriptionOwnerLock(pool: pg.Pool) {
  return async function withOwner<T>(uid: string, work: () => Promise<T>, contention: "wait" | "reject" = "reject"): Promise<T> {
    const key = [`subscription:${uid}`];
    const deadline = Date.now() + 5_000;
    let client = await acquireOwner(pool, key);
    while (!client && contention === "wait" && Date.now() < deadline) {
      await delay(100);
      client = await acquireOwner(pool, key);
    }
    if (!client) throw new ApiError(409, "Another subscription change is in progress. Try again.");
    try {
      return await work();
    } finally {
      let discard = true;
      try {
        await client.query("SELECT pg_advisory_unlock(hashtextextended($1, 0))", key);
        discard = false;
      } finally {
        client.release(discard);
      }
    }
  };
}

export const withSubscriptionOwner = subscriptionOwnerLock(identityPool);
