import express from "express";
import request from "supertest";
import { describe, expect, it } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { BoundTenant } from "../../lib/sa-to-tenant.js";
import { RecordingDocuments } from "../../test-helpers/recording-documents.js";
import { createFleetBrokerRoutes } from "./index.js";

const GATEWAY_ID = "shared-blue";

function gatewayRoot(): Record<string, unknown> {
  return {
    gatewayId: GATEWAY_ID, createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test", latestRelease: 1,
    desiredRelease: 1, liveRelease: 1, desiredStatus: "running", configSchemaVersion: 1, profile: null, gatewayClass: "shared",
    imageProfile: "standard", sizingTier: null, gcpProject: null, gatewayContainerSecurityContext: null, serviceAccountName: null,
    serviceAccount: null, builderAccess: null, ownerUid: null, builderSlug: null, modelBrokerLimits: null, preemption: null,
  };
}

function fixture(seed: Record<string, Record<string, unknown>> = { [`gateways/${GATEWAY_ID}`]: gatewayRoot() }) {
  const documents = new RecordingDocuments(seed);
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: GATEWAY_ID } as BoundTenant;
    next();
  });
  app.use("/internal/fleet", createFleetBrokerRoutes({ store: createDocumentFixtureStore(documents), now: () => 5_000 }));
  return { app, documents };
}

const flush = (app: express.Express, body: Record<string, unknown>) =>
  request(app).post("/internal/fleet/prestop-flush").send(body);
const completed = {
  phase: "completed",
  reason: "prestop",
  gatewayClass: "shared",
  result: { ok: false, durationMs: 40, steps: [{ name: "workspace", status: "failed", error: "push refused", durationMs: 30 }, { name: "odd", status: "lost" }] },
};

describe("POST /internal/fleet/prestop-flush", () => {
  it.each([
    { phase: "stopping", reason: "prestop", gatewayClass: "shared" },
    { phase: "started", reason: "sigterm", gatewayClass: "shared" },
    { phase: "started", reason: "prestop" },
    { phase: "completed", reason: "prestop", gatewayClass: "shared" },
  ])("rejects a malformed flush event %#", async (event) => {
    const { app, documents } = fixture();

    const res = await flush(app, event);

    expect([res.status, res.body]).toEqual([400, { error: "invalid_prestop_flush_event" }]);
    expect(documents.writes).toEqual([]);
  });

  it("records the normalized flush result on the bound gateway's root", async () => {
    const { app, documents } = fixture();

    expect((await flush(app, completed)).status).toBe(204);

    expect(documents.get(`gateways/${GATEWAY_ID}`)?.lastPreStopFlush).toMatchObject({
      phase: "completed",
      reason: "prestop",
      gatewayClass: "shared",
      result: {
        ok: false,
        durationMs: 40,
        steps: [
          { name: "workspace", status: "failed", error: "push refused", durationMs: 30 },
          { name: "odd", status: "failed", durationMs: 0 },
        ],
      },
    });
  });

  it("answers 409 when the bound gateway has no durable root", async () => {
    const { app, documents } = fixture({});

    const res = await flush(app, { phase: "started", reason: "prestop", gatewayClass: "shared" });

    expect([res.status, res.body]).toEqual([409, { error: "gateway_config_missing", gatewayId: GATEWAY_ID }]);
    expect(documents.writes).toEqual([]);
  });
});
