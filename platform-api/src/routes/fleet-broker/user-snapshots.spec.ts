import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { BoundTenant } from "../../lib/sa-to-tenant.js";
import { RecordingDocuments } from "../../test-helpers/recording-documents.js";
import { createFleetBrokerRoutes } from "./index.js";

const GATEWAY_ID = "shared-blue";

function fixture() {
  const documents = new RecordingDocuments({
    "users/uid-alice": { slug: "alice", provisioning: { openclaw: { gatewayId: GATEWAY_ID, slug: "alice" } } },
    "users/uid-unnamed": { provisioning: { openclaw: { gatewayId: GATEWAY_ID } } },
    "users/uid-bob": { slug: "bob", provisioning: { openclaw: { gatewayId: "shared-green", slug: "bob" } } },
  });
  const reconcileDefaultAgentProjectMembership = vi.fn(async () => ({ pendingProjectIds: ["project-pending"] }));
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: GATEWAY_ID } as BoundTenant;
    next();
  });
  app.use("/internal/fleet", createFleetBrokerRoutes({
    store: createDocumentFixtureStore(documents),
    now: () => 5_000,
    reconcileDefaultAgentProjectMembership,
  }));
  return { app, reconcileDefaultAgentProjectMembership };
}

const post = (app: express.Express, path: string, body: Record<string, unknown>) =>
  request(app).post(`/internal/fleet/${path}`).send(body);

describe("POST /internal/fleet/reconcile-project-coach-membership", () => {
  it("reconciles only a named user assigned to the bound gateway", async () => {
    const { app, reconcileDefaultAgentProjectMembership } = fixture();

    const answers = await Promise.all([{}, { uid: "uid-bob" }, { uid: "uid-unnamed" }].map(async (body) => {
      const res = await post(app, "reconcile-project-coach-membership", body);
      return [res.status, res.body];
    }));

    expect(answers).toEqual([
      [400, { error: "uid_required" }],
      [403, { error: "forbidden" }],
      [404, { error: "not_found" }],
    ]);
    expect(reconcileDefaultAgentProjectMembership).not.toHaveBeenCalled();
  });

  it("answers the project agents still pending for the assigned user", async () => {
    const { app, reconcileDefaultAgentProjectMembership } = fixture();

    const res = await post(app, "reconcile-project-coach-membership", { uid: "uid-alice" });

    expect([res.status, res.body]).toEqual([200, { pendingProjectAgents: ["project-pending"] }]);
    expect(reconcileDefaultAgentProjectMembership).toHaveBeenCalledWith({ defaultAgentMmUserId: null, projects: [] });
  });
});

describe("POST /internal/fleet/assignment-watch", () => {
  it("refuses a revision that is not the bound gateway's own before streaming", async () => {
    const { app } = fixture();

    const res = await post(app, "assignment-watch", { revisionId: "shared-green" });

    expect([res.status, res.body]).toEqual([400, { error: "invalid_revision", gatewayId: GATEWAY_ID, revisionId: "shared-green" }]);
  });
});
