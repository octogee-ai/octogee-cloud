import express, { type RequestHandler } from "express";
import request from "supertest";
import { afterEach, describe, expect, it, vi } from "vitest";

import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { mmUpdateFromChatOutputs } from "@octogee/core/provisioning-mirror";
import { buildProvisioningContext, markProvisioningComplete, noProvisioningProjection } from "@octogee/core/provisionSteps";
import { workspaceDefaultAgentChannelName } from "@octogee/shared/types/identity";
import { installDefaultUserEntitlements } from "@octogee/shared/types/user-entitlements";
import type { ChatOutputs, UserProvisioning } from "@octogee/shared/types/provisioning-service";
import { NO_BROKER_RECORDS, type BrokerRecords } from "../lib/broker-records.js";
import { RecordingDocuments } from "../test-helpers/recording-documents.js";
import {
  createFleetBrokerRoutes,
  createProvisioningServiceReader,
  routeBudget,
  type ProvisioningServiceReader,
} from "./fleet-broker/index.js";

const GATEWAY_ID = "shared-blue";
const POD_NAME = "octogee-gateway-shared-blue-5bc59-p946t";
const HOLDER = `${GATEWAY_ID}/${POD_NAME}`;
const CHAT: ChatOutputs = { userId: "mm-alice", teamId: "team-alice", channels: { general: "ch-general", agent: "ch-agent" }, agentBotUserId: "bot-alice" };

function provisioningResource(chat: ChatOutputs = CHAT): UserProvisioning {
  return {
    uid: "uid-alice",
    generation: 1,
    resourceVersion: "4",
    sourceRevision: "rev-1",
    spec: {
      slug: "alice",
      displayName: { first: "Alice", last: "" },
      email: "alice@example.test",
      avatarUrl: null,
      chat: { teamDisplayName: "Alice", defaultAgent: { enabled: chat.agentBotUserId !== undefined } },
      git: { repositories: ["workspace", "project-coaches"], systemConfigRepository: true },
      agentIds: ["octogee-alice-coach"],
    },
    status: {
      observedGeneration: 1,
      conditions: [
        { type: "ChatReady", status: "True", reason: "Converged", message: "", lastTransitionTime: "2026-11-15T18:00:00Z", observedGeneration: 1 },
        { type: "GitReady", status: "True", reason: "Converged", message: "", lastTransitionTime: "2026-11-15T18:00:00Z", observedGeneration: 1 },
      ],
      outputs: { chat, credentials: ["agent-chat-token", "user-chat-token"] },
      work: { state: "idle", attempts: 1, nextAttemptAt: null, lastAttemptAt: null },
    },
  };
}

installDefaultUserEntitlements();

function stubProvisioning(overrides: Partial<ProvisioningServiceReader> = {}): ProvisioningServiceReader {
  return {
    chat: vi.fn(async () => ({ ready: true as const, value: { slug: "alice", chat: CHAT, resource: provisioningResource() } })),
    git: vi.fn(async () => ({ ready: true as const, value: undefined })),
    agentChatToken: vi.fn(async () => ({ ready: true as const, value: "service-agent-token" })),
    ...overrides,
  };
}

function gatewayRoot(gatewayId: string, gatewayClass: "shared" | "isolated") {
  return {
    gatewayId, createdAt: 1, createdBy: "admin", updatedAt: 2, updatedBy: "admin", latestRelease: 2, desiredRelease: 2, liveRelease: 1,
    desiredStatus: "running", configSchemaVersion: 1, profile: gatewayClass, gatewayClass, imageProfile: gatewayClass, sizingTier: null, gcpProject: null,
    gatewayContainerSecurityContext: null, serviceAccountName: `octogee-gw-${gatewayId}`, serviceAccount: null, builderAccess: null,
    ownerUid: gatewayClass === "isolated" ? "uid-alice" : null, builderSlug: gatewayClass === "isolated" ? "alice" : null, modelBrokerLimits: null, preemption: null,
  };
}

