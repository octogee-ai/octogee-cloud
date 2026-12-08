import { afterEach, describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { loadSnapshot } from "@octogee/core/broker-user-snapshot";
import { createCachedHouseModelResolver, createCachedUserAgentDefaultResolver } from "@octogee/core/model-broker/model-config";
import type { PlatformStateStore } from "@octogee/core/platform-state";
import { snapshotConfigFingerprint } from "@octogee/core/user-snapshot-mapping";
import { installDefaultUserEntitlements } from "@octogee/shared/types/user-entitlements";
import { platformStateUserDocuments } from "../user-documents.js";
import { createHeldNativeSourceReconciler } from "./held-native-source-reconcile.js";

const requestHeldNativeSourceReconcile = vi.hoisted(() => vi.fn());

vi.mock("@octogee/core/fleet-migration-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@octogee/core/fleet-migration-client")>();
  return { ...actual, requestHeldNativeSourceReconcile };
});

installDefaultUserEntitlements();

const UID = "uid-lin";
const SLUG = "lin";
const SOURCE_GATEWAY_ID = "lin-s-vm";
const TARGET_GATEWAY_ID = "shared-a";
const VM_ID = "1234";
const BOOT_DISK_ID = "boot-1";
const HOME_DISK_ID = "home-1";

function createStore(ownerGatewayId: string | null): PlatformStateStore {
  const fixture = createDocumentFixtureStore({
    ...(ownerGatewayId !== null
      ? {
          [`users/${UID}`]: {
            username: SLUG,
            mattermost: { userId: "mm-lin" },
            provisioning: {
              status: "complete",
              homeDisk: { id: HOME_DISK_ID, source: "home" },
              git: { repoUrl: "http://gitea.invalid/lin/workspace.git" },
              openclaw: {
                slug: SLUG,
                gatewayId: ownerGatewayId,
                status: "complete",
                agentIds: ["octogee-lin-coach"],
                migration: { phase: "transferring", state: "moving", startedAt: 100, operationId: "op-1" },
              },
            },
          },
        }
      : {}),
    [`gateways/${SOURCE_GATEWAY_ID}`]: {
      gatewayId: SOURCE_GATEWAY_ID,
      gatewayClass: "isolated",
      ownerUid: UID,
      builderSlug: SLUG,
      desiredStatus: "running",
      desiredRelease: 1,
      liveRelease: 1,
      latestRelease: 1,
    },
    [`glmGateways/${SOURCE_GATEWAY_ID}`]: {
      docKind: "runtime",
      gatewayId: SOURCE_GATEWAY_ID,
      release: 1,
      lifecycle: "serving",
      runtime: "gce-vm",
      vm: {
        instanceName: "vm-lin",
        instanceId: VM_ID,
        zone: "us-central1-a",
        internalIp: "10.0.0.8",
        status: "RUNNING",
      },
    },
  });
  return {
    ...fixture,
    users: { ...fixture.users, accounts: { get: async () => null } },
  } as unknown as PlatformStateStore;
}

const scope = {
  operationId: "op-1",
  uid: UID,
  slug: SLUG,
  requestId: "r".repeat(64),
  sourceGatewayId: SOURCE_GATEWAY_ID,
  targetGatewayId: TARGET_GATEWAY_ID,
  sourceEpoch: 2,
  schedulerMigrationId: "mig-op-1",
};

const backing = {
  vmId: VM_ID,
  bootId: "336053f2-c076-4202-9851-d713bce658a3",
  bootDiskId: BOOT_DISK_ID,
  homeDiskId: HOME_DISK_ID,
};

function createVmStub() {
  return {
    describe: vi.fn(async () => ({
      gatewayId: SOURCE_GATEWAY_ID,
      status: "RUNNING",
      metadata: { "octogee-owner-uid": UID },
      instanceId: VM_ID,
      internalIp: "10.0.0.8",
    })),
    readAttachedGuestDisks: vi.fn(async () => ({
      homeDiskId: HOME_DISK_ID,
      bootDiskId: BOOT_DISK_ID,
    })),
  };
}

afterEach(() => {
  vi.clearAllMocks();
});

describe("createHeldNativeSourceReconciler", () => {
  it("reconciles without failing custody when user_accounts has no row", async () => {
    const store = createStore(SOURCE_GATEWAY_ID);
    const documents = platformStateUserDocuments(store);
    const owner = (await store.users.records.get(UID))!;
    const root = (await store.gateways.roots.get(SOURCE_GATEWAY_ID))!;
    const options = { platformConfig: store.config.platform };
    const [house, userAgentDefault] = await Promise.all([
      createCachedHouseModelResolver(options)(),
      createCachedUserAgentDefaultResolver(options)(),
    ]);
    const expectedSnapshot = (await loadSnapshot(
      {
        store,
        records: {
          userDocuments: {
            agent: (uid) => documents.agent(uid),
            projectRecipes: (slug) => documents.projectRecipes!(slug),
          },
        },
      },
      owner,
      {},
      { gatewayId: SOURCE_GATEWAY_ID, gatewayData: root, modelDials: { freeTierModelRef: house.ref, userAgentDefault } },
    ))!;
    const appliedFingerprint = snapshotConfigFingerprint(expectedSnapshot);
    requestHeldNativeSourceReconcile.mockResolvedValue({
      appliedFingerprint,
      ok: true,
    });

    const reconcile = createHeldNativeSourceReconciler({
      store,
      documents,
      privateKey: "unused-key",
      port: "8080",
      vm: createVmStub() as never,
    });

    const proof = await reconcile(
      { ...scope, claimStartedAt: 10 },
      async () => undefined,
      { scope, source: backing, holdGeneration: "h".repeat(64) },
    );

    expect(proof).toEqual({ appliedFingerprint, ok: true });
    expect(requestHeldNativeSourceReconcile).toHaveBeenCalledOnce();
  });

  it("still rejects with lost owner custody when the owner no longer belongs to the source gateway", async () => {
    const store = createStore("other-gateway");
    const reconcile = createHeldNativeSourceReconciler({
      store,
      documents: platformStateUserDocuments(store),
      privateKey: "unused-key",
      port: "8080",
      vm: createVmStub() as never,
    });

    await expect(
      reconcile(
        { ...scope, claimStartedAt: 10 },
        async () => undefined,
        { scope, source: backing, holdGeneration: "h".repeat(64) },
      ),
    ).rejects.toThrow("Held source lost owner custody");
    expect(requestHeldNativeSourceReconcile).not.toHaveBeenCalled();
  });

  it("rejects without reconciling when the user record is missing", async () => {
    const store = createStore(null);
    const reconcile = createHeldNativeSourceReconciler({
      store,
      documents: platformStateUserDocuments(store),
      privateKey: "unused-key",
      port: "8080",
      vm: createVmStub() as never,
    });

    await expect(
      reconcile(
        { ...scope, claimStartedAt: 10 },
        async () => undefined,
        { scope, source: backing, holdGeneration: "h".repeat(64) },
      ),
    ).rejects.toThrow();
    expect(requestHeldNativeSourceReconcile).not.toHaveBeenCalled();
  });
});
