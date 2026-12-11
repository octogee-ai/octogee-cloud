import express, { type RequestHandler } from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { isolatedGatewayRoot } from "@octogee/core-testing/admin-fleet-route-app";
import { NO_BROKER_RECORDS } from "../lib/broker-records.js";
import { createByokBrokerRoutes } from "./byok-broker.js";

const AGENT_ID = "octogee-alice-coach";
const UID = "uid-alice";
const GATEWAY_ID = "gw-alice";

function googlePayload(overrides: Partial<{
  access: string;
  refresh: string;
  expires: number;
  nonce: string | undefined;
}> = {}): string {
  return JSON.stringify({
    type: "oauth",
    provider: "google",
    access: overrides.access ?? "ya29.a1",
    refresh: overrides.refresh ?? "1//ref",
    expires: overrides.expires ?? 1_900_000_000_000,
    email: "alice@example.com",
    accountId: "sub-alice",
    subscriptionType: "google-ai-ultra",
    dpop: {
      jwk: { kty: "EC", crv: "P-256", x: "x", y: "y", d: "d" },
      ...(overrides.nonce !== undefined ? { nonce: overrides.nonce } : { nonce: "n1" }),
    },
  });
}

async function setupBroker(storedGoogle?: string) {
  const store = createDocumentFixtureStore({
    [`gateways/${GATEWAY_ID}`]: isolatedGatewayRoot(GATEWAY_ID, UID, "alice"),
    [`users/${UID}`]: {
      username: "alice",
      accountLifecycle: { status: "active" },
      provisioning: { openclaw: { gatewayId: GATEWAY_ID, slug: "alice", agentIds: [AGENT_ID] } },
    },
  });
  await store.users.subscriptionLinks.put({
    uid: UID,
    provider: "google",
    modelCredentialProvider: "google-plan",
    status: "connected",
    gatewayId: GATEWAY_ID,
    flowId: "flow-g",
    reason: null,
    updatedAt: 1,
  });

  const readSecret = vi.fn(async () => {
    if (!storedGoogle) throw new Error("not found");
    return storedGoogle;
  });
  const writeByosubCredential = vi.fn(async (_name: string, _value: string) => ({
    ok: true as const,
    changed: true as const,
    versionName: "v2",
    destroyed: 1,
  }));

  const app = express();
  app.use(express.json());
  app.use(((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: GATEWAY_ID, tokenSource: "ksa" } as never;
    next();
  }) as RequestHandler);
  app.use(
    "/internal/byok",
    createByokBrokerRoutes({
      store,
      records: NO_BROKER_RECORDS,
      readSecret,
      writeByosubCredential,
    }),
  );

  return { app, writeByosubCredential };
}

describe("byok-broker Google AI Plan syncback and user routes", () => {
  it("resolves refProvider google from /byosub-user", async () => {
    const { app } = await setupBroker();
    const res = await request(app)
      .post("/internal/byok/byosub-user")
      .send({ uid: UID })
      .expect(200);
    expect(res.body).toEqual({
      user: { uid: UID, slug: "alice", gatewayId: GATEWAY_ID, refProvider: "google" },
    });
  });

  it("writes rotated Google credentials and rejects malformed or stale payloads", async () => {
    const newerStored = googlePayload({ access: "ya29.a2", expires: 1_900_005_000_000, nonce: "n2" });
    const { app, writeByosubCredential } = await setupBroker(newerStored);

    await request(app)
      .post("/internal/byok/byosub-cred-syncback")
      .send({ agentId: AGENT_ID, provider: "google", credential: '{"provider":"google"}' })
      .expect(400);
    expect(writeByosubCredential).not.toHaveBeenCalled();

    const stale = await request(app)
      .post("/internal/byok/byosub-cred-syncback")
      .send({ agentId: AGENT_ID, provider: "google", credential: googlePayload({ expires: 1_900_000_000_000 }) })
      .expect(200);
    expect(stale.body).toEqual({ changed: false, destroyed: 0 });
    expect(writeByosubCredential).not.toHaveBeenCalled();

    const identical = await request(app)
      .post("/internal/byok/byosub-cred-syncback")
      .send({ agentId: AGENT_ID, provider: "google", credential: newerStored })
      .expect(200);
    expect(identical.body).toEqual({ changed: false, destroyed: 0 });
    expect(writeByosubCredential).not.toHaveBeenCalled();

    const nonceRotated = googlePayload({ access: "ya29.a2", expires: 1_900_005_000_000, nonce: "n3" });
    const updatedNonce = await request(app)
      .post("/internal/byok/byosub-cred-syncback")
      .send({ agentId: AGENT_ID, provider: "google", credential: nonceRotated })
      .expect(200);
    expect(updatedNonce.body).toEqual({ changed: true, destroyed: 1 });
    expect(writeByosubCredential).toHaveBeenCalledWith(`byosub-${UID}-google`, nonceRotated);
  });
});
