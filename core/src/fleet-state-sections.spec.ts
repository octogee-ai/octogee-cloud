import { readFileSync } from "node:fs";
import { Compile } from "typebox/schema";
import express from "express";
import request from "supertest";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { releasePayloadHash, type ReleasePayload } from "@octogee/shared/types/gateway-releases";
import { SHARED_POOL_SCALER_CREATOR } from "@octogee/shared/types/shared-gateway-pool";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { addAdminFleetRoutes, createAdminFleetMutationRunner } from "./admin-fleet-router.js";
import { centralGatewayReleasePayload, type ReleaseDigestManifest } from "./artifact-registry.js";
import { addAdminSharedPoolRoutes, readFleetState } from "./admin-shared-pool-router.js";
import { FLEET_STATE_SECTIONS, readFleetStateSections, type GatewayKubernetesReader, type SourceRecoveryPendingReader } from "./fleet-state-sections.js";
import type { PlatformStateStore } from "./platform-state/store.js";

type Data = Record<string, unknown>;

const records = new Map<string, Data>();
const NOW = 2_000_000;
const CONTROLLER_STARTED_AT = 100;
const PLATFORM: ReleasePayload = { imageRepository: "registry.example/gateway", imageTag: `abc1234@sha256:${"a".repeat(64)}` };
const PREVIOUS: ReleasePayload = { imageRepository: "registry.example/gateway", imageTag: `def5678@sha256:${"d".repeat(64)}` };
const manifest: ReleaseDigestManifest = {
  sourceSha: "a".repeat(40), manifestDigest: `sha256:${"e".repeat(64)}`, openclawVersion: "2026.12.8",
  openclawSourceSha: "b".repeat(40), repository: "registry.example/images",
  surfaces: { gateway: {
    "octogee-gateway": `sha256:${"a".repeat(64)}`, "octogee-gateway-builder": `sha256:${"b".repeat(64)}`,
    "gateway-edge": `sha256:${"c".repeat(64)}`,
  }, platform: {} },
};

const reader: GatewayKubernetesReader = (runtime) => runtime === null
  ? { kubernetes: { status: "unknown", totalPods: null, readyPods: null, ageMs: null }, kubernetesObservedAt: null }
  : { kubernetes: { status: "ready", totalPods: 1, readyPods: 1, ageMs: 5 }, kubernetesObservedAt: NOW - 5 };

function store(): PlatformStateStore {
  return createDocumentFixtureStore(records, { serializeTransactions: true });
}

function app(options: { readInstalledSharedRelease?: () => Promise<boolean>; platformStore?: PlatformStateStore; readGatewayKubernetes?: GatewayKubernetesReader; sourceRecoveryPending?: SourceRecoveryPendingReader } = {}) {
  const platformStore = options.platformStore ?? store();
  const server = express();
  server.use(express.json());
  addAdminSharedPoolRoutes(server, {
    store: platformStore,
    platformArtifact: PLATFORM,
    releaseEnvironment: "test",
    releaseAuthority: { resolveManifest: async () => manifest, aliasesFor: vi.fn(), keepTagsFor: vi.fn(), ensureAliases: vi.fn() },
    readInstalledSharedRelease: options.readInstalledSharedRelease,
    controllerStartedAt: CONTROLLER_STARTED_AT,
    journal: createAdminFleetMutationRunner(platformStore),
    now: () => NOW,
    ...(options.readGatewayKubernetes ? { readGatewayKubernetes: options.readGatewayKubernetes } : {}),
    ...(options.sourceRecoveryPending ? { sourceRecoveryPending: options.sourceRecoveryPending } : {}),
  });
  server.use((error: Error, _req: express.Request, res: express.Response, _next: express.NextFunction) => {
    res.status(500).json({ error: error.message });
  });
  return server;
}

function root(gatewayId: string, overrides: Data = {}): Data {
  return {
    gatewayId, createdAt: 1, createdBy: SHARED_POOL_SCALER_CREATOR, updatedAt: 10, updatedBy: "test", configSchemaVersion: 1,
    profile: null, gatewayClass: "shared", imageProfile: "standard", sizingTier: null, gcpProject: null,
    gatewayContainerSecurityContext: null, serviceAccountName: null, serviceAccount: null, builderAccess: null,
    ownerUid: null, builderSlug: null, modelBrokerLimits: null, allocation: null,
    latestRelease: 1, desiredRelease: 1, liveRelease: 1, desiredStatus: "running", ...overrides,
  };
}

