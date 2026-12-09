import type { ModelCredentialRecord, PlatformUserRecord, PlatformStateRepositories } from "@octogee/core/platform-state";
import { readGatewayAuthorizationInStore, type GatewayAuthorization } from "@octogee/core/gateway-live-release";
import {
  Sha256TtlLruCache,
  type ModelBrokerProvider,
  type ModelBrokerTokenRecord,
} from "@octogee/core/model-broker/tokens";
import { readSecret as defaultReadSecret } from "@octogee/core/secret-store";
import { userAssignedToGateway } from "@octogee/core/assigned-user";

export type ModelBrokerProviderKeySource = "platform" | "owner_model_credential";

export interface ModelBrokerProviderKey {
  apiKey: string;
  source: ModelBrokerProviderKeySource;
  secretName?: string;
}

export interface ResolveModelBrokerProviderKeyInput {
  provider: ModelBrokerProvider;
  record: ModelBrokerTokenRecord;
  bypassCache?: boolean;
}

export interface ModelBrokerProviderKeyResolver {
  (input: ResolveModelBrokerProviderKeyInput): Promise<ModelBrokerProviderKey | null>;
  invalidate?(gatewayId: string, ownerUid?: string | null): void;
  clearCache?(): void;
}

type ProviderKeyState = Pick<PlatformStateRepositories, "users" | "gateways">;

export interface AnthropicProviderKeyResolverDeps {
  store: ProviderKeyState;
  platformKey?: string;
  readSecret?: (name: string) => Promise<string>;
  cacheTtlMs?: number;
  maxCacheEntries?: number;
  now?: () => number;
}

export interface ModelBrokerProviderKeyResolverDeps {
  store: ProviderKeyState;
  platformKeys?: Partial<Record<ModelBrokerProvider, string | undefined>>;
  readSecret?: (name: string) => Promise<string>;
  cacheTtlMs?: number;
  maxCacheEntries?: number;
  now?: () => number;
}

export type AnthropicModelCredentialResolution =
  | { kind: "platform" }
  | { kind: "deny" }
  | { kind: "owner_model_credential"; secretName: string };

const SLUG_PATTERN = /^[a-z0-9][a-z0-9-]*$/;
const DEFAULT_PROVIDER_KEY_CACHE_TTL_MS = 30_000;
const DEFAULT_PROVIDER_KEY_CACHE_MAX_ENTRIES = 10_000;

export function configuredAnthropicModelCredentialResolution(
  builderSlug: string | null,
  credential: ModelCredentialRecord | null,
): AnthropicModelCredentialResolution {
  if (
    credential?.active !== true ||
    credential.provider !== "anthropic" ||
    credential.mode !== "api_key"
  ) {
    return { kind: "platform" };
  }
  const slug = builderSlug !== null && SLUG_PATTERN.test(builderSlug) ? builderSlug : null;
  if (!slug) return { kind: "deny" };
  const expected = `byok-${slug}-anthropic`;
  return credential.secretName === expected
    ? { kind: "owner_model_credential", secretName: expected }
    : { kind: "deny" };
}

function platformKeyResolution(platformKey: string | undefined): ModelBrokerProviderKey | null {
  const apiKey = platformKey?.trim();
  return apiKey ? { apiKey, source: "platform" } : null;
}

interface OwnerKeyAuthority {
  user: PlatformUserRecord | null;
  credential: ModelCredentialRecord | null;
}

async function readOwnerKeyAuthority(
  deps: Pick<AnthropicProviderKeyResolverDeps, "store">,
  ownerUid: string,
): Promise<OwnerKeyAuthority> {
  const [user, credential] = await Promise.all([
    deps.store.users.records.get(ownerUid),
    deps.store.users.modelCredentials.get(ownerUid),
  ]);
  return { user, credential };
}

function assignedUserOwnsKey(
  record: ModelBrokerTokenRecord,
  user: PlatformUserRecord | null,
  authorization: GatewayAuthorization | null,
): user is PlatformUserRecord {
  return authorization?.config.gatewayClass === "isolated" &&
    authorization.config.ownerUid === record.ownerUid &&
    user !== null &&
    userAssignedToGateway(user, record.gatewayId, authorization.config.builderSlug);
}

function providerKeyCacheKey(provider: ModelBrokerProvider, record: ModelBrokerTokenRecord): string {
  return `${provider}\0${record.gatewayId}\0${record.ownerUid ?? ""}\0${record.tokenHash}`;
}

