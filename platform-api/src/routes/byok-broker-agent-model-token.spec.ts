import express, { type RequestHandler } from "express";
import request from "supertest";
import { describe, expect, it } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { durableGatewayRoot } from "@octogee/core-testing/admin-fleet-route-app";
import { operatorRailRegistry } from "@octogee/core/model-broker/rails";
import { createModelBrokerTokenStore } from "@octogee/core/model-broker/tokens";
import type { UserAccount } from "@octogee/core/user-account";
import { NO_BROKER_RECORDS } from "../lib/broker-records.js";
import { createByokBrokerRoutes } from "./byok-broker.js";

const AGENT_ID = "octogee-alice-coach";
const UID = "uid-alice";
const NOW = Date.UTC(2026, 10, 18, 12, 0, 0);

function account(): UserAccount {
  return {
    uid: UID,
    username: "alice",
    email: null,
    displayName: null,
    lastActive: null,
    planInputs: {},
    usage: {},
    mattermostUsername: null,
  };
}

function createApp(
  docs: Record<string, Record<string, unknown>>,
  getGatewayId: () => string,
  getNow: () => number,
) {
  const store = createDocumentFixtureStore(docs);
  const app = express();
  app.use(express.json());
  app.use(((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: getGatewayId(), tokenSource: "ksa" } as never;
    next();
  }) as RequestHandler);
  app.use(
    "/internal/byok",
    createByokBrokerRoutes({
      store,
      records: {
        ...NO_BROKER_RECORDS,
        accounts: {
          get: async (uid) => (uid === UID ? account() : null),
          getMany: async () => new Map(),
          list: async () => new Map(),
        },
      },
      rails: operatorRailRegistry(),
      now: getNow,
    }),
  );
  return { app, store };
}

describe("POST /internal/byok/agent-model-token revocation and assignment checks", () => {
  it("writes a revocable pointer, revokes old gateway tokens on move, and refuses cached tokens after unassignment", async () => {
    let clock = NOW;
    let boundGatewayId = "shared-1";
    const docs: Record<string, Record<string, unknown>> = {
      "gateways/shared-1": durableGatewayRoot("shared-1"),
      "gateways/shared-2": durableGatewayRoot("shared-2"),
      [`users/${UID}`]: {
        username: "alice",
        accountLifecycle: { status: "active" },
        provisioning: { openclaw: { gatewayId: "shared-1", slug: "alice", agentIds: [AGENT_ID] } },
      },
    };
    const { app, store } = createApp(docs, () => boundGatewayId, () => clock);
    const tokenStore = createModelBrokerTokenStore(store);

    const first = await request(app)
      .post("/internal/byok/agent-model-token")
      .send({ agentId: AGENT_ID, provider: "anthropic" })
      .expect(200);
    const oldToken = first.body.value as string;
    expect(oldToken).toMatch(/^ogk_shared-1_/);

    const pointer = await store.access.modelBrokerGatewayTokens.get(
      `agent-model-token:shared-1:${UID}:anthropic:model`,
    );
    expect(pointer).not.toBeNull();
    await expect(tokenStore.lookupToken(oldToken, clock)).resolves.toMatchObject({ outcome: "valid" });

    docs[`users/${UID}`] = {
      username: "alice",
      accountLifecycle: { status: "active" },
      provisioning: { openclaw: { gatewayId: "shared-2", slug: "alice", agentIds: [AGENT_ID] } },
    };

    clock += 1_000;
    await request(app)
      .post("/internal/byok/agent-model-token")
      .send({ agentId: AGENT_ID, provider: "anthropic" })
      .expect(403);

    boundGatewayId = "shared-2";
    const second = await request(app)
      .post("/internal/byok/agent-model-token")
      .send({ agentId: AGENT_ID, provider: "anthropic" })
      .expect(200);
    expect(second.body.value).toMatch(/^ogk_shared-2_/);

    await expect(tokenStore.lookupToken(oldToken, clock)).resolves.toMatchObject({ outcome: "revoked" });
    await expect(tokenStore.lookupToken(second.body.value as string, clock)).resolves.toMatchObject({
      outcome: "valid",
    });
    expect(
      await store.access.modelBrokerGatewayTokens.get(
        `agent-model-token:shared-1:${UID}:anthropic:model`,
      ),
    ).toBeNull();
  });
});