function seedGateway(gatewayId: string, overrides: Data = {}, payload: ReleasePayload = PLATFORM, withRuntime = true): void {
  records.set(`gateways/${gatewayId}`, root(gatewayId, overrides));
  records.set(`gateways/${gatewayId}/releases/1`, {
    gatewayId, release: 1, createdAt: 1, createdBy: "test", sourceRelease: null, note: null, payloadHash: releasePayloadHash(payload), payload,
  });
  if (withRuntime) {
    records.set(`glmGateways/${gatewayId}`, {
      docKind: "runtime", gatewayId, release: 1, lifecycle: "serving",
      helm: { imageRepository: payload.imageRepository, imageTag: payload.imageTag },
      heartbeat: { status: "ready", version: "abc1234", mountedCustomers: [], lastHeartbeatAt: NOW },
    });
  }
}

const LEASE = { leaseId: "lease-1", generation: 2, status: "provisioning", targetGatewayId: "gw-isolated", sourceGatewayId: "shared-aaaaaaaaaaaa", sourceAssignmentEpoch: 3 };

function seedUsers(): void {
  records.set("users/uid-a", {
    username: "alice",
    onboardingStep: "complete",
    accountLifecycle: { status: "active" },
    provisioning: {
      status: "complete",
      openclaw: {
        gatewayId: "shared-aaaaaaaaaaaa", gatewayProfile: "standard", status: "complete", managedBy: "operator",
        activationLease: LEASE, migration: { operationId: "op-m" }, runtimeReset: { operationId: "op-r" },
        greeting: { sent: true },
      },
      computer: { instanceId: "vm-1" },
      homeMigration: { step: "copy" },
      homeStorage: { bytes: 10 },
      homeCapacity: { gb: 30 },
      homeErasure: [{ at: 1 }],
      computerRecovery: { operationId: "op-c", gatewayId: "gw-isolated" },
    },
  });
  records.set("users/uid-b", { username: "bob", onboardingStep: "complete", provisioning: { status: "complete" } });
}

function seedOperations(): void {
  records.set("glmOperations/migrate-pending", { kind: "migrate-user", status: "pending", createdBy: "x", createdAt: 1, input: { uid: "uid-a" }, steps: [] });
  records.set("glmOperations/migrate-running", { kind: "migrate-user", status: "running", createdBy: "x", createdAt: 2, startedAt: 3, input: { uid: "uid-b" }, steps: [] });
  records.set("glmOperations/migrate-done", { kind: "migrate-user", status: "succeeded", createdBy: "x", createdAt: 1, input: { uid: "uid-a" }, steps: [] });
  records.set("glmOperations/restart-pending", { kind: "restart-gateway", status: "pending", createdBy: "x", createdAt: 1, input: { gatewayId: "shared-aaaaaaaaaaaa" }, steps: [] });
}

function seedFleet(): void {
  seedGateway("shared-aaaaaaaaaaaa");
  seedGateway("shared-bbbbbbbbbbbb", {}, PREVIOUS);
  seedGateway("shared-cccccccccccc", { desiredStatus: "draining" });
  seedGateway("gw-isolated", { gatewayClass: "isolated", profile: "builder", ownerUid: "uid-a" }, PLATFORM, false);
  records.set("gateways/shared-aaaaaaaaaaaa/assignments/uid-a", {
    uid: "uid-a", gatewayId: "shared-aaaaaaaaaaaa", slug: "alice", source: "repair", state: "serving", epoch: 3, createdAt: 1, updatedAt: 1, updatedByOperationId: null,
  });
  records.set("glmControllerState/sharedPoolScaler", { schemaVersion: 1, actionSequence: 3, lastActionAt: 5, replacements: [] });
  seedUsers();
  seedOperations();
}

