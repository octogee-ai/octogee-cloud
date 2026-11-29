import { lazyInstance } from "@octogee/core/lazy-instance";
import { createPostgresModelBrokerUsageLedger } from "@octogee/core/model-broker-usage-ledger";
import { platformRailRegistry } from "@octogee/core/model-broker/rails";
import { createLedgerModelBrokerUsageStore } from "@octogee/core/model-broker/usage";
import {
  createPlatformStatePool,
  platformDatabaseSettingsFromEnvironment,
  platformStateStoreFromEnvironment,
} from "@octogee/core/platform-state";
import { platformStateUserAccountReader } from "@octogee/core/platform-state-user-accounts";
import { readSecret } from "@octogee/core/secret-store";
import { createServiceLogger } from "@octogee/shared/server/service-logger";

import { createPlatformLlmBrokerApp } from "./platform-app.js";

const logger = createServiceLogger("llm-broker");
const databaseLogger = {
  warn: (message: string, detail: Readonly<Record<string, unknown>>) => logger.warn(message, { ...detail }),
  error: (message: string, detail: Readonly<Record<string, unknown>>) => logger.error(message, { ...detail }),
};

const state = lazyInstance(() =>
  platformStateStoreFromEnvironment({ applicationName: "llm-broker", logger: databaseLogger }));
const usagePool = createPlatformStatePool(platformDatabaseSettingsFromEnvironment(process.env), {
  applicationName: "llm-broker-usage",
  logger: databaseLogger,
});
const ledger = createPostgresModelBrokerUsageLedger(usagePool);

const app = createPlatformLlmBrokerApp({
  env: process.env,
  state,
  accounts: platformStateUserAccountReader(state),
  usageStore: createLedgerModelBrokerUsageStore(ledger),
  ledger,
  readSecret: (name) => readSecret(name),
  logger,
});

const port = Number.parseInt(process.env.PORT || "3010", 10);
app.listen(port, () => {
  logger.info("llm-broker listening", {
    port,
    rails: platformRailRegistry().railIds,
    sha: process.env.BUILD_SHA || "unknown",
    node: process.version,
  });
});
