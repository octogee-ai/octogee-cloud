import {
  createHash,
  createPublicKey,
  generateKeyPairSync,
  randomBytes,
  randomUUID,
  sign,
  type KeyObject,
} from "node:crypto";
import * as fs from "node:fs";
import * as path from "node:path";
import type { DpopJwk } from "./model-credential-materializer.js";

export const GOOGLE_PLAN_AUTH_URL = "https://accounts.google.com/o/oauth2/v2/auth";
export const GOOGLE_PLAN_TOKEN_URL = "https://oauth2.googleapis.com/token";
export const GOOGLE_PLAN_REDIRECT_URI = "http://127.0.0.1:8787/oauth2callback";
export const GOOGLE_PLAN_SCOPE =
  "https://www.googleapis.com/auth/generative-language.peruserquota";
export const DEFAULT_OPENCLAW_INSTALL_DIR = "/usr/local/lib/node_modules/openclaw";

const SIGN_IN_SCOPE = `openid email profile ${GOOGLE_PLAN_SCOPE}`;
const DEFAULT_EXPIRY_MINUTES = 10;
const DEFAULT_TERMINAL_GRACE_MS = 5 * 60_000;
const TOKEN_TIMEOUT_MS = 30_000;
const TOKEN_MAX_BYTES = 256 * 1024;
const CLIENT_ID_RE = /\bCLIENT_ID\s*=\s*["'`]([^"'`]+)["'`]/;
const CLIENT_SECRET_RE = /\bCLIENT_SECRET\s*=\s*["'`]([^"'`]+)["'`]/;
const RELATIVE_IMPORT_RE = /\bfrom\s*["'](\.[^"']+)["']/g;

export interface GooglePlanOAuthClient {
  clientId: string;
  clientSecret: string;
}

export type GooglePlanPhase =
  | "awaiting_user"
  | "submitting"
  | "capturing"
  | "connected"
  | "expired"
  | "failed";

export interface GooglePlanStartResult {
  flowId: string;
  verificationUrl: string;
  expiresInMinutes: number | null;
  state: GooglePlanPhase;
}

export interface GooglePlanStatusResult {
  state: GooglePlanPhase;
  expiresInMinutes?: number;
  reason?: string;
}

export interface GooglePlanTokenHttpResponse {
  status: number;
  headers: Headers;
  payload?: Record<string, unknown>;
}

export interface GooglePlanAuthDeps {
  oauthClient?: GooglePlanOAuthClient;
  openclawInstallDir?: string;
  postToken?: (req: {
    form: Record<string, string>;
    headers: Record<string, string>;
    signal?: AbortSignal;
  }) => Promise<GooglePlanTokenHttpResponse>;
  generateDpopKeyPair?: () => { privateKey: KeyObject; jwk: DpopJwk };
  postCapture: (
    flowId: string,
    credential: string,
  ) => Promise<{ ok: boolean; reason?: string }>;
  writeAuthProfile?: (agentId: string, credentialJson: string) => Promise<void>;
  now: () => number;
  defaultExpiryMinutes?: number;
  terminalGraceMs?: number;
  log?: (m: string) => void;
}

export interface GooglePlanAuthManager {
  start(agentId: string): Promise<GooglePlanStartResult>;
  submit(flowId: string, codeOrCallbackUrl: string): Promise<GooglePlanStatusResult | null>;
  status(flowId: string): GooglePlanStatusResult | null;
}

interface FlowRecord {
  flowId: string;
  agentId: string;
  verifier: string;
  state: string;
  nonce: string;
  clientId: string;
  clientSecret: string;
  verificationUrl: string;
  expiresAt: number;
  expiresInMinutes: number | null;
  phase: GooglePlanPhase;
  reason?: string;
  terminalAt: number | null;
}

class TokenExchangeError extends Error {
  readonly reconsent?: boolean;

  constructor(message: string, reconsent?: boolean) {
    super(message);
    this.reconsent = reconsent;
  }
}

const TERMINAL: ReadonlySet<GooglePlanPhase> = new Set([
  "connected",
  "expired",
  "failed",
]);

function readNonBlankString(value: unknown): string | undefined {
  return typeof value === "string" && value.trim().length > 0 ? value.trim() : undefined;
}

function generatePkcePair(): { verifier: string; challenge: string } {
  const verifier = randomBytes(32).toString("base64url");
  const challenge = createHash("sha256").update(verifier).digest("base64url");
  return { verifier, challenge };
}

function extractOAuthClientFromSource(source: string): GooglePlanOAuthClient | null {
  const clientId = readNonBlankString(CLIENT_ID_RE.exec(source)?.[1]);
  const clientSecret = readNonBlankString(CLIENT_SECRET_RE.exec(source)?.[1]);
  return clientId && clientSecret ? { clientId, clientSecret } : null;
}

function resolveModuleInsideRoot(root: string, fromFile: string, specifier: string): string | null {
  const target = path.resolve(path.dirname(fromFile), specifier);
  const rootPrefix = `${root}${path.sep}`;
  if (!target.startsWith(rootPrefix)) return null;
  return fs.existsSync(target) ? target : null;
}

function readOAuthClientFromOpenClawFile(installRoot: string, entryFile: string): GooglePlanOAuthClient | null {
  if (!fs.existsSync(entryFile)) return null;
  const source = fs.readFileSync(entryFile, "utf8");
  const direct = extractOAuthClientFromSource(source);
  if (direct) return direct;
  for (const match of source.matchAll(RELATIVE_IMPORT_RE)) {
    const chunk = resolveModuleInsideRoot(installRoot, entryFile, match[1]);
    if (!chunk) continue;
    const nested = extractOAuthClientFromSource(fs.readFileSync(chunk, "utf8"));
    if (nested) return nested;
  }
  return null;
}

export function resolveGooglePlanOAuthClient(opts?: {
  openclawInstallDir?: string;
  env?: NodeJS.ProcessEnv;
}): GooglePlanOAuthClient {
  const env = opts?.env ?? process.env;
  const envId = readNonBlankString(env.OPENCLAW_GOOGLE_PLAN_CLIENT_ID);
  const envSecret = readNonBlankString(env.OPENCLAW_GOOGLE_PLAN_CLIENT_SECRET);
  if (envId && envSecret) return { clientId: envId, clientSecret: envSecret };

  const installDir = path.resolve(
    opts?.openclawInstallDir ?? readNonBlankString(env.OPENCLAW_INSTALL_DIR) ?? DEFAULT_OPENCLAW_INSTALL_DIR,
  );
  const candidates = [
    path.join(installDir, "dist", "extensions", "google", "plan-oauth.js"),
    path.join(installDir, "extensions", "google", "plan-oauth.ts"),
  ];
  for (const candidate of candidates) {
    const resolved = readOAuthClientFromOpenClawFile(installDir, candidate);
    if (resolved) return resolved;
  }
  throw new Error(
    "OpenClaw Google AI Plan OAuth client unavailable — install OpenClaw or set OPENCLAW_GOOGLE_PLAN_CLIENT_ID and OPENCLAW_GOOGLE_PLAN_CLIENT_SECRET",
  );
}

export function buildGooglePlanAuthorizeUrl(params: {
  clientId: string;
  challenge: string;
  state: string;
  nonce: string;
  redirectUri?: string;
  reconsent?: boolean;
}): string {
  return `${GOOGLE_PLAN_AUTH_URL}?${new URLSearchParams({
    client_id: params.clientId,
    redirect_uri: params.redirectUri ?? GOOGLE_PLAN_REDIRECT_URI,
    response_type: "code",
    scope: SIGN_IN_SCOPE,
    code_challenge: params.challenge,
    code_challenge_method: "S256",
    state: params.state,
    nonce: params.nonce,
    ...(params.reconsent ? { prompt: "consent" } : {}),
  })}`;
}

function extractCallbackFields(value: string, url: URL | null): {
  code?: string;
  state?: string;
  error?: string;
} {
  if (url) {
    return {
      code: readNonBlankString(url.searchParams.get("code")),
      state: readNonBlankString(url.searchParams.get("state")),
      error: readNonBlankString(url.searchParams.get("error")),
    };
  }
  if (/(?:^|[?&])(?:code|state|error)=/.test(value)) {
    const params = new URLSearchParams(value.replace(/^[?#]+/, ""));
    return {
      code: readNonBlankString(params.get("code")),
      state: readNonBlankString(params.get("state")),
      error: readNonBlankString(params.get("error")),
    };
  }
  const [rawCode, rawState] = value.split("#", 2);
  return {
    code: readNonBlankString(rawCode),
    state: readNonBlankString(rawState),
  };
}

function callbackUrlError(url: URL | null, expectedSignInUrl?: string): string | null {
  if (!url) return null;
  if (
    url.hostname === "accounts.google.com" &&
    url.pathname.startsWith("/signin/oauth/error")
  ) {
    return 'This Google account is not enabled for Google AI Ultra plan sign-in ("Access blocked"). Use a Gemini API key instead.';
  }
  const signIn = expectedSignInUrl ? URL.parse(expectedSignInUrl) : null;
  if (signIn && url.origin === signIn.origin && url.pathname === signIn.pathname) {
    return "Paste the redirect URL after approving sign-in, not the Google sign-in page URL.";
  }
  return null;
}

export function parseGooglePlanCallbackInput(
  input: string,
  expected: { state?: string; signInUrl?: string },
): { ok: true; code: string } | { ok: false; reason: string } {
  const value = input
    .trim()
    .replace(/^(["'`“‘])([\s\S]*)["'`”’]$/u, "$2")
    .trim();
  if (!value) {
    return {
      ok: false,
      reason: "Paste the redirect URL or authorization code after signing in.",
    };
  }
  const url = URL.parse(value);
  const urlProblem = callbackUrlError(url, expected.signInUrl);
  if (urlProblem) return { ok: false, reason: urlProblem };

  const { code, state, error } = extractCallbackFields(value, url);
  if (state && expected.state && state !== expected.state) {
    return {
      ok: false,
      reason: "That redirect belongs to an older sign-in attempt. Start again and paste the new redirect URL.",
    };
  }
  if (error) {
    return {
      ok: false,
      reason:
        error === "access_denied"
          ? "Google sign-in was cancelled or denied."
          : `Google sign-in failed (${error}).`,
    };
  }
  if (!code) {
    return {
      ok: false,
      reason: "No authorization code found. Copy the entire redirect URL from your browser's address bar.",
    };
  }
  return { ok: true, code };
}

function defaultGenerateDpopKeyPair(): { privateKey: KeyObject; jwk: DpopJwk } {
  const { privateKey } = generateKeyPairSync("ec", { namedCurve: "P-256" });
  const exported = privateKey.export({ format: "jwk" }) as DpopJwk;
  return {
    privateKey,
    jwk: {
      kty: "EC",
      crv: "P-256",
      x: exported.x,
      y: exported.y,
      d: exported.d,
    },
  };
}

export function createDpopProof(params: {
  privateKey: KeyObject;
  jti: string;
  nonce?: string;
  skewMs: number;
  nowMs: number;
}): string {
  const { kty, crv, x, y } = createPublicKey(params.privateKey).export({
    format: "jwk",
  }) as { kty: string; crv: string; x: string; y: string };
  const input = [
    { typ: "dpop+jwt", alg: "ES256", jwk: { kty, crv, x, y } },
    {
      jti: params.jti,
      htm: "POST",
      htu: GOOGLE_PLAN_TOKEN_URL,
      iat: Math.floor((params.nowMs + params.skewMs) / 1000),
      ...(params.nonce ? { nonce: params.nonce } : {}),
    },
  ]
    .map((part) => Buffer.from(JSON.stringify(part)).toString("base64url"))
    .join(".");
  const signature = sign("sha256", Buffer.from(input), {
    key: params.privateKey,
    dsaEncoding: "ieee-p1363",
  });
  return `${input}.${signature.toString("base64url")}`;
}

async function defaultFetchToken(req: {
  form: Record<string, string>;
  headers: Record<string, string>;
  signal?: AbortSignal;
}): Promise<GooglePlanTokenHttpResponse> {
  const signal = req.signal
    ? AbortSignal.any([req.signal, AbortSignal.timeout(TOKEN_TIMEOUT_MS)])
    : AbortSignal.timeout(TOKEN_TIMEOUT_MS);
  const response = await fetch(GOOGLE_PLAN_TOKEN_URL, {
    method: "POST",
    headers: req.headers,
    body: new URLSearchParams(req.form),
    signal,
  });
  const text = await response.text();
  if (Buffer.byteLength(text, "utf8") > TOKEN_MAX_BYTES) {
    throw new TokenExchangeError("Google token response exceeded size limit");
  }
  let payload: Record<string, unknown> | undefined;
  try {
    const parsed: unknown = JSON.parse(text);
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      payload = parsed as Record<string, unknown>;
    }
  } catch {
    payload = undefined;
  }
  return { status: response.status, headers: response.headers, payload };
}

function hasPlanScope(scope: string | undefined): boolean {
  return scope?.split(/\s+/).includes(GOOGLE_PLAN_SCOPE) ?? false;
}

function resolveExpiresAtMs(durationSeconds: unknown, nowMs: number): number | undefined {
  if (typeof durationSeconds !== "number" || !Number.isFinite(durationSeconds) || durationSeconds <= 0) {
    return undefined;
  }
  return nowMs + Math.floor(durationSeconds * 1000);
}

export function readGoogleIdTokenClaims(
  idToken: string | undefined,
  expectedNonce: string,
  expectedClientId: string,
  nowMs: number,
): { sub: string; email?: string } {
  let claims: Record<string, unknown> = {};
  try {
    const part = idToken?.split(".")[1] ?? "";
    claims = JSON.parse(Buffer.from(part, "base64url").toString("utf8")) as Record<string, unknown>;
  } catch {
    claims = {};
  }
  const sub = readNonBlankString(claims.sub);
  if (
    !sub ||
    !["https://accounts.google.com", "accounts.google.com"].includes(String(claims.iss)) ||
    claims.aud !== expectedClientId ||
    claims.nonce !== expectedNonce ||
    typeof claims.exp !== "number" ||
    !Number.isFinite(claims.exp) ||
    claims.exp * 1000 < nowMs - 60_000
  ) {
    throw new TokenExchangeError(
      "Google returned an ID token that does not match this sign-in.",
    );
  }
  return { sub, email: readNonBlankString(claims.email) };
}

function classifyTokenFailure(
  status: number,
  payload: Record<string, unknown> | undefined,
): TokenExchangeError {
  const error = readNonBlankString(payload?.error);
  const bodyText = payload ? JSON.stringify(payload) : "";
  if (status === 403 && /\bSERVICE_DISABLED\b|OAuth client is not authorized/i.test(bodyText)) {
    return new TokenExchangeError(
      "Google has disabled Gemini access for OpenClaw's sign-in. Use a Gemini API key instead.",
    );
  }
  if (
    status === 403 &&
    /\bACCESS_TOKEN_SCOPE_INSUFFICIENT\b|insufficient authentication scopes/i.test(bodyText)
  ) {
    return new TokenExchangeError(
      'Google sign-in finished without the Gemini permission. Try again and keep "Use your Google Account to access generative AI capabilities" checked.',
      true,
    );
  }
  if (error === "invalid_dpop_proof") {
    return new TokenExchangeError(
      "Google couldn't verify the device proof for this sign-in. Try signing in again.",
    );
  }
  if (error === "invalid_grant") {
    return new TokenExchangeError(
      "Google rejected this authorization code or refresh grant. Start again and paste a fresh redirect URL.",
    );
  }
  const fallback = error ?? `HTTP ${status}`;
  return new TokenExchangeError(`Google rejected this sign-in (${fallback}).`);
}

type TokenTransport = NonNullable<GooglePlanAuthDeps["postToken"]>;

function statusForFlow(rec: FlowRecord, nowMs: number): GooglePlanStatusResult {
  if (rec.phase === "awaiting_user") {
    return {
      state: rec.phase,
      expiresInMinutes: Math.max(0, Math.ceil((rec.expiresAt - nowMs) / 60_000)),
    };
  }
  if (rec.phase === "failed") return { state: "failed", reason: rec.reason };
  return { state: rec.phase };
}

async function postTokenCall(args: {
  postTokenTransport: TokenTransport;
  form: Record<string, string>;
  privateKey: KeyObject;
  nonce: string | undefined;
  skewMs: number;
  nowMs: number;
}): Promise<GooglePlanTokenHttpResponse> {
  const refreshing = args.form.grant_type === "refresh_token";
  const jti = refreshing
    ? randomBytes(24).toString("base64url")
    : createHash("sha256").update(args.form.code ?? "").digest("base64url");
  return args.postTokenTransport({
    form: args.form,
    headers: {
      "Content-Type": "application/x-www-form-urlencoded",
      Accept: "application/json",
      DPoP: createDpopProof({
        privateKey: args.privateKey,
        jti,
        nonce: refreshing ? args.nonce : undefined,
        skewMs: args.skewMs,
        nowMs: args.nowMs,
      }),
    },
  });
}

async function sendTokenWithDpopRetry(args: {
  postTokenTransport: TokenTransport;
  now: () => number;
  form: Record<string, string>;
  privateKey: KeyObject;
  nonce?: string;
}): Promise<{ response: GooglePlanTokenHttpResponse; nonce?: string }> {
  let nonce = args.nonce;
  let response = await postTokenCall({
    postTokenTransport: args.postTokenTransport,
    form: args.form,
    privateKey: args.privateKey,
    nonce,
    skewMs: 0,
    nowMs: args.now(),
  });
  if (args.form.grant_type !== "refresh_token" || response.status !== 400) {
    return { response, nonce };
  }
  const retryNonce = response.headers.get("dpop-nonce") ?? undefined;
  const error = response.payload?.error;
  if (error === "use_dpop_nonce" && retryNonce) {
    nonce = retryNonce;
    response = await postTokenCall({
      postTokenTransport: args.postTokenTransport,
      form: args.form,
      privateKey: args.privateKey,
      nonce,
      skewMs: 0,
      nowMs: args.now(),
    });
    return { response, nonce };
  }
  const serverTime = Date.parse(response.headers.get("date") ?? "");
  if (error === "invalid_dpop_proof" && Number.isFinite(serverTime)) {
    response = await postTokenCall({
      postTokenTransport: args.postTokenTransport,
      form: args.form,
      privateKey: args.privateKey,
      nonce,
      skewMs: serverTime - args.now(),
      nowMs: args.now(),
    });
  }
  return { response, nonce };
}

async function requestTokenWithDpopRetry(args: {
  postTokenTransport: TokenTransport;
  now: () => number;
  form: Record<string, string>;
  privateKey: KeyObject;
  nonce?: string;
}) {
  const { response, nonce } = await sendTokenWithDpopRetry(args);
  const { status, headers, payload } = response;
  if (status < 200 || status >= 300 || !payload || readNonBlankString(payload.error)) {
    throw classifyTokenFailure(status, payload);
  }
  const nowMs = args.now();
  const access = readNonBlankString(payload.access_token);
  const expires = resolveExpiresAtMs(payload.expires_in, nowMs);
  if (!access || expires === undefined) {
    throw new TokenExchangeError(
      "Google token response had no usable access_token or expires_in.",
    );
  }
  return {
    access,
    expires,
    refresh: readNonBlankString(payload.refresh_token),
    refreshExpiresAt: resolveExpiresAtMs(payload.refresh_token_expires_in, nowMs),
    scope: readNonBlankString(payload.scope),
    idToken: readNonBlankString(payload.id_token),
    nonce: headers.get("dpop-nonce") ?? nonce,
  };
}

async function exchangeGoogleAuthorizationCode(args: {
  rec: FlowRecord;
  code: string;
  postTokenTransport: TokenTransport;
  generateKey: () => { privateKey: KeyObject; jwk: DpopJwk };
  now: () => number;
}): Promise<string> {
  const { privateKey, jwk } = args.generateKey();
  const token = await requestTokenWithDpopRetry({
    postTokenTransport: args.postTokenTransport,
    now: args.now,
    form: {
      grant_type: "authorization_code",
      code: args.code,
      code_verifier: args.rec.verifier,
      redirect_uri: GOOGLE_PLAN_REDIRECT_URI,
      client_id: args.rec.clientId,
      client_secret: args.rec.clientSecret,
    },
    privateKey,
  });
  if (!hasPlanScope(token.scope) || !token.refresh) {
    throw new TokenExchangeError(
      hasPlanScope(token.scope)
        ? "Google returned no refresh token for this sign-in."
        : 'Google sign-in finished without the Gemini permission. When you sign in again, keep "Use your Google Account to access generative AI capabilities" checked.',
      true,
    );
  }
  const identity = readGoogleIdTokenClaims(
    token.idToken,
    args.rec.nonce,
    args.rec.clientId,
    args.now(),
  );
  const refreshed = await requestTokenWithDpopRetry({
    postTokenTransport: args.postTokenTransport,
    now: args.now,
    form: {
      grant_type: "refresh_token",
      refresh_token: token.refresh,
      client_id: args.rec.clientId,
      client_secret: args.rec.clientSecret,
    },
    privateKey,
    nonce: token.nonce,
  });
  if (refreshed.scope !== undefined && !hasPlanScope(refreshed.scope)) {
    throw new TokenExchangeError(
      'Google sign-in validation lost the Gemini permission. Sign in again and keep "Use your Google Account to access generative AI capabilities" checked.',
      true,
    );
  }
  const refreshExpiresAt = refreshed.refreshExpiresAt ?? token.refreshExpiresAt;
  return JSON.stringify({
    type: "oauth",
    provider: "google",
    access: refreshed.access,
    refresh: refreshed.refresh ?? token.refresh,
    expires: refreshed.expires,
    accountId: identity.sub,
    ...(identity.email ? { email: identity.email } : {}),
    subscriptionType: "google-ai-ultra",
    dpop: {
      jwk,
      ...(refreshed.nonce ? { nonce: refreshed.nonce } : {}),
    },
    ...(refreshExpiresAt !== undefined ? { refreshExpiresAt } : {}),
  });
}

export function createGooglePlanManager(deps: GooglePlanAuthDeps): GooglePlanAuthManager {
  const log = deps.log ?? (() => {});
  const postTokenTransport = deps.postToken ?? defaultFetchToken;
  const generateKey = deps.generateDpopKeyPair ?? defaultGenerateDpopKeyPair;
  const defaultExpiryMinutes = deps.defaultExpiryMinutes ?? DEFAULT_EXPIRY_MINUTES;
  const terminalGraceMs = deps.terminalGraceMs ?? DEFAULT_TERMINAL_GRACE_MS;

  const byFlow = new Map<string, FlowRecord>();
  const flowByAgent = new Map<string, string>();
  const reconsentAgents = new Set<string>();
  let cachedOAuthClient = deps.oauthClient;

  function resolveClient(): GooglePlanOAuthClient {
    cachedOAuthClient ??= resolveGooglePlanOAuthClient({
      openclawInstallDir: deps.openclawInstallDir,
    });
    return cachedOAuthClient;
  }

  function evictExpiredTerminals(): void {
    const now = deps.now();
    for (const [flowId, rec] of byFlow) {
      if (rec.terminalAt !== null && now - rec.terminalAt >= terminalGraceMs) {
        byFlow.delete(flowId);
        if (flowByAgent.get(rec.agentId) === flowId) flowByAgent.delete(rec.agentId);
      }
    }
  }

  function markTerminal(rec: FlowRecord, phase: GooglePlanPhase, reason?: string): void {
    rec.phase = phase;
    rec.reason = reason;
    if (!TERMINAL.has(phase)) return;
    if (rec.terminalAt === null) rec.terminalAt = deps.now();
    if (flowByAgent.get(rec.agentId) === rec.flowId) flowByAgent.delete(rec.agentId);
  }

  function tick(rec: FlowRecord): void {
    if (rec.phase === "awaiting_user" && deps.now() >= rec.expiresAt) {
      markTerminal(rec, "expired");
    }
  }

  function liveFlowFor(agentId: string): FlowRecord | null {
    const flowId = flowByAgent.get(agentId);
    if (!flowId) return null;
    const rec = byFlow.get(flowId);
    if (!rec) return null;
    tick(rec);
    return rec.phase === "awaiting_user" || rec.phase === "submitting" || rec.phase === "capturing"
      ? rec
      : null;
  }

  async function start(agentId: string): Promise<GooglePlanStartResult> {
    evictExpiredTerminals();
    const existing = liveFlowFor(agentId);
    if (existing) {
      return {
        flowId: existing.flowId,
        verificationUrl: existing.verificationUrl,
        expiresInMinutes: existing.expiresInMinutes,
        state: existing.phase,
      };
    }
    const client = resolveClient();
    const flowId = randomUUID();
    const { verifier, challenge } = generatePkcePair();
    const state = randomBytes(32).toString("base64url");
    const nonce = randomBytes(32).toString("base64url");
    const verificationUrl = buildGooglePlanAuthorizeUrl({
      clientId: client.clientId,
      challenge,
      state,
      nonce,
      reconsent: reconsentAgents.has(agentId),
    });
    const rec: FlowRecord = {
      flowId,
      agentId,
      verifier,
      state,
      nonce,
      clientId: client.clientId,
      clientSecret: client.clientSecret,
      verificationUrl,
      expiresAt: deps.now() + defaultExpiryMinutes * 60_000,
      expiresInMinutes: defaultExpiryMinutes,
      phase: "awaiting_user",
      terminalAt: null,
    };
    byFlow.set(flowId, rec);
    flowByAgent.set(agentId, flowId);
    log(`google-plan: ${agentId} flow=${flowId} → awaiting_user`);
    return {
      flowId,
      verificationUrl,
      expiresInMinutes: rec.expiresInMinutes,
      state: rec.phase,
    };
  }

  async function submit(
    flowId: string,
    codeOrCallbackUrl: string,
  ): Promise<GooglePlanStatusResult | null> {
    evictExpiredTerminals();
    const rec = byFlow.get(flowId);
    if (!rec) return null;
    tick(rec);
    if (rec.phase !== "awaiting_user") return statusForFlow(rec, deps.now());

    const parsed = parseGooglePlanCallbackInput(codeOrCallbackUrl, {
      state: rec.state,
      signInUrl: rec.verificationUrl,
    });
    if (!parsed.ok) {
      markTerminal(rec, "failed", parsed.reason);
      return statusForFlow(rec, deps.now());
    }

    rec.phase = "submitting";
    let credentialPayload: string;
    try {
      credentialPayload = await exchangeGoogleAuthorizationCode({
        rec,
        code: parsed.code,
        postTokenTransport,
        generateKey,
        now: deps.now,
      });
      reconsentAgents.delete(rec.agentId);
    } catch (err) {
      if (err instanceof TokenExchangeError && err.reconsent) {
        reconsentAgents.add(rec.agentId);
      }
      markTerminal(rec, "failed", err instanceof Error ? err.message : String(err));
      return statusForFlow(rec, deps.now());
    }

    rec.phase = "capturing";
    let captureResult: { ok: boolean; reason?: string };
    try {
      captureResult = await deps.postCapture(rec.flowId, credentialPayload);
    } catch (err) {
      captureResult = {
        ok: false,
        reason: err instanceof Error ? err.message : String(err),
      };
    }
    if (!captureResult.ok) {
      markTerminal(rec, "failed", captureResult.reason ?? "capture failed");
      return statusForFlow(rec, deps.now());
    }

    if (deps.writeAuthProfile) {
      try {
        await deps.writeAuthProfile(rec.agentId, credentialPayload);
      } catch (err) {
        log(
          `google-plan: auth store pre-write skipped for ${rec.agentId} — ${(err as Error).message}`,
        );
      }
    }

    markTerminal(rec, "connected");
    log(`google-plan: ${rec.agentId} flow=${rec.flowId} → connected`);
    return statusForFlow(rec, deps.now());
  }

  function status(flowId: string): GooglePlanStatusResult | null {
    evictExpiredTerminals();
    const rec = byFlow.get(flowId);
    if (!rec) return null;
    tick(rec);
    return statusForFlow(rec, deps.now());
  }

  return { start, submit, status };
}
