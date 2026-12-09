import express, { type RequestHandler } from "express";
import request from "supertest";
import { afterEach, describe, expect, it, vi } from "vitest";

import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { DEFAULT_AGENT_LOOK } from "@octogee/shared/types/agent-characters";
import { workspaceDefaultAgentChannelName } from "@octogee/shared/types/identity";
import { installDefaultUserEntitlements } from "@octogee/shared/types/user-entitlements";
import type { UserProvisioning } from "@octogee/shared/types/provisioning-service";
import { mmUpdateFromChatOutputs } from "@octogee/core/provisioning-mirror";
import { buildProvisioningContext, markProvisioningComplete, noProvisioningProjection } from "@octogee/core/provisionSteps";
import { NO_BROKER_RECORDS, type BrokerRecords } from "../lib/broker-records.js";
import { RecordingDocuments } from "../test-helpers/recording-documents.js";
import { ProvisioningServiceError } from "@octogee/core/provisioning-service-client";
import {
  createFleetBrokerRoutes,
  createProvisioningServiceReader,
  routeBudget,
  type ProvisionedUserReport,
  type ProvisioningServiceReader,
  type ProvisioningWait,
} from "./fleet-broker/index.js";

const GATEWAY_ID = "shared-blue";
const CHAT = { userId: "mm-alice", teamId: "team-alice", channels: { general: "ch-general", agent: "ch-agent" }, agentBotUserId: "bot-alice" };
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
const READY_CHAT: ProvisioningWait<{ slug: string; chat: typeof CHAT; resource: UserProvisioning }> = {
  ready: true,
  value: { slug: "alice", chat: CHAT, resource: RESOURCE },
};

function stubProvisioning(overrides: Partial<ProvisioningServiceReader> = {}): ProvisioningServiceReader {
  return {
    chat: vi.fn(async () => READY_CHAT),
    git: vi.fn(async () => ({ ready: true as const, value: undefined })),
    agentChatToken: vi.fn(async () => ({ ready: true as const, value: "service-agent-token" })),
    ...overrides,
  };
}

function fixture(options: {
  provisioning?: ProvisioningServiceReader | null;
  mattermostUserId?: string;
  agentDocument?: Record<string, unknown>;
  onUserProvisioned?: (report: ProvisionedUserReport) => Promise<void>;
  mirrorWaitMs?: number;
} = {}) {
  const documents = new RecordingDocuments({
    "users/uid-alice": {
      username: "alice",
      ...(options.mattermostUserId ? { mattermost: { userId: options.mattermostUserId } } : {}),
      provisioning: { openclaw: { gatewayId: GATEWAY_ID, slug: "alice" } },
    },
  });
  const store = createDocumentFixtureStore(documents);
  const sync = vi.fn(async () => []);
  const records: BrokerRecords = {
    ...NO_BROKER_RECORDS,
    userDocuments: {
      ...NO_BROKER_RECORDS.userDocuments,
      account: async () => ({ username: "alice" }),
      agent: async () => options.agentDocument,
    },
    agentIdentity: { ...NO_BROKER_RECORDS.agentIdentity, sync },
  };
  const renderAvatar = vi.fn(async () => Buffer.from("png"));
  const app = express();
  app.use(express.json());
  app.use(((req, _res, next) => {
    req.boundTenant = { kind: "gateway", gatewayId: GATEWAY_ID, tokenSource: "ksa" } as never;
    next();
  }) as RequestHandler);
  app.use("/internal/fleet", createFleetBrokerRoutes({
    store,
    records,
    renderAvatar,
    provisioningService: options.provisioning === undefined ? stubProvisioning() : options.provisioning,
    mirrorWaitMs: options.mirrorWaitMs ?? 50,
    ...(options.onUserProvisioned ? { onUserProvisioned: options.onUserProvisioned } : {}),
  }));
  return { app, store, documents, sync, renderAvatar };
}

const post = (app: express.Express, path: string, body: Record<string, unknown> = {}) =>
  request(app).post(`/internal/fleet/${path}`).send({ gatewayId: GATEWAY_ID, uid: "uid-alice", ...body });

async function putDefaultAgentSecret(store: ReturnType<typeof createDocumentFixtureStore>, personalToken: string, mattermostUserId = "bot-alice") {
  await store.secrets.put("uid-alice", {
    kind: "coach-mattermost",
    secretId: "coachMattermost",
    projectId: null,
    personalToken,
    mattermostUserId,
    createdAt: Date.now(),
    rotatedAt: null,
  });
}

async function mirrorFully(store: ReturnType<typeof createDocumentFixtureStore>) {
  const mmUpdate = mmUpdateFromChatOutputs({ slug: "alice", chat: CHAT, agentChannelName: workspaceDefaultAgentChannelName("alice"), proxyUrl: null });
  await markProvisioningComplete(buildProvisioningContext("uid-alice", { username: "alice" }), mmUpdate, [...RESOURCE.spec.agentIds], noProvisioningProjection, store);
}

