import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { mountGooglePlanAuth } from "../lib/google-plan-auth-http.js";
import type { GooglePlanAuthManager } from "../lib/google-plan-auth.js";

function appWith(manager: GooglePlanAuthManager, internalServiceKey = "secret-key") {
  const app = express();
  app.use(express.json());
  mountGooglePlanAuth(app, { manager, internalServiceKey });
  return app;
}

describe("google-plan-auth HTTP handlers", () => {
  it("enforces internal key auth and validates agentId, flowId, and code", async () => {
    const manager: GooglePlanAuthManager = {
      start: vi.fn(async () => ({
        flowId: "flow-1",
        verificationUrl: "https://accounts.google.com/o/oauth2/v2/auth?state=s",
        expiresInMinutes: 10,
        state: "awaiting_user",
      })),
      submit: vi.fn(async (flowId) => (flowId === "missing" ? null : { state: "connected" })),
      status: vi.fn((flowId) => (flowId === "missing" ? null : { state: "connected" })),
    };

    const app = appWith(manager);
    await request(app).post("/internal/byosub/google-plan/start").send({ agentId: "octogee-a-coach" }).expect(401);
    await request(app)
      .post("/internal/byosub/google-plan/start")
      .set("X-Internal-Service-Key", "secret-key")
      .send({ agentId: "../../evil" })
      .expect(400);

    const startRes = await request(app)
      .post("/internal/byosub/google-plan/start")
      .set("X-Internal-Service-Key", "secret-key")
      .send({ agentId: "octogee-a-coach" })
      .expect(200);
    expect(startRes.body.flowId).toBe("flow-1");

    await request(app)
      .post("/internal/byosub/google-plan/submit")
      .set("X-Internal-Service-Key", "secret-key")
      .send({ flowId: "missing", code: "abc" })
      .expect(404);
    const submitRes = await request(app)
      .post("/internal/byosub/google-plan/submit")
      .set("X-Internal-Service-Key", "secret-key")
      .send({ flowId: "flow-1", code: "http://127.0.0.1:8787/oauth2callback?code=abc&state=s" })
      .expect(200);
    expect(submitRes.body).toEqual({ state: "connected" });

    await request(app)
      .get("/internal/byosub/google-plan/status/missing")
      .set("X-Internal-Service-Key", "secret-key")
      .expect(404);
    const statusRes = await request(app)
      .get("/internal/byosub/google-plan/status/flow-1")
      .set("X-Internal-Service-Key", "secret-key")
      .expect(200);
    expect(statusRes.body).toEqual({ state: "connected" });
  });
});
