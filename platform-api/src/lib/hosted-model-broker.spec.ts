import { durableGatewayRoot } from "@octogee/core-testing/admin-fleet-route-app";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { MissingOwnerModelBrokerGrantError, type OwnerGrantReader, type OwnerModelBrokerGrant } from "@octogee/core/model-broker/limits";
import { describe, expect, it, vi } from "vitest";
import { createHostedModelGrants, hostedModelBrokerFromEnvironment } from "./hosted-model-broker.js";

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
