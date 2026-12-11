import type express from "express";
import type { IdentityProvider } from "@octogee/core/identity-provider";
import { internalFetch } from "@octogee/core/internal-fetch";
import type { ModelBrokerUsageLedger as PlatformUsageLedger } from "@octogee/core/model-broker-usage-ledger";
import type { FundedBudgetInterruption, FundedBudgetInterruptionHandler } from "@octogee/core/model-broker/budget";
import {
  createCachedOwnerModelBrokerGrantResolver,
  envDefaultModelBrokerLimits,
  parseOptionalLimitNumber,
} from "@octogee/core/model-broker/limits";
import { createCachedHouseModelResolver } from "@octogee/core/model-broker/model-config";
import { platformRailRegistry } from "@octogee/core/model-broker/rails";
import {
  createCachedModelBrokerTokenStore,
  createModelBrokerTokenStore,
} from "@octogee/core/model-broker/tokens";
import type { ModelBrokerUsageStore } from "@octogee/core/model-broker/usage";
import type { PlatformStateStore } from "@octogee/core/platform-state";
import type { UserAccountReader } from "@octogee/core/user-account";
import { installUserEntitlements, staticUserEntitlements } from "@octogee/shared/types/user-entitlements";

import { createLlmBrokerApp } from "./app.js";
import {
  createLlmBrokerControlRouter,
  type ServiceAccountTokenReviewer,
} from "./control-routes.js";
import { createModelBrokerOwnerResolver } from "./owner-access.js";
import { createModelBrokerProviderKeyResolver } from "./provider-keys.js";
import { createVertexAccessTokenResolver, vertexProviderConfigFromEnv } from "./vertex.js";

type Environment = Readonly<Record<string, string | undefined>>;

export interface PlatformLlmBrokerLogger {
  info(message: string, fields?: Record<string, unknown>): void;
  error(message: string, fields?: Record<string, unknown>): void;
}

export interface PlatformLlmBrokerSources {
  readonly env: Environment;
  readonly state: PlatformStateStore;
  readonly accounts: UserAccountReader;
  readonly usageStore: ModelBrokerUsageStore;
  readonly ledger?: PlatformUsageLedger;
  readonly readSecret: (name: string) => Promise<string>;
  readonly logger: PlatformLlmBrokerLogger;
  readonly fetchImpl?: typeof fetch;
  readonly now?: () => number;
  readonly onBudgetInterruption?: FundedBudgetInterruptionHandler;
  readonly webhookTokenPath?: string;
  readonly reviewServiceAccountToken?: ServiceAccountTokenReviewer;
  readonly operatorIdentity?: IdentityProvider | null;
}

function budgetInterruptionHandler(sources: PlatformLlmBrokerSources): FundedBudgetInterruptionHandler | undefined {
  const webhookUrl = sources.env.LLM_BROKER_BUDGET_INTERRUPTION_WEBHOOK_URL?.trim();
  if (!webhookUrl) return sources.onBudgetInterruption;
  return async ({ uid, reason }: { uid: string; reason: FundedBudgetInterruption }) => {
    const response = await internalFetch(
      webhookUrl,
      {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ uid, reason }),
      },
      {
        requireProjectedToken: true,
        ...(sources.fetchImpl ? { fetchImpl: sources.fetchImpl } : {}),
        ...(sources.webhookTokenPath ? { tokenPath: sources.webhookTokenPath } : {}),
      },
    );
    if (!response.ok) {
      throw new Error(`budget interruption webhook failed (${response.status})`);
    }
  };
}

