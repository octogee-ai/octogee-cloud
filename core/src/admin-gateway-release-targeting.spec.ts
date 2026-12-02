import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { releasePayloadHash, type ReleasePayload } from "@octogee/shared/types/gateway-releases";
import { SHARED_POOL_SCALER_CREATOR } from "@octogee/shared/types/shared-gateway-pool";
import { createDocumentFixtureStore, FIXTURE_SIZING_PROFILES } from "@octogee/core-testing/journal-store";
import { addAdminFleetRoutes } from "./admin-fleet-router.js";
import {
  centralGatewayReleasePayload,
  ReleaseDigestManifestNotFoundError,
  type CentralReleaseAuthority,
  type ReleaseDigestManifest,
} from "./artifact-registry.js";
import { noUserAccounts } from "./user-account.js";

type Data = Record<string, unknown>;

const SOURCE_SHA_A = "a".repeat(40);
const SOURCE_SHA_B = "b".repeat(40);
const OPENCLAW_SHA_B = "c".repeat(40);
const REPO = "us-central1-docker.pkg.dev/octogee/octogee";
const DIGEST_GW = `sha256:${"1".repeat(64)}`;
const DIGEST_BUILDER = `sha256:${"2".repeat(64)}`;
const DIGEST_EDGE = `sha256:${"3".repeat(64)}`;
const MANIFEST_DIGEST = `sha256:${"9".repeat(64)}`;

const MANIFEST_B: ReleaseDigestManifest = {
  sourceSha: SOURCE_SHA_B,
  manifestDigest: MANIFEST_DIGEST,
  openclawVersion: "2026.11.11",
  openclawSourceSha: OPENCLAW_SHA_B,
  openclawUpstreamRef: "main",
  repository: REPO,
  surfaces: {
    gateway: {
      "octogee-gateway": DIGEST_GW,
      "octogee-gateway-builder": DIGEST_BUILDER,
      "gateway-edge": DIGEST_EDGE,
    },
    platform: {},
  },
};

const PAYLOAD_B = centralGatewayReleasePayload(MANIFEST_B);
const PAYLOAD_OLD: ReleasePayload = {
  imageRepository: `${REPO}/octogee-gateway`,
  imageTag: `aaaaaaa-oc2026.11.10@sha256:${"4".repeat(64)}`,
  openclawSourceSha: "d".repeat(40),
  profileImages: {
    isolated: {
      imageRepository: `${REPO}/octogee-gateway-builder`,
      imageTag: `aaaaaaa-oc2026.11.10@sha256:${"5".repeat(64)}`,
    },
  },
  gatewayEdgeImage: {
    imageRepository: `${REPO}/gateway-edge`,
    imageTag: `aaaaaaa-oc2026.11.10@sha256:${"6".repeat(64)}`,
  },
};

function mockAuthority(manifests: Record<string, ReleaseDigestManifest> = { [SOURCE_SHA_B]: MANIFEST_B }) {
  const resolveManifest = vi.fn(async (sha: string) => {
    const found = manifests[sha];
    if (!found) throw new ReleaseDigestManifestNotFoundError(sha);
    return found;
  });
  const authority: CentralReleaseAuthority = {
    resolveManifest,
    aliasesFor: () => [],
    keepTagsFor: () => [],
    ensureAliases: async () => [],
  };
  return { authority, resolveManifest };
}

function gatewayRoot(gatewayId: string, overrides: Data = {}): Data {
  return {
    gatewayId,
    createdAt: 1,
    createdBy: "operator:chris",
    updatedAt: 10,
    updatedBy: "operator:chris",
    configSchemaVersion: 1,
    profile: null,
    gatewayClass: "shared",
    imageProfile: "standard",
    sizingTier: null,
    gcpProject: null,
    gatewayContainerSecurityContext: null,
    serviceAccountName: null,
    serviceAccount: null,
    builderAccess: null,
    ownerUid: null,
    builderSlug: null,
    modelBrokerLimits: null,
    allocation: null,
    latestRelease: 1,
    desiredRelease: 1,
    liveRelease: 1,
    desiredStatus: "running",
    ...overrides,
  };
}