export function createAnthropicProviderKeyResolver(
  deps: AnthropicProviderKeyResolverDeps,
): ModelBrokerProviderKeyResolver {
  const readSecret = deps.readSecret ?? defaultReadSecret;
  const cacheTtlMs = deps.cacheTtlMs ?? DEFAULT_PROVIDER_KEY_CACHE_TTL_MS;
  const now = deps.now ?? Date.now;
  const cache = new Sha256TtlLruCache<{
    gatewayId: string;
    ownerUid: string | null;
    key: ModelBrokerProviderKey;
  }>({
    ttlMs: cacheTtlMs,
    maxEntries: deps.maxCacheEntries ?? DEFAULT_PROVIDER_KEY_CACHE_MAX_ENTRIES,
    now,
  });

  const cacheResolved = (
    cacheKey: string,
    record: ModelBrokerTokenRecord,
    key: ModelBrokerProviderKey | null,
    bypassCache: boolean | undefined,
  ): ModelBrokerProviderKey | null => {
    if (key && !bypassCache && cacheTtlMs > 0) {
      cache.set(cacheKey, { gatewayId: record.gatewayId, ownerUid: record.ownerUid, key }, now());
    } else if (!key) {
      cache.delete(cacheKey);
    }
    return key;
  };

  const resolveOwnerSecretKey = async (
    record: ModelBrokerTokenRecord,
    secretName: string,
  ): Promise<ModelBrokerProviderKey | null> => {
    const apiKey = (await readSecret(secretName)).trim();
    if (!apiKey) return null;
    const [current, currentOwner] = await Promise.all([
      readGatewayAuthorizationInStore(deps.store, record.gatewayId),
      readOwnerKeyAuthority(deps, record.ownerUid!),
    ]);
    if (!assignedUserOwnsKey(record, currentOwner.user, current)) return null;
    const currentResolution = configuredAnthropicModelCredentialResolution(
      currentOwner.user.slug,
      currentOwner.credential,
    );
    if (currentResolution.kind !== "owner_model_credential" || currentResolution.secretName !== secretName) {
      return null;
    }
    return { apiKey, source: "owner_model_credential", secretName };
  };

  const resolveUncached = async (record: ModelBrokerTokenRecord): Promise<ModelBrokerProviderKey | null> => {
    const authorization = await readGatewayAuthorizationInStore(deps.store, record.gatewayId);
    if (!authorization) return null;
    if (authorization.config.gatewayClass === "shared") return platformKeyResolution(deps.platformKey);

    const owner = await readOwnerKeyAuthority(deps, record.ownerUid!);
    if (!assignedUserOwnsKey(record, owner.user, authorization)) return null;
    const resolution = configuredAnthropicModelCredentialResolution(owner.user.slug, owner.credential);
    if (resolution.kind === "deny") return null;
    if (resolution.kind === "platform") return platformKeyResolution(deps.platformKey);
    return resolveOwnerSecretKey(record, resolution.secretName);
  };

  const resolve = (async ({ provider, record, bypassCache }: ResolveModelBrokerProviderKeyInput) => {
    if (provider !== "anthropic") return null;
    if (!record.ownerUid) return platformKeyResolution(deps.platformKey);

    const cacheKey = providerKeyCacheKey(provider, record);
    if (!bypassCache && cacheTtlMs > 0) {
      const cached = cache.get(cacheKey, now());
      if (cached) return cached.key;
    }
    const resolved = await resolveUncached(record);
    return cacheResolved(cacheKey, record, resolved, bypassCache);
  }) as ModelBrokerProviderKeyResolver;

  resolve.invalidate = (gatewayId: string, ownerUid?: string | null) => {
    cache.deleteWhere(
      (entry) =>
        entry.gatewayId === gatewayId &&
        (ownerUid === undefined || entry.ownerUid === ownerUid),
    );
  };
  resolve.clearCache = () => {
    cache.clear();
  };

  return resolve;
}

export function createModelBrokerProviderKeyResolver(
  deps: ModelBrokerProviderKeyResolverDeps,
): ModelBrokerProviderKeyResolver {
  const anthropic = createAnthropicProviderKeyResolver({
    store: deps.store,
    platformKey: deps.platformKeys?.anthropic,
    readSecret: deps.readSecret,
    cacheTtlMs: deps.cacheTtlMs,
    maxCacheEntries: deps.maxCacheEntries,
    now: deps.now,
  });
  const resolve = (async (input: ResolveModelBrokerProviderKeyInput) => {
    if (input.provider === "anthropic") return anthropic(input);
    if (input.provider === "openrouter") {
      return platformKeyResolution(deps.platformKeys?.openrouter);
    }
    if (input.provider === "openai") {
      return platformKeyResolution(deps.platformKeys?.openai);
    }
    if (input.provider === "meta") return platformKeyResolution(deps.platformKeys?.meta);
    return null;
  }) as ModelBrokerProviderKeyResolver;

  resolve.invalidate = (gatewayId: string, ownerUid?: string | null) => {
    anthropic.invalidate?.(gatewayId, ownerUid);
  };
  resolve.clearCache = () => {
    anthropic.clearCache?.();
  };

  return resolve;
}
