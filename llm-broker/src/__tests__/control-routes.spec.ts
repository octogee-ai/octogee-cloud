import { isPlatformResponse } from "@octogee/shared/server/platform-api-v1";
import * as crypto from "node:crypto";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import request from "supertest";
import { afterEach, describe, expect, it, vi } from "vitest";

import { K8S_SA_TOKEN_HEADER } from "@octogee/core/internal-fetch";
import { createInMemoryModelBrokerUsageLedger } from "@octogee/core/model-broker-usage-ledger";
import { createModelBrokerTokenStore } from "@octogee/core/model-broker/tokens";
import { createLedgerModelBrokerUsageStore } from "@octogee/core/model-broker/usage";
import { signOperatorToken } from "@octogee/core/operator-token";
import { SecretNotFoundError } from "@octogee/core/secret-store";
import { noUserAccounts } from "@octogee/core/user-account";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";

import type { ServiceAccountTokenReviewer } from "../control-routes.js";
import { createPlatformLlmBrokerApp } from "../platform-app.js";

const VALID_SA_JWT = `${"a".repeat(20)}.${"b".repeat(20)}.${"c".repeat(20)}`;
const BASE_NOW = 1_800_000_000_000;

function gatewayRoot(gatewayId: string): Record<string, unknown> {
  return {
    gatewayId, createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test",
    latestRelease: 1, desiredRelease: 1, liveRelease: 1, desiredStatus: "running", configSchemaVersion: 1,
    profile: null, gatewayClass: "shared", imageProfile: "standard", sizingTier: null, gcpProject: null,
    gatewayContainerSecurityContext: null, serviceAccountName: null, serviceAccount: null, builderAccess: null,
    ownerUid: null, builderSlug: null, modelBrokerLimits: null, preemption: null,
  };
}

function makeOperatorKeypair() {
  const { publicKey, privateKey } = crypto.generateKeyPairSync("ed25519");
  return {
    publicPem: publicKey.export({ type: "spki", format: "pem" }).toString(),
    privatePem: privateKey.export({ type: "pkcs8", format: "pem" }).toString(),
  };
}

