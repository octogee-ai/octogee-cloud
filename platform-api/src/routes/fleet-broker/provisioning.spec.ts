import express from "express";
import request from "supertest";
import { describe, expect, it } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { BoundTenant } from "../../lib/sa-to-tenant.js";
import { RecordingDocuments } from "../../test-helpers/recording-documents.js";
import { createFleetBrokerRoutes } from "./index.js";

const GATEWAY_ID = "shared-blue";
const ASSIGNED_ROUTES = ["set-toolchain-status", "runtime-reset-ack", "project-agent-readiness", "mounted"] as const;

function fixture() {
  const documents = new RecordingDocuments({
    "users/uid-alice": { slug: "alice", provisioning: { openclaw: { gatewayId: GATEWAY_ID, slug: "alice" } } },
    "users/uid-bob": { slug: "bob", provisioning: { openclaw: { gatewayId: "shared-green", slug: "bob" } } },
  });
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: GATEWAY_ID } as BoundTenant;
    next();
  });
  app.use("/internal/fleet", createFleetBrokerRoutes({ store: createDocumentFixtureStore(documents), now: () => 5_000 }));
  return { app, documents };
}

const post = (app: express.Express, path: string, body: Record<string, unknown>) =>
  request(app).post(`/internal/fleet/${path}`).send(body);

describe("assigned user provisioning routes", () => {
  it.each(ASSIGNED_ROUTES)("%s answers only for a uid assigned to the bound gateway", async (path) => {
    const { app, documents } = fixture();

    const withoutUid = await post(app, path, {});
    expect([withoutUid.status, withoutUid.body]).toEqual([400, { error: "uid_required" }]);
    for (const uid of ["uid-bob", "uid-nobody"]) {
      const refused = await post(app, path, { uid });
      expect([refused.status, refused.body]).toEqual([403, { error: "forbidden" }]);
    }
    expect(documents.writes).toEqual([]);
  });

  it.each([
    ["set-toolchain-status", { status: "installing" }, "invalid_status"],
    ["runtime-reset-ack", { operationId: "op-1", generation: -1 }, "invalid_runtime_reset_ack"],
    ["project-agent-readiness", { projects: "all" }, "invalid_project_agent_readiness"],
    ["mounted", { mounted: "yes" }, "invalid_mounted"],
  ])("%s rejects a malformed report", async (path, body, error) => {
    const { app, documents } = fixture();

    const res = await post(app, path, { uid: "uid-alice", ...body });

    expect([res.status, res.body]).toEqual([400, { error }]);
    expect(documents.writes).toEqual([]);
  });

  it("records the mount state and toolchain status of the assigned user", async () => {
    const { app, documents } = fixture();

    expect((await post(app, "mounted", { uid: "uid-alice", mounted: true })).status).toBe(204);
    expect((await post(app, "set-toolchain-status", { uid: "uid-alice", status: "ready" })).status).toBe(204);

    expect(documents.get("users/uid-alice")).toMatchObject({
      provisioning: { openclaw: { mounted: true, toolchain: { status: "ready" } } },
    });
  });

  it("acknowledges a runtime reset without a pending marker as a no-op", async () => {
    const { app, documents } = fixture();

    const res = await post(app, "runtime-reset-ack", { uid: "uid-alice", operationId: "op-1", generation: 2 });

    expect(res.status).toBe(204);
    expect(documents.writes).toEqual([]);
  });
});
