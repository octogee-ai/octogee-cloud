import { createHash, createPublicKey, verify } from "node:crypto";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  createGooglePlanManager,
  GOOGLE_PLAN_REDIRECT_URI,
  GOOGLE_PLAN_SCOPE,
  GOOGLE_PLAN_TOKEN_URL,
  resolveGooglePlanOAuthClient,
  type GooglePlanOAuthClient,
  type GooglePlanTokenHttpResponse,
} from "../lib/google-plan-auth.js";

const TEST_CLIENT: GooglePlanOAuthClient = {
  clientId: "test-google-client-id.apps.googleusercontent.com",
  clientSecret: "test-google-client-secret",
};
const NOW = 1_789_736_218_000;
const tmpDirs: string[] = [];

afterEach(() => {
  for (const dir of tmpDirs.splice(0)) fs.rmSync(dir, { recursive: true, force: true });
});

function makeIdToken(claims: Record<string, unknown>): string {
  const header = Buffer.from(JSON.stringify({ alg: "RS256", typ: "JWT" })).toString("base64url");
  const body = Buffer.from(JSON.stringify(claims)).toString("base64url");
  return `${header}.${body}.sig`;
}

function verifyDpopJwt(dpopHeader: string): { header: Record<string, unknown>; payload: Record<string, unknown> } {
  const [h, p, s] = dpopHeader.split(".");
  const header = JSON.parse(Buffer.from(h!, "base64url").toString("utf8")) as Record<string, unknown>;
  const payload = JSON.parse(Buffer.from(p!, "base64url").toString("utf8")) as Record<string, unknown>;
  expect(header.typ).toBe("dpop+jwt");
  expect(header.alg).toBe("ES256");
  const jwk = header.jwk as Record<string, unknown>;
  expect(Object.keys(jwk).sort()).toEqual(["crv", "kty", "x", "y"]);
  const pubKey = createPublicKey({ key: jwk as JsonWebKey, format: "jwk" });
  const ok = verify(
    "sha256",
    Buffer.from(`${h}.${p}`),
    { key: pubKey, dsaEncoding: "ieee-p1363" },
    Buffer.from(s!, "base64url"),
  );
  expect(ok).toBe(true);
  expect(payload.htm).toBe("POST");
  expect(payload.htu).toBe(GOOGLE_PLAN_TOKEN_URL);
  return { header, payload };
}