installDefaultUserEntitlements();

afterEach(() => {
  vi.unstubAllEnvs();
  vi.restoreAllMocks();
});

describe("POST /internal/fleet/provision-mattermost with provisioning-service as sole owner", () => {
  it("answers mmUpdate from provisioning-service chat outputs and agent token", async () => {
    vi.stubEnv("API_PUBLIC_URL", "https://api.example.test");
    const { app } = fixture();

    const response = await post(app, "provision-mattermost").expect(200);

    expect(response.body).toEqual({
      mmUpdate: {
        "mattermost.userId": "mm-alice",
        "mattermost.username": "alice",
        "mattermost.teamId": "team-alice",
        "mattermost.generalChannelId": "ch-general",
        "mattermost.channelId": "ch-agent",
        "mattermost.dmChannelId": "ch-agent",
        "mattermost.channelName": workspaceDefaultAgentChannelName("alice"),
        "mattermost.proxyUrl": "https://api.example.test",
        "mattermost.coachUserId": "bot-alice",
        _coachPersonalToken: "service-agent-token",
      },
    });
  });

  it("prefers an existing platform coach-mattermost secret without calling agentChatToken", async () => {
    const provisioning = stubProvisioning();
    const { app, store } = fixture({ provisioning });
    await putDefaultAgentSecret(store, "platform-agent-token");

    const response = await post(app, "provision-mattermost").expect(200);

    expect(response.body.mmUpdate._coachPersonalToken).toBe("platform-agent-token");
    expect(provisioning.agentChatToken).not.toHaveBeenCalled();
  });

  it("returns 503 Retry-After when chat is pending", async () => {
    const { app } = fixture({
      provisioning: stubProvisioning({
        chat: vi.fn(async () => ({ ready: false as const, reason: "GenerationNotObserved", retryAfterSeconds: 2 })),
      }),
    });

    const response = await post(app, "provision-mattermost").expect(503);
    expect(response.headers["retry-after"]).toBe("2");
    expect(response.body).toEqual({ error: "provisioning_pending", reason: "GenerationNotObserved" });
  });

  it("returns 409 when provisioning-service is not configured", async () => {
    const { app } = fixture({ provisioning: null });
    const response = await post(app, "provision-mattermost").expect(409);
    expect(response.body).toEqual({ error: "provisioning_service_not_configured" });
  });
});

describe("POST /internal/fleet/set-mattermost-fields and /provisioned", () => {
  it("answers 204 once mirrored, and 503 WaitingForMirror when mirror never arrives inside wait budget", async () => {
    const { app, store } = fixture({ mirrorWaitMs: 25 });
    const pending = await post(app, "set-mattermost-fields", { mmUpdate: { "mattermost.userId": "mm-alice" } }).expect(503);
    expect(pending.body).toEqual({ error: "provisioning_pending", reason: "WaitingForMirror" });

    await mirrorFully(store);
    await post(app, "set-mattermost-fields", { mmUpdate: { "mattermost.userId": "mm-alice" } }).expect(204);
  });

  it("applies default agent look on /provisioned when no custom picture is set", async () => {
    const { app, sync, renderAvatar } = fixture({ agentDocument: { look: DEFAULT_AGENT_LOOK } });

    await post(app, "provisioned", { first: true }).expect(204);

    expect(renderAvatar).toHaveBeenCalledTimes(1);
    expect(sync).toHaveBeenCalledWith("uid-alice", expect.objectContaining({ look: DEFAULT_AGENT_LOOK }), { slug: "alice" });
  });

  it("re-lists cleanly when watchProvisionings answers 410 resource-version-expired", async () => {
    const getProvisioning = vi.fn()
      .mockResolvedValueOnce(null)
      .mockResolvedValueOnce(null)
      .mockResolvedValueOnce(RESOURCE);
    const listProvisionings = vi.fn()
      .mockResolvedValueOnce({ items: [], resourceVersion: "1" })
      .mockResolvedValueOnce({ items: [], resourceVersion: "5" });
    const watchProvisionings = vi.fn()
      .mockRejectedValueOnce(new ProvisioningServiceError(410, "resource-version-expired", "resource version expired"));

    const reader = createProvisioningServiceReader({
      client: {
        getProvisioning,
        getCredential: vi.fn(async () => null),
        listProvisionings,
        watchProvisionings,
      },
    });

    const result = await reader.chat("uid-alice", routeBudget(10_000));
    expect(result).toEqual({
      ready: true,
      value: { slug: "alice", chat: CHAT, resource: RESOURCE },
    });
    expect(listProvisionings).toHaveBeenCalledTimes(2);
    expect(watchProvisionings).toHaveBeenCalledTimes(1);
  });
});
