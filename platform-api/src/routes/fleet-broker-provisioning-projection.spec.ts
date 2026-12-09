import express, { type RequestHandler } from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";

import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { ChatOutputs, UserProvisioning } from "@octogee/shared/types/provisioning-service";
import { NO_BROKER_RECORDS, type BrokerRecords } from "../lib/broker-records.js";
import { RecordingDocuments } from "../test-helpers/recording-documents.js";
import { createFleetBrokerRoutes, type ProvisioningServiceReader } from "./fleet-broker/index.js";

const GATEWAY_ID = "shared-blue";
const CHAT: ChatOutputs = {
  userId: "mm-alice",
  teamId: "team-alice",
  channels: { general: "ch-general", agent: "ch-agent" },
  agentBotUserId: "bot-alice",
};
const RESOURCE: UserProvisioning = {
  uid: "uid-alice",
  generation: 1,
  resourceVersion: "4",
  sourceRevision: "rev-1",
  spec: {
    slug: "alice",
    displayName: { first: "Alice", last: "" },
    email: "alice@example.test",
    avatarUrl: null,
    chat: { teamDisplayName: "Alice", defaultAgent: { enabled: true } },
    git: { repositories: ["workspace", "project-coaches"], systemConfigRepository: true },
    agentIds: ["octogee-alice-coach"],
  },
  status: {
    observedGeneration: 1,
    conditions: [
      { type: "ChatReady", status: "True", reason: "Converged", message: "", lastTransitionTime: "2026-11-15T18:00:00Z", observedGeneration: 1 },
      { type: "GitReady", status: "True", reason: "Converged", message: "", lastTransitionTime: "2026-11-15T18:00:00Z", observedGeneration: 1 },
    ],
    outputs: { chat: CHAT, credentials: ["agent-chat-token", "user-chat-token"] },
    work: { state: "idle", attempts: 1, nextAttemptAt: null, lastAttemptAt: null },
  },
};

function stubProvisioningService(): ProvisioningServiceReader {
  return {
    chat: vi.fn(async () => ({ ready: true as const, value: { slug: "alice", chat: CHAT, resource: RESOURCE } })),
    git: vi.fn(async () => ({ ready: true as const, value: undefined })),
    agentChatToken: vi.fn(async () => ({ ready: true as const, value: "service-agent-token" })),
  };
}

function server(opts: { provisioningProjection?: object; provisioningService?: ProvisioningServiceReader | null } = {}) {
  const documents = new RecordingDocuments({
    "users/uid-alice": { username: "alice", provisioning: { openclaw: { gatewayId: GATEWAY_ID, slug: "alice" } } },
  });
  const records: BrokerRecords = {
    ...NO_BROKER_RECORDS,
    userDocuments: { ...NO_BROKER_RECORDS.userDocuments, account: async () => ({ username: "alice" }) },
  };
  const app = express();
  app.use(express.json());
  app.use(((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: GATEWAY_ID, tokenSource: "ksa" } as never;
    next();
  }) as RequestHandler);
  app.use("/internal/fleet", createFleetBrokerRoutes({
    store: createDocumentFixtureStore(documents),
    records,
    renderAvatar: async () => Buffer.alloc(0),
    provisioningService: opts.provisioningService === undefined ? stubProvisioningService() : opts.provisioningService,
    ...(opts.provisioningProjection ? { provisioningProjection: opts.provisioningProjection as never } : {}),
  }));
  return app;
}

describe("POST /internal/fleet/provision-mattermost and set-mattermost-fields single-owner provisioning", () => {
  it("refuses with 409 when provisioning-service is not configured (no legacy in-band fallback)", async () => {
    const app = server({ provisioningService: null });

    const mm = await request(app)
      .post("/internal/fleet/provision-mattermost")
      .send({ gatewayId: GATEWAY_ID, uid: "uid-alice" })
      .expect(409);
    expect(mm.body).toEqual({ error: "provisioning_service_not_configured" });

    const setFields = await request(app)
      .post("/internal/fleet/set-mattermost-fields")
      .send({ gatewayId: GATEWAY_ID, uid: "uid-alice", mmUpdate: { "mattermost.userId": "mm-alice" } })
      .expect(409);
    expect(setFields.body).toEqual({ error: "provisioning_service_not_configured" });
  });

  it("reads stored Mattermost channel names from the installed product projection", async () => {
    const storedMattermostNames = vi.fn(async () => ({ username: "alice", coachChannelName: "custom-octo-channel" }));
    const app = server({
      provisioningProjection: {
        storedMattermostNames,
        systemConfig: async () => undefined,
        user: async () => undefined,
        workspace: async () => undefined,
        channel: async () => undefined,
        agent: async () => undefined,
        workspaceEntry: async () => undefined,
      },
    });

    const response = await request(app)
      .post("/internal/fleet/provision-mattermost")
      .send({ gatewayId: GATEWAY_ID, uid: "uid-alice" })
      .expect(200);

    expect(storedMattermostNames).toHaveBeenCalledWith("uid-alice", "alice");
    expect(response.body.mmUpdate["mattermost.channelName"]).toBe("custom-octo-channel");
  });
});
