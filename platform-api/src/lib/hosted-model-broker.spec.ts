import express from "express";
import requestHttp from "supertest";
import { durableGatewayRoot } from "@octogee/core-testing/admin-fleet-route-app";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { MissingOwnerModelBrokerGrantError, type OwnerGrantReader, type OwnerModelBrokerGrant } from "@octogee/core/model-broker/limits";
import { createModelBrokerTokenStore } from "@octogee/core/model-broker/tokens";
import { noUserAccounts } from "@octogee/core/user-account";
import { describe, expect, it, vi } from "vitest";
import { createHostedModelGrants, hostedModelBrokerFromEnvironment } from "./hosted-model-broker.js";
import { createByokBrokerRoutes } from "../routes/byok-broker.js";
import { createModelKeyIssuerRoutes } from "../routes/model-key-issuer.js";

const gatewayId = "shared-blue";
const ownerUid = "owner";
const now = 1234;
const request = { gatewayId, ownerUid, now };
const state = createDocumentFixtureStore({
  [`gateways/${gatewayId}`]: durableGatewayRoot(gatewayId),
});
const stored: OwnerModelBrokerGrant = {
  rail: "spend_window",
  limits: { spendWindowUsd: 3, spendWeekUsd: 20, requestsPerMinute: 10 },
  policy: { freeTier: true, houseFallback: true },
  fundedBudget: null,
  priceMultiplier: 1.25,
};

describe("hosted model grant authority", () => {
  it("leaves standalone model broker wiring on the operator policy", () => {
    expect(hostedModelBrokerFromEnvironment(state, {})).toBeUndefined();
  });

  it("reads the current stored grant for both spend authorization and minting", async () => {
    const getOwnerGrant = vi.fn<OwnerGrantReader["getOwnerGrant"]>().mockResolvedValue({ grant: stored });
    const grants = createHostedModelGrants(state, { getOwnerGrant }, {});
    await expect(grants.resolve(request)).resolves.toEqual(stored);
    await expect(grants.mint(request)).resolves.toEqual(stored);
    getOwnerGrant.mockResolvedValueOnce(null);
    await expect(grants.resolve(request)).rejects.toThrow(MissingOwnerModelBrokerGrantError);
    expect(getOwnerGrant.mock.calls).toEqual([[ownerUid], [ownerUid], [ownerUid]]);
  });

  it("permits pending signup credentials with zero spend but fails closed on a datastore error", async () => {
    const getOwnerGrant = vi.fn<OwnerGrantReader["getOwnerGrant"]>()
      .mockResolvedValueOnce(null)
      .mockRejectedValueOnce(new Error("database unavailable"));
    const grants = createHostedModelGrants(state, { getOwnerGrant }, {});
    await expect(grants.mint(request)).resolves.toMatchObject({
      limits: { spendWindowUsd: 0, spendWeekUsd: 0, requestsPerMinute: 0 },
      policy: { freeTier: true, houseFallback: false },
    });
    await expect(grants.mint(request)).rejects.toThrow("database unavailable");
  });
});

describe("hosted token minting", () => {
  it.each([true, false])("applies the live or pending grant through both mint routes (stored grant: %s)", async (ready) => {
    const state = createDocumentFixtureStore({
      [`gateways/${gatewayId}`]: durableGatewayRoot(gatewayId),
      [`users/${ownerUid}`]: {
        username: "alice",
        provisioning: { openclaw: { gatewayId, slug: "alice", agentIds: ["octogee-alice-coach"] } },
      },
    });
    const getOwnerGrant = vi.fn<OwnerGrantReader["getOwnerGrant"]>().mockResolvedValue(ready ? { grant: stored } : null);
    const grants = createHostedModelGrants(state, { getOwnerGrant }, {});
    const tokens = createModelBrokerTokenStore(state);
    const app = express();
    app.use(express.json());
    app.use((req, _res, next) => {
      req.boundTenant = { kind: "gateway", gatewayId };
      next();
    });
    app.use("/model-keys", createModelKeyIssuerRoutes({
      state, accounts: noUserAccounts, tokens, bearerToken: "issuer", now: () => now, mintHostedModelGrant: grants.mint,
    }));
    app.use("/byok", createByokBrokerRoutes({ store: state, now: () => now, hostedModelGrants: grants }));

    const direct = await requestHttp(app).post("/model-keys/issue").set("authorization", "Bearer issuer").send({
      gatewayId, ownerUid, secretName: `gateway-model-key-${gatewayId}`, provider: "anthropic",
    }).expect(200);
    const agent = await requestHttp(app).post("/byok/agent-model-token").send({
      agentId: "octogee-alice-coach", provider: "openrouter",
    }).expect(200);
    const limits = ready ? stored.limits : { spendWindowUsd: 0, spendWeekUsd: 0, requestsPerMinute: 0 };
    for (const value of [direct.body.value, agent.body.value]) {
      await expect(tokens.lookupToken(value as string, now)).resolves.toMatchObject({ outcome: "valid", record: { ownerUid, limits } });
    }
    expect(getOwnerGrant.mock.calls).toEqual([[ownerUid], [ownerUid]]);
  });
});