beforeEach(() => {
  records.clear();
  records.set("config/orchestrator", { sharedGatewayAutoscaling: { enabled: true, buildersPerGateway: 4 } });
});

describe("GET /fleet/state wire contract", () => {
  const schema = JSON.parse(readFileSync(new URL("../../docs/contracts/fleet-state.schema.json", import.meta.url), "utf8"));
  const response = Compile(schema);
  const error = Compile(schema.$defs.error);

  it("accepts the documented client examples", () => {
    for (const example of schema.examples) expect(response.Errors(example)[1]).toEqual([]);
  });

  it.each(["", ...FLEET_STATE_SECTIONS, FLEET_STATE_SECTIONS.join(",")])("validates the live response for %j", async selection => {
    seedFleet();
    const path = selection ? "/fleet/state?sections=" + selection : "/fleet/state";
    const result = await request(app()).get(path).expect(200);
    expect(response.Errors(result.body)[1]).toEqual([]);
    if (selection) {
      expect(result.body.sections).toEqual(selection.split(","));
      const missing = selection === "releases" ? "gatewayReleases" : selection.split(",")[0]!;
      const incomplete = { ...result.body };
      delete incomplete[missing];
      expect(response.Check(incomplete)).toBe(false);
    }
  });

  it("rejects missing selections, incomplete release data and malformed items", async () => {
    seedFleet();
    const { body } = await request(app()).get("/fleet/state?sections=releases,users").expect(200);
    expect(response.Check({ ...body, sections: [...body.sections, "operations"] })).toBe(false);
    expect(response.Check({ ...body, users: [{}] })).toBe(false);
    expect(response.Check({ ...body, gatewayReleases: { "shared-a": {} } })).toBe(false);
    expect(response.Check({ generatedAt: NOW, fleetControllerStartedAt: null, users: [] })).toBe(false);
  });

  it("validates the target-bound assessment and requires a payload hash", async () => {
    seedFleet();
    const { body } = await request(app()).get(`/fleet/state?sections=releases&targetSourceSha=${manifest.sourceSha}`).expect(200);
    expect(response.Errors(body)[1]).toEqual([]);
    expect(response.Check({ ...body, gatewayReleaseAssessment: { ...body.gatewayReleaseAssessment, payloadHash: null } })).toBe(false);
  });

  it.each(["sections=unknown", "operationStatus=bogus", "sections=users&targetSourceSha=bad"])("validates the 400 body for %s", async query => {
    const { body } = await request(app()).get("/fleet/state?" + query).expect(400);
    expect(error.Check(body)).toBe(true);
    expect(response.Check(body)).toBe(false);
  });
});