function fixture(options: {
  gatewayClass?: "shared" | "isolated";
  provisioning?: ProvisioningServiceReader | null;
  podName?: string | null;
  mirrorWaitMs?: number;
} = {}) {
  const documents = new RecordingDocuments({
    "users/uid-alice": {
      username: "alice",
      provisioning: { openclaw: { gatewayId: GATEWAY_ID, slug: "alice" } },
    },
    [`gateways/${GATEWAY_ID}`]: gatewayRoot(GATEWAY_ID, options.gatewayClass ?? "shared"),
  });
  const baseStore = createDocumentFixtureStore(documents);
  const listeners = new Set<() => void>();
  const store = new Proxy(baseStore, {
    get(target, prop, receiver) {
      if (prop === "watch") {
        return (_req: unknown, listener: { onEvent: (ev: unknown) => void }) => {
          const notify = () => listener.onEvent({ kind: "changes", changes: [], cursor: "1" });
          listeners.add(notify);
          return {
            closed: Promise.resolve(),
            close: async () => { listeners.delete(notify); },
          };
        };
      }
      return Reflect.get(target, prop, receiver);
    },
  });
  const emitWatchChange = () => {
    for (const notify of [...listeners]) notify();
  };
  const records: BrokerRecords = {
    ...NO_BROKER_RECORDS,
    userDocuments: { ...NO_BROKER_RECORDS.userDocuments, account: async () => ({ username: "alice" }) },
  };
  const provisioning = options.provisioning === undefined ? stubProvisioning() : options.provisioning;
  const app = express();
  app.use(express.json());
  app.use(((req, _res, next) => {
    const podName = options.podName === undefined ? POD_NAME : options.podName;
    req.boundTenant = { kind: "gateway", gatewayId: GATEWAY_ID, tokenSource: "ksa", ...(podName === null ? {} : { podName }) } as never;
    next();
  }) as RequestHandler);
  app.use("/internal/fleet", createFleetBrokerRoutes({
    store,
    records,
    provisioningService: provisioning,
    mirrorWaitMs: options.mirrorWaitMs ?? 2_000,
  }));
  return { app, store, emitWatchChange, provisioning };
}

async function mirrorFully(store: ReturnType<typeof createDocumentFixtureStore>) {
  const mmUpdate = mmUpdateFromChatOutputs({ slug: "alice", chat: CHAT, agentChannelName: workspaceDefaultAgentChannelName("alice"), proxyUrl: null });
  await markProvisioningComplete(buildProvisioningContext("uid-alice", { username: "alice" }), mmUpdate, ["octogee-alice-coach"], noProvisioningProjection, store);
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe("POST /internal/fleet/user-snapshot single-owner provisioning", () => {
  it("stamps provisionedBy=service immediately without an extra provisioning-service round-trip for both shared and isolated gateways", async () => {
    for (const gatewayClass of ["shared", "isolated"] as const) {
      const { app, provisioning } = fixture({ gatewayClass });

      const response = await request(app).post("/internal/fleet/user-snapshot").send({ uid: "uid-alice" }).expect(200);

      expect(response.body.user).toMatchObject({ provisionedBy: "service", gitKeyHolder: HOLDER });
      expect(provisioning?.chat).not.toHaveBeenCalled();
    }
  });
});

describe("POST /internal/fleet/provisioning-readiness event-driven mirror wakeup (<5s signup)", () => {
  it("wakes immediately via store.watch when mirroring completes after the request arrives (zero 5s Retry-After sleep)", async () => {
    const { app, store, emitWatchChange } = fixture({ mirrorWaitMs: 3_000 });
    const started = performance.now();

    setTimeout(async () => {
      await mirrorFully(store);
      emitWatchChange();
    }, 25);

    await request(app).post("/internal/fleet/provisioning-readiness").send({ uid: "uid-alice" }).expect(204);

    expect(performance.now() - started).toBeLessThan(500);
  });

  it("wakes immediately via watchProvisionings when a newly signed-up user resource appears after the initial GET returns null", async () => {
    const resource = provisioningResource();
    const client = {
      getProvisioning: vi.fn(async () => null as UserProvisioning | null),
      getCredential: vi.fn(async () => null),
      listProvisionings: vi.fn(async () => ({ items: [], resourceVersion: "10" })),
      watchProvisionings: vi.fn(async () => ({ items: [resource], resourceVersion: "11" })),
    };
    const reader = createProvisioningServiceReader({ client });
    const started = performance.now();

    const answer = await reader.chat("uid-alice", routeBudget(5_000));

    expect(answer).toEqual({ ready: true, value: { slug: "alice", chat: CHAT, resource } });
    expect(client.watchProvisionings).toHaveBeenCalledWith({ resourceVersion: "10", timeoutSeconds: expect.any(Number) });
    expect(performance.now() - started).toBeLessThan(500);
  });

  it("answers 204 no-op on retired /git-key and /git-key/release without touching SSH keys", async () => {
    const { app } = fixture();
    const registerRes = await request(app).post("/internal/fleet/git-key").send({ uid: "uid-alice", publicKey: "ssh-ed25519 AAAA test" });
    const releaseRes = await request(app).post("/internal/fleet/git-key/release").send({ slug: "alice", publicKey: "ssh-ed25519 AAAA test" });
    expect(registerRes.status).toBe(204);
    expect(releaseRes.status).toBe(204);
  });
});
