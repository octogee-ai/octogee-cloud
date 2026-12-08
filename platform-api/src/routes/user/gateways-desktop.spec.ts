import express from "express";
import request from "supertest";
import { beforeEach, describe, expect, it, vi } from "vitest";

const { docs, readSizingKey } = vi.hoisted(() => ({
  docs: {} as Record<string, Record<string, unknown> | undefined>,
  readSizingKey: vi.fn(async () => "default"),
}));

vi.mock("@octogee/core/identity/user-accounts", () => ({ readSizingKey }));

vi.mock("@octogee/core/http/auth", () => ({
  requireAuth: (req: express.Request, _res: express.Response, next: express.NextFunction) => {
    req.uid = req.get("authorization");
    next();
  },
}));

vi.mock("@octogee/core/identity/platform-state-store", async () => {
  const { createDocumentFixtureStore } = await import("@octogee/core-testing/journal-store");
  return { platformStateStore: createDocumentFixtureStore(docs) };
});

const { createIsolatedGatewayRoutes } = await import("./gateways.js");

function isolatedRoot(gatewayId: string) {
  return {
    gatewayId,
    createdAt: 1,
    createdBy: "test",
    updatedAt: 1,
    updatedBy: "test",
    desiredRelease: 1,
    latestRelease: 1,
    liveRelease: 1,
    desiredStatus: "running",
    configSchemaVersion: 1,
    profile: "isolated",
    gatewayClass: "isolated",
    imageProfile: "isolated",
    sizingTier: null,
    gcpProject: null,
    gatewayContainerSecurityContext: null,
    serviceAccountName: null,
    serviceAccount: null,
    builderAccess: null,
    ownerUid: "alice",
    builderSlug: "alice",
    modelBrokerLimits: null,
    preemption: null,
  };
}

function servingRuntime(gatewayId: string, runtime: Record<string, unknown>) {
  return {
    docKind: "runtime",
    gatewayId,
    release: 1,
    lifecycle: "serving",
    createdAt: 1,
    createdByOperationId: null,
    lastError: { message: null, at: null },
    ...runtime,
  };
}

async function listedGateway() {
  const app = express();
  app.use(createIsolatedGatewayRoutes());
  const response = await request(app).get("/gateways/me").set("authorization", "alice");
  expect(response.status, JSON.stringify(response.body)).toBe(200);
  expect(response.body.gateways).toHaveLength(1);
  return response.body.gateways[0];
}

describe("the signed-in user's gateway list", () => {
  beforeEach(() => {
    readSizingKey.mockClear();
    for (const path of Object.keys(docs)) delete docs[path];
    docs["users/alice"] = { provisioning: { openclaw: { slug: "alice", gatewayId: "gw-alice" } } };
    docs["gateways/gw-alice"] = isolatedRoot("gw-alice");
  });

  it("lists the owner's per-user dashboard without a sizing profile", async () => {
    docs["gateways/gw-alice"] = { ...isolatedRoot("gw-alice"), builderAccess: { controlUiEnabled: true, controlIdentity: "per-user" } };
    expect(await listedGateway()).toMatchObject({ gatewayId: "gw-alice", via: "owner" });
    expect(readSizingKey).not.toHaveBeenCalled();
  });

  it("checks the owner's per-user dashboard readiness without a sizing profile", async () => {
    docs["gateways/gw-alice"] = { ...isolatedRoot("gw-alice"), builderAccess: { controlUiEnabled: true, controlIdentity: "per-user" } };
    const app = express();
    app.use(createIsolatedGatewayRoutes());
    const response = await request(app).post("/gateways/gw-alice/openclaw-ticket").set("authorization", "alice");
    expect(response.status).toBe(409);
    expect(response.body).toMatchObject({ error: "gateway-not-ready" });
    expect(readSizingKey).not.toHaveBeenCalled();
  });

  it("uses the owner's current sizing entitlement for a member dashboard ticket", async () => {
    docs["gateways/gw-alice"] = { ...isolatedRoot("gw-alice"), builderAccess: { controlUiEnabled: true, controlIdentity: "per-user" } };
    docs["workspaces/alice"] = { id: "alice", ownerUid: "alice" };
    docs["workspaces/alice/members/bob"] = {
      role: "member", canonicalSource: "mattermost-general", canonicalState: "active",
      mattermostChannelId: "a".repeat(26), mattermostUserId: "b".repeat(26),
    };
    docs["config/orchestrator"] = { sizingProfiles: { pro: { isolation: "shared" } } };
    const readOwnerSizingKey = vi.fn().mockResolvedValueOnce("pro").mockResolvedValueOnce(null);
    const app = express();
    app.use(createIsolatedGatewayRoutes({ readOwnerSizingKey }));
    await request(app).post("/gateways/gw-alice/openclaw-ticket").set("authorization", "bob").expect(409);
    await request(app).post("/gateways/gw-alice/openclaw-ticket").set("authorization", "bob").expect(404);
    expect(readOwnerSizingKey).toHaveBeenCalledWith("alice", expect.any(Number));
  });

  it("says a gateway running on a VM has a desktop", async () => {
    docs["glmGateways/gw-alice"] = servingRuntime("gw-alice", { runtime: "gce-vm", vm: { status: "RUNNING" } });
    expect(await listedGateway()).toMatchObject({ gatewayId: "gw-alice", hasDesktop: true });
  });

  it("says a gateway running as a pod has no desktop", async () => {
    docs["glmGateways/gw-alice"] = servingRuntime("gw-alice", { runtime: "cluster" });
    expect(await listedGateway()).toMatchObject({ gatewayId: "gw-alice", hasDesktop: false });
  });

  it("says a gateway with no runtime record yet has no desktop", async () => {
    expect(await listedGateway()).toMatchObject({ gatewayId: "gw-alice", hasDesktop: false });
  });
});
