import { lazyInstance } from "../lazy-instance.js";
import { createPlatformStatePool, platformDatabaseSettingsFromEnvironment, platformStateStoreFromEnvironment } from "../platform-state/index.js";
import { ApiError } from "../http/errors.js";
import { logger } from "../http/logging.js";
export const platformStateStore = lazyInstance(() => platformStateStoreFromEnvironment({
    applicationName: "octogee-api",
    logger: {
        warn: (message, detail) => logger.warn(message, detail),
        error: (message, detail) => logger.error(message, detail),
    },
}));
const subscriptionLocks = lazyInstance(() => createPlatformStatePool(platformDatabaseSettingsFromEnvironment(), {
    applicationName: "subscription-controls",
    logger,
}));
export async function withSubscriptionOwner(uid, work) {
    const client = await subscriptionLocks.connect().catch((error) => {
        logger.error("Subscription lock pool unavailable", { message: error instanceof Error ? error.message : String(error) });
        throw new ApiError(503, "Subscription storage is busy. Try again.");
    });
    const key = [`subscription:${uid}`];
    let discard = true;
    try {
        const result = await client.query("SELECT pg_try_advisory_lock(hashtextextended($1, 0)) AS acquired", key);
        if (!result.rows[0]?.acquired) {
            discard = false;
            throw new ApiError(409, "Another subscription change is in progress. Try again.");
        }
        try {
            return await work();
        }
        finally {
            await client.query("SELECT pg_advisory_unlock(hashtextextended($1, 0))", key);
            discard = false;
        }
    }
    finally {
        client.release(discard);
    }
}
