
import {
  MODEL_CREDENTIAL_CATALOG,
  type ModelCredentialActiveStaticProviderId,
  type ModelCredentialOAuthProviderId,
} from "@octogee/shared/types/model-credentials";
import { MODEL_CATALOG } from "@octogee/shared/types/model-catalog";

export type ModelCredentialMaterializerProvider =
  | ModelCredentialActiveStaticProviderId
  | ModelCredentialOAuthProviderId;

export type ModelCredentialMaterializerMode = "api_key" | "oauth";

export interface ModelCredentialConfigInput {
  slug: string;
  provider: ModelCredentialMaterializerProvider;
  baseUrl?: string;
  model?: string;
}

export interface ExecSecretRef {
  source: "exec";
  provider: string;
  id: string;
}

export type AuthProfileEntry =
  | { type: "api_key"; provider: string; keyRef: ExecSecretRef }
  | { type: "oauth"; provider: string };

export interface AuthProfilesJson {
  profiles: Record<string, AuthProfileEntry>;
}

export interface CustomProviderEntry {
  api: "openai-completions";
  baseUrl: string;
  apiKey: ExecSecretRef;
  models: Array<{ id: string; name: string }>;
}

export interface ModelsJson {
  providers: Record<string, CustomProviderEntry>;
}

export interface ModelCredentialConfigOutput {
  authProfiles: AuthProfilesJson | null;
  models: ModelsJson | null;
  agentModelOverride: string | null;
}

export interface ModelCredentialMaterializerProviderSpec {
  mode: ModelCredentialMaterializerMode;
  shape: "profile" | "customProvider";

  profileKey?: string;

  authProvider: string;
  defaultModel: string | null;

  baseUrl?: string;
}

export const MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS = Object.fromEntries(
  MODEL_CREDENTIAL_CATALOG
    .filter((entry) => entry.activeSlotEligible)
    .map((entry) => [
      entry.id,
      {
        mode: entry.modes[0],
        shape:
          entry.materialization.kind === "custom-openai-provider"
            ? "customProvider"
            : "profile",
        ...(entry.openclaw.configProfileId
          ? { profileKey: entry.openclaw.configProfileId }
          : {}),
        authProvider: entry.openclaw.authProvider,
        defaultModel: entry.defaults.model,
        ...(entry.baseUrl.kind === "canonical"
          ? { baseUrl: entry.baseUrl.value }
          : {}),
      },
    ]),
) as Record<ModelCredentialMaterializerProvider, ModelCredentialMaterializerProviderSpec>;

const SECRET_RESOLVER_PROVIDER = "gcp-secret-manager";
const SLUG_PATTERN = /^[a-z0-9][a-z0-9-]*$/;

function secretIdFor(slug: string, provider: ModelCredentialMaterializerProvider): string {
  return `byok-${slug}-${provider}/latest`;
}

function customProviderName(slug: string): string {
  return `custom-${slug}`;
}

function assertSlug(slug: string): void {
  if (!slug || !SLUG_PATTERN.test(slug)) {
    throw new Error(`invalid slug ${JSON.stringify(slug)} — must match /^[a-z0-9][a-z0-9-]*$/`);
  }
}

function assertHttpUrl(input: string, label: string): void {
  let url: URL;
  try {
    url = new URL(input);
  } catch {
    throw new Error(`${label} is not a valid URL: ${JSON.stringify(input)}`);
  }
  if (url.protocol !== "http:" && url.protocol !== "https:") {
    throw new Error(`${label} must be http or https, got ${JSON.stringify(input)}`);
  }
  if (url.search || url.hash) {
    throw new Error(`${label} must not contain query strings or fragments: ${JSON.stringify(input)}`);
  }
}

const MODEL_PATTERN = /^[A-Za-z0-9._/-]+$/;

function assertModel(input: string): void {
  const fail = (why: string): never => {
    throw new Error(`invalid model ${JSON.stringify(input)} — ${why}`);
  };
  if (!input) fail("empty");
  if (!MODEL_PATTERN.test(input)) fail("must match /^[A-Za-z0-9._/-]+$/");
  if (input.startsWith("/") || input.endsWith("/")) fail("must not start or end with /");
  if (input.includes("//")) fail("must not contain //");
  if (input.split("/").includes("..")) fail("must not contain .. segments");
}