describe("GET /fleet/state sections", () => {
  it("answers without sections exactly as the full read did", async () => {
    seedFleet();
    const platformStore = store();

    const res = await request(app({ platformStore, readGatewayKubernetes: reader })).get("/fleet/state").expect(200);

    const expected = await readFleetState(platformStore, {
      operationStatuses: ["pending", "running"],
      platformArtifact: PLATFORM,
      controllerStartedAt: CONTROLLER_STARTED_AT,
      now: NOW,
    });
    expect(res.text).toBe(JSON.stringify(expected));
  });

  it("answers only the requested sections, in the canonical section order", async () => {
    seedFleet();

    const res = await request(app()).get("/fleet/state?sections=assignments,config").expect(200);

    expect(Object.keys(res.body)).toEqual(["generatedAt", "fleetControllerStartedAt", "sections", "config", "assignments"]);
    expect(res.body).toMatchObject({ generatedAt: NOW, fleetControllerStartedAt: CONTROLLER_STARTED_AT, sections: ["config", "assignments"] });
    expect(res.body.assignments).toEqual([expect.objectContaining({ uid: "uid-a", gatewayId: "shared-aaaaaaaaaaaa", epoch: 3 })]);
  });

  it.each(["", "users,bogus", "users,,config"])("refuses the selector %j", async (sections) => {
    const res = await request(app()).get(`/fleet/state?sections=${sections}`).expect(400);
    expect(res.body.error).toContain("sections must be a comma-separated list of config, sharedPoolAutomation, users, gateways, releases, assignments, runtimes, operations, migrations");
  });

  it("refuses a repeated selector parameter", async () => {
    await request(app()).get("/fleet/state?sections=users&sections=config").expect(400);
  });

  it("answers each user with the activation lease, home, fences and gateway mirror the placement dispatch reads", async () => {
    seedFleet();

    const res = await request(app()).get("/fleet/state?sections=users").expect(200);

    expect(res.body.users).toEqual([
      {
        uid: "uid-a",
        slug: "alice",
        admitted: true,
        accountLifecycle: { status: "active" },
        provisioning: { status: "complete" },
        gateway: { gatewayId: "shared-aaaaaaaaaaaa", gatewayProfile: "standard" },
        openclaw: { status: "complete", managedBy: "operator" },
        activationLease: LEASE,
        fences: {
          computerRecovery: { operationId: "op-c", gatewayId: "gw-isolated" },
          migration: { operationId: "op-m" },
          runtimeReset: { operationId: "op-r" },
        },
        home: {
          computer: { instanceId: "vm-1" },
          homeStorage: { bytes: 10 },
          homeMigration: { step: "copy" },
          homeErasure: [{ at: 1 }],
          homeCapacity: { gb: 30 },
        },
      },
      {
        uid: "uid-b",
        slug: "bob",
        admitted: true,
        accountLifecycle: null,
        provisioning: { status: "complete" },
        gateway: null,
        openclaw: {},
        activationLease: null,
        fences: {},
        home: {},
      },
    ]);
  });

  it("answers each gateway with its Kubernetes reading and the time it was observed", async () => {
    seedFleet();
    const readGatewayKubernetes = vi.fn(reader);

    const res = await request(app({ readGatewayKubernetes })).get("/fleet/state?sections=gateways").expect(200);

    const byId = Object.fromEntries(res.body.gateways.map((gateway: Data) => [gateway.gatewayId, gateway]));
    expect(byId["shared-aaaaaaaaaaaa"]).toMatchObject({
      desiredStatus: "running",
      kubernetes: { status: "ready", totalPods: 1, readyPods: 1, ageMs: 5 },
      kubernetesObservedAt: NOW - 5,
    });
    expect(byId["gw-isolated"]).toMatchObject({
      kubernetes: { status: "unknown", totalPods: null, readyPods: null, ageMs: null },
      kubernetesObservedAt: null,
    });
    expect(readGatewayKubernetes).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "shared-aaaaaaaaaaaa" }), NOW);
    expect(readGatewayKubernetes).toHaveBeenCalledWith(null, NOW);
  });

  it("answers every gateway's Kubernetes reading as unknown when this server has no observer", async () => {
    seedFleet();

    const res = await request(app()).get("/fleet/state?sections=gateways").expect(200);

    for (const gateway of res.body.gateways as Data[]) {
      expect(gateway).toMatchObject({
        kubernetes: { status: "unknown", totalPods: null, readyPods: null, ageMs: null },
        kubernetesObservedAt: null,
      });
    }
  });

  it.each([
    ["running", "repairing", true],
    ["running", "booting", true],
    ["running", "handoff", true],
    ["pending", "repair-parking", true],
    ["pending", undefined, false],
    ["failed", "repairing", false],
    ["succeeded", "parked", false],
  ])("reports a %s parked upgrade in %s as active only while it holds the gateway", async (status, prewarmState, active) => {
    seedFleet();
    records.set("glmOperations/prewarm", {
      kind: "prewarm-gateway", status, createdBy: "test", createdAt: 4,
      gatewayId: "gw-isolated", input: { gatewayId: "gw-isolated", uid: "uid-a" }, steps: [],
      ...(prewarmState && { output: { prewarmState } }),
    });

    const state = await readFleetStateSections(store(), {
      sections: ["gateways"], operationStatuses: [], now: NOW, projectUser: () => ({ provisioning: {}, openclaw: {} }),
    });

    expect((state.gateways as Data[]).find((gateway) => gateway.gatewayId === "gw-isolated"))
      .toMatchObject({ parkedPrewarmActive: active });
  });

  it("answers the release hashes and the shared gateways whose latest release is the platform artifact", async () => {
    seedFleet();

    const res = await request(app()).get("/fleet/state?sections=releases").expect(200);

    expect(res.body).toMatchObject({
      platformArtifactHash: releasePayloadHash(PLATFORM),
      latestReleasePayloadHashes: {
        "shared-aaaaaaaaaaaa": releasePayloadHash(PLATFORM),
        "shared-bbbbbbbbbbbb": releasePayloadHash(PREVIOUS),
        "shared-cccccccccccc": releasePayloadHash(PLATFORM),
      },
      platformCurrentSharedGatewayIds: ["shared-aaaaaaaaaaaa", "shared-cccccccccccc"],
    });
  });

  it.each(["/fleet/state", "/fleet/state?sections=releases"])("selects an installed Shared runtime while preserving its release hash on %s", async (path) => {
    seedGateway("shared-bbbbbbbbbbbb", {}, PREVIOUS);
    const readInstalledSharedRelease = Object.assign(vi.fn(async () => true), { installedPayloadHash: async () => releasePayloadHash(PREVIOUS) });

    const response = await request(app({ readInstalledSharedRelease })).get(path).expect(200);

    expect(response.body.gatewayReleases["shared-bbbbbbbbbbbb"].installedPayloadHash).toBe(releasePayloadHash(PREVIOUS));
    expect(response.body.platformCurrentSharedGatewayIds).toEqual(["shared-bbbbbbbbbbbb"]);
    expect(response.body.latestReleasePayloadHashes["shared-bbbbbbbbbbbb"]).toBe(releasePayloadHash(PREVIOUS));
    expect(readInstalledSharedRelease).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "shared-bbbbbbbbbbbb" }), PREVIOUS, PLATFORM);
  });

  it("answers active migrations whatever operation statuses the caller asked for", async () => {
    seedFleet();

    const res = await request(app()).get("/fleet/state?sections=migrations,operations&operationStatus=succeeded").expect(200);

    expect(res.body.migrations.map((operation: Data) => operation.id).sort()).toEqual(["migrate-pending", "migrate-running"]);
    expect(res.body.operations.map((operation: Data) => operation.id)).toEqual(["migrate-done"]);
  });

  it("marks each active migration with the source recovery verdict of the injected reader", async () => {
    seedFleet();
    const sourceRecoveryPending = vi.fn((operation: { id: string }) => operation.id === "migrate-running");

    const res = await request(app({ sourceRecoveryPending })).get("/fleet/state?sections=migrations").expect(200);

    expect(Object.fromEntries(res.body.migrations.map((operation: Data) => [operation.id, operation.sourceRecoveryPending])))
      .toEqual({ "migrate-pending": false, "migrate-running": true });
  });

  it("leaves the source recovery verdict absent when no reader is injected", async () => {
    seedFleet();

    const res = await request(app()).get("/fleet/state?sections=migrations").expect(200);

    expect(res.body.migrations.every((operation: Data) => !("sourceRecoveryPending" in operation))).toBe(true);
  });

  it("reads only the records its sections need", async () => {
    seedFleet();
    const platformStore = store();
    const reads: string[] = [];
    const tracked: PlatformStateStore = {
      ...platformStore,
      transaction: (options, run) => platformStore.transaction(options, (transaction) => run(new Proxy(transaction, {
        get(target, area: string) {
          const value = Reflect.get(target, area) as unknown;
          return typeof value === "object" && value !== null ? tracking(value, area, reads) : value;
        },
      }))),
    } as PlatformStateStore;

    await request(app({ platformStore: tracked })).get("/fleet/state?sections=config").expect(200);

    expect(reads.filter((read) => read !== "config.orchestrator.get")).toEqual([]);
  });
});