describe("llm-broker HTTP control API", () => {
  const tempDirs: string[] = [];

  afterEach(() => {
    for (const dir of tempDirs.splice(0)) {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  async function setup(options: {
    env?: Record<string, string | undefined>;
    reviewServiceAccountToken?: ServiceAccountTokenReviewer;
    upstreamCostTokens?: number;
    webhookToken?: string;
    gatewayLimits?: { spendWindowUsd: number };
  } = {}) {
    let currentNow = BASE_NOW;
    const state = createDocumentFixtureStore({
      "gateways/shared-1": { ...gatewayRoot("shared-1"), modelBrokerLimits: options.gatewayLimits ?? null },
      "users/uid-lin": { username: "lin", provisioning: { openclaw: { gatewayId: "shared-1" } } },
    });
    const ledger = createInMemoryModelBrokerUsageLedger();
    const usageStore = createLedgerModelBrokerUsageStore(ledger);
    const webhookCalls: Array<{ url: string; headers: Headers; body: unknown }> = [];
    const upstreamModels: string[] = [];
    let messageSeq = 0;

    let webhookTokenPath: string | undefined;
    if (options.webhookToken !== undefined) {
      const dir = mkdtempSync(join(tmpdir(), "llm-broker-webhook-"));
      tempDirs.push(dir);
      webhookTokenPath = join(dir, "token");
      writeFileSync(webhookTokenPath, options.webhookToken, "utf8");
    }

    const fetchImpl = vi.fn(async (input: string | URL | Request, init?: RequestInit) => {
      const url = String(input);
      if (url.startsWith("https://webhook.example.test/")) {
        webhookCalls.push({
          url,
          headers: new Headers(init?.headers),
          body: typeof init?.body === "string" ? JSON.parse(init.body) : null,
        });
        return new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { "content-type": "application/json" },
        });
      }
      const parsedBody = typeof init?.body === "string"
        ? JSON.parse(init.body) as { model?: string }
        : Buffer.isBuffer(init?.body)
          ? JSON.parse(init.body.toString("utf8")) as { model?: string }
          : {};
      if (parsedBody.model) upstreamModels.push(parsedBody.model);
      messageSeq += 1;
      return new Response(
        JSON.stringify({
          id: `msg_${messageSeq}`,
          model: parsedBody.model ?? "claude-sonnet-4-6",
          usage: { input_tokens: options.upstreamCostTokens ?? 1_000_000, output_tokens: 0 },
        }),
        { headers: { "content-type": "application/json" } },
      );
    });

    const reviewServiceAccountToken: ServiceAccountTokenReviewer =
      options.reviewServiceAccountToken ?? (async () => ({
        authenticated: true,
        namespace: "octogee",
        saName: "octogee-api",
        audiences: ["octogee-api"],
      }));

    const errors: unknown[] = [];
    const app = createPlatformLlmBrokerApp({
      env: {
        ANTHROPIC_API_KEY: "platform-anthropic-key",
        LLM_BROKER_HOUSE_MODEL: "claude-haiku-4-5",
        ...options.env,
      },
      state,
      accounts: noUserAccounts,
      usageStore,
      ledger,
      readSecret: async (name) => { throw new SecretNotFoundError(name); },
      logger: { info: () => undefined, error: (_msg, fields) => errors.push(fields?.err) },
      fetchImpl: fetchImpl as unknown as typeof fetch,
      now: () => currentNow,
      webhookTokenPath,
      reviewServiceAccountToken,
    });

    const issued = await createModelBrokerTokenStore(state).issueToken({
      gatewayId: "shared-1",
      ownerUid: "uid-lin",
      provider: "anthropic",
      secretName: "agent-model-token-shared-1-uid-lin",
      skipPointer: true,
      ttlSeconds: 3600,
      now: currentNow,
      limits: { spendWindowUsd: null, spendWeekUsd: null, requestsPerMinute: null },
      policy: { freeTier: false, houseFallback: true },
    });

    const sendModelCall = () =>
      request(app)
        .post("/v1/messages")
        .buffer(true)
        .set("x-api-key", issued.token)
        .send({ model: "claude-sonnet-4-6", max_tokens: 16, messages: [{ role: "user", content: "hi" }] });

    return {
      app,
      ledger,
      webhookCalls,
      upstreamModels,
      errors,
      sendModelCall,
      setNow: (next: number) => { currentNow = next; },
      now: () => currentNow,
    };
  }

  it("enforces projected K8s SA token and operator bearer authentication on control endpoints", async () => {
    const keys = makeOperatorKeypair();
    const reviewer = vi.fn<ServiceAccountTokenReviewer>(async (token) => {
      if (token === VALID_SA_JWT) {
        return { authenticated: true, namespace: "octogee", saName: "octogee-api", audiences: ["octogee-api"] };
      }
      return { authenticated: true, namespace: "octogee", saName: "octogee-gateway", audiences: ["octogee-api"] };
    });

    const { app, now } = await setup({
      env: { FLEET_OPERATOR_PUBLIC_KEY: keys.publicPem, FLEET_OPERATOR_TOKEN_AUDIENCE: "test" },
      reviewServiceAccountToken: reviewer,
    });

    await request(app).get("/v1/owners/uid-lin/balance").expect(401);
    await request(app).get("/v1/owners/uid-lin/balance").set(K8S_SA_TOKEN_HEADER, "not-a-jwt").expect(401);
    expect(reviewer).not.toHaveBeenCalled();

    const otherJwt = `${"d".repeat(20)}.${"e".repeat(20)}.${"f".repeat(20)}`;
    await request(app).get("/v1/owners/uid-lin/balance").set(K8S_SA_TOKEN_HEADER, otherJwt).expect(403);

    await request(app).get("/v1/owners/uid-lin/balance").set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT).expect(200);

    const operatorJwt = signOperatorToken({
      privateKey: keys.privatePem,
      subject: "ops-cli",
      audience: "test",
      now,
    });
    await request(app)
      .get("/v1/owners/uid-lin/balance")
      .set("authorization", `Bearer ${operatorJwt}`)
      .expect(200);
  });

  it("validates grants, persists them, and immediately invalidates the grant cache on PUT and DELETE", async () => {
    const { app, sendModelCall, upstreamModels } = await setup();

    await request(app)
      .get("/v1/owners/uid-lin/grant")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .expect(404);

    await request(app)
      .put("/v1/owners/uid-lin/grant")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .send({ rail: "unknown_rail" })
      .expect(400);

    await sendModelCall().expect(200);
    expect(upstreamModels).toEqual(["claude-sonnet-4-6"]);

    const putRes = await request(app)
      .put("/v1/owners/uid-lin/grant")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .send({
        rail: "spend_window",
        limits: { spendWindowUsd: 100, spendWeekUsd: 500, requestsPerMinute: null },
        policy: { houseOnly: true, houseFallback: true },
      })
      .expect(200);
    expect(isPlatformResponse("putOwnerGrant", putRes.body)).toBe(true);
    expect(putRes.body.grant).toMatchObject({
      rail: "spend_window",
      policy: { freeTier: true, houseFallback: true },
    });

    const getRes = await request(app)
      .get("/v1/owners/uid-lin/grant")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .expect(200);
    expect(isPlatformResponse("getOwnerGrant", getRes.body)).toBe(true);
    expect(getRes.body.ownerUid).toBe("uid-lin");

    await sendModelCall().expect(402);
    expect(upstreamModels).toEqual(["claude-sonnet-4-6"]);

    await request(app)
      .delete("/v1/owners/uid-lin/grant")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .expect(204);

    await sendModelCall().expect(200);
    expect(upstreamModels).toEqual(["claude-sonnet-4-6", "claude-sonnet-4-6"]);
  });

  it("requires fresh owner grants for platform-funded model calls when enabled", async () => {
    const { ledger, sendModelCall, upstreamModels } = await setup({
      env: { LLM_BROKER_REQUIRE_OWNER_GRANTS: "true" },
    });

    await sendModelCall().expect(403, { error: "model broker owner grant required" });
    expect(upstreamModels).toEqual([]);

    await ledger.putOwnerGrant("uid-lin", {
      rail: "operator",
      limits: { spendWindowUsd: null, spendWeekUsd: null, requestsPerMinute: null },
      policy: { freeTier: false, houseFallback: true },
    }, BASE_NOW);
    await sendModelCall().expect(200);

    await ledger.deleteOwnerGrant("uid-lin");
    await sendModelCall().expect(403, { error: "model broker owner grant required" });
    expect(upstreamModels).toEqual(["claude-sonnet-4-6"]);
  });

  it("honors the paid owner's spend cap and debits prepaid fallback despite a looser gateway override", async () => {
    const { app, ledger, sendModelCall } = await setup({
      env: { LLM_BROKER_REQUIRE_OWNER_GRANTS: "true" },
      gatewayLimits: { spendWindowUsd: 100 },
    });
    await request(app)
      .put("/v1/owners/uid-lin/grant")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .send({
        rail: "spend_window",
        limits: { spendWindowUsd: 1, requestsPerMinute: 2 },
        policy: { houseFallback: false },
        priceMultiplier: 1.5,
      })
      .expect(200);

    await sendModelCall().expect(200);
    await sendModelCall().expect(402);
    await ledger.adjustBalance({ idempotencyKey: "paid-topup", ownerUid: "uid-lin", deltaUsd: 10, nowMs: BASE_NOW });

    await sendModelCall().expect(200);
    await expect(ledger.readBalance("uid-lin")).resolves.toBeCloseTo(5.5, 8);
    await sendModelCall().expect(429);
    await expect(ledger.readBalance("uid-lin")).resolves.toBeCloseTo(5.5, 8);
  });

  it("handles idempotent balance adjustments and debits prepaid_balance calls with priceMultiplier", async () => {
    const { app, sendModelCall } = await setup({ env: { LLM_BROKER_REQUIRE_OWNER_GRANTS: "true" } });

    await request(app)
      .put("/v1/owners/uid-lin/grant")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .send({
        rail: "prepaid_balance",
        policy: { houseFallback: false },
        priceMultiplier: 1.5,
      })
      .expect(200);

    await sendModelCall().expect(402);

    const first = await request(app)
      .post("/v1/owners/uid-lin/balance/adjust")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .send({ idempotencyKey: "topup-1", deltaUsd: 10 })
      .expect(200);
    expect(isPlatformResponse("adjustOwnerBalance", first.body)).toBe(true);
    expect(first.body).toEqual({ ownerUid: "uid-lin", balanceUsd: 10, applied: true });

    const replay = await request(app)
      .post("/v1/owners/uid-lin/balance/adjust")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .send({ idempotencyKey: "topup-1", deltaUsd: 10 })
      .expect(200);
    expect(replay.body).toEqual({ ownerUid: "uid-lin", balanceUsd: 10, applied: false });

    await sendModelCall().expect(200);

    const bal = await request(app)
      .get("/v1/owners/uid-lin/balance")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .expect(200);
    expect(isPlatformResponse("getOwnerBalance", bal.body)).toBe(true);
    expect(bal.body.ownerUid).toBe("uid-lin");
    expect(bal.body.balanceUsd).toBeCloseTo(5.5, 8);
  });

  it("enforces funded_budget unlockSchedule, fires budget interruption webhook, and falls back to balance", async () => {
    const { app, sendModelCall, setNow, webhookCalls } = await setup({
      env: {
        LLM_BROKER_REQUIRE_OWNER_GRANTS: "true",
        LLM_BROKER_BUDGET_INTERRUPTION_WEBHOOK_URL: "https://webhook.example.test/budget-interruption",
      },
      webhookToken: "projected-sa-jwt-token",
    });

    const binding = { grantId: "g-1", rev: 1 };
    const expiresAtMs = BASE_NOW + 600_000;

    const fbPut = await request(app)
      .put("/v1/owners/uid-lin/funded-budgets/fb-lin-1")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .send({ binding, expiresAtMs })
      .expect(200);
    expect(isPlatformResponse("putFundedBudget", fbPut.body)).toBe(true);
    expect(fbPut.body).toMatchObject({ ledgerKey: "fb-lin-1", ownerUid: "uid-lin", chargeUsd: 0 });

    await request(app)
      .put("/v1/owners/uid-other/funded-budgets/fb-lin-1")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .send({ binding, expiresAtMs })
      .expect(409);

    const budget = await request(app)
      .get("/v1/owners/uid-lin/funded-budgets/fb-lin-1")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .expect(200);
    expect(isPlatformResponse("getFundedBudget", budget.body)).toBe(true);

    await request(app)
      .get("/v1/owners/uid-other/funded-budgets/fb-lin-1")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .expect(404);

    await request(app)
      .put("/v1/owners/uid-lin/grant")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .send({
        rail: "funded_budget",
        priceMultiplier: 1.2,
        fundedBudget: {
          ledgerKey: "fb-lin-1",
          ledgerBinding: binding,
          expiresAtMs,
          capUsd: 2.5,
          hardCapUsd: 5.5,
          unlockSchedule: [
            { atMs: BASE_NOW, capUsd: 2.5 },
            { atMs: BASE_NOW + 120_000, capUsd: 5.5 },
          ],
        },
      })
      .expect(200);

    await sendModelCall().expect(200);

    const fbGet = await request(app)
      .get("/v1/owners/uid-lin/funded-budgets/fb-lin-1")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .expect(200);
    expect(fbGet.body).toMatchObject({ chargeUsd: 3, requestCount: 1 });

    setNow(BASE_NOW + 30_000);
    const waitingRes = await sendModelCall().expect(402);
    expect(waitingRes.headers["retry-after"]).toBe("90");
    expect(webhookCalls).toHaveLength(1);
    expect(webhookCalls[0].url).toBe("https://webhook.example.test/budget-interruption");
    expect(webhookCalls[0].headers.get(K8S_SA_TOKEN_HEADER)).toBe("projected-sa-jwt-token");
    expect(webhookCalls[0].body).toEqual({ uid: "uid-lin", reason: "awaiting_increase" });

    setNow(BASE_NOW + 120_000);
    await sendModelCall().expect(200);

    await request(app)
      .post("/v1/owners/uid-lin/balance/adjust")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .send({ idempotencyKey: "fallback-topup", deltaUsd: 10 })
      .expect(200);

    await sendModelCall().expect(200);

    const summary = await request(app)
      .get("/v1/owners/uid-lin/usage/summary")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .expect(200);
    expect(isPlatformResponse("getOwnerUsageSummary", summary.body)).toBe(true);
    expect(summary.body.lifetime).toMatchObject({ requestCount: 3 });
    expect(summary.body.balanceUsd).toBeCloseTo(6.4, 8);
    expect(summary.body.activeFundedBudgets).toHaveLength(1);
    expect(summary.body.activeFundedBudgets[0]).toMatchObject({ ledgerKey: "fb-lin-1", chargeUsd: 6, requestCount: 2 });

    const page1 = await request(app)
      .get("/v1/usage/events?afterSeq=0&limit=2")
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .expect(200);
    expect(isPlatformResponse("listUsageEvents", page1.body)).toBe(true);
    expect(page1.body.events).toHaveLength(2);
    expect(page1.body.events.map((e: { seq: number }) => e.seq)).toEqual([1, 2]);
    expect(page1.body.nextSeq).toBe(2);

    const page2 = await request(app)
      .get(`/v1/usage/events?afterSeq=${page1.body.nextSeq}&limit=10`)
      .set(K8S_SA_TOKEN_HEADER, VALID_SA_JWT)
      .expect(200);
    expect(page2.body.events).toHaveLength(1);
    expect(page2.body.events[0].seq).toBe(3);
    expect(page2.body.nextSeq).toBe(3);
  });
});
