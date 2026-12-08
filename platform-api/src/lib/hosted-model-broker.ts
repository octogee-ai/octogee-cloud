import { lazyInstance } from "@octogee/core/lazy-instance";
import {
  envDefaultModelBrokerLimits,
  MissingOwnerModelBrokerGrantError,
  resolveOwnerModelBrokerGrant,
  type LiveOwnerGrantResolver,
  type ModelBrokerGrantReaders,
  type OwnerGrantReader,
  type OwnerModelBrokerGrant,
} from "@octogee/core/model-broker/limits";
import { OPERATOR_RAIL_ID, platformRailRegistry } from "@octogee/core/model-broker/rails";
import { createLedgerModelBrokerUsageStore } from "@octogee/core/model-broker/usage";
import { createPostgresModelBrokerUsageLedger } from "@octogee/core/model-broker-usage-ledger";
import { createPlatformStatePool, platformDatabaseSettingsFromEnvironment } from "@octogee/core/platform-state";
import { noUserAccounts } from "@octogee/core/user-account";
import { logger } from "@octogee/core/http/logging";

export interface HostedModelGrants {
  resolve: LiveOwnerGrantResolver;
  mint: LiveOwnerGrantResolver;
}

const PENDING_GRANT: OwnerModelBrokerGrant = {
  rail: OPERATOR_RAIL_ID,
  limits: { spendWindowUsd: 0, spendWeekUsd: 0, requestsPerMinute: 0 },
  policy: { freeTier: true, houseFallback: false },
};

export function createHostedModelGrants(
  state: ModelBrokerGrantReaders["state"],
  ownerGrants: OwnerGrantReader,
  env: NodeJS.ProcessEnv = process.env,
): HostedModelGrants {
  const rails = platformRailRegistry();
  const resolve: LiveOwnerGrantResolver = async ({ gatewayId, ownerUid, now }) => {
    const grant = await resolveOwnerModelBrokerGrant({
      state,
      accounts: noUserAccounts,
      ownerGrants,
      requireStoredGrant: true,
      gatewayId,
      ownerUid: ownerUid ?? undefined,
      now,
      defaults: envDefaultModelBrokerLimits(env),
      rails,
    });
    rails.rail(grant.rail);
    return grant;
  };
  return {
    resolve,
    async mint(input) {
      try {
        return await resolve(input);
      } catch (error) {
        if (!(error instanceof MissingOwnerModelBrokerGrantError)) throw error;
        // The broker resolves the live grant for attributed spend. A newly
        // admitted user may mint credentials before that grant is published.
        return PENDING_GRANT;
      }
    },
  };
}

export function hostedModelBrokerFromEnvironment(
  state: ModelBrokerGrantReaders["state"],
  env: NodeJS.ProcessEnv = process.env,
) {
  if (env.LLM_BROKER_REQUIRE_OWNER_GRANTS !== "true") return undefined;
  const ledger = lazyInstance(() => createPostgresModelBrokerUsageLedger(
    createPlatformStatePool(platformDatabaseSettingsFromEnvironment(env), {
      applicationName: "octogee-api-model-broker",
      logger,
    }),
  ));
  return {
    rails: platformRailRegistry(),
    grants: createHostedModelGrants(state, ledger, env),
    usage: createLedgerModelBrokerUsageStore(ledger),
  };
}
