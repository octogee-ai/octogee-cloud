import express, { type RequestHandler } from "express";
import request from "supertest";
import { describe, expect, it } from "vitest";
import { gatewayRoot } from "@octogee/core-testing/admin-dry-run-app";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { installDefaultUserEntitlements } from "@octogee/shared/types/user-entitlements";
import { NO_BROKER_RECORDS, platformStateBrokerRecords, type PlatformStateBrokerStore } from "../lib/broker-records.js";
import { createFleetBrokerRoutes } from "./fleet-broker.js";

installDefaultUserEntitlements();

const GATEWAY_ID = "shared-blue";

function createFixture(usePlatformStateRecords: boolean) {
  const fixtureStore = createDocumentFixtureStore({
    "users/uid-alice": {
      username: "alice",
      mattermost: { userId: "mm-alice" },
      provisioning: {
        status: "complete",
        git: { repoUrl: "http://gitea.invalid/alice/workspace.git" },
        openclaw: {
          gatewayId: GATEWAY_ID,
          slug: "alice",
          status: "complete",
          agentIds: ["octogee-alice-coach"],
        },
      },
    },
    [`gateways/${GATEWAY_ID}`]: gatewayRoot(GATEWAY_ID, { liveRelease: 1 }),
  });
  const store = {
    ...fixtureStore,
    users: {
      ...fixtureStore.users,
      accounts: {
        get: async () => null,
        getMany: async () => new Map(),
      },
    },
  } as unknown as typeof fixtureStore & PlatformStateBrokerStore;
  const records = usePlatformStateRecords ? platformStateBrokerRecords(store) : NO_BROKER_RECORDS;
  const app = express();
  app.use(express.json());
  app.use(((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: GATEWAY_ID, tokenSource: "ksa" } as never;
    next();
  }) as RequestHandler);
  app.use("/internal/fleet", createFleetBrokerRoutes({ store, records, legacyProvisioning: null }));
  return app;
}

describe("fleet-broker routes with missing user_accounts row", () => {
  it("returns a valid snapshot from POST /internal/fleet/user-snapshot when user_accounts is absent", async () => {
    const app = createFixture(true);

    const response = await request(app)
      .post("/internal/fleet/user-snapshot")
      .send({ uid: "uid-alice" })
      .expect(200);

    expect(response.body.user).toMatchObject({
      uid: "uid-alice",
      slug: "alice",
      gatewayId: GATEWAY_ID,
      status: "complete",
      ownerName: "alice",
      email: "",
      displayName: "",
      lastName: "",
      photoURL: "",
    });
  });

  it("includes assigned users lacking a user_accounts row in POST /internal/fleet/assigned-users", async () => {
    const app = createFixture(false);

    const response = await request(app)
      .post("/internal/fleet/assigned-users")
      .send({ completeOnly: true })
      .expect(200);

    expect(response.body.users).toHaveLength(1);
    expect(response.body.users[0]).toMatchObject({
      uid: "uid-alice",
      slug: "alice",
      gatewayId: GATEWAY_ID,
      status: "complete",
      ownerName: "alice",
      email: "",
    });
  });
});