function releaseDoc(gatewayId: string, payload: ReleasePayload, release = 1): Data {
  return {
    gatewayId,
    release,
    createdAt: 1,
    createdBy: "test",
    sourceRelease: null,
    note: null,
    payloadHash: releasePayloadHash(payload),
    payload,
  };
}

function harness(seed: Record<string, Data>, opts: {
  releaseAuthority?: CentralReleaseAuthority;
  releaseEnvironment?: "test" | "prod" | null;
  platformArtifact?: ReleasePayload;
  accounts?: { get: (uid: string) => Promise<unknown> };
} = {}) {
  const records = new Map<string, Data>(Object.entries(structuredClone(seed)));
  const store = createDocumentFixtureStore(records, { serializeTransactions: true });
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    Object.assign(req, { uid: "automation@example.iam.gserviceaccount.com", isAdmin: true });
    next();
  });
  addAdminFleetRoutes(app, {
    accounts: (opts.accounts ?? noUserAccounts) as never,
    store,
    logger: { info: vi.fn(), warn: vi.fn() },
    provisionGatewayAuthSecret: vi.fn(async () => ({})),
    listGatewayBuilds: vi.fn(async () => []),
    releaseEnvironment: opts.releaseEnvironment === undefined ? "test" : opts.releaseEnvironment,
    releaseAuthority: opts.releaseAuthority,
    platformArtifact: opts.platformArtifact ?? PAYLOAD_OLD,
    suspendAuthUser: vi.fn(async () => undefined),
    revokeConnectorGrantsForUser: vi.fn(async () => undefined),
    isolated: {
      namespace: "octogee-test",
      sourceRecoveryPending: () => false,
      ensureAuthSecret: vi.fn(async () => undefined),
      readGatewayPodDiagnostics: vi.fn(async () => ({ status: "missing", totalPods: 0 })),
    },
  });
  app.use((error: Error, _req: express.Request, res: express.Response, _next: express.NextFunction) => {
    res.status(500).json({ error: error.message });
  });
  return { app, records, store };
}

describe("GET /gateway-releases/:sourceSha", () => {
  it("resolves an immutable gateway release and caches subsequent lookups per authority", async () => {
    const { authority, resolveManifest } = mockAuthority();
    const h = harness({}, { releaseAuthority: authority });

    const first = await request(h.app).get(`/gateway-releases/${SOURCE_SHA_B}`).expect(200);
    const second = await request(h.app).get(`/gateway-releases/${SOURCE_SHA_B}`).expect(200);

    expect(first.body).toEqual({
      sourceSha: SOURCE_SHA_B,
      manifestDigest: MANIFEST_DIGEST,
      openclawVersion: "2026.11.11",
      openclawSourceSha: OPENCLAW_SHA_B,
      openclawUpstreamRef: "main",
      payloadHash: releasePayloadHash(PAYLOAD_B),
      payload: PAYLOAD_B,
    });
    expect(second.body).toEqual(first.body);
    expect(resolveManifest).toHaveBeenCalledTimes(1);
  });

  it("rejects malformed, missing, and unconfigured release lookups", async () => {
    const { authority } = mockAuthority();
    const h = harness({}, { releaseAuthority: authority });

    await request(h.app).get("/gateway-releases/not-a-sha").expect(400);
    await request(h.app).get(`/gateway-releases/${SOURCE_SHA_A}`).expect(404);

    const unconfigured = harness({}, { releaseAuthority: undefined });
    await request(unconfigured.app).get(`/gateway-releases/${SOURCE_SHA_B}`).expect(503);
  });
});