function execRef(slug: string, provider: ModelCredentialMaterializerProvider): ExecSecretRef {
  return { source: "exec", provider: SECRET_RESOLVER_PROVIDER, id: secretIdFor(slug, provider) };
}

export function buildModelCredentialConfigForProvider(input: ModelCredentialConfigInput): ModelCredentialConfigOutput {
  assertSlug(input.slug);

  const spec = MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS[input.provider];
  if (!spec) {
    throw new Error(`Unsupported provider: ${String(input.provider)}`);
  }

  if (spec.shape === "customProvider") {
    const baseUrl = spec.baseUrl ?? input.baseUrl;
    if (!baseUrl) {
      throw new Error("baseUrl is required for openai-compatible providers");
    }
    assertHttpUrl(baseUrl, "baseUrl");
    if (!input.model) {
      throw new Error(
        "model is required for openai-compatible providers (no canonical default)",
      );
    }
    assertModel(input.model);
    const provName = customProviderName(input.slug);
    return {
      authProfiles: null,
      models: {
        providers: {
          [provName]: {
            api: "openai-completions",
            baseUrl,
            apiKey: execRef(input.slug, input.provider),
            models: [{ id: input.model, name: input.model }],
          },
        },
      },
      agentModelOverride: `${provName}/${input.model}`,
    };
  }

  const profile: AuthProfileEntry =
    spec.mode === "api_key"
      ? { type: "api_key", provider: spec.authProvider, keyRef: execRef(input.slug, input.provider) }
      : { type: "oauth", provider: spec.authProvider };

  return {
    authProfiles: { profiles: { [spec.profileKey!]: profile } },
    models: null,
    agentModelOverride:
      spec.defaultModel === null ? null : input.model || spec.defaultModel,
  };
}

export function modelCredentialSecretNameFor(slug: string, provider: ModelCredentialMaterializerProvider): string {
  assertSlug(slug);
  return `byok-${slug}-${provider}`;
}

export function isModelCredentialOauthProvider(provider: ModelCredentialMaterializerProvider): boolean {
  return MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS[provider].mode === "oauth";
}

export function codexRuntimeConfig(): {
  model: string;
  modelsDef: Record<string, { agentRuntime: { id: "codex" } }>;
} {
  const model = MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS["openai-codex"].defaultModel!;
  const refs = new Set([
    model,
    ...MODEL_CATALOG.filter((entry) => entry.provider === "openai")
      .map((entry) => `openai/${entry.id}`),
  ]);
  return {
    model,
    modelsDef: Object.fromEntries(
      [...refs].map((ref) => [ref, { agentRuntime: { id: "codex" as const } }]),
    ),
  };
}

export const CLAUDE_CLI_DEFAULT_ALLOWLIST_REFS = [
  "claude-cli/claude-opus-5",
  "claude-cli/claude-sonnet-5",
  "claude-cli/claude-opus-4-8",
  "claude-cli/claude-opus-4-7",
  "claude-cli/claude-sonnet-4-6",
  "claude-cli/claude-opus-4-6",
] as const;

export function claudeCliRuntimeConfig(): {
  model: string;
  modelsDef: Record<string, Record<string, never>>;
} {
  const model = MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS["claude-cli"].defaultModel!;
  return {
    model,
    modelsDef: Object.fromEntries(CLAUDE_CLI_DEFAULT_ALLOWLIST_REFS.map((ref) => [ref, {}])),
  };
}

export const GOOGLE_PLAN_DEFAULT_ALLOWLIST_REFS = [
  "google/gemini-4-hydrogen",
  "google/gemini-4-neon",
  "google/gemini-4-carbon",
  "google/gemini-3.5-flash-lite",
  "google/gemini-flash-lite-latest",
] as const;

export const GOOGLE_PLAN_MODEL_LABELS: Readonly<Record<string, string>> = {
  "google/gemini-4-hydrogen": "Gemini 4 Hydrogen",
  "google/gemini-4-neon": "Gemini 4 Neon",
  "google/gemini-4-carbon": "Gemini 4 Carbon",
  "google/gemini-3.5-flash-lite": "Gemini 3.5 Flash-Lite",
  "google/gemini-flash-lite-latest": "Gemini Flash-Lite Latest",
};

export function googlePlanRuntimeConfig(): {
  model: string;
  modelsDef: Record<string, Record<string, never>>;
} {
  const model = MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS["google-plan"].defaultModel!;
  return {
    model,
    modelsDef: Object.fromEntries(GOOGLE_PLAN_DEFAULT_ALLOWLIST_REFS.map((ref) => [ref, {}])),
  };
}

