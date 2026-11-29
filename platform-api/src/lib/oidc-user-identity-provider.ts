import { oidcIdentityFromEnvironment, type IdentityProvider } from "@octogee/core/identity-provider";
import { installAgentChannelPurpose } from "@octogee/core/mattermost/agent-channel-purpose";
import {
  UserCredentialRejected,
  type UserIdentityProvider,
  type VerifiedUser,
} from "@octogee/core/user-identity-provider";
import {
  mattermostUserIdentityProvider,
  platformStateUserLoader,
  type PlatformUserStore,
} from "./mattermost-user-identity-provider.js";

const JWT_SEGMENT_RE = /^[A-Za-z0-9_-]+$/u;
const AVAILABILITY_ERROR_PATTERNS = [
  /failed to fetch jwks/i,
  /jwks response/i,
  /fetch failed/i,
  /econnrefused/i,
  /enotfound/i,
  /etimedout/i,
  /abort/i,
  /network/i,
];

export function looksLikeJwt(token: string): boolean {
  const parts = token.split(".");
  return parts.length === 3 && parts.every((part) => part.length > 0 && JWT_SEGMENT_RE.test(part));
}

function extractJwtAuthTime(token: string): number | null {
  try {
    const payload = token.split(".")[1];
    if (!payload) return null;
    const parsed = JSON.parse(Buffer.from(payload, "base64url").toString("utf8")) as { auth_time?: unknown } | null;
    if (typeof parsed?.auth_time === "number" && Number.isFinite(parsed.auth_time)) {
      return Math.floor(parsed.auth_time);
    }
  } catch {
    return null;
  }
  return null;
}

function isAvailabilityError(error: unknown): boolean {
  if (error instanceof TypeError) return true;
  const message = error instanceof Error ? error.message : String(error);
  return AVAILABILITY_ERROR_PATTERNS.some((pattern) => pattern.test(message));
}

export function createOidcUserIdentityProvider(options: {
  readonly oidcProvider: IdentityProvider;
  readonly fallbackVerifyBearer: UserIdentityProvider["verifyBearer"];
  readonly store: PlatformUserStore;
}): UserIdentityProvider {
  return {
    verifyBearer: async (token: string): Promise<VerifiedUser> => {
      if (!looksLikeJwt(token)) {
        return options.fallbackVerifyBearer(token);
      }
      try {
        const verified = await options.oidcProvider.verifyBearer(token);
        return {
          uid: verified.ownerId,
          authTime: extractJwtAuthTime(token),
        };
      } catch (error) {
        if (error instanceof UserCredentialRejected || isAvailabilityError(error)) {
          throw error;
        }
        throw new UserCredentialRejected(error instanceof Error ? error.message : String(error));
      }
    },
    loadUser: platformStateUserLoader(options.store),
  };
}

function readUserOidcEnv(env: Record<string, string | undefined>): {
  issuer: string;
  audience: string;
  jwksUri: string;
} | null {
  const issuer = env.USER_OIDC_ISSUER?.trim() ?? "";
  const audience = env.USER_OIDC_AUDIENCE?.trim() ?? "";
  const jwksUri = env.USER_OIDC_JWKS_URI?.trim() ?? "";
  if (issuer === "" && audience === "" && jwksUri === "") return null;
  if (issuer === "" || audience === "" || jwksUri === "") {
    throw new Error("USER_OIDC_ISSUER, USER_OIDC_AUDIENCE, and USER_OIDC_JWKS_URI must all be set together");
  }
  return { issuer, audience, jwksUri };
}

function fallbackVerifierForEnv(
  env: Record<string, string | undefined>,
  store: PlatformUserStore,
  fetchImpl: typeof fetch | undefined,
): UserIdentityProvider["verifyBearer"] {
  const mattermostUrl = env.MM_INTERNAL_URL?.trim() ?? "";
  if (!mattermostUrl) {
    return async () => {
      throw new UserCredentialRejected("Bearer token is not a valid JWT");
    };
  }
  return mattermostUserIdentityProvider({
    mattermostUrl,
    store,
    ...(fetchImpl === undefined ? {} : { fetch: fetchImpl }),
  }).verifyBearer;
}

export function userIdentityProviderFromEnv(
  env: Record<string, string | undefined>,
  store: PlatformUserStore,
  overrides: {
    readonly fetch?: typeof fetch;
    readonly oidcProvider?: IdentityProvider;
  } = {},
): UserIdentityProvider {
  if (overrides.oidcProvider) {
    return createOidcUserIdentityProvider({
      oidcProvider: overrides.oidcProvider,
      fallbackVerifyBearer: fallbackVerifierForEnv(env, store, overrides.fetch),
      store,
    });
  }

  const config = readUserOidcEnv(env);
  if (!config) {
    return mattermostUserIdentityProvider({
      mattermostUrl: env.MM_INTERNAL_URL ?? "",
      store,
      ...(overrides.fetch === undefined ? {} : { fetch: overrides.fetch }),
    });
  }

  const oidcProvider = oidcIdentityFromEnvironment({
    FLEET_OIDC_ISSUER: config.issuer,
    FLEET_OIDC_AUDIENCE: config.audience,
    FLEET_OIDC_JWKS_URI: config.jwksUri,
  });
  if (!oidcProvider) {
    return mattermostUserIdentityProvider({
      mattermostUrl: env.MM_INTERNAL_URL ?? "",
      store,
      ...(overrides.fetch === undefined ? {} : { fetch: overrides.fetch }),
    });
  }

  return createOidcUserIdentityProvider({
    oidcProvider,
    fallbackVerifyBearer: fallbackVerifierForEnv(env, store, overrides.fetch),
    store,
  });
}

export function configureAgentChannelPurposeFromEnv(env: Record<string, string | undefined>): boolean {
  const template = env.AGENT_CHANNEL_PURPOSE_TEMPLATE?.trim() ?? "";
  if (!template) return false;
  installAgentChannelPurpose((ownerLabel: string) => template.replaceAll("${ownerLabel}", ownerLabel));
  return true;
}
