import express from "express";
import request from "supertest";
import { describe, expect, it } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { BoundTenant } from "../../lib/sa-to-tenant.js";
import { RecordingDocuments } from "../../test-helpers/recording-documents.js";
import { createFleetBrokerRoutes } from "./index.js";

const GATEWAY_ID = "isolated-alice";
const POD = { podName: `octogee-gateway-${GATEWAY_ID}-abc123-def45`, podUid: "pod-1" };
const COMMIT = "a".repeat(40);

function fixture(binding: Partial<BoundTenant>) {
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
  request(app).post(`/internal/fleet/${path}`).send(body);

describe("POST /internal/fleet/ephemeral-writer/claim", () => {
  it.each([
    { podName: POD.podName, podUid: POD.podUid },
    { ownerUid: "uid-alice", podUid: POD.podUid },
    { ownerUid: "uid-alice", podName: POD.podName },
  ])("refuses a binding without an owner and a named pod %#", async (binding) => {
    const { app, documents } = fixture(binding);

    const res = await post(app, "ephemeral-writer/claim", {});

    expect([res.status, res.body]).toEqual([403, { error: "forbidden" }]);
    expect(documents.writes).toEqual([]);
  });
});

describe("POST /internal/fleet/workspace-checkpoint", () => {
  const report = { uid: "uid-alice", assignmentEpoch: 3, observedAt: 4_000, commits: { workspace: COMMIT } };

  it.each([{ podName: POD.podName }, { podUid: POD.podUid }])("refuses a binding without a named pod %#", async (binding) => {
    const { app } = fixture(binding);

    const res = await post(app, "workspace-checkpoint", report);

    expect([res.status, res.body]).toEqual([403, { error: "forbidden" }]);
  });

  it.each([
    { ...report, uid: 7 },
    { ...report, assignmentEpoch: 1.5 },
    { ...report, observedAt: "now" },
    { ...report, commits: { docs: COMMIT } },
    { ...report, commits: { workspace: "main" } },
  ])("rejects a malformed report %#", async (body) => {
    const { app, documents } = fixture(POD);

    const res = await post(app, "workspace-checkpoint", body);

    expect([res.status, res.body]).toEqual([400, { error: "invalid_workspace_checkpoint" }]);
    expect(documents.writes).toEqual([]);
  });

  it("answers 409 with the refusal reason when the reporting pod does not hold the user's assignment", async () => {
    const { app, documents } = fixture(POD);

    const res = await post(app, "workspace-checkpoint", report);

    expect(res.status).toBe(409);
    expect(res.body).toEqual({ error: "workspace_checkpoint_writer_conflict", reason: expect.any(String) });
    expect(documents.writes).toEqual([]);
  });
});