export function createPlatformLlmBrokerApp(sources: PlatformLlmBrokerSources): express.Express {
  const { env, state, logger } = sources;
  installUserEntitlements(staticUserEntitlements);
  const rails = platformRailRegistry();
  const providerKeys = {
    anthropic: env.ANTHROPIC_API_KEY,
    openrouter: env.OPENROUTER_API_KEY,
    openai: env.OPENAI_API_KEY,
    meta: env.META_MODEL_API_KEY,
  };
  const vertexConfig = vertexProviderConfigFromEnv({ ...env });
  const log = (message: string, fields?: Record<string, unknown>) => logger.info(message, fields);

  const now = sources.now ?? Date.now;
  const hotPathCacheTtlMs =
    parseOptionalLimitNumber(env.LLM_BROKER_HOT_PATH_CACHE_TTL_MS) ?? undefined;

  const resolveGrant = createCachedOwnerModelBrokerGrantResolver({
    rails,
    state,
    accounts: sources.accounts,
    ...(sources.ledger ? { ownerGrants: sources.ledger } : {}),
    defaults: envDefaultModelBrokerLimits({ ...env }),
    ttlMs: parseOptionalLimitNumber(env.LLM_BROKER_GRANT_CACHE_TTL_MS) ?? hotPathCacheTtlMs,
    log,
  });

  const controlRouter = sources.ledger
    ? createLlmBrokerControlRouter({
        ledger: sources.ledger,
        rails,
        env,
        now,
        onGrantChanged: (uid) => resolveGrant.invalidateOwner(uid),
        logger,
        reviewServiceAccountToken: sources.reviewServiceAccountToken,
        operatorIdentity: sources.operatorIdentity,
      })
    : undefined;

  const onBudgetInterruption = budgetInterruptionHandler(sources);

  const tokenStore = createCachedModelBrokerTokenStore(createModelBrokerTokenStore(state), {
    ttlMs: hotPathCacheTtlMs,
    now,
  });
  return createLlmBrokerApp({
    store: tokenStore,
    usageStore: sources.usageStore,
    providerKeys,
    providerKeyResolver: createModelBrokerProviderKeyResolver({
      store: state,
      platformKeys: providerKeys,
      readSecret: sources.readSecret,
      cacheTtlMs: hotPathCacheTtlMs,
      now,
    }),
    ...(vertexConfig ? { vertex: { ...vertexConfig, accessToken: createVertexAccessTokenResolver() } } : {}),
    providerUpstreamBaseUrls: {
      anthropic: env.ANTHROPIC_UPSTREAM_BASE_URL,
      openrouter: env.OPENROUTER_UPSTREAM_BASE_URL,
      openai: env.OPENAI_UPSTREAM_BASE_URL,
    },
    houseModel: env.LLM_BROKER_HOUSE_MODEL,
    providerHouseModels: {
      anthropic: env.LLM_BROKER_HOUSE_MODEL,
      openrouter: env.LLM_BROKER_OPENROUTER_HOUSE_MODEL,
      openai: env.LLM_BROKER_OPENAI_HOUSE_MODEL,
      vertex: env.LLM_BROKER_VERTEX_HOUSE_MODEL,
    },
    vertexGeminiHouseModel: env.LLM_BROKER_VERTEX_GEMINI_HOUSE_MODEL,
    requireHouseModelProvider: true,
    resolveHouseModel: createCachedHouseModelResolver({
      platformConfig: state.config.platform,
      onError: (err) => logger.error("llm-broker house model dial resolution failed", { err }),
    }),
    rails,
    resolveGrant,
    requireOwnerGrants: env.LLM_BROKER_REQUIRE_OWNER_GRANTS === "true",
    resolveOwnerAccess: createModelBrokerOwnerResolver(state, {
      cacheTtlMs: hotPathCacheTtlMs,
      now,
    }),
    hotPathCacheTtlMs,
    log,
    onMeteringError: (err) => logger.error("llm-broker usage metering failed", { err }),
    ...(onBudgetInterruption ? { onBudgetInterruption } : {}),
    ...(controlRouter ? { controlRouter } : {}),
    ...(sources.fetchImpl ? { fetchImpl: sources.fetchImpl } : {}),
    now,
  });
}
