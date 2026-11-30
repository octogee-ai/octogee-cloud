import express from "express";
import request from "supertest";
import { describe, expect, it } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { BoundTenant } from "../../lib/sa-to-tenant.js";
import { RecordingDocuments } from "../../test-helpers/recording-documents.js";
import { createFleetBrokerRoutes } from "./index.js";

const GATEWAY_ID = "shared-blue";
const POD = { podName: `octogee-gateway-${GATEWAY_ID}-abc123-def45`, podUid: "pod-1" };
const BOOT = { revisionId: GATEWAY_ID, releaseKey: "release-1" };

function fixture(binding: Partial<BoundTenant> = POD) {
  const documents = new RecordingDocuments({});
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: GATEWAY_ID, ...binding } as BoundTenant;
    next();
  });
  app.use("/internal/fleet", createFleetBrokerRoutes({ store: createDocumentFixtureStore(documents), now: () => 5_000 }));
  return { app, documents };
}

const post = (app: express.Express, path: string, body: Record<string, unknown>) =>
  request(app).post(`/internal/fleet/openclaw-boot/${path}`).send(body);

describe("OpenClaw boot claim and health", () => {
  it.each(["claim", "healthy"])("%s refuses a boot that is not the bound pod's own release", async (path) => {
    const refusals = [
      [{ podName: POD.podName }, BOOT],
      [{ podUid: POD.podUid }, BOOT],
      [POD, { ...BOOT, revisionId: "shared-green" }],
      [POD, { ...BOOT, releaseKey: " " }],
      [POD, { ...BOOT, openclawBuild: "not a build" }],
    ] as const;
    for (const [binding, body] of refusals) {
      const { app, documents } = fixture(binding);
      const res = await post(app, path, body);
      expect([res.status, res.body]).toEqual([403, { error: "forbidden" }]);
      expect(documents.writes).toEqual([]);
    }
  });

  it.each(["claim", "healthy"])("%s answers 409 while the gateway has no runtime record", async (path) => {
    const { app, documents } = fixture();

    const res = await post(app, path, BOOT);

    expect([res.status, res.body]).toEqual([409, { error: "gateway_runtime_missing" }]);
    expect(documents.writes).toEqual([]);
  });
});
