import express, { type RequestHandler } from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { gatewayRoot } from "@octogee/core-testing/admin-dry-run-app";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { installDefaultUserEntitlements } from "@octogee/shared/types/user-entitlements";
import { NO_BROKER_RECORDS, platformStateBrokerRecords, type PlatformStateBrokerStore } from "../lib/broker-records.js";
import type { RuntimeModelPoliciesReader, RuntimeModelPolicy } from "../lib/product-model-access.js";
import { createFleetBrokerRoutes } from "./fleet-broker/index.js";

installDefaultUserEntitlements();

const GATEWAY_ID = "shared-blue";

function createFixture(usePlatformStateRecords: boolean, readRuntimePolicies?: RuntimeModelPoliciesReader) {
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
  app.use("/internal/fleet", createFleetBrokerRoutes({ store, records, provisioningService: null, readRuntimePolicies }));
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

const freePolicy: RuntimeModelPolicy = {
  resolvedPolicy: { modelAccess: "house_only", spendWeekUsd: 10, spendWindowUsd: 2, toolAccess: false, houseFallback: true },
  contextTemplateKey: "free",
  contextFilePolicy: { templateKey: "free", removedFiles: ["BOOTSTRAP.md"] },
};

describe("hosted fleet runtime policy", () => {
  it("uses product policy in both authorized snapshot paths even when contact metadata is absent", async () => {
    const readRuntimePolicies = vi.fn<RuntimeModelPoliciesReader>(async () => new Map([["uid-alice", freePolicy]]));
    const app = createFixture(true, readRuntimePolicies);
    const individual = await request(app).post("/internal/fleet/user-snapshot").send({ uid: "uid-alice" }).expect(200);
    const roster = await request(app).post("/internal/fleet/assigned-users").send({ completeOnly: true }).expect(200);

    expect(individual.body.user).toMatchObject(freePolicy);
    expect(roster.body.users).toMatchObject([{ uid: "uid-alice", ...freePolicy }]);
    expect(readRuntimePolicies.mock.calls).toEqual([[["uid-alice"]], [["uid-alice"]]]);
  });

  it("does not load product policy for an unauthorized snapshot", async () => {
    const readRuntimePolicies = vi.fn<RuntimeModelPoliciesReader>();
    const app = createFixture(true, readRuntimePolicies);

    await request(app).post("/internal/fleet/user-snapshot").send({ uid: "uid-other" }).expect(403);
    expect(readRuntimePolicies).not.toHaveBeenCalled();
  });

  it("does not publish an unrestricted or incomplete snapshot on product failure", async () => {
    const readRuntimePolicies = vi.fn<RuntimeModelPoliciesReader>()
      .mockRejectedValueOnce(new Error("unavailable"))
      .mockResolvedValueOnce(new Map());
    const app = createFixture(true, readRuntimePolicies);
    const individual = await request(app).post("/internal/fleet/user-snapshot").send({ uid: "uid-alice" }).expect(503);
    const roster = await request(app).post("/internal/fleet/assigned-users").send({ completeOnly: true }).expect(503);

    expect(individual.body).toEqual({ error: "runtime_model_policy_unavailable" });
    expect(roster.body).toEqual({ error: "runtime_model_policy_unavailable" });
  });
});