export interface DpopJwk {
  kty: "EC";
  crv: "P-256";
  x: string;
  y: string;
  d: string;
}

export interface OAuthDpopBinding {
  jwk: DpopJwk;
  nonce?: string;
}

export interface OAuthCredential {
  type: "oauth";
  provider: string;
  access: string;
  refresh?: string;
  expires: number;
  accountId?: string;
  idToken?: string;
  chatgptPlanType?: string;
  subscriptionType?: string;
  email?: string;
  dpop?: OAuthDpopBinding;
  refreshExpiresAt?: number;
  copyToAgents?: boolean;
}

export interface AuthProfilesStoreV1 {
  version: 1;
  profiles: Record<string, OAuthCredential>;
}

export const OPENAI_CODEX_DEFAULT_PROFILE_ID = "openai:octogee-chatgpt";
export const CLAUDE_CLI_DEFAULT_PROFILE_ID = "anthropic:claude-cli";
export const GOOGLE_PLAN_DEFAULT_PROFILE_ID = "google:octogee-gemini";
const CLAUDE_CLI_TOKEN_TTL_MS = 365 * 24 * 60 * 60 * 1000;

function readPositiveInt(value: unknown): number | undefined {
  return typeof value === "number" && Number.isFinite(value) && value > 0
    ? Math.floor(value)
    : undefined;
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return Boolean(value) && typeof value === "object" && !Array.isArray(value);
}

function parseDpopConfig(dpopRaw: unknown): OAuthDpopBinding {
  if (!isPlainObject(dpopRaw)) {
    throw new Error("google-plan credential: missing dpop object");
  }
  const jwkRaw = dpopRaw.jwk;
  if (!isPlainObject(jwkRaw)) {
    throw new Error("google-plan credential: missing dpop.jwk object");
  }
  if (jwkRaw.kty !== "EC" || jwkRaw.crv !== "P-256") {
    throw new Error("google-plan credential: dpop.jwk must be EC P-256");
  }
  const x = codexStr(jwkRaw.x);
  const y = codexStr(jwkRaw.y);
  const d = codexStr(jwkRaw.d);
  if (!x || !y || !d) {
    throw new Error("google-plan credential: missing dpop.jwk EC coordinates");
  }
  if (dpopRaw.nonce !== undefined && !codexStr(dpopRaw.nonce)) {
    throw new Error("google-plan credential: invalid dpop.nonce");
  }
  const nonce = codexStr(dpopRaw.nonce);
  return {
    jwk: { kty: "EC", crv: "P-256", x, y, d },
    ...(nonce ? { nonce } : {}),
  };
}

function readOptionalExpires(value: unknown, label: string): number | undefined {
  if (value === undefined) return undefined;
  const parsed = readPositiveInt(value);
  if (parsed === undefined) {
    throw new Error(`google-plan credential: invalid ${label}`);
  }
  return parsed;
}

function missingGooglePlanField(
  access: string | undefined,
  refresh: string | undefined,
): string {
  if (!access) return "missing access token";
  if (!refresh) return "missing refresh token";
  return "invalid expires";
}

export function parseGooglePlanCredentialObject(parsed: unknown): OAuthCredential {
  if (!isPlainObject(parsed)) {
    throw new Error("google-plan credential: expected JSON object");
  }
  if (parsed.type !== undefined && parsed.type !== "oauth") {
    throw new Error("google-plan credential: expected type oauth");
  }
  if (parsed.provider !== undefined && parsed.provider !== "google") {
    throw new Error("google-plan credential: expected provider google");
  }
  const access = codexStr(parsed.access);
  const refresh = codexStr(parsed.refresh);
  const expires = readPositiveInt(parsed.expires);
  if (!access || !refresh || expires === undefined) {
    throw new Error(`google-plan credential: ${missingGooglePlanField(access, refresh)}`);
  }
  const dpop = parseDpopConfig(parsed.dpop);
  const refreshExpiresAt = readOptionalExpires(parsed.refreshExpiresAt, "refreshExpiresAt");
  const accountId = codexStr(parsed.accountId);
  const email = codexStr(parsed.email);
  const subscriptionType = codexStr(parsed.subscriptionType);

  return {
    type: "oauth",
    provider: "google",
    access,
    refresh,
    expires,
    ...(accountId ? { accountId } : {}),
    ...(email ? { email } : {}),
    ...(subscriptionType ? { subscriptionType } : {}),
    dpop,
    ...(refreshExpiresAt !== undefined ? { refreshExpiresAt } : {}),
  };
}