describe("GET /fleet/state gatewayReleases", () => {
  it("reports per-gateway release summaries for all non-retired shared and isolated gateways", async () => {
    const h = harness({
      "gateways/shared-1a54965577b1a": gatewayRoot("shared-1a54965577b1a"),
      "gateways/shared-1a54965577b1a/releases/1": releaseDoc("shared-1a54965577b1a", PAYLOAD_B),
      "gateways/alice-m-12345678": gatewayRoot("alice-m-12345678", {
        gatewayClass: "isolated",
        imageProfile: "isolated",
        desiredStatus: "paused",
        ownerUid: "uid-alice",
        builderSlug: "alice",
      }),
      "gateways/alice-m-12345678/releases/1": releaseDoc("alice-m-12345678", PAYLOAD_OLD),
      "gateways/bob-s-retired": gatewayRoot("bob-s-retired", {
        gatewayClass: "isolated",
        desiredStatus: "retired",
        ownerUid: "uid-bob",
      }),
      "gateways/bob-s-retired/releases/1": releaseDoc("bob-s-retired", PAYLOAD_OLD),
    });

    const full = await request(h.app).get("/fleet/state").expect(200);
    const sectioned = await request(h.app).get("/fleet/state?sections=releases").expect(200);

    const expected = {
      "shared-1a54965577b1a": {
        latestRelease: 1,
        liveRelease: 1,
        latestPayloadHash: releasePayloadHash(PAYLOAD_B),
        livePayloadHash: releasePayloadHash(PAYLOAD_B),
        imageTag: PAYLOAD_B.imageTag,
        builderImageTag: PAYLOAD_B.profileImages && "isolated" in PAYLOAD_B.profileImages ? PAYLOAD_B.profileImages.isolated.imageTag : null,
        gatewayEdgeImageTag: PAYLOAD_B.gatewayEdgeImage?.imageTag ?? null,
        openclawSourceSha: OPENCLAW_SHA_B,
      },
      "alice-m-12345678": {
        latestRelease: 1,
        liveRelease: 1,
        latestPayloadHash: releasePayloadHash(PAYLOAD_OLD),
        livePayloadHash: releasePayloadHash(PAYLOAD_OLD),
        imageTag: PAYLOAD_OLD.imageTag,
        builderImageTag: PAYLOAD_OLD.profileImages && "isolated" in PAYLOAD_OLD.profileImages ? PAYLOAD_OLD.profileImages.isolated.imageTag : null,
        gatewayEdgeImageTag: PAYLOAD_OLD.gatewayEdgeImage?.imageTag ?? null,
        openclawSourceSha: PAYLOAD_OLD.openclawSourceSha ?? null,
      },
    };
    expect(full.body.gatewayReleases).toEqual(expected);
    expect(sectioned.body.gatewayReleases).toEqual(expected);
    expect(Object.keys(full.body.latestReleasePayloadHashes)).toEqual(["shared-1a54965577b1a"]);
  });
});

describe("POST /shared-gateways with explicit sourceSha and operator-added replacements", () => {
  it.each(["shared-1a54965577b1a", "operator-pool"])("mints the requested release to replace operator-added %s", async (source) => {
    const { authority } = mockAuthority();
    const h = harness({
      [`gateways/${source}`]: gatewayRoot(source, { createdBy: "operator:chris" }),
      [`gateways/${source}/releases/1`]: releaseDoc(source, PAYLOAD_OLD),
      "glmControllerState/sharedPoolScaler": { schemaVersion: 1, actionSequence: 2, lastActionAt: 5, replacements: [] },
    }, { releaseAuthority: authority, platformArtifact: PAYLOAD_OLD });

    const res = await request(h.app).post("/shared-gateways").send({
      gatewayId: "shared-cccccccccccc",
      reason: "platform-replacement",
      replacesGatewayId: source,
      sourceSha: SOURCE_SHA_B,
      automationState: {
        expectedSequence: 2,
        replacements: [{ sourceGatewayId: source, targetGatewayId: "shared-cccccccccccc", updatedAt: 100 }],
      },
    }).expect(202);

    expect(res.body).toMatchObject({ gatewayId: "shared-cccccccccccc", automationSequence: 3 });
    expect(h.records.get("gateways/shared-cccccccccccc/releases/1")).toMatchObject({
      payload: PAYLOAD_B,
      payloadHash: releasePayloadHash(PAYLOAD_B),
    });
    expect(h.records.get(`glmOperations/${res.body.operationId}`)).toMatchObject({
      kind: "add-gateway",
      createdBy: SHARED_POOL_SCALER_CREATOR,
      input: {
        gatewayId: "shared-cccccccccccc",
        sourceSha: SOURCE_SHA_B,
        manifestDigest: MANIFEST_DIGEST,
        imageTag: PAYLOAD_B.imageTag,
        replacesGatewayId: source,
      },
    });
  });

  it("rejects an unknown or malformed sourceSha without writing state", async () => {
    const { authority } = mockAuthority();
    const h = harness({}, { releaseAuthority: authority });

    await request(h.app).post("/shared-gateways").send({
      gatewayId: "shared-cccccccccccc",
      reason: "minimum-replicas",
      sourceSha: "short",
      automationState: { expectedSequence: null, replacements: [] },
    }).expect(400);

    await request(h.app).post("/shared-gateways").send({
      gatewayId: "shared-cccccccccccc",
      reason: "minimum-replicas",
      sourceSha: SOURCE_SHA_A,
      automationState: { expectedSequence: null, replacements: [] },
    }).expect(404);

    expect(h.records.has("gateways/shared-cccccccccccc")).toBe(false);
  });
});

