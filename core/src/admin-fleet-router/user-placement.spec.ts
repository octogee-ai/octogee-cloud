import request from "supertest";
import type express from "express";
import { describe, expect, it } from "vitest";

import { FLEET, harness, placedUser, send, servingSharedGateway, type ChangingRequest, type Seed } from "@octogee/core-testing/admin-dry-run-app";
import { FIXTURE_SIZING_PROFILES } from "@octogee/core-testing/journal-store";

const UNPLACED_BO: Seed = {
  "users/uid-bo": { username: "bo", onboardingStep: "complete", provisioning: { status: "complete", openclaw: { slug: "bo" } } },
};

function unisolatedUserFleet(): Seed {
  return {
    "config/orchestrator": { defaultGatewayId: "shared-a", sharedGatewayIds: ["shared-a"], sizingProfiles: FIXTURE_SIZING_PROFILES },
    ...servingSharedGateway("shared-a"),
    ...placedUser("uid-lin", "lin", "shared-a"),
  };
}

async function audits(app: express.Express): Promise<Record<string, unknown>[]> {
  const listed = await request(app).get("/operations?limit=100").expect(200);
  return (listed.body.operations as Record<string, unknown>[]).filter((record) => record.recordType === "audit");
}

describe("a user placement change", () => {
  it.each<[string, ChangingRequest, Seed, number, string]>([
    ["a park", {
      method: "patch", path: "/users/uid-ada/placement", body: { managedBy: "operator", gatewayId: null },
    }, FLEET, 200, "park user"],
    ["a release to the fleet controller", {
      method: "patch", path: "/users/uid-ada/placement", body: { managedBy: "cowboy" },
    }, FLEET, 200, "release user to the fleet controller"],
    ["a migration", { method: "post", path: "/users/uid-ada/migrate", body: { to: "shared-b" } }, FLEET, 202, "migrate user"],
    ["a move to an isolated gateway", {
      method: "post", path: "/users/uid-lin/isolated-gateway", body: { sizingProfile: "hobby" },
    }, unisolatedUserFleet(), 202, "move user to an isolated gateway"],
  ])("journals %s as a completed audit by the operator", async (_change, call, seed, status, what) => {
    const h = harness(seed);

    const applied = await send(h.app, call, false);

    expect(applied.status, JSON.stringify(applied.body)).toBe(status);
    expect(await audits(h.app)).toEqual([expect.objectContaining({ what, actor: "operator", status: "completed" })]);
  });

  it("journals a refused park as a failed audit and answers why", async () => {
    const h = harness(FLEET);

    const refused = await request(h.app).patch("/users/uid-ghost/placement").send({ managedBy: "operator", gatewayId: null }).expect(404);

    expect(refused.body).toEqual({ error: "user not found", uid: "uid-ghost" });
    expect(await audits(h.app)).toEqual([expect.objectContaining({ what: "park user", status: "failed", error: "user not found" })]);
  });

  it("journals a refused first placement as a failed audit and answers why", async () => {
    const h = harness({ ...FLEET, ...UNPLACED_BO });

    const refused = await request(h.app).post("/users/uid-bo/first-placement")
      .send({ gatewayId: "shared-b", slug: "bo", expectedTargetUsersAtMost: 0 }).expect(409);

    expect(refused.body).toEqual({
      code: "precondition-failed", reasonCode: "initial-placement-blocked", reason: "user is not pending provisioning",
    });
    expect(await audits(h.app)).toEqual([expect.objectContaining({
      what: "place a user on their first gateway", status: "failed", error: "user is not pending provisioning",
    })]);
  });

  it.each<[string, ChangingRequest, number]>([
    ["a migration to an unregistered gateway", { method: "post", path: "/users/uid-ada/migrate", body: { to: "nowhere" } }, 404],
    ["a migration to the user's current gateway", { method: "post", path: "/users/uid-ada/migrate", body: { to: "shared-a" } }, 409],
    ["a migration without a target", { method: "post", path: "/users/uid-ada/migrate", body: {} }, 400],
    ["a placement command that neither parks nor releases", { method: "patch", path: "/users/uid-ada/placement", body: { managedBy: "operator" } }, 400],
    ["an assignment without a gateway", { method: "post", path: "/users/uid-bo/assign", body: {} }, 400],
    ["a first placement without a slug", { method: "post", path: "/users/uid-bo/first-placement", body: { gatewayId: "shared-b" } }, 400],
  ])("refuses %s before it journals or writes anything", async (_change, call, status) => {
    const h = harness({ ...FLEET, ...UNPLACED_BO });
    const before = h.snapshot();

    await send(h.app, call, false).expect(status);

    expect(h.snapshot()).toBe(before);
  });

  it("finds a user's current gateway by slug and answers 404 for an unknown slug", async () => {
    const h = harness(FLEET);

    await request(h.app).get("/user-by-slug/ada").expect(200, { uid: "uid-ada", currentGatewayId: "shared-a" });
    await request(h.app).get("/user-by-slug/nobody").expect(404, { error: "user not found", slug: "nobody" });
  });
});
