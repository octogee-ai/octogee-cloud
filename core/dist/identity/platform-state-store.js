import { lazyInstance } from "../lazy-instance.js";
import { createPlatformStatePool, platformDatabaseSettingsFromEnvironment, platformStateStoreFromEnvironment } from "../platform-state/index.js";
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
    const client = await subscriptionLocks.connect();
    let discard = false;
    try {
        await client.query("SELECT pg_advisory_lock(hashtextextended($1, 0))", [`subscription:${uid}`]);
        try {
            return await work();
        }
        finally {
            await client.query("SELECT pg_advisory_unlock(hashtextextended($1, 0))", [`subscription:${uid}`]);
        }
    }
    catch (error) {
        discard = true;
        throw error;
    }
    finally {
        client.release(discard);
    }
}