describe("isolated gateway explicit sourceSha targeting", () => {
  it("allocates a fresh isolated builder on the requested sourceSha instead of copying the shared gateway build", async () => {
    const { authority } = mockAuthority();
    const h = harness({
      "config/orchestrator": {
        placementAutomationOwner: "client",
        placementAutomationYieldedAt: 1_000,
        defaultGatewayId: "shared-old",
        sharedGatewayIds: ["shared-old"],
        sizingProfiles: {
          ...FIXTURE_SIZING_PROFILES,
          default: { isolation: "isolated", sizingTier: "s", computer: { runtime: "cluster", homeSizeGiB: 4 }, fallbackStorageGb: null },
        },
      },
      "gateways/shared-old": gatewayRoot("shared-old"),
      "gateways/shared-old/releases/1": releaseDoc("shared-old", PAYLOAD_OLD),
      "gateways/shared-old/assignments/uid-alice": {
        uid: "uid-alice", slug: "alice", gatewayId: "shared-old", source: "onboarding", state: "serving", epoch: 4,
        createdAt: 1, updatedAt: 1, updatedByOperationId: null,
      },
      "users/uid-alice": {
        username: "alice",
        provisioning: {
          status: "complete",
          openclaw: {
            gatewayId: "shared-old",
            slug: "alice",
            activationLease: {
              leaseId: "lease-one",
              generation: 1,
              status: "requested",
              cause: "run-start",
              builderSlug: "alice",
              sourceGatewayId: "shared-old",
              sourceAssignmentEpoch: 4,
              entitlementTier: "default",
              sizingTier: "s",
              requestedAt: 10_000,
            },
          },
        },
      },
    }, {
      releaseAuthority: authority,
      accounts: {
        get: async (uid: string) => ({ uid, username: "alice", email: null, displayName: null, lastActive: null, planInputs: {}, usage: {}, mattermostUsername: null }),
      },
    });

    const res = await request(h.app).post("/users/uid-alice/isolated-gateway/allocate").send({
      leaseId: "lease-one",
      generation: 1,
      sourceGatewayId: "shared-old",
      sourceAssignmentEpoch: 4,
      sizingKey: "default",
      sizingTier: "s",
      sourceSha: SOURCE_SHA_B,
    }).expect(200);

    const gatewayId = res.body.gatewayId as string;
    expect(res.body).toMatchObject({ uid: "uid-alice", outcome: "allocated" });
    expect(h.records.get(`gateways/${gatewayId}/releases/1`)).toMatchObject({
      payload: PAYLOAD_B,
      payloadHash: releasePayloadHash(PAYLOAD_B),
    });
  });

  it("allows operator isolated gateway creation with an explicit sourceSha", async () => {
    const { authority } = mockAuthority();
    const h = harness({
      "config/orchestrator": {
        defaultGatewayId: "shared-old",
        sharedGatewayIds: ["shared-old"],
        sizingProfiles: FIXTURE_SIZING_PROFILES,
      },
      "gateways/shared-old": gatewayRoot("shared-old"),
      "gateways/shared-old/releases/1": releaseDoc("shared-old", PAYLOAD_OLD),
      "gateways/shared-old/assignments/uid-lin": {
        uid: "uid-lin", slug: "lin", gatewayId: "shared-old", source: "onboarding", state: "serving", epoch: 3,
        createdAt: 1, updatedAt: 1, updatedByOperationId: null,
      },
      "users/uid-lin": {
        username: "lin",
        provisioning: { status: "complete", openclaw: { slug: "lin", status: "complete", gatewayId: "shared-old" } },
      },
    }, { releaseAuthority: authority });

    const res = await request(h.app).post("/users/uid-lin/isolated-gateway").send({
      sizingProfile: "hobby",
      sourceSha: SOURCE_SHA_B,
    }).expect(202);

    const gatewayId = res.body.gatewayId as string;
    expect(h.records.get(`gateways/${gatewayId}/releases/1`)).toMatchObject({
      payload: PAYLOAD_B,
      payloadHash: releasePayloadHash(PAYLOAD_B),
    });
  });

  it("refuses an automated rollout after Cloud accepted an owner release selection and preserves manual deploy", async () => {
    const { authority } = mockAuthority();
    const id = "alice-m-12345678";
    const h = harness({
      [`gateways/${id}`]: gatewayRoot(id, { gatewayClass: "isolated", imageProfile: "isolated", ownerUid: "uid-alice", builderSlug: "alice" }),
      [`gateways/${id}/releases/1`]: releaseDoc(id, PAYLOAD_OLD),
      "glmOperations/rebuild": { id: "rebuild", kind: "migrate-user", status: "pending", origin: "operator", inputUid: "uid-alice",
        input: { uid: "uid-alice", source: "operator-durable-rebuild", durableRebuild: true }, createdBy: "operator", createdAt: 1,
        startedAt: null, completedAt: null, steps: [] },
    }, { releaseAuthority: authority });
    const deploy = () => request(h.app).post(`/gateways/${id}/deploy`);
    await deploy().send({ sourceSha: SOURCE_SHA_B, environmentBuilderOwnerUid: "uid-other" }).expect(409);
    const result = await deploy().send({ sourceSha: SOURCE_SHA_B, environmentBuilderOwnerUid: "uid-alice" }).expect(409);
    expect(result.body.error).toContain("release selection");
    expect(h.records.get(`gateways/${id}/releases/2`)).toBeUndefined();
    await deploy().send({ sourceSha: SOURCE_SHA_B }).expect(202);
  });

  it("queues parked guest release prewarm, reports already-current, and rejects ineligible gateways", async () => {
    const { authority } = mockAuthority();
    const h = harness({
      "gateways/alice-m-12345678": gatewayRoot("alice-m-12345678", {
        gatewayClass: "isolated",
        imageProfile: "isolated",
        sizingTier: "m",
        sizingProfile: "pro",
        desiredStatus: "paused",
        ownerUid: "uid-alice",
        builderSlug: "alice",
        allocation: { kind: "disposable-builder", schemaVersion: 1, leaseId: "lease-1", generation: 1, claimedByUid: "uid-alice" },
      }),
      "gateways/alice-m-12345678/releases/1": releaseDoc("alice-m-12345678", PAYLOAD_OLD),
      "glmGateways/alice-m-12345678": {
        docKind: "runtime",
        gatewayId: "alice-m-12345678",
        release: 1,
        lifecycle: "paused",
        runtime: "gce-vm",
        vm: { instanceId: "vm-1", status: "SUSPENDED" },
        helm: {},
        heartbeat: { status: "ready", version: "aaaaaaa", mountedCustomers: [], lastHeartbeatAt: 1_000 },
      },
      "users/uid-alice": {
        username: "alice",
        provisioning: { status: "complete", openclaw: { slug: "alice", gatewayId: "shared-old" } },
      },
    }, { releaseAuthority: authority });

    const queued = await request(h.app)
      .post("/isolated-gateways/alice-m-12345678/prewarm-guest-release")
      .send({ uid: "uid-alice", sourceSha: SOURCE_SHA_B })
      .expect(202);

    expect(queued.body).toMatchObject({
      gatewayId: "alice-m-12345678",
      uid: "uid-alice",
      sourceSha: SOURCE_SHA_B,
      status: "queued",
    });
    expect(h.records.get(`glmOperations/${queued.body.operationId}`)).toMatchObject({
      kind: "prewarm-gateway",
      status: "pending",
      input: {
        uid: "uid-alice",
        gatewayId: "alice-m-12345678",
        mode: "guest-release",
        sourceSha: SOURCE_SHA_B,
        payload: PAYLOAD_B,
      },
    });

    await request(h.app)
      .post("/isolated-gateways/alice-m-12345678/prewarm-guest-release")
      .send({ uid: "uid-wrong", sourceSha: SOURCE_SHA_B })
      .expect(409);
  });
});