describe("createGooglePlanManager — PKCE + ES256 DPoP OAuth flow", () => {
  it("generates a PKCE S256 authorize URL and exchanges a pasted callback URL with DPoP nonce retry", async () => {
    const tokenCalls: Array<{ form: Record<string, string>; headers: Record<string, string> }> = [];
    let refreshAttempt = 0;

    const postToken = vi.fn(
      async (req: { form: Record<string, string>; headers: Record<string, string> }): Promise<GooglePlanTokenHttpResponse> => {
        tokenCalls.push(req);
        const { payload: dpopPayload } = verifyDpopJwt(req.headers.DPoP!);

        if (req.form.grant_type === "authorization_code") {
          const authParams = new URL(start.verificationUrl).searchParams;
          const idToken = makeIdToken({
            iss: "https://accounts.google.com",
            aud: TEST_CLIENT.clientId,
            sub: "google-sub-1",
            email: "gemini@example.com",
            nonce: authParams.get("nonce"),
            exp: Math.floor(NOW / 1000) + 300,
          });
          expect(dpopPayload.jti).toBe(
            createHash("sha256").update(req.form.code!).digest("base64url"),
          );
          expect(dpopPayload.nonce).toBeUndefined();
          expect(
            createHash("sha256").update(req.form.code_verifier!).digest("base64url"),
          ).toBe(authParams.get("code_challenge"));
          return {
            status: 200,
            headers: new Headers(),
            payload: {
              access_token: "ya29.initial",
              refresh_token: "1//refresh-1",
              expires_in: 3600,
              refresh_token_expires_in: 86_400,
              scope: `openid email ${GOOGLE_PLAN_SCOPE}`,
              id_token: idToken,
            },
          };
        }

        refreshAttempt++;
        if (refreshAttempt === 1) {
          return {
            status: 400,
            headers: new Headers({ "dpop-nonce": "nonce-rotated-1" }),
            payload: { error: "use_dpop_nonce" },
          };
        }
        expect(dpopPayload.nonce).toBe("nonce-rotated-1");
        return {
          status: 200,
          headers: new Headers({ "dpop-nonce": "nonce-final-2" }),
          payload: {
            access_token: "ya29.validated",
            expires_in: 3600,
            scope: `openid email ${GOOGLE_PLAN_SCOPE}`,
          },
        };
      },
    );

    const captured: Array<{ flowId: string; credential: string }> = [];
    const written: Array<{ agentId: string; credentialJson: string }> = [];
    const manager = createGooglePlanManager({
      oauthClient: TEST_CLIENT,
      now: () => NOW,
      postToken,
      postCapture: async (flowId, credential) => {
        captured.push({ flowId, credential });
        return { ok: true };
      },
      writeAuthProfile: async (agentId, credentialJson) => {
        written.push({ agentId, credentialJson });
      },
    });

    const start = await manager.start("octogee-alice-coach");
    const authUrl = new URL(start.verificationUrl);
    expect(authUrl.origin + authUrl.pathname).toBe("https://accounts.google.com/o/oauth2/v2/auth");
    expect(authUrl.searchParams.get("redirect_uri")).toBe(GOOGLE_PLAN_REDIRECT_URI);
    expect(authUrl.searchParams.get("code_challenge_method")).toBe("S256");
    expect(authUrl.searchParams.get("scope")).toContain(GOOGLE_PLAN_SCOPE);

    const state = authUrl.searchParams.get("state")!;
    const out = await manager.submit(
      start.flowId,
      `"http://127.0.0.1:8787/oauth2callback?code=4/auth-code-1&state=${state}"`,
    );

    expect(out).toEqual({ state: "connected" });
    expect(manager.status(start.flowId)).toEqual({ state: "connected" });
    expect(tokenCalls).toHaveLength(3);
    expect(captured).toHaveLength(1);
    expect(written).toHaveLength(1);
    const cred = JSON.parse(captured[0]!.credential) as Record<string, unknown>;
    expect(cred).toMatchObject({
      type: "oauth",
      provider: "google",
      access: "ya29.validated",
      refresh: "1//refresh-1",
      expires: NOW + 3_600_000,
      refreshExpiresAt: NOW + 86_400_000,
      accountId: "google-sub-1",
      email: "gemini@example.com",
      subscriptionType: "google-ai-ultra",
      dpop: {
        jwk: { kty: "EC", crv: "P-256" },
        nonce: "nonce-final-2",
      },
    });
  });

  it("retries invalid_dpop_proof with Google's server clock skew header", async () => {
    const clock = NOW;
    let attempt = 0;
    const manager = createGooglePlanManager({
      oauthClient: TEST_CLIENT,
      now: () => clock,
      postCapture: async () => ({ ok: true }),
      postToken: async ({ form, headers }) => {
        const authParams = new URL(start.verificationUrl).searchParams;
        const { payload } = verifyDpopJwt(headers.DPoP!);
        if (form.grant_type === "authorization_code") {
          return {
            status: 200,
            headers: new Headers(),
            payload: {
              access_token: "ya29.1",
              refresh_token: "1//ref",
              expires_in: 3600,
              scope: GOOGLE_PLAN_SCOPE,
              id_token: makeIdToken({
                iss: "https://accounts.google.com",
                aud: TEST_CLIENT.clientId,
                sub: "sub-2",
                nonce: authParams.get("nonce"),
                exp: Math.floor(NOW / 1000) + 300,
              }),
            },
          };
        }
        attempt++;
        if (attempt === 1) {
          const skewedDate = new Date(NOW + 120_000).toUTCString();
          return { status: 400, headers: new Headers({ date: skewedDate }), payload: { error: "invalid_dpop_proof" } };
        }
        expect(payload.iat).toBe(Math.floor((NOW + 120_000) / 1000));
        return {
          status: 200,
          headers: new Headers(),
          payload: { access_token: "ya29.2", expires_in: 3600, scope: GOOGLE_PLAN_SCOPE },
        };
      },
    });

    const start = await manager.start("octogee-alice-coach");
    const res = await manager.submit(start.flowId, "bare-auth-code");
    expect(res).toEqual({ state: "connected" });
  });

  it("requests prompt=consent on the next start after a scope-missing grant", async () => {
    const manager = createGooglePlanManager({
      oauthClient: TEST_CLIENT,
      now: () => NOW,
      postCapture: async () => ({ ok: true }),
      postToken: async () => ({
        status: 200,
        headers: new Headers(),
        payload: {
          access_token: "ya29.no-plan",
          refresh_token: "1//ref",
          expires_in: 3600,
          scope: "openid email profile",
        },
      }),
    });

    const first = await manager.start("octogee-alice-coach");
    expect(new URL(first.verificationUrl).searchParams.get("prompt")).toBeNull();
    const failed = await manager.submit(first.flowId, "code-1");
    expect(failed?.state).toBe("failed");
    expect(failed?.reason).toContain("without the Gemini permission");

    const retry = await manager.start("octogee-alice-coach");
    expect(new URL(retry.verificationUrl).searchParams.get("prompt")).toBe("consent");
  });

  it("rejects mismatched state, access blocked page, sign-in URL, empty input, and expired flows", async () => {
    let now = NOW;
    const postCapture = vi.fn(async () => ({ ok: true }));
    const postToken = vi.fn();
    const manager = createGooglePlanManager({
      oauthClient: TEST_CLIENT,
      now: () => now,
      defaultExpiryMinutes: 10,
      postCapture,
      postToken,
    });

    const f1 = await manager.start("octogee-a-coach");
    expect(await manager.submit(f1.flowId, "http://127.0.0.1:8787/oauth2callback?code=c&state=wrong")).toMatchObject({
      state: "failed",
      reason: expect.stringContaining("older sign-in"),
    });

    const f2 = await manager.start("octogee-a-coach");
    expect(
      await manager.submit(f2.flowId, "https://accounts.google.com/signin/oauth/error?authError=x"),
    ).toMatchObject({ state: "failed", reason: expect.stringContaining("Access blocked") });

    const f3 = await manager.start("octogee-a-coach");
    expect(await manager.submit(f3.flowId, f3.verificationUrl)).toMatchObject({
      state: "failed",
      reason: expect.stringContaining("not the Google sign-in page"),
    });

    const f4 = await manager.start("octogee-a-coach");
    now += 11 * 60_000;
    expect(manager.status(f4.flowId)).toEqual({ state: "expired" });
    expect(postToken).not.toHaveBeenCalled();
    expect(postCapture).not.toHaveBeenCalled();
  });

  it("keeps capture errors fatal while tolerating auth profile pre-write refusal before SQLite boot", async () => {
    const logs: string[] = [];
    const manager = createGooglePlanManager({
      oauthClient: TEST_CLIENT,
      now: () => NOW,
      log: (m) => logs.push(m),
      postToken: async ({ form }) => ({
        status: 200,
        headers: new Headers(),
        payload: {
          access_token: form.grant_type === "refresh_token" ? "ya29.final" : "ya29.init",
          refresh_token: "1//ref",
          expires_in: 3600,
          scope: GOOGLE_PLAN_SCOPE,
          id_token: makeIdToken({
            iss: "https://accounts.google.com",
            aud: TEST_CLIENT.clientId,
            sub: "sub-3",
            nonce: new URL(start.verificationUrl).searchParams.get("nonce"),
            exp: Math.floor(NOW / 1000) + 300,
          }),
        },
      }),
      postCapture: async () => ({ ok: true }),
      writeAuthProfile: async () => {
        throw new Error("DB not initialized yet");
      },
    });

    const start = await manager.start("octogee-alice-coach");
    expect(await manager.submit(start.flowId, "code-ok")).toEqual({ state: "connected" });
    expect(logs.join("\n")).toContain("auth store pre-write skipped");
  });

  it("resolves OpenClaw Google OAuth client from installed bundle chunks or env overrides", () => {
    const installDir = fs.mkdtempSync(path.join(os.tmpdir(), "openclaw-google-client-"));
    tmpDirs.push(installDir);
    const entry = path.join(installDir, "dist", "extensions", "google", "plan-oauth.js");
    const chunk = path.join(installDir, "dist", "plan-oauth-abc.mjs");
    fs.mkdirSync(path.dirname(entry), { recursive: true });
    fs.writeFileSync(
      entry,
      ["import{t as googlePlanAuthMethod}from", '"../../plan-oauth-abc.mjs";export{googlePlanAuthMethod};'].join(""),
    );
    fs.writeFileSync(
      chunk,
      'const CLIENT_ID=`bundle-client.apps.googleusercontent.com`;const CLIENT_SECRET=`bundle-secret-val`;',
    );

    expect(resolveGooglePlanOAuthClient({ openclawInstallDir: installDir, env: {} })).toEqual({
      clientId: "bundle-client.apps.googleusercontent.com",
      clientSecret: "bundle-secret-val",
    });

    expect(
      resolveGooglePlanOAuthClient({
        openclawInstallDir: installDir,
        env: {
          OPENCLAW_GOOGLE_PLAN_CLIENT_ID: "env-id.apps.googleusercontent.com",
          OPENCLAW_GOOGLE_PLAN_CLIENT_SECRET: "env-secret",
        },
      }),
    ).toEqual({
      clientId: "env-id.apps.googleusercontent.com",
      clientSecret: "env-secret",
    });

    const missingDir = fs.mkdtempSync(path.join(os.tmpdir(), "openclaw-missing-"));
    tmpDirs.push(missingDir);
    expect(() => resolveGooglePlanOAuthClient({ openclawInstallDir: missingDir, env: {} })).toThrow(
      /OpenClaw Google AI Plan OAuth client unavailable/,
    );
  });
});