describe("target release assessment", () => {
  const shared = "shared-aaaaaaaaaaaa";
  const isolated = "alice-isolated";
  const target = centralGatewayReleasePayload(manifest);
  const url = `/fleet/state?sections=releases&targetSourceSha=${manifest.sourceSha}`;
  const source = { ...target, openclawSourceSha: "f".repeat(40) };
  const lease = { status: "parked", leaseId: "lease", generation: 1, targetGatewayId: isolated };
  const assignment = {
    uid: "uid-a", slug: "alice", state: "serving", source: "repair", createdAt: 1, updatedAt: 1, updatedByOperationId: null,
  };

  function parked(payload: ReleasePayload = source) {
    seedGateway(shared, {}, target);
    Object.assign(records.get(`glmGateways/${shared}`)!.heartbeat as Data, { version: target.imageTag.split("@")[0] });
    seedGateway(isolated, {
      desiredStatus: "paused", gatewayClass: "isolated", ownerUid: "uid-a", builderSlug: "alice",
      allocation: { kind: "disposable-builder", claimedByUid: "uid-a", leaseId: "lease", generation: 1 },
    }, payload);
    records.set("users/uid-a", { username: "alice", provisioning: {
      status: "complete", homeDisk: { id: "234" }, openclaw: { gatewayId: shared, activationLease: lease },
    } });
    records.set(`gateways/${shared}/assignments/uid-a`, { ...assignment, gatewayId: shared, epoch: 3 });
    const runtime = records.get(`glmGateways/${isolated}`)!;
    const gateway = (payload.profileImages as { isolated: ReleasePayload }).isolated;
    const image = (name: string, { imageRepository, imageTag }: ReleasePayload) => ({
      name, running: true, imageReference: `${imageRepository}:${imageTag}`,
      digests: [`${imageRepository}@${imageTag.split("@")[1]}`],
    });
    Object.assign(runtime, { runtime: "gce-vm", openclawHealthyBuild: payload.openclawSourceSha,
      vm: { status: "SUSPENDED", instanceId: "123", startedAt: 1 },
      vmImages: { observedAt: NOW - 1, instanceId: "123", containers: [image("gateway", gateway), image("gateway-edge", payload.gatewayEdgeImage!)] } });
    return runtime;
  }

  function operation(status: string, output = {}, overrides = {}) {
    records.set("glmOperations/last", {
      kind: "prewarm-gateway", status, gatewayId: isolated, inputUid: "uid-a", steps: [], createdBy: "test", createdAt: NOW - 2,
      completedAt: NOW - 1, input: { uid: "uid-a", gatewayId: isolated, mode: "guest-release", generation: 1,
        payload: target, sourceSha: manifest.sourceSha, environmentRollout: true, ...overrides }, output,
    });
  }

  async function assess() {
    const res = await request(app()).get(url);
    expect(res.status, res.body.error).toBe(200);
    return res.body.gatewayReleaseAssessment.gateways[isolated];
  }

  it("requires a verified target and release selection", async () => {
    await request(app()).get("/fleet/state?sections=releases&targetSourceSha=bad").expect(400);
    await request(app()).get(`${url}&targetSourceSha=${manifest.sourceSha}`).expect(400);
    await request(app()).get(`/fleet/state?targetSourceSha=${manifest.sourceSha}`).expect(400);
    await request(app()).get(`/fleet/state?sections=users&targetSourceSha=${manifest.sourceSha}`).expect(400);
    await request(app()).get(url.replace(manifest.sourceSha, "b".repeat(40))).expect(409);
    expect((await request(app()).get("/fleet/state?sections=releases")).body.gatewayReleaseAssessment).toBeUndefined();
  });

  it("covers every nonretired root and requires Shared installation evidence", async () => {
    parked();
    seedGateway("retired", { desiredStatus: "retired" });
    const hash = releasePayloadHash(target);
    const read = Object.assign(vi.fn(async () => false), { installedPayloadHash: async () => hash });
    const res = await request(app({ readInstalledSharedRelease: read })).get(url).expect(200);
    expect(res.body.gatewayReleaseAssessment).toMatchObject({ sourceSha: manifest.sourceSha, payloadHash: hash,
      gateways: { [shared]: { state: "current", action: "none" }, [isolated]: { state: "pending", action: "prewarm" } } });
    expect(res.body.gatewayReleaseAssessment.gateways.retired).toBeUndefined();
    expect(res.body.users).toBeUndefined();
    const missing = await request(app()).get(url).expect(200);
    expect(missing.body.gatewayReleaseAssessment.gateways[shared].state).toBe("blocked");
    records.delete(`glmGateways/${shared}`);
    const stale = await request(app({ readInstalledSharedRelease: read })).get(url).expect(200);
    expect(stale.body.gatewayReleaseAssessment.gateways[shared]).toMatchObject({ state: "blocked", reason: expect.stringContaining("missing-runtime") });
  });

  it("exposes only the same target assessment to the release status CLI", async () => {
    parked();
    const server = express();
    addAdminFleetRoutes(server, {
      store: store(), accounts: { get: vi.fn(), getMany: vi.fn(), list: vi.fn() },
      logger: { info: vi.fn(), warn: vi.fn() }, provisionGatewayAuthSecret: vi.fn(), listGatewayBuilds: vi.fn(),
      suspendAuthUser: vi.fn(), revokeConnectorGrantsForUser: vi.fn(), releaseEnvironment: "test",
      releaseAuthority: { resolveManifest: async () => manifest, aliasesFor: vi.fn(), keepTagsFor: vi.fn(), ensureAliases: vi.fn() },
    });
    const fleet = await request(app()).get(url).expect(200);
    const status = await request(server).get(`/release-status?targetSourceSha=${manifest.sourceSha}`).expect(200);
    expect(status.body).toEqual({ gatewayReleaseAssessment: fleet.body.gatewayReleaseAssessment });
    await request(server).get("/release-status?targetSourceSha=bad").expect(400);
  });

  it("requires the live guest identity and original instance receipt, ignoring Shared-only changes", async () => {
    const runtime = parked({ ...target, imageTag: target.imageTag.replace(/@.+$/, "@sha256:" + "d".repeat(64)) });
    expect(await assess()).toMatchObject({ state: "current", action: "none" });
    Object.assign(runtime.vm as Data, { startedAt: NOW });
    expect(await assess()).toMatchObject({ state: "blocked", action: "none" });
    Object.assign(runtime.vmImages as Data, { instanceId: "another" });
    expect(await assess()).toMatchObject({ state: "pending", action: "prewarm" });
    records.delete(`gateways/${isolated}/releases/1`);
    expect(await assess()).toMatchObject({ state: "blocked", action: "none" });
  });

  it("never prewarms a paused assigned VM and sends its active owner to live reconciliation", async () => {
    const runtime = parked();
    const user = records.get("users/uid-a")!.provisioning as Data;
    user.openclaw = { gatewayId: isolated, activationLease: { ...lease, status: "active" } };
    records.delete(`gateways/${shared}/assignments/uid-a`);
    records.set(`gateways/${isolated}/assignments/uid-a`, { ...assignment, gatewayId: isolated, epoch: 4 });
    expect(await assess()).toMatchObject({ state: "blocked", action: "none" });
    records.get(`gateways/${isolated}`)!.desiredStatus = "running";
    Object.assign(runtime.vm as Data, { status: "RUNNING" });
    expect(await assess()).toMatchObject({ state: "pending", action: "reconcile-live" });
    runtime.openclawHealthyBuild = "e".repeat(40);
    expect(await assess()).toMatchObject({ state: "blocked", action: "none" });
    runtime.openclawHealthyBuild = source.openclawSourceSha;
    Object.assign(runtime.vmImages as Data, { observedAt: 1 });
    expect(await assess()).toMatchObject({ state: "blocked", action: "none" });
  });

  it("treats changes to the installed edge as drift despite a matching OpenClaw build", async () => {
    const edge = target.gatewayEdgeImage!;
    parked({ ...target, gatewayEdgeImage: { ...edge, imageTag: edge.imageTag.replace(/@.+$/, "@sha256:" + "d".repeat(64)) } });
    expect(await assess()).toMatchObject({ state: "pending", action: "prewarm" });
  });

  it("refuses to schedule work that environment admission would decline for an operator selection", async () => {
    parked();
    records.set("glmOperations/selection", {
      kind: "migrate-user", inputUid: "uid-a", origin: "operator", status: "succeeded", createdAt: NOW - 1,
      input: { uid: "uid-a", source: "operator-durable-rebuild", durableRebuild: true }, steps: [],
    });
    expect(await assess()).toMatchObject({ state: "deferred", action: "none", reason: expect.stringContaining("selection") });
  });

  it("holds a preparing durable rebuild and fails closed for malformed custody", async () => {
    const runtime = parked(target);
    runtime.vmHome = { durableRebuildCandidate: {
      phase: "preparing", uid: "uid-a", sourceGatewayId: shared, sourceAssignmentEpoch: 3,
      targetRelease: { release: 1, payloadHash: releasePayloadHash(target), openclawSourceSha: manifest.openclawSourceSha },
    } };
    expect(await assess()).toMatchObject({ state: "deferred", action: "none", reason: expect.stringContaining("durable rebuild") });
    runtime.vmHome = { durableRebuildCandidate: {} };
    expect(await assess()).toMatchObject({ state: "blocked", action: "none" });
  });

  it("blocks an unsuspended VM, a runtime restart fence and an owner under recovery", async () => {
    const runtime = parked();
    Object.assign(runtime.vm as Data, { status: "STOPPED" });
    expect(await assess()).toMatchObject({ state: "blocked", action: "none", reason: expect.stringContaining("suspended") });
    Object.assign(runtime.vm as Data, { status: "SUSPENDED" });
    const root = records.get(`gateways/${isolated}`)!;
    root.runtimeRestartFence = { gatewayId: isolated, kind: "restart", phase: "started", startedAt: NOW };
    expect(await assess()).toMatchObject({ state: "blocked", action: "none", reason: expect.stringContaining("restart") });
    delete root.runtimeRestartFence;
    Object.assign(records.get("users/uid-a")!.provisioning as Data, { computerRecovery: { gatewayId: isolated, operationId: "op-1" } });
    expect(await assess()).toMatchObject({ state: "blocked", action: "none", reason: expect.stringContaining("recovery") });
  });

  it("distinguishes an older target in flight from a successful operation without installed evidence", async () => {
    parked();
    operation("running", {}, { sourceSha: "d".repeat(40) });
    expect(await assess()).toMatchObject({ state: "superseded", action: "none" });
    operation("succeeded", { prewarmState: "parked" });
    expect(await assess()).toMatchObject({ state: "pending", action: "prewarm" });
  });

  it.each([["pending", "queued"], ["running", "upgrading"], ["failed", "failed"], ["rolled-back", "failed"]])(
    "observes %s prewarm work despite the client's requested operation filters", async (status, expected) => {
      parked();
      operation(status);
      expect(await assess()).toMatchObject({ state: expected, action: "none" });
    });

  it("does not report success or reschedule unchanged refusals for the same target and allocation", async () => {
    parked();
    operation("succeeded", { prewarmState: "ineligible", ineligibleReason: "disk changed" });
    expect(await assess()).toMatchObject({ state: "blocked", action: "none", reason: "disk changed" });
    const root = records.get(`gateways/${isolated}`)!;
    root.updatedAt = NOW;
    expect(await assess()).toMatchObject({ state: "pending", action: "prewarm" });
    root.updatedAt = 10;
    records.get("glmOperations/last")!.completedAt = NOW - 15 * 60_000;
    expect(await assess()).toMatchObject({ state: "pending", action: "prewarm" });
    operation("failed");
    records.get("glmOperations/last")!.completedAt = NOW - 5 * 60_000;
    expect(await assess()).toMatchObject({ state: "pending", action: "prewarm" });
    operation("succeeded", { prewarmState: "ineligible" }, { generation: 0 });
    expect(await assess()).toMatchObject({ state: "pending", action: "prewarm" });
    operation("succeeded", { prewarmState: "ineligible" }, { payload: source });
    expect(await assess()).toMatchObject({ state: "pending", action: "prewarm" });
  });
});

function tracking(value: object, path: string, reads: string[]): object {
  return new Proxy(value, {
    get(target, key: string) {
      const member = Reflect.get(target, key) as unknown;
      if (typeof member === "function") {
        return (...args: unknown[]) => {
          reads.push(`${path}.${key}`);
          return (member as (...input: unknown[]) => unknown).apply(target, args);
        };
      }
      return typeof member === "object" && member !== null ? tracking(member, `${path}.${key}`, reads) : member;
    },
  });
}