export function buildGooglePlanAuthProfilesStore(rawJson: string): AuthProfilesStoreV1 {
  let parsed: unknown;
  try {
    parsed = JSON.parse(rawJson);
  } catch {
    throw new Error("google-plan credential: not valid JSON");
  }
  const credential = parseGooglePlanCredentialObject(parsed);
  return {
    version: 1,
    profiles: {
      [GOOGLE_PLAN_DEFAULT_PROFILE_ID]: {
        ...credential,
        copyToAgents: true,
      },
    },
  };
}

export function buildGooglePlanCredentialJsonFromStore(
  authProfilesStoreText: string,
): string | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(authProfilesStoreText);
  } catch {
    return null;
  }
  const profiles = (parsed as { profiles?: Record<string, unknown> } | null)?.profiles;
  if (!isPlainObject(profiles)) return null;
  const rawProfile = profiles[GOOGLE_PLAN_DEFAULT_PROFILE_ID];
  if (!isPlainObject(rawProfile) || rawProfile.type !== "oauth") return null;
  try {
    const credential = parseGooglePlanCredentialObject(rawProfile);
    return JSON.stringify(credential);
  } catch {
    return null;
  }
}

function parseClaudeCliSsoCredentialObject(parsed: unknown): OAuthCredential {
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error("claude-cli SSO credential: expected JSON object");
  }
  const oauth = (parsed as { claudeAiOauth?: unknown }).claudeAiOauth;
  if (!oauth || typeof oauth !== "object" || Array.isArray(oauth)) {
    throw new Error("claude-cli SSO credential: missing claudeAiOauth object");
  }
  const fields = oauth as Record<string, unknown>;
  const accessToken = fields.accessToken;
  if (typeof accessToken !== "string" || accessToken.length === 0) {
    throw new Error("claude-cli SSO credential: missing claudeAiOauth.accessToken");
  }
  const refreshToken = fields.refreshToken;
  if (typeof refreshToken !== "string" || refreshToken.length === 0) {
    throw new Error("claude-cli SSO credential: missing claudeAiOauth.refreshToken");
  }
  const expiresAt = fields.expiresAt;
  if (
    typeof expiresAt !== "number" ||
    !Number.isFinite(expiresAt) ||
    expiresAt <= 0
  ) {
    throw new Error("claude-cli SSO credential: invalid claudeAiOauth.expiresAt");
  }
  return {
    type: "oauth",
    provider: "anthropic",
    access: accessToken,
    refresh: refreshToken,
    expires: Math.floor(expiresAt),
    copyToAgents: true,
  };
}

function parseClaudeCliSsoCredential(raw: string): OAuthCredential | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    throw new Error("claude-cli SSO credential: not valid JSON");
  }
  return parseClaudeCliSsoCredentialObject(parsed);
}

export function buildClaudeCliNativeCredentialsJson(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed.startsWith("{")) return null;
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    throw new Error("claude-cli SSO credential: not valid JSON");
  }
  parseClaudeCliSsoCredentialObject(parsed);
  return `${JSON.stringify(parsed, null, 2)}\n`;
}

// Claude SUBSCRIPTION (claude setup-token) → the per-agent claude-cli OAuth
// profile. The credential is a single long-lived bearer (sk-ant-oat01-…) with
// NO refresh token, so — unlike codex — there is no JWT to parse and nothing to
// refresh; stamp a 1-year horizon from the mint time so openclaw uses it rather
// than treating expires:0 as refresh-needed. Real death surfaces reactively as
// a 401 → needs_reauth.
export function buildClaudeCliAuthProfilesStore(
  token: string,
  nowMs: number,
): AuthProfilesStoreV1 {
  if (!token || !token.trim()) {
    throw new Error("claude-cli credential: empty setup-token");
  }
  const trimmed = token.trim();
  const profile =
    trimmed.startsWith("{")
      ? parseClaudeCliSsoCredential(trimmed)
      : null;
  if (profile && profile.expires <= nowMs) {
    throw new Error("claude-cli SSO credential: expired");
  }
  return {
    version: 1,
    profiles: {
      [CLAUDE_CLI_DEFAULT_PROFILE_ID]: profile ?? {
        type: "oauth",
        provider: "anthropic",
        access: trimmed,
        expires: nowMs + CLAUDE_CLI_TOKEN_TTL_MS,
        copyToAgents: true,
      },
    },
  };
}

