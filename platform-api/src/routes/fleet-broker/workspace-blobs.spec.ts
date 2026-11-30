import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { FleetBrokerBlobSignedUrl } from "@octogee/shared/types/fleet-broker";
import type { BoundTenant } from "../../lib/sa-to-tenant.js";
import { createFleetBrokerRoutes } from "./index.js";

const GATEWAY_ID = "shared-blue";

function fixture() {
  const createBlobSignedUrl = vi.fn(async ({ gcsPath }: { gcsPath: string }): Promise<FleetBrokerBlobSignedUrl> => ({
    url: `https://blobs.example.test/${gcsPath}`,
    method: "GET",
    gcsPath,
    expiresAt: "2026-11-30T00:10:00.000Z",
  }));
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: GATEWAY_ID } as BoundTenant;
    next();
  });
  app.use("/internal/fleet", createFleetBrokerRoutes({
    store: createDocumentFixtureStore({
      "users/uid-alice": { provisioning: { openclaw: { gatewayId: GATEWAY_ID, slug: "alice" } } },
      "users/uid-bob": { provisioning: { openclaw: { gatewayId: "shared-green", slug: "bob" } } },
    }),
    now: () => 5_000,
    createBlobSignedUrl,
  }));
  return { app, createBlobSignedUrl };
}

const downloadUrl = (app: express.Express, body: Record<string, unknown>) =>
  request(app).post("/internal/fleet/blob/download-url").send(body);

describe("POST /internal/fleet/blob/download-url", () => {
  it("signs a read only for a slug assigned to the bound gateway and a relative path", async () => {
    const f = fixture();
    const answers = [];
    for (const body of [{ path: "notes.md" }, { slug: "bob", path: "notes.md" }, { slug: "alice", path: "../notes.md" }]) {
      const res = await downloadUrl(f.app, body);
      answers.push([res.status, res.body]);
    }

    expect(answers).toEqual([
      [400, { error: "invalid_slug" }],
      [403, { error: "forbidden" }],
      [400, { error: "invalid_path" }],
    ]);
    expect(f.createBlobSignedUrl).not.toHaveBeenCalled();
  });

  it("answers the signed read URL for the assigned slug's blob", async () => {
    const f = fixture();

    const res = await downloadUrl(f.app, { slug: "alice", path: "notes/today.md" });

    expect(res.status).toBe(200);
    expect(f.createBlobSignedUrl).toHaveBeenCalledWith({ gcsPath: expect.stringContaining("alice"), action: "read" });
    const [[{ gcsPath }]] = f.createBlobSignedUrl.mock.calls;
    expect(gcsPath.endsWith("notes/today.md")).toBe(true);
    expect(res.body).toEqual({ url: `https://blobs.example.test/${gcsPath}`, method: "GET", gcsPath, expiresAt: "2026-11-30T00:10:00.000Z" });
  });
});