function codexStr(v: unknown): string | undefined {
  return typeof v === "string" && v.length > 0 ? v : undefined;
}

function codexJwtClaims(
  token: string | undefined,
): Record<string, unknown> | undefined {
  if (!token) return undefined;
  try {
    return JSON.parse(
      Buffer.from(token.split(".")[1], "base64url").toString("utf8"),
    ) as Record<string, unknown>;
  } catch {
    return undefined; 
  }
}

function codexJwtDerived(
  access: string,
  idToken: string | undefined,
): { expires: number; chatgptPlanType?: string; email?: string } {
  const accessExp = codexJwtClaims(access)?.exp;
  const expires =
    typeof accessExp === "number" && Number.isFinite(accessExp) && accessExp > 0
      ? Math.floor(accessExp) * 1000
      : 0;
  const idClaims = codexJwtClaims(idToken);
  if (!idClaims) return { expires };
  const ocAuth = idClaims["https://api.openai.com/auth"] as
    | Record<string, unknown>
    | undefined;
  const chatgptPlanType = codexStr(ocAuth?.chatgpt_plan_type);
  const email = codexStr(idClaims.email);
  return {
    expires,
    ...(chatgptPlanType ? { chatgptPlanType } : {}),
    ...(email ? { email } : {}),
  };
}

export function buildCodexAuthProfilesStore(
  codexAuthJsonText: string,
): AuthProfilesStoreV1 {
  let parsed: unknown;
  try {
    parsed = JSON.parse(codexAuthJsonText);
  } catch {
    throw new Error("codex auth.json: unparseable JSON");
  }
  const tokens =
    (parsed as { tokens?: Record<string, unknown> } | null)?.tokens ?? {};

  const access = codexStr(tokens.access_token);
  if (!access) {
    throw new Error("codex auth.json: missing tokens.access_token");
  }
  const refresh = codexStr(tokens.refresh_token);
  if (!refresh) {
    throw new Error("codex auth.json: missing tokens.refresh_token");
  }
  const accountId = codexStr(tokens.account_id);
  const idToken = codexStr(tokens.id_token);
  const { expires, chatgptPlanType, email } = codexJwtDerived(access, idToken);

  const profile: OAuthCredential = {
    type: "oauth",
    provider: "openai",
    access,
    refresh,
    expires,
    copyToAgents: true,
    ...(accountId ? { accountId } : {}),
    ...(idToken ? { idToken } : {}),
    ...(chatgptPlanType ? { chatgptPlanType } : {}),
    ...(email ? { email } : {}),
  };
  return {
    version: 1,
    profiles: { [OPENAI_CODEX_DEFAULT_PROFILE_ID]: profile },
  };
}

export function buildCodexAuthJsonFromStore(
  authProfilesStoreText: string,
): string | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(authProfilesStoreText);
  } catch {
    return null;
  }
  const profiles = (parsed as { profiles?: Record<string, unknown> } | null)
    ?.profiles;
  if (!profiles || typeof profiles !== "object") return null;
  const p = profiles[OPENAI_CODEX_DEFAULT_PROFILE_ID] as
    | Record<string, unknown>
    | undefined;
  if (!p || p.type !== "oauth") return null;
  const access = codexStr(p.access);
  const refresh = codexStr(p.refresh);
  if (!access || !refresh) return null; 
  const accountId = codexStr(p.accountId);
  const idToken = codexStr(p.idToken);
  const lastRefresh = codexAccessIssuedAt(access);
  return JSON.stringify({
    auth_mode: "chatgpt",
    OPENAI_API_KEY: null,
    tokens: {
      access_token: access,
      refresh_token: refresh,
      ...(accountId ? { account_id: accountId } : {}),
      ...(idToken ? { id_token: idToken } : {}),
    },
    ...(lastRefresh ? { last_refresh: lastRefresh } : {}),
  });
}

function codexAccessIssuedAt(access: string): string | undefined {
  const iat = codexJwtClaims(access)?.iat;
  return typeof iat === "number" && Number.isFinite(iat) && iat > 0
    ? new Date(Math.floor(iat) * 1000).toISOString()
    : undefined;
}
