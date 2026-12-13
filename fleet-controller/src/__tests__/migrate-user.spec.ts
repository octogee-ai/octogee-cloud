import express from "express";
import request from "supertest";
import { addAdminFleetRoutes } from "@octogee/core/admin-fleet-router";
import { claimGatewayRetirementInStore } from "@octogee/core/gateway-retirement-claim";
import { PARKED_OPERATION_WAITING_ON } from "@octogee/core/operation-stall-park";
import { noUserAccounts } from "@octogee/core/user-account";
import * as initialConfigAdmission from "../lib/initial-shared-config.js";
import { acknowledgeUserRestore, beginUserRestore, readUserRestoreAuthoritySnapshot } from "@octogee/core/fleet-state";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import {
  DurableRebuildApprovalChangedError,
  durableScheduleApprovalHash,
  durableWorkspaceApprovalHash,
  readDurableRebuildProgress,
  recordDurableRebuildTargetProgress,
  reserveDurableRebuild,
  saveDurableRebuild,
  setDurableRebuildSourceAdmission,
} from "@octogee/core/durable-user-rebuild";
import { continuousPlacementMigrationOperationId } from "@octogee/core/placement-migrations";
import { migrationSourceReady } from "../migration-root-stability.js";
import { generateKeyPairSync } from "node:crypto";
import { describe, it, expect, vi } from "vitest";
import type { Operation, OperationStep } from "@octogee/shared/types/glm";
import type { OperationRecord } from "@octogee/core/platform-state";
import { createMigrateUserHandler } from "../handlers/migrate-user";
import type { MigrateUserDeps } from "../handlers/migrate-user";
import type { OperationContext } from "../operation-router";
import { createMigrationClient, MigrationDrainPendingError, MigrationRpcError, MigrationTransportError, SharedRuntimeReentryUnavailableError, type MigrationClient } from "@octogee/core/fleet-migration-client";
import {
  ADD_USER_DEADLINE_MS,
  MIGRATION_VERIFY_DEFAULT_AGENT_ATTACH_IN_PROGRESS,
  type ScheduleRecord,
  type ScheduleTransferDoc,
} from "@octogee/shared/types/fleet-controller";
import type { FleetBrokerUserSnapshot } from "@octogee/shared/types/fleet-broker";
import { buildOperationCompletionUpdate, classifyOperationFailure, MAX_OPERATION_ATTEMPTS, MAX_OPERATOR_ISOLATED_GATEWAY_WAIT_ATTEMPTS, OPERATOR_ISOLATED_GATEWAY_WAIT_MS } from "../operation-retry";
import { markGatewayLive, resolveSourceRevision } from "../index.js";
import type { DurableGateway } from "../converge-gateway.js";
import { assertUserRestoreSettled, createOperationContext, PendingUserRestoreError } from "../operation-context";
import { builderReturnOperationId, DISKLESS_ACTIVATION_WRITER_EXCLUDED } from "@octogee/shared/types/isolated-operation-ids";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { NativeReturnPark, NativeSourcePark } from "../lib/native-vm-return";
import { retireNativeSchedulerBeforeStage } from "../lib/native-scheduler-retirement";
import { createCronCustodyGateways, type CronCustodyGateways, type CustodyJob } from "@octogee/core-testing/cron-custody";
import { restoreScheduleTransfer, type ScheduleRestoreRecord } from "@octogee/core/user-migration-v2";

const SOURCE_SYSTEM_CONFIG_COMMIT = "a".repeat(40);
const STANDUP: ScheduleRecord = { sourceJobId: "job-standup", agentId: "octogee-alice-coach", job: { name: "standup", schedule: { kind: "cron", expr: "0 9 * * *" } } };
const PENDING_SCHEDULES: ScheduleTransferDoc = {
  migrationId: "mig-op-1", slug: "alice", sourceGatewayId: "gw-blue", targetGatewayId: "gw-green", records: [STANDUP], skipped: [], snapshotAt: 4_500,
};
const TARGET_SYSTEM_CONFIG_COMMIT = "c".repeat(40);

const SNAPSHOT: FleetBrokerUserSnapshot = {
  uid: "uid-alice",
  slug: "alice",
  tier: "trial",
  gatewayId: "gw-blue",
  status: "complete",
  agentIds: ["octogee-alice-coach"],
  repoUrl: "git@gitea:octogee/alice.git",
  mattermostUserId: "mm-alice",
  customerMmUserId: "mm-alice",
  channels: [],
  projects: [],
  ownerName: "Alice",
  email: "alice@example.com",
  displayName: "Alice",
  lastName: "",
  photoURL: "",
  persona: null,
  coachToken: "coach-token",
  coachMmUserId: "mm-coach",
} as unknown as FleetBrokerUserSnapshot;

function gatewayRootFence(
  gatewayId: string,
  release = 1,
): NonNullable<Operation["userMigrationV2"]>["sourceRootFence"] {
  return {
    gatewayId,
    updatedAt: gatewayId === "gw-blue" ? 17 : 18,
    latestRelease: release,
    desiredRelease: release,
    liveRelease: release,
    gatewayClass: "isolated",
    ownerUid: "uid-alice",
    builderSlug: "alice",
    configHash: gatewayId === "gw-blue" ? "7".repeat(64) : "8".repeat(64),
  };
}

function mkOp(overrides: Partial<OperationRecord>): OperationRecord {
  return {
    id: "op-1",
    kind: "migrate-user",
    status: "running",
    createdBy: "admin@example.com",
    createdAt: 1_000,
    startedAt: 4_000,
    completedAt: null,
    input: { uid: "uid-alice", toGatewayId: "gw-green" },
    steps: [],
    ...overrides,
  };
}

function happyClient(): MigrationClient & { calls: string[] } {
  const calls: string[] = [];
  return {
    abortImport: vi.fn(async () => undefined),
    listExportPaths: vi.fn(async () => { throw new Error("happyClient does not list export paths"); }),
    scheduler: vi.fn(async ({ migrationId, phase }) => ({ operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true, snapshot: { retainedJobIds: [] } })),
    schedules: vi.fn(async (request: Parameters<MigrationClient["schedules"]>[0]) => {
      calls.push(`schedules:${request.gatewayId}:${request.op}`);
      if (request.op === "snapshot") return { migrationId: request.migrationId, slug: request.slug, op: "snapshot", records: [STANDUP], skipped: [] };
      if (request.op === "remove") return { migrationId: request.migrationId, slug: request.slug, op: "remove", removed: request.jobIds.length, failed: [] };
      return { migrationId: request.migrationId, slug: request.slug, op: "restore", created: request.records.length, existing: 0, failed: [] };
    }) as unknown as MigrationClient["schedules"],
    restoreTarget: vi.fn(async ({ gatewayId, slug }) => {
      calls.push(`restore:${gatewayId}`);
      return { migrationId: "mig-op-1", slug, restored: true, steps: [] };
    }) as MigrationClient["restoreTarget"],
    sourceActivationReadiness: vi.fn(async () => "ready" as const),
    resume: vi.fn(async () => undefined),
    resumeFreshTarget: vi.fn(async () => undefined),
    quiesce: vi.fn(async ({ gatewayId, slug }) => {
      calls.push(`quiesce:${gatewayId}`);
      return { migrationId: "mig-op-1", slug, drained: true, runningCount: 0 };
    }) as MigrationClient["quiesce"],
    flushGateway: vi.fn(async ({ migrationId, slug, reason }) => ({
      migrationId,
      slug,
      ok: true,
      durationMs: 1,
      systemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT,
      ...(reason === "builder-durable-rebuild" ? { workspaceCheckpoint: true as const } : {}),
      steps: [],
    })) as MigrationClient["flushGateway"],
    transferState: vi.fn(async ({ fromGatewayId, toGatewayId, slug, mode, migrationId }) => {
      calls.push(`transfer:${mode ?? "default"}:${fromGatewayId}->${toGatewayId}`);
      return { migrationId, slug, imported: true };
    }) as MigrationClient["transferState"],
    verifyTarget: vi.fn(async ({ gatewayId, slug }) => {
      calls.push(`verify:${gatewayId}`);
      return {
        migrationId: "mig-op-1",
        slug,
        ready: true,
        checks: { customerDir: true, coachWired: true, mountMarked: true },
      };
    }) as MigrationClient["verifyTarget"],
    unmount: vi.fn(async ({ gatewayId, slug }) => {
      calls.push(`unmount:${gatewayId}`);
      return { migrationId: "mig-op-1", slug, unmounted: true };
    }) as MigrationClient["unmount"],
    calls,
  } as MigrationClient & { calls: string[] };
}

interface HarnessOptions {
  client?: MigrationClient & { calls: string[] };
  durable?: boolean;
  sourceGatewayId?: string;
}

function verifiedBuild(release: number, openclawSourceSha = "d".repeat(40), imageDigest = `sha256:${"e".repeat(64)}`) {
  return { release, openclawSourceSha, imageDigest, isolatedImageDigest: imageDigest, payloadHash: "f".repeat(64) };
}

function mkDeps(options: HarnessOptions = {}) {
  const client = options.client ?? happyClient();
  const events: string[] = [];
  const persisted: Array<NonNullable<Operation["userMigrationV2"]>> = [];
  const transfers = new Map<string, ScheduleTransferDoc>();
  const setMigrationPhase = vi.fn<NonNullable<MigrateUserDeps["setMigrationPhase"]>>(async () => undefined);
  const deps: MigrateUserDeps = {
    readScheduleTransfer: vi.fn(async (uid: string, migrationId: string) => structuredClone(transfers.get(`${uid}/${migrationId}`)) ?? null),
    saveScheduleTransfer: vi.fn(async (uid: string, doc: ScheduleTransferDoc) => {
      transfers.set(`${uid}/${doc.migrationId}`, structuredClone(doc));
      events.push(`schedules-saved:${uid}/${doc.migrationId}`);
    }),
    recordScheduleRestore: vi.fn(async (uid: string, migrationId: string, restore) => {
      transfers.set(`${uid}/${migrationId}`, { ...transfers.get(`${uid}/${migrationId}`)!, ...restore });
      events.push(`schedules-restored:${uid}/${migrationId}:${restore.restoredTo}`);
    }),
    readUser: vi.fn(async () => ({
      slug: "alice",
      currentGatewayId: options.sourceGatewayId ?? "gw-blue",
    })),
    readUserSnapshot: vi.fn(async () => SNAPSHOT),
    prepareNativeVmReturn: vi.fn(async () => null),
    retireNativeSchedulerBeforeStage: vi.fn(async () => undefined),
    readOperation: vi.fn(async () => null),
    readUserAgentIds: vi.fn(async () => []),
    readOpenClawBuild: vi.fn(async (_, release) => verifiedBuild(release)),
    commitCutover: vi.fn(async (commit) => {
      events.push(`cutover:${commit.fromGatewayId}->${commit.toGatewayId}:mirror=${commit.flipMirror}`);
    }),
    resolveGatewayUrl: vi.fn(async (gatewayId: string) => `http://${gatewayId}.svc:3003`),
    reportMigrationProgress: vi.fn(async () => undefined),
    recordMigrationProgress: vi.fn(async () => undefined),
    buildClient: vi.fn(() => client),
    assertMigrationRecoveryAuthority: vi.fn(async () => undefined),
    assertMigrationSourcePreparationAuthority: vi.fn(async () => undefined),
    setMigrationPhase,
    completeMigrationRecovery: vi.fn(async () => undefined),
    prepareIsolatedRecoveryTarget: vi.fn(async () => undefined),
    prepareMigrationAgentStores: vi.fn(async () => undefined),
    resolveSourcePlacement: vi.fn(async () => ({
      release: 1,
      epoch: 4,
      assignmentMode: "assigned" as const,
    })),
    resolveTargetPlacement: vi.fn(async () => ({ ok: true as const, release: 2, gatewayClass: "shared" as const })),
    setAssignmentState: vi.fn(async (input) => {
      events.push(`assignment:${input.gatewayId}:${input.state}`);
    }),
    readGatewayRootFence: vi.fn(async (gatewayId: string) => gatewayRootFence(
      gatewayId,
      gatewayId === "gw-blue" ? 1 : 2,
    )),
    commitV2Cutover: vi.fn(async (input) => {
      events.push(`v2-cutover:${input.sourceGatewayId}->${input.targetGatewayId}`);
    }),
    useDurableMigration: vi.fn(async () => options.durable === true),
    findPreemptedVm: vi.fn(async () => null),
    genMigrationId: (operationId: string) => `mig-${operationId}`,
    now: vi.fn(() => 5_000),
    sleep: vi.fn(async () => undefined),
    log: vi.fn(),
  };
  const steps: OperationStep[] = [];
  const ctx: OperationContext = {
    assertActiveClaim: vi.fn(async () => undefined),
    persistSchedulerHandoff: vi.fn(async () => undefined),
    persistCutoverCommitted: vi.fn(async (at: number) => {
      events.push(`cutover-recorded:${at}`);
    }),
    reportStep: vi.fn(async (step: OperationStep) => {
      steps.push(step);
    }),
    persistUserMigrationV2: vi.fn(async (state) => {
      persisted.push(state);
    }),
  } as unknown as OperationContext;
  const transfer = vi.mocked(client.transferState).getMockImplementation()!;
  vi.mocked(client.transferState).mockImplementation(async (request) => {
    const response = await transfer(request);
    if (!request.acknowledgeBuilderHandoff) return response;
    const handoff = vi.mocked(ctx.persistSchedulerHandoff!).mock.lastCall![0];
    const placement = await vi.mocked(deps.resolveSourcePlacement).mock.results.at(-1)?.value;
    return {
      ...response,
      builderHandoff: {
        migrationId: request.migrationId, uid: handoff.uid, slug: request.slug,
        gatewayId: request.toGatewayId, sourceGatewayId: request.fromGatewayId,
        sourceEpoch: placement?.epoch ?? 0, claimStartedAt: Number(handoff.migrationId.split(":").at(-1)),
        transferAttemptId: "transfer-1", targetPodUid: "pod-green", systemConfigCommit: TARGET_SYSTEM_CONFIG_COMMIT,
        anchors: [{ agentId: "octogee-alice-coach", storeId: "store-coach", schema: "coach" }],
      },
    };
  });
  return { deps, ctx, client, events, steps, persisted, transfers, setMigrationPhase };
}

function mockNativeReturn(checkpointRequested = false) {
  return {
    checkpointRequested,
    requestCheckpoint: vi.fn(async () => {}),
    awaitCheckpoint: vi.fn(async () => {}),
    release: vi.fn(async () => {}),
    releaseWriterHold: vi.fn(async () => {}),
    sourceVmStatus: vi.fn(async (): Promise<string | null> => "RUNNING"),
    park: vi.fn(async (park: NativeSourcePark): Promise<NativeReturnPark> =>
      park.mode === "suspend" ? { parked: "suspended" } : { parked: "stopped", stopReason: park.reason }),
    acknowledgeCompletedSchedulerHandoff: vi.fn(async () => {}),
  };
}

describe("previous native return cleanup ownership", () => {
  const privateKey = generateKeyPairSync("ed25519").privateKey.export({ type: "pkcs8", format: "pem" }).toString();

  it.each(["acknowledged", "unready", "retargeted", "abort-failed", "abort-mismatch", "unmount-failed", "unmount-mismatch", "claim-lost", "owner-changed", "missing-preparer", "source-url-claim-lost", "scheduler-owner-changed", "ingress-claim-lost", "target-url-claim-lost"] as const)("cleans the old Shared import before source resume can reclaim PostgreSQL ownership: %s", async scenario => {
    const source = "builder-alice", target = "shared-green";
    const h = mkDeps({ sourceGatewayId: source });
    const native = mockNativeReturn();
    h.deps.prepareNativeVmReturn = vi.fn(async () => native);
    const events: string[] = [];
    let targetDetached = false;
    let owner = "shared", claimLost = false, ownerChanged = false;
    h.ctx.assertActiveClaim = vi.fn(async () => { if (claimLost) throw new Error("fixture operation claim lost"); });
    h.deps.readUser = vi.fn(async () => ({ slug: "alice", currentGatewayId: ownerChanged ? "foreign-user" : source }));
    const prepareAgentStores = vi.fn(async (gatewayId: string, slug: string) => {
      expect(slug).toBe("alice");
      events.push(`ownership:${gatewayId}`);
      if (gatewayId === source) owner = "builder";
    });
    h.deps.prepareMigrationAgentStores = scenario === "missing-preparer" ? undefined : vi.fn(async (gatewayId, slug, authority) => {
      expect(authority?.expectedUserUid).toBe("uid-alice");
      await authority?.assertCurrent();
      await prepareAgentStores(gatewayId, slug);
      await authority?.assertCurrent();
    });
    const fetch: typeof globalThis.fetch = vi.fn(async (input, init) => {
      const url = new URL(String(input));
      const body = JSON.parse(String(init?.body)) as { migrationId: string; slug: string; mode?: string; phase?: string };
      const reply = (value: unknown, status = 200) => Promise.resolve(new Response(JSON.stringify(value), { status }));
      if (url.pathname.startsWith("/scheduler/")) {
        events.push(`scheduler:${url.pathname.endsWith(target) ? target : source}:${body.phase}`);
        if (url.pathname.endsWith(source) && body.phase === "resume") {
          if (owner !== "builder") return reply({ error: "source scheduler cannot read foreign PostgreSQL stores" }, 500);
          ownerChanged = scenario === "scheduler-owner-changed";
        }
        return reply({ operationId: body.migrationId, phase: body.phase, agentIds: [], drained: true });
      }
      if (url.pathname.startsWith("/abort-rsync-import/")) {
        events.push(`abort:${body.mode}`);
        if (scenario === "abort-failed") return reply({ error: "import cleanup failed" }, 500);
        return reply({ migrationId: scenario === "abort-mismatch" ? "foreign-import" : body.migrationId, slug: body.slug, imported: false });
      }
      if (url.pathname.startsWith("/unmount/")) {
        events.push("unmount");
        if (owner !== "shared") return reply({ error: "permission denied for canonical agent schema" }, 500);
        if (scenario === "unmount-failed") return reply({ error: "Native detach incomplete" }, 500);
        targetDetached = true;
        claimLost = scenario === "claim-lost";
        ownerChanged = scenario === "owner-changed";
        return reply({ migrationId: scenario === "unmount-mismatch" ? "foreign-import" : body.migrationId, slug: body.slug, unmounted: true });
      }
      if (url.pathname.startsWith("/resume/")) {
        events.push("resume");
        if (!targetDetached) return reply({ error: "source resumed before old target cleanup" }, 500);
        claimLost = scenario === "ingress-claim-lost";
        return reply({ resumed: true });
      }
      throw new Error(`unexpected migration RPC ${url.pathname}`);
    });
    const transferState = vi.fn<MigrationClient["transferState"]>();
    h.deps.buildClient = resolveGatewayUrl => createMigrationClient({ privateKey, resolveGatewayUrl, fetch, prepareAgentStores, transferState });
    h.deps.resolveGatewayUrl = vi.fn(async (gatewayId, options) => {
      if (scenario === "unready" && gatewayId === target && options?.allowUnready !== true) throw new Error("old Shared target requires its exact recovery transport");
      if (gatewayId === source && scenario === "source-url-claim-lost" || gatewayId === target && scenario === "target-url-claim-lost") claimLost = true;
      return `http://${gatewayId}.fixture:3003`;
    });
    h.deps.resolveSourcePlacement = vi.fn(async () => { throw new Error("fixture forward boundary reached"); });
    const operation = mkOp({ attempts: 21, input: { uid: "uid-alice", userSlug: "alice", fromGatewayId: source, toGatewayId: scenario === "retargeted" ? "shared-new" : target, source: "builder-activation-lease" },
      schedulerHandoff: { migrationId: "mig-op-1:scheduler:21:claim:1000", uid: "uid-alice", slug: "alice", fromGatewayId: source, toGatewayId: target } });
    const result = await createMigrateUserHandler(h.deps)(operation, h.ctx);
    if (scenario === "acknowledged" || scenario === "unready" || scenario === "retargeted") {
      expect(events).toEqual([`scheduler:${target}:abort`, "abort:keys", "abort:pre", "abort:final", "unmount", `ownership:${source}`, `scheduler:${source}:resume`, `ownership:${source}`, "resume"]);
      expect(result).toMatchObject({ success: false, error: "fixture forward boundary reached" });
      expect(h.deps.resolveSourcePlacement).toHaveBeenCalledOnce();
    } else {
      expect(result.success).toBe(false);
      if (["source-url-claim-lost", "scheduler-owner-changed", "ingress-claim-lost"].includes(scenario)) {
        expect(prepareAgentStores).toHaveBeenCalledTimes(scenario === "ingress-claim-lost" ? 2 : 1);
        if (scenario === "source-url-claim-lost") expect(events).not.toContain(`scheduler:${source}:resume`);
        if (scenario !== "ingress-claim-lost") expect(events).not.toContain("resume");
      } else {
        expect(prepareAgentStores).not.toHaveBeenCalled();
        if (scenario === "target-url-claim-lost") expect(fetch).not.toHaveBeenCalled();
        expect(events).not.toContain(`scheduler:${source}:resume`);
        expect(events).not.toContain("resume");
      }
      expect(h.deps.resolveSourcePlacement).not.toHaveBeenCalled();
    }
    expect(h.deps.resolveGatewayUrl).toHaveBeenCalledWith(target, { allowUnready: true });
    expect(transferState).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });
});

describe("PostgreSQL agent context transfer", () => {
  it.each(["pristine", "released", "claim-lost", "authority-lost", "missing-preparer"] as const)("restores Shared database access before resolving source readiness: %s", async scenario => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    const op = mkOp({ input: { uid: "uid-alice", fromGatewayId: "shared-blue", toGatewayId: "gw-green" } });
    if (scenario === "released") Object.assign(op, {
      schedulerHandoff: { migrationId: "mig-op-1:scheduler:1:claim:1000", fromGatewayId: "shared-blue", toGatewayId: "gw-green", uid: "uid-alice", slug: "alice" },
      schedulerHandoffReleased: true, schedulerHandoffReleasedAt: 3000,
    });
    let prepared = false, lost = false;
    const order: string[] = [];
    h.ctx.assertActiveClaim = vi.fn(async () => { if (lost && scenario === "claim-lost") throw new Error("source preparation claim changed"); });
    h.deps.assertMigrationSourcePreparationAuthority = vi.fn(async params => {
      expect(params).toEqual({ uid: "uid-alice", slug: "alice", sourceGatewayId: "shared-blue", targetGatewayId: "gw-green", sourceEpoch: 4, operationId: "op-1", claimStartedAt: 4000 });
      if (lost && scenario === "authority-lost") throw new Error("source preparation placement changed");
    });
    h.deps.prepareMigrationAgentStores = scenario === "missing-preparer" ? undefined : vi.fn(async (gatewayId, slug, authority) => {
      expect([gatewayId, slug, authority?.expectedUserUid]).toEqual(["shared-blue", "alice", "uid-alice"]);
      await authority?.assertCurrent();
      prepared = true; lost = true; order.push("ownership");
    });
    h.deps.resolveGatewayUrl = vi.fn(async gatewayId => {
      if (gatewayId === "shared-blue") {
        if (!prepared) throw new Error("source readiness blocked by agent-store permissions");
        order.push("source-ready");
      }
      return `http://${gatewayId}.svc:3003`;
    });
    const result = await createMigrateUserHandler(h.deps)(op, h.ctx);
    if (scenario === "pristine" || scenario === "released") {
      expect(result).toMatchObject({ success: true });
      expect(order.slice(0, 2)).toEqual(["ownership", "source-ready"]);
      expect(h.deps.setMigrationPhase).toHaveBeenCalledWith({ uid: "uid-alice", sourceGatewayId: "shared-blue", operationId: "op-1", phase: "preparing" });
    } else {
      expect(result.success).toBe(false);
      expect(h.deps.resolveGatewayUrl).not.toHaveBeenCalled();
      expect(h.client.transferState).not.toHaveBeenCalled();
    }
  });

  it("does not reclaim Shared stores during an admitted current handoff", async () => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    const op = mkOp({ input: { uid: "uid-alice", fromGatewayId: "shared-blue", toGatewayId: "gw-green" },
      schedulerHandoff: { migrationId: "mig-op-1:scheduler:1:claim:4000", fromGatewayId: "shared-blue", toGatewayId: "gw-green", uid: "uid-alice", slug: "alice" } });
    expect(await createMigrateUserHandler(h.deps)(op, h.ctx)).toMatchObject({ success: true });
    expect(h.deps.prepareMigrationAgentStores).not.toHaveBeenCalled();
    expect(h.deps.assertMigrationSourcePreparationAuthority).not.toHaveBeenCalled();
  });

  it.each([false, true])("uses the current store without selecting an archived context (durable=%s)", async durable => {
    const h = mkDeps({ durable });
    expect(await createMigrateUserHandler(h.deps)(mkOp({ startedAt: 4000 }), h.ctx)).toMatchObject({ success: true });
    expect(h.client.transferState).toHaveBeenCalledWith(expect.objectContaining({ mode: "final" }));
  });
});

describe("abandoned Shared migration recovery", () => {
  it.each(["success", "missing-callback", "ownership-failed", "authority-lost", "claim-lost", "endpoint-claim-lost", "missing-claim", "cleanup-failed"] as const)("prepares source store ownership before recovery scheduler resume: %s", async scenario => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const handoff = { migrationId: "mig-op-1:scheduler:1:claim:1000", fromGatewayId: "shared-blue", toGatewayId: "shared-green",
      uid: "uid-alice", slug: "alice", stageAfterCutover: true as const,
      sourceRecovery: { migrationId: "mig-op-1:scheduler:1:claim:1000", sourceEpoch: 4, steps: [{ name: "quiesce-source", status: "done" as const }] } };
    const request = mkOp({ input: { uid: "uid-alice", fromGatewayId: "shared-blue", toGatewayId: "shared-green", recoverSourceOnly: true }, schedulerHandoff: handoff, attempts: 1 });
    const order: string[] = [];
    let prepared = false, authorityLost = false, claimLost = false;
    h.deps.assertMigrationRecoveryAuthority = vi.fn(async () => { if (authorityLost) throw new Error("recovery authority changed after ownership await"); });
    vi.mocked(h.deps.resolveGatewayUrl).mockImplementation(async (gatewayId, options) => {
      if (gatewayId !== "shared-blue") return `http://${gatewayId}.svc:3003`;
      if (!prepared) throw new Error("source runtime is not ready until store ownership is restored");
      if (!options?.allowUnready) throw new Error("Shared Service excludes the recovery Pod while ingress is held");
      if (scenario === "endpoint-claim-lost") claimLost = true;
      return "http://10.0.0.8:3003";
    });
    h.ctx.assertActiveClaim = scenario === "missing-claim" ? undefined : vi.fn(async () => { if (claimLost) throw new Error("operation claim replaced after ownership await"); });
    h.client.abortImport = vi.fn(async ({ mode }) => { order.push(`abort:${mode}`); });
    vi.mocked(h.client.unmount).mockImplementation(async ({ migrationId, slug }) => {
      order.push("unmount");
      if (scenario === "cleanup-failed") throw new Error("target cleanup incomplete");
      return { migrationId, slug, unmounted: true };
    });
    const prepare = vi.fn<NonNullable<MigrateUserDeps["prepareMigrationAgentStores"]>>(async (gatewayId, slug, authority) => {
      expect(gatewayId).toBe("shared-blue"); expect(slug).toBe("alice");
      expect(authority?.expectedUserUid).toBe("uid-alice");
      expect(authority?.assertCurrent).toBeTypeOf("function");
      await authority?.assertCurrent();
      order.push("ownership");
      if (scenario === "ownership-failed") throw new Error("ownership transfer refused");
      prepared = true;
      authorityLost = scenario === "authority-lost"; claimLost = scenario === "claim-lost";
    });
    h.deps.prepareMigrationAgentStores = scenario === "missing-callback" ? undefined : prepare;
    h.client.scheduler = vi.fn(async ({ migrationId, phase }) => {
      order.push(`scheduler:${phase}`);
      if (!prepared) throw new Error("permission denied for source agent schema");
      return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true };
    });
    h.client.resume = vi.fn(async () => { order.push("resume"); });
    h.deps.completeMigrationRecovery = vi.fn(async () => { order.push("complete"); });
    const result = await createMigrateUserHandler(h.deps)(request, h.ctx);
    if (scenario === "success") {
      expect(result, JSON.stringify(result)).toMatchObject({ success: false, rolledBack: true });
      expect(order).toEqual(["abort:keys", "abort:pre", "abort:final", "unmount", "ownership", "scheduler:resume", "resume", "complete"]);
      expect(h.deps.resolveGatewayUrl).toHaveBeenCalledWith("shared-blue", { allowUnready: true });
      expect(prepare).toHaveBeenCalledOnce();
    } else {
      expect(result.rolledBack).not.toBe(true);
      expect(h.client.scheduler).not.toHaveBeenCalled();
      expect(h.client.resume).not.toHaveBeenCalled();
      expect(h.deps.completeMigrationRecovery).not.toHaveBeenCalled();
      if (["missing-callback", "missing-claim", "cleanup-failed"].includes(scenario)) expect(prepare).not.toHaveBeenCalled();
      else expect(prepare).toHaveBeenCalledOnce();
    }
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });

  it.each(["success", "resume-failure", "authority-failure", "ownership-changed", "never-quiesced", "controller-restart"])("restores a pre-cutover user activation through the existing source-only worker: %s", async (scenario) => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const target = "alice-s-12345678";
    const id = `builder-activate-${target}-g1`;
    const request = mkOp({ id, status: "running", startedAt: 4_000, attempts: 1,
      input: { uid: "uid-alice", userSlug: "alice", fromGatewayId: "shared-blue", toGatewayId: target, source: "builder-activation-lease", recoverSourceOnly: true },
      schedulerHandoff: { migrationId: `mig-${id}:scheduler:1:claim:1000`, fromGatewayId: "shared-blue", toGatewayId: target, uid: "uid-alice", slug: "alice", stageAfterCutover: true },
    });
    const sourceRecovery: NonNullable<NonNullable<Operation["schedulerHandoff"]>["sourceRecovery"]> = { migrationId: request.schedulerHandoff!.migrationId, sourceEpoch: 4, steps: [{ name: "quiesce-source", status: "done" }] };
    request.schedulerHandoff!.sourceRecovery = sourceRecovery;
    if (scenario === "controller-restart") {
      delete request.input.recoverSourceOnly;
      delete request.schedulerHandoff!.sourceRecovery;
      h.client.abortImport = vi.fn().mockRejectedValue(new Error("live worker unavailable"));
      h.client.unmount = vi.fn(async ({ slug, migrationId }) => ({ migrationId, slug, unmounted: true }));
    }
    if (scenario === "resume-failure") h.client.resume = vi.fn().mockRejectedValue(new Error("native resume refused"));
    if (scenario === "authority-failure") h.deps.assertMigrationRecoveryAuthority = vi.fn().mockRejectedValue(new Error("authority changed"));
    if (scenario === "ownership-changed") h.deps.assertMigrationRecoveryAuthority = vi.fn().mockResolvedValueOnce(undefined).mockRejectedValue(new Error("authority changed during target cleanup"));
    if (scenario === "never-quiesced") {
      request.attemptHistory = [{ attempt: 1, startedAt: 1_000, completedAt: 2_000, error: "keys failed", classification: "transient", steps: [{ name: "keys-sync-state", status: "failed" }] }];
      sourceRecovery.steps = request.attemptHistory[0].steps;
      h.client.resume = vi.fn().mockRejectedValue(new Error("foreign voice hold"));
    }
    const result = await createMigrateUserHandler(h.deps)(request, h.ctx);
    expect(result.success).toBe(false);
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
    if (scenario === "success" || scenario === "never-quiesced" || scenario === "controller-restart") {
      expect(result.rolledBack).toBe(true);
      expect(h.deps.resolveGatewayUrl).toHaveBeenCalledWith(target, { allowUnready: true });
      expect(h.client.abortImport).not.toHaveBeenCalled();
      expect(h.client.unmount).toHaveBeenCalledOnce();
      if (scenario !== "never-quiesced") expect(h.client.resume).toHaveBeenCalledOnce();
      else expect(h.client.resume).not.toHaveBeenCalled();
      expect(h.deps.completeMigrationRecovery).toHaveBeenCalledOnce();
      expect(h.steps).toContainEqual(expect.objectContaining({ name: "recover-source", status: "done" }));
    } else {
      expect(h.deps.completeMigrationRecovery).not.toHaveBeenCalled();
      if (scenario === "authority-failure" || scenario === "ownership-changed") expect(h.client.resume).not.toHaveBeenCalled();
    }
  });
  it.each(["reserved", "missing-callback", "authority-lost", "scheduler-first", "scheduler-failed", "terminal-changed"] as const)("reserves an abandoned isolated target before source-only cleanup: %s", async scenario => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const target = "alice-m-12345678", id = `builder-activate-${target}-g1`;
    const op = mkOp({ id, status: "running", startedAt: 4_000, attempts: 1,
      input: { uid: "uid-alice", userSlug: "alice", fromGatewayId: "shared-blue", toGatewayId: target, source: "builder-activation-lease", recoverSourceOnly: true },
      schedulerHandoff: { migrationId: `mig-${id}:scheduler:1:claim:1000`, fromGatewayId: "shared-blue", toGatewayId: target,
        uid: "uid-alice", slug: "alice", stageAfterCutover: true },
    });
    op.schedulerHandoff!.sourceRecovery = { migrationId: op.schedulerHandoff!.migrationId, sourceEpoch: 4,
      steps: [{ name: "quiesce-source", status: "done" }] };
    if (scenario.startsWith("scheduler-")) delete op.schedulerHandoff!.stageAfterCutover;
    const events: string[] = [];
    h.client.scheduler = vi.fn(async ({ migrationId, phase }) => {
      events.push(`scheduler:${phase}`);
      if (scenario === "scheduler-failed" && phase === "abort") throw new Error("scheduler abort unavailable");
      return { operationId: migrationId, phase, agentIds: [], drained: true };
    });
    const originalUnmount = h.client.unmount;
    h.client.unmount = vi.fn(async request => {
      if (!reserved || scenario === "terminal-changed") throw new Error("User import cleanup has no matching target reservation");
      events.push("unmount");
      return originalUnmount(request);
    });
    let reserved = false;
    const reserve = vi.fn(async () => { events.push("reserve"); reserved = true; });
    h.deps.prepareIsolatedRecoveryTarget = scenario === "missing-callback" ? undefined : reserve;
    h.deps.assertMigrationRecoveryAuthority = vi.fn(async () => {
      events.push("authority");
      if (scenario === "authority-lost" && reserved) throw new Error("authority changed after reservation");
    });
    const result = await createMigrateUserHandler(h.deps)(op, h.ctx);
    if (scenario === "reserved") {
      expect(result, JSON.stringify(result)).toMatchObject({ success: false, rolledBack: true });
      expect(reserve).toHaveBeenCalledExactlyOnceWith({ recovery: { uid: "uid-alice", sourceGatewayId: "shared-blue", operationId: id, sourceEpoch: 4, claimStartedAt: 4_000 },
        targetGatewayId: target, migrationId: `mig-${id}`, slug: "alice" });
      expect(events.filter(event => event !== "authority")).toEqual(["reserve", "unmount", "scheduler:resume"]);
      expect(h.deps.prepareMigrationAgentStores).toHaveBeenNthCalledWith(1, target, "alice", expect.objectContaining({ expectedUserUid: "uid-alice" }));
      expect(h.deps.completeMigrationRecovery).toHaveBeenCalledOnce();
    } else {
      expect(result.rolledBack).not.toBe(true);
      expect(h.client.abortImport).not.toHaveBeenCalled();
      if (scenario.startsWith("scheduler-")) {
        expect(reserve).not.toHaveBeenCalled();
        expect(events).toEqual(["scheduler:abort"]);
      }
      expect(h.client.resume).not.toHaveBeenCalled();
      expect(h.deps.completeMigrationRecovery).not.toHaveBeenCalled();
    }
  });

  it.each(["handed-back", "authority-lost", "claim-lost"] as const)("hands the carried stores to the user's user for target cleanup and back to the source before it resumes: %s", async scenario => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const target = "alice-m-12345678", id = `builder-activate-${target}-g1`;
    const op = mkOp({ id, status: "running", startedAt: 4_000, attempts: 1,
      input: { uid: "uid-alice", userSlug: "alice", fromGatewayId: "shared-blue", toGatewayId: target, source: "builder-activation-lease", recoverSourceOnly: true },
      schedulerHandoff: { migrationId: `mig-${id}:scheduler:1:claim:1000`, fromGatewayId: "shared-blue", toGatewayId: target,
        uid: "uid-alice", slug: "alice", stageAfterCutover: true },
    });
    op.schedulerHandoff!.sourceRecovery = { migrationId: op.schedulerHandoff!.migrationId, sourceEpoch: 4,
      steps: [{ name: "quiesce-source", status: "done" }] };
    const events: string[] = [];
    let owner = "shared-blue", changed = false;
    vi.mocked(h.deps.resolveGatewayUrl).mockImplementation(async (gatewayId, options) => {
      if (gatewayId === target && options?.allowUnready) changed = scenario !== "handed-back";
      return `http://${gatewayId}.svc:3003`;
    });
    h.deps.assertMigrationRecoveryAuthority = vi.fn(async () => { if (changed && scenario === "authority-lost") throw new Error("recovery authority changed during target cleanup"); });
    h.ctx.assertActiveClaim = vi.fn(async () => { if (changed && scenario === "claim-lost") throw new Error("operation re-claimed during target cleanup"); });
    h.deps.prepareIsolatedRecoveryTarget = vi.fn(async () => { events.push("reserve"); });
    h.deps.prepareMigrationAgentStores = vi.fn(async (gatewayId, slug, authority) => {
      expect({ slug, uid: authority?.expectedUserUid }).toEqual({ slug: "alice", uid: "uid-alice" });
      await authority!.assertCurrent();
      owner = gatewayId;
      events.push(`stores:${gatewayId}`);
    });
    const unmount = h.client.unmount;
    h.client.unmount = vi.fn(async request => {
      if (owner !== target) throw new Error("PostgreSQL search capability unavailable: insufficient CREATE privilege");
      events.push(`unmount:${request.gatewayId}`);
      return unmount(request);
    });
    const resume = h.client.resume;
    h.client.resume = vi.fn(async request => {
      if (owner !== "shared-blue") throw new Error("source resumed without its stores");
      events.push("resume");
      return resume(request);
    });

    const result = await createMigrateUserHandler(h.deps)(op, h.ctx);

    if (scenario === "handed-back") {
      expect(result, JSON.stringify(result)).toMatchObject({ success: false, rolledBack: true });
      expect(events).toEqual(["reserve", `stores:${target}`, `unmount:${target}`, "stores:shared-blue", "resume"]);
      expect(h.deps.completeMigrationRecovery).toHaveBeenCalledOnce();
    } else {
      expect(result.rolledBack).not.toBe(true);
      expect(events).toEqual(["reserve", `stores:${target}`]);
      expect(h.client.scheduler).not.toHaveBeenCalled();
      expect(h.client.resume).not.toHaveBeenCalled();
      expect(h.deps.completeMigrationRecovery).not.toHaveBeenCalled();
    }
  });

  const previous = { migrationId: "mig-op-1:scheduler:1:claim:1000", fromGatewayId: "shared-blue", toGatewayId: "shared-green", uid: "uid-alice", slug: "alice" };
  function recovery() {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    return h;
  }
  const op = () => mkOp({ status: "running", startedAt: 4_000, schedulerHandoff: previous, attempts: 1, input: { uid: "uid-alice", fromGatewayId: "shared-blue", toGatewayId: "shared-green" } });
  it.each(["missing", "foreign-id", "changed-epoch", "history-evicted"])("requires exact durable recovery intent before native mutation: %s", async (scenario) => {
    const h = recovery();
    const request = op();
    request.input.recoverSourceOnly = true;
    const steps: OperationStep[] = [{ name: "keys-sync-state", status: "done" }, { name: "pre-sync-state", status: "failed", error: "agent database files are still held open: /state/agent.sqlite" }, { name: "rollback:unmount-target", status: "failed" }];
    request.schedulerHandoff = { ...previous, sourceRecovery: { migrationId: previous.migrationId, sourceEpoch: 4, steps } };
    if (scenario === "missing") delete request.schedulerHandoff.sourceRecovery;
    if (scenario === "foreign-id") request.schedulerHandoff.sourceRecovery!.migrationId = "mig-other:scheduler:1:claim:1000";
    if (scenario === "changed-epoch") request.schedulerHandoff.sourceRecovery!.sourceEpoch = 3;
    request.attemptHistory = Array.from({ length: 20 }, (_, index) => ({ attempt: 4 + index, startedAt: 1_000, completedAt: 2_000, error: "cleanup failed", classification: "terminal", steps: [] }));
    vi.mocked(h.client.resume).mockRejectedValue(new Error("foreign voice hold"));
    const result = await createMigrateUserHandler(h.deps)(request, h.ctx);
    expect(result.rolledBack === true).toBe(scenario === "history-evicted");
    expect(h.client.resume).not.toHaveBeenCalled();
    if (scenario !== "history-evicted") {
      expect(h.client.abortImport).not.toHaveBeenCalled();
      expect(h.client.unmount).not.toHaveBeenCalled();
      expect(h.client.scheduler).not.toHaveBeenCalled();
    }
  });
  it.each([
    ["failed in pre-sync before any quiesce", [{ name: "keys-sync-state", status: "done" }, { name: "pre-sync-state", status: "failed" }, { name: "rollback:unmount-gateway", status: "done" }]],
    ["failed its pre-drain probe", [{ name: "keys-sync-state", status: "done" }, { name: "pre-sync-state", status: "done" }, { name: "target-scheduler-ready", status: "done" }, { name: "wait-for-active-work", status: "failed" }, { name: "rollback:unmount-gateway", status: "done" }]],
    ["skipped its quiesce", [{ name: "keys-sync-state", status: "done" }, { name: "quiesce-source", status: "skipped" }, { name: "pre-sync-state", status: "failed" }]],
    ["never started its quiesce", [{ name: "keys-sync-state", status: "done" }, { name: "quiesce-source", status: "pending" }]],
  ] as const)("retries a move whose previous attempt %s without demanding recovery authority or touching the source", async (_label, steps) => {
    const h = recovery();
    const request = op();
    request.attemptHistory = [{ attempt: 1, startedAt: 1_000, completedAt: 2_000,
      error: "/push-rsync-state/shared-blue: 500 Timed out waiting for an OpenClaw runtime update",
      classification: "transient",
      steps: [...steps],
    }];
    h.deps.assertMigrationRecoveryAuthority = vi.fn().mockRejectedValue(new Error("workspace migration recovery authority changed"));

    expect(await createMigrateUserHandler(h.deps)(request, h.ctx)).toMatchObject({ success: true });

    expect(h.deps.assertMigrationRecoveryAuthority).not.toHaveBeenCalled();
    expect(h.deps.completeMigrationRecovery).not.toHaveBeenCalled();
    expect(h.client.abortImport).toHaveBeenCalledTimes(3);
    expect(h.client.unmount).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "shared-green" }));
    expect(h.client.scheduler).not.toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "shared-blue", phase: "resume" }));
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.client.transferState).toHaveBeenCalled();
  });

  it("releases source ingress, without recovery authority, when the previous attempt died after its probe acquired the hold", async () => {
    const h = recovery();
    const request = op();
    request.attemptHistory = [{ attempt: 1, startedAt: 1_000, completedAt: 2_000, error: "controller restarted", classification: "transient",
      steps: [{ name: "keys-sync-state", status: "done" }, { name: "pre-sync-state", status: "done" }, { name: "wait-for-active-work", status: "done" }],
    }];
    h.deps.assertMigrationRecoveryAuthority = vi.fn().mockRejectedValue(new Error("workspace migration recovery authority changed"));

    expect(await createMigrateUserHandler(h.deps)(request, h.ctx)).toMatchObject({ success: true });

    expect(h.deps.assertMigrationRecoveryAuthority).not.toHaveBeenCalled();
    expect(h.client.resume).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "shared-blue" }));
    expect(h.client.scheduler).not.toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "shared-blue", phase: "resume" }));
  });

  it("still demands recovery authority when the previous attempt held the source", async () => {
    const h = recovery();
    const request = op();
    request.attemptHistory = [{ attempt: 1, startedAt: 1_000, completedAt: 2_000, error: "flush failed", classification: "transient",
      steps: [{ name: "keys-sync-state", status: "done" }, { name: "quiesce-source", status: "done" }, { name: "flush-source", status: "failed" }],
    }];
    h.deps.assertMigrationRecoveryAuthority = vi.fn().mockRejectedValue(new Error("workspace migration recovery authority changed"));

    expect(await createMigrateUserHandler(h.deps)(request, h.ctx)).toMatchObject({ success: false });

    expect(h.deps.assertMigrationRecoveryAuthority).toHaveBeenCalledOnce();
    expect(h.client.transferState).not.toHaveBeenCalled();
  });

  it("aborts all old imports and the target before reopening native source ingress and publishing recovery", async () => {
    const h = recovery();
    const order: string[] = [];
    vi.mocked(h.client.abortImport).mockImplementation(async ({ mode }) => { order.push(`abort:${mode}`); });
    vi.mocked(h.client.unmount).mockImplementation(async ({ gatewayId, migrationId, slug }) => { order.push(`unmount:${gatewayId}`); return { migrationId, slug, unmounted: true }; });
    vi.mocked(h.client.resume).mockImplementation(async () => { order.push("resume"); });
    vi.mocked(h.deps.completeMigrationRecovery!).mockImplementation(async (input) => {
      expect(order).toEqual(["abort:keys", "abort:pre", "abort:final", "unmount:shared-green", "resume"]);
      expect(input).toMatchObject({ sourceEpoch: 4, claimStartedAt: 4_000, operationId: "op-1" });
      order.push("published");
    });
    expect(await createMigrateUserHandler(h.deps)(op(), h.ctx)).toMatchObject({ success: true });
    expect(h.client.abortImport).toHaveBeenCalledTimes(3);
    expect(h.ctx.persistSchedulerHandoff).toHaveBeenCalledWith(expect.objectContaining({ migrationId: "mig-op-1:scheduler:2:claim:4000" }));
  });
  it.each(["authority", "abort", "unmount", "resume", "publish"])("does not start a fresh transfer after %s recovery failure", async (step) => {
    const h = recovery();
    const fail = vi.fn(async () => { throw new Error("recovery refused"); });
    if (step === "authority") h.deps.assertMigrationRecoveryAuthority = fail;
    if (step === "abort") h.client.abortImport = fail;
    if (step === "unmount") h.client.unmount = fail;
    if (step === "resume") h.client.resume = fail;
    if (step === "publish") h.deps.completeMigrationRecovery = fail;
    expect(await createMigrateUserHandler(h.deps)(op(), h.ctx)).toMatchObject({ success: false });
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.ctx.persistSchedulerHandoff).not.toHaveBeenCalled();
    if (step !== "publish") expect(h.deps.completeMigrationRecovery).not.toHaveBeenCalled();
  });
  it("finishes boot recovery as a rollback rather than retrying the abandoned target", async () => {
    const h = recovery();
    const request = op();
    request.input.recoverSourceOnly = true;
    request.schedulerHandoff = { ...previous, sourceRecovery: { migrationId: previous.migrationId, sourceEpoch: 4, steps: [{ name: "quiesce-source", status: "done" }] } };
    expect(await createMigrateUserHandler(h.deps)(request, h.ctx)).toMatchObject({ success: false, rolledBack: true, error: "abandoned Shared migration rolled back; native source recovery completed" });
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.client.verifyTarget).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
    expect(h.steps).toContainEqual(expect.objectContaining({ name: "recover-source", status: "done" }));
  });
  it("resumes the source without contacting a removed target whose cleanup already completed", async () => {
    const h = recovery();
    const request = op();
    request.input.recoverSourceOnly = true;
    request.schedulerHandoff = { ...previous, sourceRecovery: { migrationId: previous.migrationId, sourceEpoch: 4, steps: [
      { name: "quiesce-source", status: "done" },
      { name: "rollback:scheduler-abort", status: "done" },
      { name: "rollback:unmount-target", status: "done" },
    ] } };
    vi.mocked(h.deps.resolveGatewayUrl).mockImplementation(async gatewayId => {
      if (gatewayId === "shared-green") throw new Error("target gateway was removed");
      return "http://source";
    });
    expect(await createMigrateUserHandler(h.deps)(request, h.ctx)).toMatchObject({ success: false, rolledBack: true });
    expect(h.client.abortImport).not.toHaveBeenCalled();
    expect(h.client.unmount).not.toHaveBeenCalled();
    expect(h.client.resume).toHaveBeenCalledOnce();
    expect(h.client.scheduler).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "shared-blue", phase: "resume" }));
    expect(h.deps.completeMigrationRecovery).toHaveBeenCalledOnce();
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });
  it("resumes the source of a failed move to an isolated gateway without contacting the target once that target is retired", async () => {
    const h = recovery();
    const target = "alice-xs-12345678";
    const request = op();
    request.input = { uid: "uid-alice", userSlug: "alice", source: "operator-isolated-gateway", fromGatewayId: "shared-blue", toGatewayId: target, recoverSourceOnly: true };
    request.schedulerHandoff = { ...previous, toGatewayId: target, stageAfterCutover: true, sourceRecovery: { migrationId: previous.migrationId, sourceEpoch: 4, steps: [
      { name: "quiesce-source", status: "done" },
      { name: "flush-source", status: "done" },
      { name: "final-sync-state", status: "failed" },
      { name: "rollback:unmount-target", status: "failed" },
    ], retiredTarget: { gatewayId: target } } };
    const order: string[] = [];
    vi.mocked(h.deps.resolveGatewayUrl).mockImplementation(async gatewayId => {
      if (gatewayId === target) throw new Error("target gateway was retired");
      return "http://source";
    });
    h.deps.assertMigrationRecoveryAuthority = vi.fn(async () => { order.push("authority"); });
    h.client.scheduler = vi.fn(async ({ migrationId, phase, gatewayId }) => {
      order.push(`scheduler:${phase}:${gatewayId}`);
      return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true };
    });
    h.client.resume = vi.fn(async ({ gatewayId }) => { order.push(`resume:${gatewayId}`); });
    h.deps.completeMigrationRecovery = vi.fn(async () => { order.push("complete"); });

    expect(await createMigrateUserHandler(h.deps)(request, h.ctx)).toMatchObject({
      success: false, rolledBack: true, error: "abandoned Shared migration rolled back; native source recovery completed",
    });

    expect(order.filter(step => step !== "authority")).toEqual(["scheduler:resume:shared-blue", "resume:shared-blue", "complete"]);
    expect(order[0]).toBe("authority");
    expect(order[order.indexOf("scheduler:resume:shared-blue") - 1]).toBe("authority");
    expect(order[order.indexOf("resume:shared-blue") - 1]).toBe("authority");
    expect(order[order.indexOf("complete") - 1]).toBe("authority");
    expect(h.deps.resolveGatewayUrl).not.toHaveBeenCalledWith(target, expect.anything());
    expect(h.deps.resolveGatewayUrl).not.toHaveBeenCalledWith(target);
    expect(h.client.abortImport).not.toHaveBeenCalled();
    expect(h.client.unmount).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });
  it("does not release unrelated voice ingress when the abandoned attempt failed before quiescence", async () => {
    const h = recovery();
    const request = op();
    request.input.recoverSourceOnly = true;
    request.attemptHistory = [{ attempt: 1, startedAt: 1_000, completedAt: 2_000,
      error: "rsync import port 30873 is already serving migrationId=other slug=bob",
      classification: "terminal", steps: [{ name: "keys-sync-state", status: "failed" }],
    }];
    request.schedulerHandoff = { ...previous, sourceRecovery: { migrationId: previous.migrationId, sourceEpoch: 4, steps: request.attemptHistory[0].steps } };
    vi.mocked(h.client.resume).mockRejectedValue(new Error("foreign voice hold"));
    expect(await createMigrateUserHandler(h.deps)(request, h.ctx)).toMatchObject({ rolledBack: true });
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.client.scheduler).toHaveBeenCalledWith(expect.objectContaining({ phase: "resume", gatewayId: "shared-blue" }));
    expect(h.deps.completeMigrationRecovery).toHaveBeenCalledOnce();
  });
  it.each(["released", "still-held", "purge-failed", "failed-entry", "transient"])("retries held target cleanup before publishing pre-quiesce source recovery: %s", async (scenario) => {
    const h = recovery();
    const request = op();
    request.input.recoverSourceOnly = true;
    request.attemptHistory = [{ attempt: 1, startedAt: 1_000, completedAt: 2_000,
      error: "agent database files are still held open: /state/agents/alice/agent/openclaw-agent.sqlite",
      classification: "terminal", steps: [{ name: "keys-sync-state", status: "done" }, { name: "pre-sync-state", status: "failed" }, { name: "rollback:unmount-target", status: "failed" }],
    }];
    if (scenario === "purge-failed") request.attemptHistory[0].error = "native cleanup incomplete: purgeFailed=true failed=[]";
    if (scenario === "failed-entry") request.attemptHistory[0].error = 'native cleanup incomplete: purgeFailed=false failed=["database purge failed"]';
    if (scenario === "transient") request.attemptHistory[0].error = "request timed out";
    request.attemptHistory[0].steps[1].error = request.attemptHistory[0].error;
    request.schedulerHandoff = { ...previous, sourceRecovery: { migrationId: previous.migrationId, sourceEpoch: 4, steps: request.attemptHistory[0].steps } };
    vi.mocked(h.client.resume).mockRejectedValue(new Error("foreign voice hold"));
    if (scenario === "still-held") vi.mocked(h.client.unmount).mockRejectedValue(new Error("agent database files are still held open"));

    const result = await createMigrateUserHandler(h.deps)(request, h.ctx);

    expect(result.rolledBack === true).toBe(scenario !== "still-held");
    if (scenario === "still-held") expect(result).toMatchObject({ success: false, error: "agent database files are still held open" });
    expect(h.client.abortImport).toHaveBeenCalledTimes(3);
    expect(h.client.unmount).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "shared-green" }));
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.deps.completeMigrationRecovery).toHaveBeenCalledTimes(scenario !== "still-held" ? 1 : 0);
  });

  it("refuses source-only recovery without original evidence despite another attempt's keys-sync failure", async () => {
    const h = recovery();
    const request = op();
    request.attempts = 2;
    request.input.recoverSourceOnly = true;
    request.steps = [{ name: "keys-sync-state", status: "failed" }];
    vi.mocked(h.client.resume).mockRejectedValue(new Error("voice hold still owned"));
    expect(await createMigrateUserHandler(h.deps)(request, h.ctx)).toMatchObject({ success: false, error: "Shared migration recovery intent missing or changed" });
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.deps.completeMigrationRecovery).not.toHaveBeenCalled();
  });
  it.each(["cutover", "source-moved"])("refuses source-only recovery before native RPCs after %s", async (scenario) => {
    const h = recovery();
    const request = op();
    request.input.recoverSourceOnly = true;
    if (scenario === "cutover") request.cutoverCommittedAt = 3_000;
    if (scenario === "source-moved") request.input.fromGatewayId = "shared-other";
    expect(await createMigrateUserHandler(h.deps)(request, h.ctx)).toMatchObject({ success: false, rolledBack: false });
    expect(h.client.scheduler).not.toHaveBeenCalled();
    expect(h.client.abortImport).not.toHaveBeenCalled();
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.deps.completeMigrationRecovery).not.toHaveBeenCalled();
  });
});

describe("private project agent workspace rollout", () => {
  it.each(["wake", "idle return"] as const)("keeps the source serving during %s until the running target supports the workspace", async direction => {
    const h = mkDeps();
    const wake = direction === "wake";
    const source = wake ? "shared-blue" : "user-blue";
    const target = wake ? "user-green" : "shared-green";
    vi.mocked(h.deps.readUser).mockResolvedValue({ slug: "alice", currentGatewayId: source });
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, gatewayClass: wake ? "shared" : "isolated" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: wake ? "isolated" : "shared" });
    const native = mockNativeReturn();
    if (!wake) vi.mocked(h.deps.prepareNativeVmReturn).mockResolvedValue(native);
    const readWorkspace = vi.fn(async (gatewayId: string): Promise<boolean | undefined> => gatewayId === source ? true : undefined);
    h.deps.readPrivateProjectAgentWorkspace = readWorkspace;
    const operation = mkOp({ origin: "automatic", input: { uid: "uid-alice", fromGatewayId: source, toGatewayId: target } });
    const handler = createMigrateUserHandler(h.deps);

    expect(await handler(operation, h.ctx)).toMatchObject({
      success: false,
      error: expect.stringContaining("gateway compatibility pending: status 503"),
      output: { gatewayCompatibilityPending: true },
    });
    expect(readWorkspace.mock.calls).toEqual([[source, "alice"], [target, "alice"]]);
    expect(h.deps.setMigrationPhase).not.toHaveBeenCalled();
    expect(h.deps.prepareNativeVmReturn).not.toHaveBeenCalled();
    expect(h.deps.setAssignmentState).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();

    readWorkspace.mockImplementation(async gatewayId => gatewayId === source);
    expect(await handler(operation, h.ctx)).toMatchObject({ success: true });
    expect(h.client.quiesce).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: source }));
    expect(h.deps.commitCutover).toHaveBeenCalledOnce();
  });

  it.each([undefined, false])("allows an older or ineligible source to move normally (%s)", async workspace => {
    const h = mkDeps();
    const readWorkspace = vi.fn(async (gatewayId: string) => gatewayId === "gw-blue" ? workspace : undefined);
    h.deps.readPrivateProjectAgentWorkspace = readWorkspace;
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });
    expect(readWorkspace).toHaveBeenCalledExactlyOnceWith("gw-blue", "alice");
    expect(h.deps.commitCutover).toHaveBeenCalledOnce();
  });
  it("waits when a GitHub-backed agent is eligible to adopt the private path before source quiesce", async () => {
    const h = mkDeps();
    h.deps.readPrivateProjectAgentWorkspace = vi.fn(async gatewayId => gatewayId === "gw-blue" ? false : undefined);
    vi.mocked(h.deps.readUserSnapshot).mockResolvedValue({ ...SNAPSHOT, projectAgents: [
      { projectId: "orbit", githubBacked: true, enabled: true, mmUserId: "bot", token: "pat", status: "provisioning" },
    ] });
    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
    expect(result).toMatchObject({ success: false, output: { gatewayCompatibilityPending: true } });
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.deps.setAssignmentState).not.toHaveBeenCalled();
  });

  it("keeps source custody when the running source cannot verify its workspace", async () => {
    const h = mkDeps();
    h.deps.readPrivateProjectAgentWorkspace = vi.fn(async () => { throw new Error("Gateway config could not be read"); });
    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
    expect(result).toMatchObject({ success: false, error: expect.stringContaining("Gateway config could not be read"),
      output: { gatewayCompatibilityPending: true } });
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });
});

describe("native VM return", () => {
  function nativeReturn(h: ReturnType<typeof mkDeps>) {
    const native = mockNativeReturn();
    h.deps.prepareNativeVmReturn = vi.fn(async () => native);
    return native;
  }

  it("recovers the reported older scheduler hold before retrying the same quiesce", async () => {
    const h = mkDeps();
    nativeReturn(h);
    const oldScheduler = "mig-builder-return-alice-s-old-g3:scheduler:1:claim:2000";
    h.deps.recoverAbandonedNativeScheduler = vi.fn(async () => undefined);
    const quiesce = h.client.quiesce;
    let blocked = true;
    h.client.quiesce = vi.fn(async request => {
      if (blocked && request.schedulerHandoff) {
        blocked = false;
        throw new MigrationRpcError("/quiesce/gw-blue: 500 quiesce failed", { status: 500, details: {
          error: "quiesce failed", message: `Cron agent octogee-alice-coach is held for migration ${oldScheduler}`,
        } });
      }
      return quiesce(request);
    });
    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
    expect(result.success).toBe(true);
    expect(h.deps.recoverAbandonedNativeScheduler).toHaveBeenCalledOnce();
    expect(h.deps.recoverAbandonedNativeScheduler).toHaveBeenCalledWith(
      expect.objectContaining({ fromGatewayId: "gw-blue", sourceEpoch: 4, hold: {
        operationId: "builder-return-alice-s-old-g3", migrationId: oldScheduler, agentId: "octogee-alice-coach",
      } }), expect.any(Function), expect.any(Function),
    );
    expect(vi.mocked(h.client.quiesce).mock.calls.filter(([request]) => request.schedulerHandoff)).toHaveLength(2);
  });

  it.each(["unavailable", "unsupported"] as const)("leaves a Native source serving when activation readiness is %s", async (readiness) => {
    const h = mkDeps();
    const native = nativeReturn(h);
    vi.mocked(h.client.sourceActivationReadiness).mockResolvedValue(readiness);

    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);

    expect(result).toMatchObject({
      success: false, rolledBack: false, error: "native return source activation export unavailable: status 503",
      output: { gatewayCompatibilityPending: true },
    });
    expect(classifyOperationFailure(result.error)).toBe("transient");
    expect(h.client.sourceActivationReadiness).toHaveBeenCalledExactlyOnceWith({ migrationId: "mig-op-1", gatewayId: "gw-blue", slug: "alice" });
    expect(h.ctx.persistSchedulerHandoff).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.deps.setAssignmentState).not.toHaveBeenCalled();
    expect(native.requestCheckpoint).not.toHaveBeenCalled();
  });

  it.each(["unavailable", "unsupported"] as const)("rolls back before forward recovery if source readiness becomes %s during Native drain", async (readiness) => {
    const h = mkDeps();
    const native = nativeReturn(h);
    vi.mocked(h.client.sourceActivationReadiness).mockResolvedValueOnce("ready").mockResolvedValueOnce(readiness);

    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);

    expect(result).toMatchObject({ success: false, rolledBack: true, error: "native return source activation export unavailable: status 503" });
    expect(h.client.transferState).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ mode: "keys" }));
    expect(h.client.quiesce).toHaveBeenCalledTimes(2);
    expect(h.client.resume).toHaveBeenCalledExactlyOnceWith({ migrationId: "mig-op-1", gatewayId: "gw-blue", slug: "alice" });
    expect(h.deps.setAssignmentState).toHaveBeenLastCalledWith(expect.objectContaining({ gatewayId: "gw-blue", state: "serving" }));
    expect(vi.mocked(h.ctx.persistSchedulerHandoff!).mock.calls.every(([state]) => !state.forwardRecovery)).toBe(true);
    expect(native.requestCheckpoint).not.toHaveBeenCalled();
  });

  it("keeps rollout exclusion for a Native return with an existing scheduler handoff", async () => {
    const h = mkDeps();
    nativeReturn(h);
    vi.mocked(h.client.sourceActivationReadiness).mockResolvedValue("unsupported");
    const schedulerHandoff = {
      migrationId: "mig-op-1:scheduler:1:claim:4000", uid: "uid-alice", slug: "alice",
      fromGatewayId: "gw-blue", toGatewayId: "gw-green",
    };

    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff }), h.ctx);

    expect(result).toEqual({
      steps: [], success: false, rolledBack: false, error: "native return source activation export unavailable: status 503",
    });
    expect(h.ctx.persistSchedulerHandoff).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
  });

  it("continues a validated Native forward recovery on its live source release", async () => {
    const h = mkDeps();
    const native = nativeReturn(h);
    const sourceRoot = { gatewayClass: "isolated", desiredStatus: "running" as const, desiredRelease: 2, liveRelease: 1 };
    vi.mocked(h.deps.useDurableMigration).mockImplementation(async (_source, _target, retainedRelease) => {
      if (!migrationSourceReady(sourceRoot, retainedRelease)) throw new Error("source gateway not migration-ready");
      return false;
    });
    const handoff = { migrationId: "mig-op-1:scheduler:1:claim:4000", uid: "uid-alice", slug: "alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", forwardRecovery: { schemaVersion: 1 as const, phase: "source-flushed" as const, sourceEpoch: 4 } };
    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: handoff }), h.ctx);
    expect(result).toMatchObject({ success: true });
    expect(native.park).toHaveBeenCalledOnce();
    expect(h.deps.useDurableMigration).toHaveBeenCalledWith("gw-blue", "gw-green", 1);
    expect(h.ctx.assertActiveClaim).toHaveBeenCalledWith(true);
    expect(h.client.sourceActivationReadiness).not.toHaveBeenCalled();
  });

  it("retains the live Native source release before the forward checkpoint", async () => {
    const h = mkDeps();
    const native = nativeReturn(h);
    const sourceRoot = { gatewayClass: "isolated", desiredStatus: "running" as const, desiredRelease: 2, liveRelease: 1 };
    vi.mocked(h.deps.useDurableMigration).mockImplementation(async (_source, _target, retainedRelease) => {
      if (!migrationSourceReady(sourceRoot, retainedRelease)) throw new Error("source gateway not migration-ready");
      return false;
    });
    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
    expect(result).toMatchObject({ success: true });
    expect(native.requestCheckpoint).toHaveBeenCalledOnce();
    expect(native.awaitCheckpoint).toHaveBeenCalledOnce();
    expect(native.park).toHaveBeenCalledOnce();
    expect(h.client.scheduler).toHaveBeenCalledWith(expect.objectContaining({ phase: "activate" }));
  });

  it("rejects an unconverged source for an ordinary migration", async () => {
    const h = mkDeps();
    const sourceRoot = { gatewayClass: "isolated", desiredStatus: "running" as const, desiredRelease: 2, liveRelease: 1 };
    vi.mocked(h.deps.useDurableMigration).mockImplementation(async (_source, _target, retainedRelease) => {
      if (!migrationSourceReady(sourceRoot, retainedRelease)) throw new Error("source gateway not migration-ready");
      return false;
    });
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: false, error: "source gateway not migration-ready" });
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.client.sourceActivationReadiness).not.toHaveBeenCalled();
  });

  it("does not relax source readiness when the forward recovery scope changed", async () => {
    const h = mkDeps();
    nativeReturn(h);
    const handoff = { migrationId: "mig-op-1:scheduler:1:claim:4000", uid: "uid-alice", slug: "alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", forwardRecovery: { schemaVersion: 1 as const, phase: "source-flushed" as const, sourceEpoch: 999 } };
    await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: handoff }), h.ctx);
    expect(h.deps.useDurableMigration).not.toHaveBeenCalled();
  });

  it("restores target SSH keys before retrying a fenced Native return", async () => {
    const h = mkDeps();
    nativeReturn(h);
    let targetHasKey = false;
    vi.mocked(h.client.transferState).mockImplementation(async request => {
      if (request.mode === "keys") targetHasKey = true;
      if (request.mode === "final" && !targetHasKey) throw new Error("local SSH public key is missing for alice");
      return { migrationId: request.migrationId, slug: request.slug, imported: true };
    });
    const handoff = { migrationId: "mig-op-1:scheduler:1:claim:4000", uid: "uid-alice", slug: "alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", forwardRecovery: { schemaVersion: 1 as const, phase: "source-flushed" as const, sourceEpoch: 4 } };
    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: handoff }), h.ctx);
    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(vi.mocked(h.client.transferState).mock.calls.map(([request]) => request.mode)).toEqual(["keys", "final"]);
    const stage = vi.mocked(h.client.scheduler).mock.calls.findIndex(([request]) => request.phase === "stage");
    expect(stage).toBeGreaterThanOrEqual(0);
    expect(vi.mocked(h.client.scheduler).mock.invocationCallOrder[stage]).toBeGreaterThan(
      vi.mocked(h.client.transferState).mock.invocationCallOrder[1],
    );
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.ctx.assertActiveClaim).toHaveBeenCalledWith(true);
  });

  it("keeps the source fenced when recovery key transfer fails", async () => {
    const h = mkDeps();
    nativeReturn(h);
    vi.mocked(h.client.transferState).mockRejectedValue(new Error("key transfer unavailable"));
    const handoff = { migrationId: "mig-op-1:scheduler:1:claim:4000", uid: "uid-alice", slug: "alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", forwardRecovery: { schemaVersion: 1 as const, phase: "source-flushed" as const, sourceEpoch: 4 } };
    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: handoff }), h.ctx);
    expect(result).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("key transfer unavailable") });
    expect(vi.mocked(h.client.transferState).mock.calls.map(([request]) => request.mode)).toEqual(["keys"]);
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });

  it("returns to a shared gateway after the prior assignment removed its user SSH key", async () => {
    const h = mkDeps();
    nativeReturn(h);
    let targetHasUserKey = false;
    vi.mocked(h.client.transferState).mockImplementation(async request => {
      if (request.mode === "keys") targetHasUserKey = true;
      if (request.mode === "final" && !targetHasUserKey) {
        throw new Error("local SSH public key is missing for alice");
      }
      return { migrationId: request.migrationId, slug: request.slug, imported: true };
    });
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });
    expect(vi.mocked(h.client.transferState).mock.calls.map(([request]) => request.mode)).toEqual(["keys", "final"]);
    expect(h.client.transferState).toHaveBeenNthCalledWith(1, {
      migrationId: "mig-op-1", slug: "alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", mode: "keys",
    });
  });

  it("hands off the current PostgreSQL store before checkpoint and cutover", async () => {
    const h = mkDeps();
    const native = nativeReturn(h);
    const order: string[] = [];
    h.client.transferState = vi.fn(async request => {
      if (request.mode === "keys") return { migrationId: "mig-op-1", slug: "alice", imported: true };
      order.push("store-handoff");
      expect(request).toMatchObject({ mode: "final", includeActivationManifest: true });
      return { migrationId: "mig-op-1", slug: "alice", imported: true };
    });
    native.requestCheckpoint.mockImplementation(async () => { order.push("request-checkpoint"); });
    vi.mocked(h.deps.commitCutover).mockImplementation(async () => {
      order.push("cutover");
    });
    expect(await createMigrateUserHandler(h.deps)(mkOp({ startedAt: 4000 }), h.ctx)).toMatchObject({ success: true });
    expect(order).toEqual(["store-handoff", "request-checkpoint", "cutover"]);
  });

  it("keeps the source available when returning user keys cannot be transferred", async () => {
    const h = mkDeps();
    const native = nativeReturn(h);
    vi.mocked(h.client.transferState).mockRejectedValueOnce(new Error("user key transfer failed"));
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: false, rolledBack: true });
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.client.flushGateway).not.toHaveBeenCalled();
    expect(native.requestCheckpoint).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
    expect(h.deps.setAssignmentState).not.toHaveBeenCalledWith(expect.objectContaining({ state: "quiescing" }));
  });

  it("unmounts the user on the live user after its writer hold is released and before suspending it", async () => {
    const h = mkDeps();
    const native = nativeReturn(h);
    const order: string[] = [];
    native.awaitCheckpoint.mockImplementation(async () => { order.push("checkpoint"); });
    native.releaseWriterHold.mockImplementation(async () => { order.push("release-writers"); });
    vi.mocked(h.client.unmount).mockImplementation(async ({ gatewayId, slug }) => {
      order.push(`unmount:${gatewayId}`);
      return { migrationId: "mig-op-1", slug, unmounted: true };
    });
    native.park.mockImplementation(async park => { order.push(`park:${park.mode}`); return { parked: "suspended" }; });
    const verify = h.client.verifyTarget;
    h.client.verifyTarget = vi.fn(async request => { order.push("verify"); return verify(request); });

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true, output: { nativeSourcePark: { parked: "suspended" } } });
    expect(order).toEqual(["checkpoint", "release-writers", "unmount:gw-blue", "park:suspend", "verify"]);
    expect(native.sourceVmStatus).toHaveBeenCalledOnce();
    expect(vi.mocked(h.deps.log).mock.calls.flat().join("\n")).toContain("source gw-blue suspended for reuse");
  });

  it("retains the native home when its checkpoint fails after the store cutover", async () => {
    const h = mkDeps();
    const native = nativeReturn(h);
    native.awaitCheckpoint.mockRejectedValue(new Error("checkpoint upload failed"));
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({
      success: false, rolledBack: false, error: expect.stringContaining("checkpoint upload failed"),
    });
    expect(h.deps.commitCutover).toHaveBeenCalledOnce();
    expect(native.park).not.toHaveBeenCalled();
    expect(native.releaseWriterHold).not.toHaveBeenCalled();
    expect(h.client.resume).not.toHaveBeenCalled();
  });





  it.each([true, false])("retains the source fence after a final import refusal regardless of target cleanup: %s", async (cleanupConfirmed) => {
    const h = mkDeps();
    const native = nativeReturn(h);
    const missingWitness = "Shared import has no original workspace identity witness";
    const order: string[] = [];
    const assignment = { gatewayId: "gw-blue", epoch: 4, state: "serving" };
    vi.mocked(h.deps.setAssignmentState).mockImplementation(async request => {
      expect(request.gatewayId).toBe(assignment.gatewayId);
      expect(request.epoch).toBe(assignment.epoch);
      assignment.state = request.state;
      order.push(`assignment:${request.state}`);
    });
    vi.mocked(h.client.transferState).mockImplementation(async request => {
      if (request.mode === "final") {
        expect(request).toMatchObject({ includeActivationManifest: true });
        expect(assignment.state).toBe("quiescing");
        order.push("final-import-refused");
        throw new MigrationRpcError(missingWitness, { status: 500 });
      }
      return { migrationId: request.migrationId, slug: request.slug, imported: true };
    });
    vi.mocked(h.client.abortImport).mockImplementation(async request => { order.push(`abort:${request.gatewayId}`); });
    vi.mocked(h.client.unmount).mockImplementation(async request => {
      order.push(`unmount:${request.gatewayId}`);
      if (!cleanupConfirmed) throw new MigrationTransportError("target cleanup outcome unknown");
      return { ...request, unmounted: true };
    });
    const scheduler = h.client.scheduler;
    h.client.scheduler = vi.fn(async request => {
      order.push(`scheduler:${request.gatewayId}:${request.phase}`);
      return scheduler(request);
    });
    vi.mocked(h.client.resume).mockImplementation(async request => { order.push(`resume:${request.gatewayId}`); });

    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);

    expect(result).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining(missingWitness) });
    expect(h.client.abortImport).not.toHaveBeenCalled();
    expect(h.client.unmount).not.toHaveBeenCalled();
    expect(order).toEqual(["assignment:quiescing", "scheduler:gw-green:stage-requester", "scheduler:gw-blue:export", "scheduler:gw-green:stage", "final-import-refused"]);
    expect(assignment).toEqual({ gatewayId: "gw-blue", epoch: 4, state: "quiescing" });
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
    expect(native.requestCheckpoint).not.toHaveBeenCalled();
    expect(native.park).not.toHaveBeenCalled();
    expect(h.client.restoreTarget).not.toHaveBeenCalled();
  });

  describe("checkpoint release readiness", () => {
    const handoff = { migrationId: "mig-op-1:scheduler:1", fromGatewayId: "gw-blue", toGatewayId: "gw-green", uid: "uid-alice", slug: "alice" };
    const op = () => mkOp({ attempts: 1, schedulerHandoff: handoff, input: {
      uid: "uid-alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", source: "builder-activation-lease",
    } });

    it("finishes an operator's return that restarted after cutover: final checkpoint, then the VM parks", async () => {
      const h = mkDeps({ sourceGatewayId: "gw-green" });
      const native = nativeReturn(h);
      const operatorReturn = mkOp({ attempts: 1, schedulerHandoff: handoff, input: {
        uid: "uid-alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green",
      } });

      expect(await createMigrateUserHandler(h.deps)(operatorReturn, h.ctx)).toMatchObject({ success: true });

      expect(native.park).toHaveBeenCalledOnce();
      expect(h.steps.filter(step => step.status === "done").map(step => step.name)).toEqual(
        expect.arrayContaining(["checkpoint-native-computer", "release-native-writers", "park-native-computer"]),
      );
    });

    it.each([
      new MigrationRpcError("VM containers paused", { status: 503 }),
      new MigrationRpcError("WS open failed: Unexpected server response: 503", { status: 500 }),
      new MigrationTransportError("VM containers paused"),
    ])("waits for the thawed user to retire its schedules and unmount before suspending it: %s", async (unavailable) => {
      const h = mkDeps({ sourceGatewayId: "gw-green" });
      const native = nativeReturn(h);
      const order: string[] = [];
      native.releaseWriterHold.mockImplementation(async () => { order.push("release-writers"); });
      native.park.mockImplementation(async () => { order.push("park"); return { parked: "suspended" }; });
      const unmount = h.client.unmount;
      h.client.unmount = vi.fn(async (request) => { order.push(`unmount:${request.gatewayId}`); return unmount(request); });
      const scheduler = h.client.scheduler;
      h.client.scheduler = vi.fn(async (request) => {
        if (request.phase === "retire") {
          if (order.at(-1) === "release-writers") {
            order.push("paused");
            throw unavailable;
          }
          order.push("retired");
        } else {
          order.push("activated");
        }
        return scheduler(request);
      });
      expect(await createMigrateUserHandler(h.deps)(op(), h.ctx)).toMatchObject({ success: true });
      expect(order).toEqual(["release-writers", "paused", "retired", "unmount:gw-blue", "park", "activated"]);
      expect(native.park).toHaveBeenCalledExactlyOnceWith({ mode: "suspend" });
      expect(h.deps.sleep).toHaveBeenCalledOnce();
    });

    it("stops instead of suspending a source whose thawed user never answers the retire", async () => {
      const h = mkDeps({ sourceGatewayId: "gw-green" });
      const native = nativeReturn(h);
      let clock = 5_000;
      vi.mocked(h.deps.now).mockImplementation(() => clock);
      vi.mocked(h.deps.sleep).mockImplementation(async (ms) => { clock += ms; });
      const scheduler = h.client.scheduler;
      h.client.scheduler = vi.fn(async (request) => {
        if (request.phase === "retire") throw new MigrationRpcError("VM paused", { status: 503 });
        expect(native.park).toHaveBeenCalledOnce();
        return scheduler(request);
      });
      expect(await createMigrateUserHandler(h.deps)(op(), h.ctx)).toMatchObject({ success: true });
      expect(clock).toBe(65_000);
      expect(native.park).toHaveBeenCalledExactlyOnceWith({ mode: "stop", reason: expect.stringContaining("did not resume") });
      expect(vi.mocked(h.client.scheduler).mock.calls.map(([request]) => request.phase).at(-1)).toBe("activate");
      expect(h.client.unmount).not.toHaveBeenCalled();
      const log = vi.mocked(h.deps.log).mock.calls.flat().join("\n");
      expect(log).toContain(`stay fenced under ${handoff.migrationId}`);
      expect(log).toContain("stopped instead of suspended");
    });

    it("waits for released source cleanup when no scheduler handoff was retained", async () => {
      const h = mkDeps({ sourceGatewayId: "gw-green" });
      nativeReturn(h);
      const unmount = h.client.unmount;
      h.client.unmount = vi.fn().mockRejectedValueOnce(new MigrationRpcError("paused", { status: 503 })).mockImplementation(unmount);
      const request = op();
      delete request.schedulerHandoff;
      expect(await createMigrateUserHandler(h.deps)(request, h.ctx)).toMatchObject({ success: true });
      expect(h.client.unmount).toHaveBeenCalledTimes(2);
      expect(h.deps.sleep).toHaveBeenCalledOnce();
    });



    it.each([false, true])("releases an earlier checkpoint before deferring an active user (source fenced=%s)", async (fenced) => {
      const h = mkDeps();
      const native = nativeReturn(h);
      native.checkpointRequested = true;
      const order: string[] = [];
      native.release.mockImplementation(async () => { order.push("release"); });
      const quiesce = h.client.quiesce;
      let calls = 0;
      h.client.quiesce = vi.fn(async (request) => {
        calls++;
        if (calls === (fenced ? 2 : 1)) throw new MigrationDrainPendingError("active user");
        return quiesce(request);
      });
      const scheduler = h.client.scheduler;
      h.client.scheduler = vi.fn(async (request) => {
        if (request.phase === "resume") expect(order).toContain("release");
        return scheduler(request);
      });
      h.client.resume = vi.fn(async () => {
        expect(order).toContain("release");
        if (order.at(-1) === "release") { order.push("paused"); throw new MigrationRpcError("paused", { status: 503 }); }
        order.push("resumed");
      });
      expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ waitingForUserIdle: true, rolledBack: false });
      expect(order).toEqual(["release", "paused", "resumed"]);
      expect(native.requestCheckpoint).not.toHaveBeenCalled();
      expect(h.deps.commitCutover).not.toHaveBeenCalled();
    });



    it("does not resume a rollback until the running source is reachable", async () => {
      const h = mkDeps();
      const native = nativeReturn(h);
      native.requestCheckpoint.mockRejectedValue(new Error("native return checkpoint claim authority changed"));
      let clock = 5_000;
      vi.mocked(h.deps.now).mockImplementation(() => clock);
      vi.mocked(h.deps.sleep).mockImplementation(async (ms) => { clock += ms; });
      const scheduler = h.client.scheduler;
      h.client.scheduler = vi.fn(async (request) => {
        if (request.phase === "resume") throw new MigrationRpcError("still paused", { status: 503 });
        return scheduler(request);
      });
      const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
      expect(result).toMatchObject({ success: false, rolledBack: false });
      expect(classifyOperationFailure(result.error)).toBe("transient");
      expect(h.deps.setAssignmentState).not.toHaveBeenCalledWith(expect.objectContaining({ state: "serving" }));
      expect(h.client.resume).not.toHaveBeenCalled();
    });

    it("stops cleanup if the operation claim changes while waiting for the VM", async () => {
      const h = mkDeps({ sourceGatewayId: "gw-green" });
      nativeReturn(h);
      let claimLost = false;
      h.ctx.assertActiveClaim = vi.fn(async () => { if (claimLost) throw new Error("operation re-claimed"); });
      vi.mocked(h.client.scheduler).mockRejectedValueOnce(new MigrationRpcError("paused", { status: 503 }));
      vi.mocked(h.deps.sleep).mockImplementation(async () => { claimLost = true; });
      expect(await createMigrateUserHandler(h.deps)(op(), h.ctx)).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("operation re-claimed") });
      expect(h.client.scheduler).toHaveBeenCalledOnce();
      expect(h.client.unmount).not.toHaveBeenCalled();
    });

    it.each([
      ["TERMINATED", true], ["STOPPED", false], [null, true], ["SUSPENDED", false],
    ] as const)("skips the RPCs and stops a source VM Compute reports %s (handoff=%s)", async (status, withHandoff) => {
      const h = mkDeps({ sourceGatewayId: "gw-green" });
      const native = nativeReturn(h);
      native.sourceVmStatus.mockResolvedValue(status);
      const request = op();
      if (!withHandoff) delete request.schedulerHandoff;
      expect(await createMigrateUserHandler(h.deps)(request, h.ctx)).toMatchObject({ success: true });
      expect(vi.mocked(h.client.scheduler).mock.calls.map(([call]) => [call.gatewayId, call.phase])).toEqual(withHandoff ? [["gw-green", "activate"]] : []);
      expect(h.client.unmount).not.toHaveBeenCalled();
      expect(h.deps.sleep).not.toHaveBeenCalled();
      expect(native.park).toHaveBeenCalledExactlyOnceWith({ mode: "stop", reason: `source VM is ${status ?? "absent"}` });
      expect(h.client.verifyTarget).toHaveBeenCalledOnce();
      expect(native.acknowledgeCompletedSchedulerHandoff).toHaveBeenCalledOnce();
      expect(h.steps.filter(step => step.status === "done").map(step => step.name)).toEqual([
        "checkpoint-native-computer", "release-native-writers", "park-native-computer", ...(withHandoff ? ["activate-scheduler"] : []), "verify-target",
      ]);
      const log = vi.mocked(h.deps.log).mock.calls.flat().join("\n");
      expect(log).toContain(`source VM is ${status ?? "absent"}; scheduler retire and unmount RPCs skipped`);
      if (withHandoff) expect(log).toContain(handoff.migrationId);
    });

    it.each(["stopped", "cleanup-failure"])("does not let a stop decision bypass a lost operation claim: %s", async path => {
      const h = mkDeps({ sourceGatewayId: "gw-green" });
      const native = nativeReturn(h);
      if (path === "stopped") native.sourceVmStatus.mockResolvedValue("TERMINATED");
      h.ctx.assertActiveClaim = vi.fn().mockRejectedValue(new Error("operation re-claimed"));
      expect(await createMigrateUserHandler(h.deps)(op(), h.ctx)).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("operation re-claimed") });
      expect(h.client.scheduler).not.toHaveBeenCalled();
      expect(h.client.unmount).not.toHaveBeenCalled();
      if (path === "cleanup-failure") expect(native.park).not.toHaveBeenCalled();
    });

    it.each([
      new MigrationRpcError("unauthorized", { status: 401 }),
      new MigrationRpcError("held database files", { status: 500 }),
    ])("stops the source on an unrelated cleanup failure without polling it away: %s", async (error) => {
      const h = mkDeps({ sourceGatewayId: "gw-green" });
      const native = nativeReturn(h);
      const scheduler = h.client.scheduler;
      h.client.scheduler = vi.fn(async (request) => {
        if (request.phase === "retire") throw error;
        return scheduler(request);
      });
      expect(await createMigrateUserHandler(h.deps)(op(), h.ctx)).toMatchObject({ success: true });
      expect(h.deps.sleep).not.toHaveBeenCalled();
      expect(vi.mocked(h.client.scheduler).mock.calls.map(([request]) => request.phase)).toEqual(["retire", "activate"]);
      expect(h.client.unmount).not.toHaveBeenCalled();
      expect(native.park).toHaveBeenCalledExactlyOnceWith({ mode: "stop", reason: `live source cleanup failed: ${error.message}` });
      expect(h.steps.filter(step => step.status === "failed").map(step => step.name)).toEqual(["retire-source-scheduler"]);
    });
  });

  it("joins Shared channel readiness after source cleanup without starting a competing restore", async () => {
    const h = mkDeps();
    const native = nativeReturn(h);
    const order: string[] = [];
    let clock = 1_000;
    h.deps.now = () => clock;
    const reportStep = h.ctx.reportStep;
    h.ctx.reportStep = step => {
      if (step.name === "checkpoint-native-computer" && step.status === "done") step.startedAt = 1_000;
      return reportStep(step);
    };
    native.requestCheckpoint.mockImplementation(async () => { order.push("request-checkpoint"); });
    native.awaitCheckpoint.mockImplementation(async () => { order.push("checkpoint"); clock += 25; });
    const transfer = h.client.transferState;
    h.client.transferState = vi.fn(async input => {
      if (input.mode === "final") {
        await input.reportImport?.("running", clock);
        await input.reportImport?.("done", clock);
      }
      return transfer(input);
    });
    const verify = h.client.verifyTarget;
    h.client.verifyTarget = vi.fn(async (input) => {
      order.push("verify");
      expect(h.client.unmount).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "gw-blue" }));
      return verify(input);
    });
    vi.mocked(h.deps.commitCutover).mockImplementation(async () => { order.push("cutover"); });
    native.park.mockImplementation(async () => { order.push("park"); return { parked: "suspended" }; });

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });
    expect(order).toEqual(["request-checkpoint", "cutover", "checkpoint", "park", "verify"]);
    expect(h.setMigrationPhase.mock.calls.map(([input]) => input.phase))
      .toEqual(["preparing", "waiting", "transferring", "checkpointing"]);
    expect(h.setMigrationPhase.mock.invocationCallOrder.at(-1))
      .toBeLessThan(native.requestCheckpoint.mock.invocationCallOrder[0]!);
    expect(h.deps.recordMigrationProgress).toHaveBeenCalledWith({
      operation: expect.objectContaining({ id: "op-1" }),
      event: expect.objectContaining({ status: "running", slug: "alice", at: expect.any(Number) }),
    });
    const journal = vi.mocked(h.deps.recordMigrationProgress).mock.calls.map(([{ event }]) => [event.phase, event.status]);
    expect(journal).toEqual(expect.arrayContaining([
      ["target-import-and-activation", "running"],
      ["target-import-and-activation", "done"],
      ["checkpoint-native-computer", "done"],
      ["park-native-computer", "done"],
      ["verify-target", "done"],
    ]));
    expect(h.deps.recordMigrationProgress).toHaveBeenCalledWith({
      operation: expect.objectContaining({ id: "op-1" }),
      event: expect.objectContaining({ phase: "checkpoint-native-computer", status: "done", elapsedMs: 25 }),
    });
    const lines = vi.mocked(h.deps.log).mock.calls.map(([message]) => message);
    expect(lines.length).toBeGreaterThan(0);
    expect(lines.every((line) => line.endsWith(" op=op-1") && line.match(/ op=/gu)?.length === 1)).toBe(true);
    expect(h.client.restoreTarget).not.toHaveBeenCalled();
    expect(h.client.transferState).toHaveBeenCalledTimes(2);
    expect(h.client.transferState).toHaveBeenNthCalledWith(2, expect.objectContaining({ mode: "final", includeActivationManifest: true }));
  });

  describe("Shared restore", () => {
    const interruptedMount = {
      migrationId: "mig-op-1", slug: "alice", ready: false,
      checks: { customerDir: true, coachWired: true, mountMarked: false },
    };
    const operation = () => mkOp({ cutoverCommittedAt: 100, input: {
      uid: "uid-alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", source: "builder-activation-lease",
    } });
    function recovery(input: { dispatched: boolean } = { dispatched: true }) {
      const h = mkDeps({ sourceGatewayId: "gw-green" });
      nativeReturn(h);
      h.ctx.assertActiveClaim = vi.fn(async () => undefined);
      h.ctx.withUserRestoreFence = vi.fn(async (_input, work) => work());
      h.ctx.assertUserRestoreSettled = vi.fn(async () => undefined);
      if (input.dispatched) {
        vi.mocked(h.ctx.assertUserRestoreSettled).mockRejectedValueOnce(new PendingUserRestoreError("pending"));
      }
      vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 7 });
      vi.mocked(h.deps.readUserSnapshot).mockResolvedValue({ ...SNAPSHOT, gatewayId: "gw-green" });
      return h;
    }

    it("leaves an interrupted Shared mount for the operator even when its agent reports healthy", async () => {
      const h = recovery({ dispatched: false });
      vi.mocked(h.client.verifyTarget).mockRejectedValue(new MigrationRpcError("incomplete mount", {
        status: 409, details: { ...interruptedMount, checks: { ...interruptedMount.checks, accountHealthy: true } },
      }));
      expect(await createMigrateUserHandler(h.deps)(operation(), h.ctx)).toMatchObject({
        success: false, rolledBack: false, error: expect.stringContaining("native return completion pending: status 503: incomplete mount"),
      });
      expect(h.client.verifyTarget).toHaveBeenCalledOnce();
      expect(h.ctx.withUserRestoreFence).not.toHaveBeenCalled();
      expect(h.client.restoreTarget).not.toHaveBeenCalled();
      expect(h.steps).not.toContainEqual(expect.objectContaining({ name: "restore-target" }));
    });

    it("resumes an exact dispatched restore under its assignment fence before completing the return", async () => {
      const h = recovery();
      vi.mocked(h.client.restoreTarget).mockImplementation(async (request) => {
        expect(h.ctx.assertActiveClaim).toHaveBeenCalled();
        return { migrationId: request.migrationId, slug: request.slug, restored: true, steps: ["verify-channel-ready"] };
      });
      expect(await createMigrateUserHandler(h.deps)(operation(), h.ctx)).toMatchObject({ success: true });
      expect(h.client.restoreTarget).toHaveBeenCalledWith({
        migrationId: "mig-op-1", gatewayId: "gw-green", uid: "uid-alice", slug: "alice",
        snapshot: { ...SNAPSHOT, gatewayId: "gw-green" }, resume: true,
      });
      expect(h.ctx.withUserRestoreFence).toHaveBeenCalledWith({
        uid: "uid-alice", slug: "alice", gatewayId: "gw-green", fromGatewayId: "gw-blue", assignmentEpoch: 7, resume: true,
      }, expect.any(Function));
      expect(h.ctx.assertUserRestoreSettled).toHaveBeenCalledTimes(2);
      expect(h.steps).toContainEqual(expect.objectContaining({ name: "restore-target", status: "done" }));
      expect(h.client.verifyTarget).toHaveBeenCalledOnce();
      expect(h.client.transferState).not.toHaveBeenCalled();
      expect(h.deps.commitCutover).not.toHaveBeenCalled();
    });

    it("never resumes a restore without durable coordination", async () => {
      const h = recovery();
      delete h.ctx.withUserRestoreFence;
      expect(await createMigrateUserHandler(h.deps)(operation(), h.ctx)).toMatchObject({ success: false });
      expect(h.client.restoreTarget).not.toHaveBeenCalled();
    });

    it("keeps a replacement-pod restore fenced and pending across repeated missing-persona-witness refusals after cutover", async () => {
      const h = recovery();
      const native = nativeReturn(h);
      const missingWitness = "Shared restore has no original workspace identity witness";
      const id = builderReturnOperationId("gw-blue", 1);
      const scope = { uid: "uid-alice", slug: "alice", gatewayId: "gw-green", fromGatewayId: "gw-blue", assignmentEpoch: 7 };
      const restoreAttempt = { ...scope, operationId: id, attemptId: "restore-before-pod-loss", phase: "dispatched", claimStartedAt: 3_000, dispatchedAt: 3_100 };
      const acknowledge = vi.fn(async () => undefined);
      const begin = vi.fn(async (input: Parameters<NonNullable<OperationContext["withUserRestoreFence"]>>[0]) => {
        expect(input).toEqual({ ...scope, resume: true });
        return acknowledge;
      });
      vi.mocked(h.client.restoreTarget).mockImplementation(async request => {
        expect(request).toMatchObject({ uid: scope.uid, slug: scope.slug, gatewayId: scope.gatewayId, migrationId: `mig-${id}`, resume: true });
        expect(request.snapshot).toMatchObject({ uid: scope.uid, slug: scope.slug, gatewayId: scope.gatewayId, status: "complete" });
        throw new MigrationRpcError(missingWitness, { status: 500 });
      });

      for (const attempts of [4, 5]) {
        const op = mkOp({ id, origin: "automatic", attempts, cutoverCommittedAt: 100, input: {
          uid: scope.uid, userSlug: scope.slug, fromGatewayId: scope.fromGatewayId, toGatewayId: scope.gatewayId, source: "builder-activation-lease",
        } });
        const { ctx, steps } = createOperationContext({
          opId: id, assertActiveClaim: h.ctx.assertActiveClaim, persist: vi.fn(async () => undefined), log: vi.fn(),
          userRestore: { begin, assertSettled: async () => assertUserRestoreSettled(op, restoreAttempt) },
        });
        const result = await createMigrateUserHandler(h.deps)(op, ctx);
        expect(result).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining(`native return completion pending: status 503: ${missingWitness}`) });
        expect(steps).toContainEqual(expect.objectContaining({ name: "restore-target", status: "failed", error: missingWitness }));
        const completion = buildOperationCompletionUpdate({ op, result, steps, now: 6_000 });
        expect(completion).toMatchObject({ status: "pending", startedAt: null, attempts: attempts + 1 });
        expect(completion.error).toEqual(expect.stringContaining(missingWitness));
        expect(() => assertUserRestoreSettled(op, restoreAttempt)).toThrow(PendingUserRestoreError);
      }

      expect(h.client.restoreTarget).toHaveBeenCalledTimes(2);
      expect(begin).toHaveBeenCalledTimes(2);
      expect(acknowledge).not.toHaveBeenCalled();
      expect(h.deps.readUser).toHaveBeenCalledWith(scope.uid);
      expect(h.deps.commitCutover).not.toHaveBeenCalled();
      expect(h.deps.setAssignmentState).not.toHaveBeenCalled();
      expect(h.client.resume).not.toHaveBeenCalled();
      expect(h.client.transferState).not.toHaveBeenCalled();
      expect(h.client.unmount).not.toHaveBeenCalled();
      expect(h.client.scheduler).not.toHaveBeenCalled();
      expect(h.client.verifyTarget).not.toHaveBeenCalled();
      expect(native.releaseWriterHold).not.toHaveBeenCalled();
      expect(native.park).not.toHaveBeenCalled();
      expect(native.acknowledgeCompletedSchedulerHandoff).not.toHaveBeenCalled();
    });

    it("does not accept ready state after an ambiguous earlier restore", async () => {
      const h = recovery({ dispatched: false });
      const native = nativeReturn(h);
      vi.mocked(h.ctx.assertUserRestoreSettled!).mockRejectedValue(new Error("restore delivery remains ambiguous"));
      expect(await createMigrateUserHandler(h.deps)(operation(), h.ctx)).toMatchObject({
        success: false, error: expect.stringContaining("ambiguous"),
      });
      expect(h.client.verifyTarget).not.toHaveBeenCalled();
      expect(h.client.restoreTarget).not.toHaveBeenCalled();
      expect(native.release).not.toHaveBeenCalled();
      expect(h.client.unmount).not.toHaveBeenCalled();
      expect(h.client.scheduler).not.toHaveBeenCalled();
    });

    it("does not dispatch when placement or suspension wins the fence transaction", async () => {
      const h = recovery();
      vi.mocked(h.ctx.withUserRestoreFence!).mockRejectedValue(new Error("restore assignment changed"));
      expect(await createMigrateUserHandler(h.deps)(operation(), h.ctx)).toMatchObject({ success: false });
      expect(h.client.restoreTarget).not.toHaveBeenCalled();
    });

    it.each([
      null,
      { ...SNAPSHOT, gatewayId: "gw-other" },
      { ...SNAPSHOT, gatewayId: "gw-green", uid: "uid-other" },
      { ...SNAPSHOT, gatewayId: "gw-green", slug: "other" },
      { ...SNAPSHOT, gatewayId: "gw-green", status: "provisioning" as const },
    ])("refuses a snapshot that no longer proves the assigned complete owner: %j", async (snapshot) => {
      const h = recovery();
      vi.mocked(h.deps.readUserSnapshot).mockResolvedValue(snapshot);
      expect(await createMigrateUserHandler(h.deps)(operation(), h.ctx)).toMatchObject({ success: false, rolledBack: false });
      expect(h.client.restoreTarget).not.toHaveBeenCalled();
    });

    it("refuses recovery after losing the operation claim", async () => {
      const h = recovery();
      vi.mocked(h.ctx.assertActiveClaim!).mockRejectedValue(new Error("operation re-claimed"));
      expect(await createMigrateUserHandler(h.deps)(operation(), h.ctx)).toMatchObject({ success: false, error: expect.stringContaining("operation re-claimed") });
      expect(h.client.restoreTarget).not.toHaveBeenCalled();
    });

    it.each([
      { migrationId: "other", slug: "alice", restored: true, steps: [] },
      { migrationId: "mig-op-1", slug: "other", restored: true, steps: [] },
      { migrationId: "mig-op-1", slug: "alice", restored: false, steps: [] },
    ])("rejects an unconfirmed or mismatched restore receipt: %j", async (receipt) => {
      const h = recovery();
      vi.mocked(h.client.restoreTarget).mockResolvedValue(receipt);
      expect(await createMigrateUserHandler(h.deps)(operation(), h.ctx)).toMatchObject({ success: false, rolledBack: false });
      expect(h.client.verifyTarget).not.toHaveBeenCalled();
    });

    it("does not report restored readiness after assignment changes during the RPC", async () => {
      const h = recovery();
      vi.mocked(h.deps.readUser).mockResolvedValueOnce({ slug: "alice", currentGatewayId: "gw-green" })
        .mockResolvedValue({ slug: "alice", currentGatewayId: "gw-other" });
      expect(await createMigrateUserHandler(h.deps)(operation(), h.ctx)).toMatchObject({ success: false, error: expect.stringContaining("owner changed") });
      expect(h.client.restoreTarget).toHaveBeenCalledOnce();
      expect(h.client.verifyTarget).not.toHaveBeenCalled();
    });

    it("does not verify completion when the claim is lost during restore", async () => {
      const h = recovery();
      let claimLost = false;
      vi.mocked(h.client.restoreTarget).mockImplementation(async (request) => {
        claimLost = true;
        return { migrationId: request.migrationId, slug: request.slug, restored: true, steps: [] };
      });
      vi.mocked(h.ctx.assertActiveClaim!).mockImplementation(async () => {
        if (claimLost) throw new Error("operation re-claimed");
      });
      expect(await createMigrateUserHandler(h.deps)(operation(), h.ctx)).toMatchObject({ success: false, error: expect.stringContaining("operation re-claimed") });
      expect(h.client.restoreTarget).toHaveBeenCalledOnce();
      expect(h.client.verifyTarget).not.toHaveBeenCalled();
    });

    it("leaves a busy restore pending without changing ownership", async () => {
      const h = recovery();
      vi.mocked(h.client.restoreTarget).mockRejectedValue(new Error("mount already in flight"));
      expect(await createMigrateUserHandler(h.deps)(operation(), h.ctx)).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("mount already in flight") });
      expect(h.client.verifyTarget).not.toHaveBeenCalled();
      expect(h.steps).toContainEqual(expect.objectContaining({ name: "restore-target", status: "failed" }));
    });

    it("does not restore again when verification remains incomplete after a resumed restore", async () => {
      const h = recovery();
      vi.mocked(h.client.verifyTarget).mockRejectedValue(new MigrationRpcError("incomplete mount", { status: 409, details: interruptedMount }));
      expect(await createMigrateUserHandler(h.deps)(operation(), h.ctx)).toMatchObject({ success: false, rolledBack: false });
      expect(h.client.restoreTarget).toHaveBeenCalledOnce();
      expect(h.client.verifyTarget).toHaveBeenCalledOnce();
    });
  });

  it("retries forward when Shared is still mounting without rolling back or declaring success", async () => {
    const h = mkDeps();
    nativeReturn(h);
    vi.mocked(h.client.verifyTarget).mockRejectedValue(new Error("status 409: defaultAgent not ready"));
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({
      success: false, rolledBack: false, error: expect.stringContaining("status 503"),
    });
    expect(h.deps.commitCutover).toHaveBeenCalledOnce();
    expect(h.client.unmount).not.toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "gw-green" }));
    expect(h.deps.setAssignmentState).not.toHaveBeenCalledWith(expect.objectContaining({ state: "serving" }));
  });

  function attachInProgress(): MigrationRpcError {
    return new MigrationRpcError("/verify/gw-green: 409 agent attaching", {
      status: 409,
      code: MIGRATION_VERIFY_DEFAULT_AGENT_ATTACH_IN_PROGRESS,
    });
  }

  it("waits out a agent attach Shared reports in progress instead of failing the return", async () => {
    const h = mkDeps();
    nativeReturn(h);
    const ready = h.client.verifyTarget;
    h.client.verifyTarget = vi.fn()
      .mockRejectedValueOnce(attachInProgress())
      .mockRejectedValueOnce(attachInProgress())
      .mockImplementation(ready);

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true, rolledBack: false });
    expect(h.client.verifyTarget).toHaveBeenCalledTimes(3);
    expect(h.deps.sleep).toHaveBeenCalledTimes(2);
    expect(h.steps.filter((step) => step.status === "failed")).toEqual([]);
  });

  it("stops waiting for an in-progress agent attach at the provisioner's attach deadline", async () => {
    const h = mkDeps();
    nativeReturn(h);
    let clock = 5_000;
    vi.mocked(h.deps.now).mockImplementation(() => clock);
    vi.mocked(h.deps.sleep).mockImplementation(async (ms: number) => { clock += ms; });
    vi.mocked(h.client.verifyTarget).mockRejectedValue(attachInProgress());

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({
      success: false, rolledBack: false, error: expect.stringContaining("native return completion pending"),
    });
    const slept = vi.mocked(h.deps.sleep).mock.calls.reduce((total, [ms]) => total + ms, 0);
    expect(slept).toBeGreaterThanOrEqual(ADD_USER_DEADLINE_MS);
    expect(slept).toBeLessThan(ADD_USER_DEADLINE_MS + 30_000);
  });

  it("fails promptly when Shared reports the agent unwired with no attach in progress", async () => {
    const h = mkDeps();
    nativeReturn(h);
    vi.mocked(h.client.verifyTarget).mockRejectedValue(
      new MigrationRpcError("/verify/gw-green: 409 coachWired:false", { status: 409 }),
    );

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({
      success: false, rolledBack: false, error: expect.stringContaining("coachWired:false"),
    });
    expect(h.client.verifyTarget).toHaveBeenCalledOnce();
    expect(h.deps.sleep).not.toHaveBeenCalled();
  });

  it("stops instead of suspending a source whose live unmount fails, and says so", async () => {
    const h = mkDeps();
    const native = nativeReturn(h);
    vi.mocked(h.client.unmount).mockRejectedValue(new Error("source unreachable"));
    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
    expect(result).toMatchObject({ success: true, rolledBack: false, output: {
      nativeSourcePark: { parked: "stopped", stopReason: "live source cleanup failed: source unreachable" },
    } });
    expect(native.park).toHaveBeenCalledExactlyOnceWith({ mode: "stop", reason: "live source cleanup failed: source unreachable" });
    expect(h.client.verifyTarget).toHaveBeenCalledOnce();
    expect(h.steps.filter(step => step.status === "failed").map(step => step.name)).toEqual(["unmount-source"]);
    const log = vi.mocked(h.deps.log).mock.calls.flat().join("\n");
    expect(log).toContain("live source cleanup failed: source unreachable; stopping gw-blue instead of suspending it");
    expect(log).toContain("source gw-blue stopped instead of suspended: live source cleanup failed: source unreachable");
    expect(h.deps.setAssignmentState).not.toHaveBeenCalledWith(expect.objectContaining({ state: "serving" }));
  });

  it("finishes a cutover by stopping a source whose route is gone", async () => {
    const h = mkDeps({ sourceGatewayId: "gw-green" });
    const native = nativeReturn(h);
    vi.mocked(h.deps.resolveGatewayUrl).mockImplementation(async (id) => {
      if (id === "gw-blue") throw new Error("source VM disappeared");
      return `http://${id}:18789`;
    });
    const result = await createMigrateUserHandler(h.deps)(mkOp({ input: {
      uid: "uid-alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", source: "builder-activation-lease",
    } }), h.ctx);
    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(native.park).toHaveBeenCalledExactlyOnceWith({ mode: "stop", reason: "live source cleanup failed: source VM disappeared" });
    expect(h.client.verifyTarget).toHaveBeenCalledOnce();
  });

  it.each([false, true])("requests the native checkpoint before Shared cutover and awaits it after, before release (resumed=%s)", async (requested) => {
    const { deps, ctx, client, events } = mkDeps();
    const native = mockNativeReturn(requested);
    native.requestCheckpoint.mockImplementation(async () => { events.push("request-checkpoint"); });
    native.awaitCheckpoint.mockImplementation(async () => { events.push("native-checkpoint"); });
    native.park.mockImplementation(async () => { events.push("park"); return { parked: "suspended" }; });
    deps.prepareNativeVmReturn = vi.fn(async () => native);
    const result = await createMigrateUserHandler(deps)(mkOp({}), ctx);
    expect(result.success).toBe(true);
    expect(native.requestCheckpoint).toHaveBeenCalledOnce();
    expect(native.awaitCheckpoint).toHaveBeenCalledOnce();
    expect(events.indexOf("request-checkpoint")).toBeLessThan(events.indexOf("cutover:gw-blue->gw-green:mirror=true"));
    expect(events.indexOf("native-checkpoint")).toBeGreaterThan(events.indexOf("cutover:gw-blue->gw-green:mirror=true"));
    expect(events.indexOf("native-checkpoint")).toBeLessThan(events.indexOf("park"));
    expect(client.transferState).toHaveBeenCalledTimes(2);
    expect(client.transferState).toHaveBeenNthCalledWith(2, expect.objectContaining({ mode: "final", includeActivationManifest: true }));
    expect(client.unmount).toHaveBeenCalledOnce();
    expect(client.flushGateway).toHaveBeenCalledTimes(requested ? 0 : 1);
    expect(native.release).not.toHaveBeenCalled();
    expect(native.park).toHaveBeenCalledOnce();
  });

  it("finishes source cleanup when a retry finds the native return already cut over", async () => {
    const { deps, ctx, client } = mkDeps({ sourceGatewayId: "gw-green" });
    const native = mockNativeReturn(true);
    deps.prepareNativeVmReturn = vi.fn(async () => native);
    const result = await createMigrateUserHandler(deps)(mkOp({ input: {
      uid: "uid-alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", source: "builder-activation-lease",
    } }), ctx);
    expect(result.success).toBe(true);
    expect(native.park).toHaveBeenCalledExactlyOnceWith({ mode: "suspend" });
    expect(client.unmount).toHaveBeenCalledOnce();
    expect(client.flushGateway).not.toHaveBeenCalled();
    expect(native.requestCheckpoint).not.toHaveBeenCalled();
    expect(client.verifyTarget).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "gw-green" }));
  });

  it("does not report a recovered cutover complete while the destination is unavailable", async () => {
    const h = mkDeps({ sourceGatewayId: "gw-green" });
    nativeReturn(h);
    vi.mocked(h.client.verifyTarget).mockRejectedValue(new Error("not connected"));
    const result = await createMigrateUserHandler(h.deps)(mkOp({ input: {
      uid: "uid-alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", source: "builder-activation-lease",
    } }), h.ctx);
    expect(result).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("not connected") });
  });

  it("rolls forward after an uncertain cutover response when Shared already owns the user", async () => {
    const { deps, ctx, client } = mkDeps();
    const native = mockNativeReturn();
    deps.prepareNativeVmReturn = vi.fn(async () => native);
    vi.mocked(deps.commitCutover).mockImplementation(async () => {
      vi.mocked(deps.readUser).mockResolvedValue({ slug: "alice", currentGatewayId: "gw-green" });
      throw new Error("lost response");
    });
    const result = await createMigrateUserHandler(deps)(mkOp({}), ctx);
    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(native.release).not.toHaveBeenCalled();
    expect(native.park).toHaveBeenCalledOnce();
    expect(client.unmount).toHaveBeenCalledOnce();
    expect(deps.setAssignmentState).not.toHaveBeenCalledWith(expect.objectContaining({ state: "serving" }));
  });

  it("keeps the source assignment when the native checkpoint claim fails", async () => {
    const { deps, ctx, client } = mkDeps();
    const native = mockNativeReturn();
    native.requestCheckpoint.mockRejectedValue(new Error("native VM has another checkpoint request"));
    deps.prepareNativeVmReturn = vi.fn(async () => native);
    const result = await createMigrateUserHandler(deps)(mkOp({}), ctx);
    expect(result).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("native VM has another checkpoint request") });
    expect(native.awaitCheckpoint).not.toHaveBeenCalled();
    expect(deps.commitCutover).not.toHaveBeenCalled();
    expect(client.unmount).not.toHaveBeenCalled();
    expect(native.release).not.toHaveBeenCalled();
    expect(deps.setAssignmentState).toHaveBeenLastCalledWith(expect.objectContaining({ state: "quiescing" }));
  });

  describe("partial scheduler handoff", () => {
    const handoffId = "mig-op-1:scheduler:1:claim:4000";
    const schedulerCalls = (h: ReturnType<typeof mkDeps>) =>
      vi.mocked(h.client.scheduler).mock.calls.map(([request]) => [request.gatewayId, request.phase, request.retainNonportable]);

    it.each([false, true])("restores the Builder when Shared refuses a schedule during a mixed rollout (older Shared: %s)", async olderShared => {
      const h = mkDeps();
      const native = nativeReturn(h);
      const message = "Cron job proactive-check belongs to another requester; recreate it from its own operator";
      const snapshot = {
        version: 1, operationId: handoffId, agentIds: ["octogee-alice-coach"],
        jobs: [{ id: "proactive-check", agentId: "octogee-alice-coach" }], scratch: [], retainedJobIds: [],
      };
      vi.mocked(h.client.scheduler).mockImplementation(async ({ migrationId, phase }) => {
        if (phase === "stage-requester") {
          if (olderShared) throw new MigrationRpcError("invalid scheduler migration request", { status: 400, details: { error: "invalid scheduler migration request" } });
          return { operationId: migrationId, phase, agentIds: [], drained: true, stageRequesterProfileId: "shared-operator" };
        }
        if (phase === "stage") {
          const body = { error: "scheduler migration failed", message, retryable: false };
          throw new MigrationRpcError(`/scheduler/gw-green: 500 ${JSON.stringify(body)}`, { status: 500, retryable: false });
        }
        return { operationId: migrationId, phase, agentIds: snapshot.agentIds, drained: true, snapshot };
      });

      const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);

      expect(result).toMatchObject({ success: false, rolledBack: true, error: expect.stringContaining(message) });
      expect(classifyOperationFailure(result.error)).toBe("terminal");
      expect(schedulerCalls(h)).toEqual([
        ["gw-green", "stage-requester", undefined], ["gw-blue", "export", true], ["gw-green", "stage", undefined], ["gw-green", "abort", undefined], ["gw-blue", "resume", undefined],
      ]);
      expect(vi.mocked(h.client.scheduler).mock.calls[1][0].targetRequesterProfileId).toBe(olderShared ? undefined : "shared-operator");
      expect(h.client.transferState).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ mode: "keys" }));
      expect(h.client.resume).toHaveBeenCalledExactlyOnceWith({ migrationId: "mig-op-1", gatewayId: "gw-blue", slug: "alice" });
      expect(h.deps.setAssignmentState).toHaveBeenLastCalledWith(expect.objectContaining({ gatewayId: "gw-blue", state: "serving" }));
      expect(vi.mocked(h.ctx.persistSchedulerHandoff!).mock.calls.every(([state]) => !state.forwardRecovery)).toBe(true);
      expect(h.deps.commitCutover).not.toHaveBeenCalled();
      expect(native.requestCheckpoint).not.toHaveBeenCalled();
    });

    it("exports against the Shared requester and leaves incompatible schedules dormant on the VM", async () => {
      const h = mkDeps();
      const native = nativeReturn(h);
      const order: string[] = [];
      vi.mocked(h.client.verifyTarget).mockImplementation(async () => {
        order.push("verify");
        return { migrationId: "mig-op-1", slug: "alice", ready: true, checks: { customerDir: true, coachWired: true, mountMarked: true } };
      });
      native.acknowledgeCompletedSchedulerHandoff.mockImplementation(async () => { order.push("acknowledge"); });
      native.park.mockImplementation(async () => { order.push("park"); return { parked: "suspended" }; });
      const snapshot = { version: 1, operationId: handoffId, agentIds: ["octogee-alice-coach"], jobs: [], scratch: [], retainedJobIds: ["desktop-watch", "proactive-check"] };
      vi.mocked(h.client.quiesce).mockImplementation(async (request) => {
        order.push(`quiesce:${request.gatewayId}`);
        expect(h.ctx.persistSchedulerHandoff).toHaveBeenCalledWith({ migrationId: handoffId, fromGatewayId: "gw-blue", toGatewayId: "gw-green", uid: "uid-alice", slug: "alice" });
        return { migrationId: "mig-op-1", slug: "alice", drained: true, runningCount: 0 };
      });
      vi.mocked(h.client.scheduler).mockImplementation(async ({ gatewayId, phase, migrationId }) => {
        order.push(`${gatewayId}:${phase}`);
        if (phase === "stage-requester") {
          return { operationId: migrationId, phase, agentIds: [], drained: true, stageRequesterProfileId: "shared-operator" };
        }
        return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true, snapshot };
      });
      vi.mocked(h.deps.commitCutover).mockImplementation(async () => { order.push("cutover"); });
      vi.mocked(h.client.unmount).mockImplementation(async ({ gatewayId, slug }) => {
        order.push(`unmount:${gatewayId}`);
        return { migrationId: "mig-op-1", slug, unmounted: true };
      });

      expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });
      expect(order).toEqual(["quiesce:gw-blue", "quiesce:gw-blue", "gw-green:stage-requester", "gw-blue:export", "gw-green:stage", "cutover", "gw-blue:retire", "unmount:gw-blue", "park", "gw-green:activate", "verify", "acknowledge"]);
      expect(vi.mocked(h.client.quiesce).mock.calls[1][0]).toMatchObject({ schedulerHandoff: true, schedulerMigrationId: handoffId, retainNonportable: true });
      expect(schedulerCalls(h)).toEqual([
        ["gw-green", "stage-requester", undefined], ["gw-blue", "export", true], ["gw-green", "stage", undefined], ["gw-blue", "retire", undefined], ["gw-green", "activate", undefined],
      ]);
      expect(vi.mocked(h.client.scheduler).mock.calls[1][0]).toMatchObject({ targetRequesterProfileId: "shared-operator" });
      expect(vi.mocked(h.client.scheduler).mock.calls[2][0]).toMatchObject({ migrationId: handoffId, agentIds: ["octogee-alice-coach"], snapshot });
      expect(h.steps.filter((step) => step.status === "done").map((step) => step.name)).toEqual([
        "keys-sync-state", "wait-for-active-work", "quiesce-source", "stage-scheduler", "flush-source", "transfer-agent-store", "request-native-checkpoint", "cutover-firestore", "checkpoint-native-computer",
        "release-native-writers", "retire-source-scheduler", "unmount-source", "park-native-computer", "activate-scheduler", "verify-target",
      ]);
      expect(vi.mocked(h.deps.log).mock.calls.flat().join("\n")).toContain("desktop-watch, proactive-check");
    });

    it.each(["activate", "verify"])("does not attest completion when %s fails", async phase => {
      const h = mkDeps();
      const native = nativeReturn(h);
      if (phase === "verify") vi.mocked(h.client.verifyTarget).mockRejectedValue(new Error("target unavailable"));
      else vi.mocked(h.client.scheduler).mockImplementation(async ({ migrationId, phase }) => {
        if (phase === "activate") throw new Error("scheduler unavailable");
        return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true, snapshot: { retainedJobIds: [] } };
      });
      expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: false, rolledBack: false });
      expect(native.acknowledgeCompletedSchedulerHandoff).not.toHaveBeenCalled();
    });





    it("stops the VM and leaves its exported copies fenced for the next activation when the live retire fails", async () => {
      const h = mkDeps();
      const native = nativeReturn(h);
      vi.mocked(h.client.scheduler).mockImplementation(async ({ phase, migrationId }) => {
        if (phase === "retire") throw new Error("VM unreachable");
        if (phase === "activate") expect(native.park).toHaveBeenCalledOnce();
        return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true, snapshot: { retainedJobIds: [] } };
      });

      expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });
      expect(schedulerCalls(h).map(([, phase]) => phase)).toEqual(["stage-requester", "export", "stage", "retire", "activate"]);
      expect(h.client.unmount).not.toHaveBeenCalled();
      expect(native.park).toHaveBeenCalledExactlyOnceWith({ mode: "stop", reason: "live source cleanup failed: VM unreachable" });
      expect(vi.mocked(h.deps.log).mock.calls.flat().join("\n")).toContain(`stay fenced under ${handoffId}`);
    });

    it("does not report the schedules fenced once the live user retired them, even if its unmount then fails", async () => {
      const h = mkDeps();
      const native = nativeReturn(h);
      vi.mocked(h.client.unmount).mockRejectedValue(new MigrationRpcError("unmount refused", { status: 500 }));

      expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });
      expect(schedulerCalls(h).map(([, phase]) => phase)).toEqual(["stage-requester", "export", "stage", "retire", "activate"]);
      expect(native.park).toHaveBeenCalledExactlyOnceWith({ mode: "stop", reason: "live source cleanup failed: unmount refused" });
      expect(vi.mocked(h.deps.log).mock.calls.flat().join("\n")).not.toContain("stay fenced");
    });

    it("finishes the scheduler handoff when a retry finds the native return already cut over", async () => {
      const h = mkDeps({ sourceGatewayId: "gw-green" });
      const native = nativeReturn(h);
      const handoff = { migrationId: handoffId, fromGatewayId: "gw-blue", toGatewayId: "gw-green", uid: "uid-alice", slug: "alice" };
      const order: string[] = [];
      vi.mocked(h.client.scheduler).mockImplementation(async ({ gatewayId, phase, migrationId }) => {
        order.push(`${gatewayId}:${phase}`);
        return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true };
      });
      vi.mocked(h.client.unmount).mockImplementation(async ({ gatewayId, slug }) => {
        order.push(`unmount:${gatewayId}`);
        return { migrationId: "mig-op-1", slug, unmounted: true };
      });

      expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: handoff, attempts: 1, input: {
        uid: "uid-alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", source: "builder-activation-lease",
      } }), h.ctx)).toMatchObject({ success: true });
      expect(order).toEqual(["gw-blue:retire", "unmount:gw-blue", "gw-green:activate"]);
      expect(native.park).toHaveBeenCalledExactlyOnceWith({ mode: "suspend" });
      expect(h.client.verifyTarget).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "gw-green" }));
      expect(h.client.transferState).not.toHaveBeenCalled();
    });

    it("re-exports portable schedules under a fresh handoff when a restart resumes a claimed checkpoint", async () => {
      const h = mkDeps();
      const native = nativeReturn(h);
      native.checkpointRequested = true;
      const previous = { migrationId: handoffId, fromGatewayId: "gw-blue", toGatewayId: "gw-green", uid: "uid-alice", slug: "alice" };
      const retried = "mig-op-1:scheduler:2:claim:6000";
      const order: string[] = [];
      vi.mocked(h.client.quiesce).mockImplementation(async (request) => {
        order.push(`quiesce:${request.gatewayId}:${request.schedulerMigrationId}:${request.retainNonportable}`);
        return { migrationId: "mig-op-1", slug: "alice", drained: true, runningCount: 0 };
      });
      vi.mocked(h.client.scheduler).mockImplementation(async ({ gatewayId, phase, migrationId }) => {
        order.push(`${gatewayId}:${phase}:${migrationId}`);
        return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true, snapshot: { retainedJobIds: [] } };
      });
      vi.mocked(h.deps.commitCutover).mockImplementation(async () => { order.push("cutover"); });

      expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: previous, attempts: 1, startedAt: 6_000 }), h.ctx)).toMatchObject({ success: true });
      expect(h.client.sourceActivationReadiness).not.toHaveBeenCalled();
      expect(order).toEqual([
        `gw-green:abort:${handoffId}`, `gw-blue:resume:${handoffId}`,
        "quiesce:gw-blue:undefined:undefined",
        `quiesce:gw-blue:${retried}:true`, `gw-green:stage-requester:${retried}`, `gw-blue:export:${retried}`, `gw-green:stage:${retried}`,
        "cutover", `gw-blue:retire:${retried}`, `gw-green:activate:${retried}`,
      ]);
      expect(h.ctx.persistSchedulerHandoff).toHaveBeenCalledWith({ ...previous, migrationId: retried });
      expect(h.client.flushGateway).not.toHaveBeenCalled();
      expect(native.requestCheckpoint).toHaveBeenCalledOnce();
      expect(native.awaitCheckpoint).toHaveBeenCalledOnce();
    });
  });
});

describe("migrate-customer — gateway VM activation", () => {
  it("moves the user's schedules onto the VM through the user's schedule transfer record", async () => {
    const h = mkDeps();
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "isolated" });

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });

    expect(h.events.filter((event) => /^(schedules-|cutover:)/.test(event))).toEqual([
      "schedules-saved:uid-alice/mig-op-1", "cutover:gw-blue->gw-green:mirror=true", "schedules-restored:uid-alice/mig-op-1:gw-green",
    ]);
    expect(h.client.calls.filter((call) => call.startsWith("schedules:") || call.startsWith("unmount:"))).toEqual([
      "schedules:gw-blue:snapshot", "schedules:gw-blue:remove", "schedules:gw-green:restore", "unmount:gw-blue",
    ]);
    expect(h.transfers.get("uid-alice/mig-op-1")).toMatchObject({ sourceGatewayId: "gw-blue", targetGatewayId: "gw-green", records: [STANDUP], restoredTo: "gw-green" });
    expect(h.client.scheduler).not.toHaveBeenCalled();
    expect(vi.mocked(h.client.quiesce).mock.calls.every(([request]) => request.schedulerHandoff === undefined)).toBe(true);
  });

  it("converges the user's durable config on the source's accepted commit before verifying", async () => {
    const h = mkDeps();
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "isolated" });

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });

    expect(vi.mocked(h.client.flushGateway).mock.calls.map(([request]) => request)
      .filter((request) => request.gatewayId === "gw-green")).toEqual([expect.objectContaining({
      reason: "migration-converge",
      expectedSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT,
    })]);
  });

  it("uses the Builder's final import acknowledgment to cut over on the first attempt", async () => {
    const h = mkDeps();
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "isolated" });

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });

    expect(h.client.transferState).toHaveBeenLastCalledWith(expect.objectContaining({ mode: "final", acknowledgeBuilderHandoff: true }));
    expect(h.deps.commitCutover).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
      builderHandoff: { operationId: "op-1", acknowledgment: expect.objectContaining({ systemConfigCommit: TARGET_SYSTEM_CONFIG_COMMIT }) },
    }));
    expect(h.client.resume).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ gatewayId: "gw-green", role: "target" }));
    expect(vi.mocked(h.client.transferState).mock.invocationCallOrder.at(-1)).toBeLessThan(vi.mocked(h.deps.commitCutover).mock.invocationCallOrder[0]);
    expect(vi.mocked(h.deps.commitCutover).mock.invocationCallOrder[0]).toBeLessThan(vi.mocked(h.client.resume).mock.invocationCallOrder[0]);
    expect(h.client.flushGateway).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ gatewayId: "gw-blue", reason: "migration-final" }));
  });

  it.each(["missing", "wrong epoch", "stale claim"] as const)("keeps the Shared assignment when the Builder acknowledgment is %s", async (reason) => {
    const h = mkDeps();
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "isolated" });
    const transfer = vi.mocked(h.client.transferState).getMockImplementation()!;
    vi.mocked(h.client.transferState).mockImplementation(async (request) => {
      const response = await transfer(request);
      if (!response.builderHandoff) return response;
      if (reason === "missing") delete response.builderHandoff;
      else if (reason === "stale claim") response.builderHandoff.claimStartedAt -= 1;
      else response.builderHandoff.sourceEpoch += 1;
      return response;
    });

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({
      success: false,
      error: expect.stringContaining("did not acknowledge the current handoff"),
    });
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });

  it("fails a User-to-User activation whose source flush proves no commit", async () => {
    const h = mkDeps();
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, gatewayClass: "isolated" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "isolated" });
    vi.mocked(h.client.flushGateway).mockImplementation(async ({ migrationId, slug }) => ({
      migrationId, slug, ok: true, durationMs: 1, steps: [],
    }));

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: false });
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });

  it("never converges a Shared target, which holds no durable config", async () => {
    const h = mkDeps();

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });

    expect(vi.mocked(h.client.flushGateway).mock.calls.map(([request]) => request)
      .filter((request) => request.gatewayId === "gw-green")).toEqual([]);
  });
});

describe("migrate-customer — User activation onto a held VM", () => {
  const deferred = {
    migrationId: "mig-op-1:scheduler:1:claim:4000", fromGatewayId: "gw-blue", toGatewayId: "gw-green", uid: "uid-alice", slug: "alice",
    stageAfterCutover: true as const,
    scheduleTransfer: true as const,
  };

  function heldActivation(options: { sourceGatewayId?: string } = {}) {
    const h = mkDeps(options);
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "isolated" });
    const order: string[] = [];
    const schedules = vi.mocked(h.client.schedules).getMockImplementation()!;
    vi.mocked(h.client.schedules).mockImplementation(async (request) => {
      order.push(`${request.gatewayId}:${request.op}`);
      return schedules(request);
    });
    vi.mocked(h.deps.commitCutover).mockImplementation(async () => { order.push("cutover"); });
    vi.mocked(h.ctx.persistSchedulerHandoff!).mockImplementation(async (state) => { order.push(`persist:${JSON.stringify(state)}`); });
    vi.mocked(h.client.unmount).mockImplementation(async ({ gatewayId, slug }) => {
      order.push(`unmount:${gatewayId}`);
      return { migrationId: "mig-op-1", slug, unmounted: true };
    });
    return { ...h, order };
  }

  it("snapshots the source after it is fenced and recreates the schedules on the VM only after cutover releases it", async () => {
    const h = heldActivation();

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });

    expect(h.order).toEqual([
      `persist:${JSON.stringify(deferred)}`,
      "gw-blue:snapshot",
      "gw-blue:remove",
      `persist:${JSON.stringify({ ...deferred, forwardRecovery: { schemaVersion: 1, phase: "source-flushed", sourceEpoch: 4, sourceSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT } })}`,
      "cutover", "gw-green:restore", "unmount:gw-blue",
    ]);
  });

  it("persists a Shared target's handoff without the held-vm marker", async () => {
    const h = mkDeps();
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });
    expect(h.ctx.persistSchedulerHandoff).toHaveBeenCalledTimes(2);
    expect(h.ctx.persistSchedulerHandoff).toHaveBeenCalledWith({
      scheduleTransfer: true,
      migrationId: "mig-op-1:scheduler:1:claim:4000", fromGatewayId: "gw-blue", toGatewayId: "gw-green", uid: "uid-alice", slug: "alice",
    });
  });

  it.each([false, true])("retires deferred native schedules before the VM restore (retry=%s)", async retry => {
    const h = heldActivation(retry ? { sourceGatewayId: "gw-green" } : {});
    if (retry) h.transfers.set("uid-alice/mig-op-1", PENDING_SCHEDULES);
    vi.mocked(h.deps.retireNativeSchedulerBeforeStage).mockImplementation(async input => {
      expect(input).toEqual({ uid: "uid-alice", slug: "alice", gatewayId: "gw-green", operationId: "op-1", claimedStartedAt: 4_000 });
      h.order.push("retire-deferred-native");
    });
    const op = mkOp({ startedAt: 4_000, ...(retry ? { schedulerHandoff: deferred, attempts: 1, cutoverCommittedAt: 4_000 } : {}) });
    expect(await createMigrateUserHandler(h.deps)(op, h.ctx)).toMatchObject({ success: true });
    expect(h.order.indexOf("retire-deferred-native")).toBeGreaterThan(-1);
    expect(h.order.indexOf("retire-deferred-native")).toBeLessThan(h.order.indexOf("gw-green:restore"));
  });

  it("restores a rolled-back snapshot to the source without retiring native schedules there", async () => {
    const h = heldActivation();
    vi.mocked(h.client.flushGateway).mockRejectedValue(new Error("durable checkpoint unavailable"));

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: false, rolledBack: true });

    expect(h.order.filter((call) => /:(snapshot|restore)$/.test(call))).toEqual(["gw-blue:snapshot", "gw-blue:restore"]);
    expect(h.transfers.get("uid-alice/mig-op-1")).toMatchObject({ restoredTo: "gw-blue" });
    expect(h.deps.retireNativeSchedulerBeforeStage).not.toHaveBeenCalled();
  });

  it.each([false, true])("keeps native retirement failure pending before schedule restore (postcutover retry: %s)", async retry => {
    const h = heldActivation(retry ? { sourceGatewayId: "gw-green" } : {});
    if (retry) h.transfers.set("uid-alice/mig-op-1", PENDING_SCHEDULES);
    vi.mocked(h.deps.commitCutover).mockImplementation(async () => {
      h.order.push("cutover");
      vi.mocked(h.deps.readUser).mockResolvedValue({ slug: "alice", currentGatewayId: "gw-green" });
    });
    vi.mocked(h.deps.retireNativeSchedulerBeforeStage).mockRejectedValue(new Error("native scheduler retirement authority changed"));
    const op = mkOp(retry ? { schedulerHandoff: deferred, attempts: 1, cutoverCommittedAt: 4_000 } : {});

    const result = await createMigrateUserHandler(h.deps)(op, h.ctx);

    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(result.error).toContain("status 503");
    expect(result.error).toContain("native scheduler retirement authority changed");
    expect(h.order).not.toContain("gw-green:restore");
    expect(h.order).not.toContain("unmount:gw-blue");
    expect(h.transfers.get("uid-alice/mig-op-1")?.restoredTo).toBeUndefined();
    vi.mocked(h.deps.retireNativeSchedulerBeforeStage).mockResolvedValue(undefined);
    expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: deferred, attempts: 1, cutoverCommittedAt: 4_000 }), h.ctx))
      .toMatchObject({ success: true, rolledBack: false });
    expect(h.order).toContain("gw-green:restore");
    expect(h.order).toContain("unmount:gw-blue");
  });

  it("restores the persisted snapshot when a retry finds the cutover committed", async () => {
    const h = heldActivation({ sourceGatewayId: "gw-green" });
    h.transfers.set("uid-alice/mig-op-1", PENDING_SCHEDULES);

    expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: deferred, attempts: 1, cutoverCommittedAt: 4_000 }), h.ctx))
      .toMatchObject({ success: true });

    expect(h.order).toEqual(["gw-green:restore", "unmount:gw-blue"]);
    expect(h.client.schedules).toHaveBeenCalledWith({ migrationId: "mig-op-1", slug: "alice", gatewayId: "gw-green", op: "restore", records: [STANDUP] });
    expect(h.transfers.get("uid-alice/mig-op-1")).toMatchObject({ restoredTo: "gw-green", restoredAt: 5_000, restoreFailures: [] });
    expect(h.client.scheduler).not.toHaveBeenCalled();
  });

  it("activates the assigned user after losing the cutover acknowledgment", async () => {
    const h = heldActivation({ sourceGatewayId: "gw-green" });
    const handoff = { ...deferred, fromGatewayId: "shared-blue" };
    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: handoff, attempts: 20 }), h.ctx);
    expect(result).toMatchObject({ success: true });
    expect(h.client.resume).toHaveBeenCalledWith({ migrationId: "mig-op-1", gatewayId: "gw-green", slug: "alice", role: "target" });
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
  });

  it("keeps assignment recovery pending while the owner read is unavailable", async () => {
    const h = heldActivation();
    vi.mocked(h.deps.readUser).mockRejectedValue(new Error("unavailable"));
    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: deferred }), h.ctx);
    expect(result).toMatchObject({ success: false, error: "migration ownership lookup pending: status 503: unavailable" });
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.client.unmount).not.toHaveBeenCalled();
  });

  it("does not restore again once the snapshot is recorded restored", async () => {
    const h = heldActivation({ sourceGatewayId: "gw-green" });
    h.transfers.set("uid-alice/mig-op-1", { ...PENDING_SCHEDULES, restoredTo: "gw-green", restoredAt: 4_800, restoreFailures: [] });

    expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: deferred, attempts: 1 }), h.ctx))
      .toMatchObject({ success: true });

    expect(h.order).toEqual(["unmount:gw-blue"]);
  });

  it("keeps a committed cutover in forward recovery, the snapshot pending, while the VM cannot yet restore schedules", async () => {
    const h = heldActivation({ sourceGatewayId: "gw-green" });
    h.transfers.set("uid-alice/mig-op-1", PENDING_SCHEDULES);
    vi.mocked(h.client.schedules).mockRejectedValue(new MigrationRpcError("/schedules/gw-green: 503 OpenClaw is starting", { status: 503 }));

    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: deferred, attempts: 5, cutoverCommittedAt: 4_000 }), h.ctx);

    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(result.failedAfterCutover).toBeUndefined();
    expect(result.error).toMatch(/^migration cutover committed; destination recovery pending: status 503: .*503 OpenClaw is starting/u);
    expect(classifyOperationFailure(result.error)).toBe("transient");
    expect(h.order).toEqual([]);
    expect(h.transfers.get("uid-alice/mig-op-1")).toMatchObject({ restoreAttemptedTo: "gw-green" });
    expect(h.transfers.get("uid-alice/mig-op-1")?.restoredTo).toBeUndefined();
  });

  it("ends a committed activation without resuming an excluded diskless writer", async () => {
    const h = heldActivation({ sourceGatewayId: "gw-green" });
    h.deps.readExcludedDisklessActivation = vi.fn(async () => true);
    const op = mkOp({ schedulerHandoff: { ...deferred, fromGatewayId: "shared-blue" }, cutoverCommittedAt: 4_100 });

    const result = await createMigrateUserHandler(h.deps)(op, h.ctx);

    expect(result).toMatchObject({ success: false, rolledBack: false, failedAfterCutover: true, error: DISKLESS_ACTIVATION_WRITER_EXCLUDED });
    expect(h.deps.readExcludedDisklessActivation).toHaveBeenCalledWith({
      uid: "uid-alice", slug: "alice", gatewayId: "gw-green", claim: { operationId: op.id, startedAt: op.startedAt },
    });
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.client.flushGateway).not.toHaveBeenCalled();
    expect(h.client.unmount).not.toHaveBeenCalled();
  });

  it("keeps a committed cutover in forward recovery while its transfer record cannot be read, and restores the schedules on the retry", async () => {
    const h = heldActivation({ sourceGatewayId: "gw-green" });
    h.transfers.set("uid-alice/mig-op-1", PENDING_SCHEDULES);
    vi.mocked(h.deps.readScheduleTransfer).mockRejectedValueOnce(Object.assign(new Error("read ECONNRESET"), { code: "ECONNRESET" }));
    const op = { schedulerHandoff: deferred, attempts: 1, cutoverCommittedAt: 4_000 };

    const first = await createMigrateUserHandler(h.deps)(mkOp(op), h.ctx);

    expect(first).toMatchObject({ success: false, rolledBack: false });
    expect(first.failedAfterCutover).toBeUndefined();
    expect(first.error).toMatch(/^migration cutover committed; destination recovery pending: status 503: .*read ECONNRESET/u);
    expect(buildOperationCompletionUpdate({ op: { kind: "migrate-user", ...op }, result: first, steps: [], now: 5_000 }))
      .toMatchObject({ status: "pending", attempts: 2 });
    expect(h.order).toEqual([]);
    expect(h.transfers.get("uid-alice/mig-op-1")).toEqual(PENDING_SCHEDULES);

    expect(await createMigrateUserHandler(h.deps)(mkOp({ ...op, attempts: 2 }), h.ctx)).toMatchObject({ success: true });
    expect(h.order).toEqual(["gw-green:restore", "unmount:gw-blue"]);
    expect(h.transfers.get("uid-alice/mig-op-1")).toMatchObject({ restoredTo: "gw-green", restoreFailures: [] });
  });

  it("fails a committed cutover, without rolling it back, when the VM refuses to restore schedules", async () => {
    const h = heldActivation({ sourceGatewayId: "gw-green" });
    h.transfers.set("uid-alice/mig-op-1", PENDING_SCHEDULES);
    const refusal = '/schedules/gw-green: 500 {"error":"schedule transfer failed","message":"restore failed","retryable":false}';
    vi.mocked(h.client.schedules).mockRejectedValue(new MigrationRpcError(refusal, { status: 500, retryable: false }));

    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: deferred, attempts: 1, cutoverCommittedAt: 4_000 }), h.ctx);

    const error = "schedules were not restored after the cutover onto gw-green: 1 schedule not restored, 0 scheduler fences kept";
    expect(result).toEqual({
      steps: [], success: false, rolledBack: false, failedAfterCutover: true, error,
      output: { scheduleRestoreFailures: [{ gatewayId: "gw-green", agentId: STANDUP.agentId, sourceJobId: STANDUP.sourceJobId, job: "standup", error: refusal }] },
    });
    expect(h.order).toEqual(["unmount:gw-blue"]);
    expect(h.transfers.get("uid-alice/mig-op-1")?.restoredTo).toBeUndefined();
    expect(h.deps.log).toHaveBeenCalledWith(`[migrate-customer] ❌ alice: ${error} op=op-1`);
  });

  it("keeps a committed cutover in forward recovery while the VM lost its scheduler connection or a model's auth profile cooled down", async () => {
    const h = heldActivation({ sourceGatewayId: "gw-green" });
    const brief: ScheduleRecord = { sourceJobId: "job-brief", agentId: "octogee-alice-coach", job: { name: "brief", schedule: { kind: "cron", expr: "0 8 * * *" } } };
    h.transfers.set("uid-alice/mig-op-1", { ...PENDING_SCHEDULES, records: [STANDUP, brief] });
    const timeout = "cron.add response timed out after 30000ms";
    const cooldown = 'invalid cron.add params: Auth profile "platform-openai:default" is temporarily unavailable for platform-openai/gpt-6.1-terra.';
    vi.mocked(h.client.schedules).mockResolvedValue({
      migrationId: "mig-op-1", slug: "alice", op: "restore", created: 0, existing: 0, failed: [
        { name: "standup", agentId: STANDUP.agentId, sourceJobId: STANDUP.sourceJobId, error: timeout, retryable: true },
        { name: "brief", agentId: brief.agentId, sourceJobId: brief.sourceJobId, error: cooldown, retryable: true },
      ],
    } as never);
    const op = { schedulerHandoff: deferred, attempts: 1, cutoverCommittedAt: 4_000 };

    const result = await createMigrateUserHandler(h.deps)(mkOp(op), h.ctx);

    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(result.failedAfterCutover).toBeUndefined();
    expect(result.error).toMatch(/^migration cutover committed; destination recovery pending: status 503: /u);
    expect(result.error).toContain(`2 of 2 unrestored schedules on gw-green may yet be restored: ${timeout}`);
    expect(buildOperationCompletionUpdate({ op: { kind: "migrate-user", ...op }, result, steps: [], now: 5_000 }))
      .toMatchObject({ status: "pending", attempts: 2 });
    expect(h.order).toEqual([]);
    expect(h.transfers.get("uid-alice/mig-op-1")?.restoredTo).toBeUndefined();
  });

  it("keeps native activation pending when the target cannot be reached for scheduler retirement", async () => {
    const h = heldActivation({ sourceGatewayId: "gw-green" });
    h.transfers.set("uid-alice/mig-op-1", PENDING_SCHEDULES);
    vi.mocked(h.deps.resolveGatewayUrl).mockImplementation(async (gatewayId) => {
      if (gatewayId === "gw-green") throw new Error("gateway not registered in glmGateways: gw-green");
      return `http://${gatewayId}.svc:3003`;
    });

    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: deferred, attempts: 1, cutoverCommittedAt: 4_000 }), h.ctx);

    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(result.error).toContain("status 503: gateway not registered in glmGateways: gw-green");
    expect(h.order).toEqual([]);
    expect(h.transfers.get("uid-alice/mig-op-1")?.restoredTo).toBeUndefined();
  });

  it("resumes only the source when a retry follows a pre-cutover failure: the held VM never received anything", async () => {
    const h = heldActivation();
    const scheduler = vi.mocked(h.client.scheduler).getMockImplementation()!;
    vi.mocked(h.client.scheduler).mockImplementation(async (request) => {
      h.order.push(`${request.gatewayId}:${request.phase}:${request.migrationId}`);
      return scheduler(request);
    });

    expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: deferred, attempts: 1, startedAt: 6_000 }), h.ctx)).toMatchObject({ success: true });

    expect(h.order.filter((call) => call.includes(`:${deferred.migrationId}`))).toEqual([`gw-blue:resume:${deferred.migrationId}`]);
  });

  it("retries, never fails terminally, when a staged attempt's target cannot yet abort it", async () => {
    const h = mkDeps();
    const held = '/scheduler/gw-green: 500 {"error":"scheduler migration failed","message":"OpenClaw workspace identities are not initialized for this boot"}';
    const previous = { migrationId: "mig-op-1:scheduler:1:claim:4000", fromGatewayId: "gw-blue", toGatewayId: "gw-green", uid: "uid-alice", slug: "alice" };
    vi.mocked(h.client.scheduler).mockImplementation(async ({ gatewayId, phase }) => {
      if (gatewayId === "gw-green" && phase === "abort") throw new Error(held);
      throw new Error(`unexpected ${gatewayId}:${phase}`);
    });

    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: previous, attempts: 1, startedAt: 6_000 }), h.ctx);

    expect(result.success).toBe(false);
    expect(classifyOperationFailure(result.error)).toBe("transient");
    expect(h.client.quiesce).not.toHaveBeenCalled();
  });
});

describe("a returned VM's scheduler custody at the next activation", () => {
  const VM = "gw-blue", SHARED = "gw-green", COACH = "octogee-alice-coach", CHECK = "Proactive check", WATCH = "Inbox watch";
  const RETURN_ID = builderReturnOperationId(VM, 1);
  const RETURN_SCHEDULER = `mig-${RETURN_ID}:scheduler:1:claim:4000`;
  const ACTIVATION_ID = "op-activate", ACTIVATED_AT = 9_000;
  const RELEASE = `mig-${ACTIVATION_ID}:release:${COACH}`;
  const computer = { instanceName: "vm-alice", instanceId: "1234", zone: "us-central1-a" };
  const homeDisk = { id: "4321", source: "home-alice" };

  function retainedVm() {
    const records: Record<string, Record<string, unknown>> = {
      "users/uid-alice": { username: "alice", provisioning: { openclaw: { slug: "alice", gatewayId: VM }, homeDisk } },
      [`gateways/${VM}`]: {
        gatewayId: VM, gatewayClass: "isolated", ownerUid: "uid-alice", builderSlug: "alice", desiredStatus: "running",
        desiredRelease: 1, liveRelease: 1, latestRelease: 1,
      },
      [`glmGateways/${VM}`]: { docKind: "runtime", gatewayId: VM, release: 1, lifecycle: "serving", runtime: "gce-vm",
        vm: { ...computer, internalIp: "10.0.0.4", status: "RUNNING" } },
    };
    const store = createDocumentFixtureStore(records);
    const log = vi.fn();
    const vm = { describe: vi.fn(async () => ({ instanceId: computer.instanceId, gatewayId: VM, status: "RUNNING" })) };
    const retire: MigrateUserDeps["retireNativeSchedulerBeforeStage"] = (input, scheduler) =>
      retireNativeSchedulerBeforeStage({ store, vm: vm as never, log }, input, scheduler);
    const provisioning = () => records["users/uid-alice"].provisioning as Record<string, unknown>;
    return {
      store, records, log, retire,
      pending: () => provisioning().pendingNativeSchedulerRetirement,
      forgetPending: () => { delete provisioning().pendingNativeSchedulerRetirement; },
      park: (migrationId: string) => {
        provisioning().pendingNativeSchedulerRetirement = {
          uid: "uid-alice", slug: "alice", returnOperationId: RETURN_ID, migrationId, sourceGatewayId: VM, sharedGatewayId: SHARED,
          ...computer, homeDiskId: homeDisk.id, homeDiskSource: homeDisk.source,
        };
      },
      completeReturn: (cutoverCommittedAt: number) => {
        Object.assign(provisioning().pendingNativeSchedulerRetirement as object, { completedAt: cutoverCommittedAt + 100, cutoverCommittedAt });
      },
      journal: (id: string, row: Record<string, unknown>) => { records[`glmOperations/${id}`] = row; },
    };
  }
  type RetainedVm = ReturnType<typeof retainedVm>;

  function custodyGateways() {
    const custody = createCronCustodyGateways({ alice: [COACH] });
    custody.store(VM).add({ agentId: COACH, name: CHECK, enabled: true });
    const watch = custody.store(VM).add({ agentId: COACH, name: WATCH, enabled: true, schedule: { kind: "event" } });
    return { custody, watch };
  }

  function onCustody(h: ReturnType<typeof mkDeps>, custody: CronCustodyGateways, wrap = (client: MigrationClient) => client): void {
    vi.mocked(h.client.transferState).mockImplementation(async ({ migrationId, slug }) => ({ migrationId, slug, imported: true }));
    h.deps.buildClient = resolveGatewayUrl => wrap(custody.client(h.client, resolveGatewayUrl));
  }

  async function returnToShared(custody: CronCustodyGateways, vm: RetainedVm, source: "running" | "stopped" | "unmount-fails" = "running") {
    const h = mkDeps();
    onCustody(h, custody);
    const native = mockNativeReturn();
    h.deps.prepareNativeVmReturn = vi.fn(async () => native);
    if (source === "stopped") native.sourceVmStatus.mockResolvedValue("TERMINATED");
    if (source === "unmount-fails") vi.mocked(h.client.unmount).mockRejectedValue(new Error("unmount timed out"));
    let handoff: Operation["schedulerHandoff"];
    let cutoverCommittedAt = 0;
    vi.mocked(h.ctx.persistSchedulerHandoff!).mockImplementation(async state => { handoff = { ...state }; });
    vi.mocked(h.ctx.persistCutoverCommitted!).mockImplementation(async at => { cutoverCommittedAt = at; });
    const park = native.park.getMockImplementation()!;
    native.park.mockImplementation(async request => {
      vm.park(handoff!.migrationId);
      return park(request);
    });
    native.acknowledgeCompletedSchedulerHandoff.mockImplementation(async () => vm.completeReturn(cutoverCommittedAt));
    const op = mkOp({ id: RETURN_ID, input: { uid: "uid-alice", fromGatewayId: VM, toGatewayId: SHARED } });
    const result = await createMigrateUserHandler(h.deps)(op, h.ctx);
    expect(result).toMatchObject({ success: true });
    expect(handoff?.migrationId).toBe(RETURN_SCHEDULER);
    const { id: _id, ...row } = op;
    vm.journal(RETURN_ID, {
      ...row, origin: "automatic", inputUid: "uid-alice", gatewayId: SHARED, status: "succeeded", completedAt: cutoverCommittedAt + 100,
      cutoverCommittedAt, schedulerHandoff: handoff, schedulerHandoffReleased: true,
    });
    return result;
  }

  async function activateOntoVm(
    custody: CronCustodyGateways, vm: RetainedVm,
    options: { attempts?: number; wrap?: (client: MigrationClient) => MigrationClient; id?: string; at?: number } = {},
  ) {
    const { attempts, wrap, id = ACTIVATION_ID, at = ACTIVATED_AT } = options;
    const h = mkDeps({ sourceGatewayId: SHARED });
    onCustody(h, custody, wrap);
    vi.mocked(h.deps.now).mockReturnValue(at);
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "isolated" });
    vi.mocked(h.deps.commitCutover).mockImplementation(async () => {
      vi.mocked(h.deps.readUser).mockResolvedValue({ slug: "alice", currentGatewayId: VM });
    });
    h.deps.retireNativeSchedulerBeforeStage = vm.retire;
    h.deps.readOperation = vi.fn(async (operationId: string) => vm.store.journal.operations.get(operationId));
    h.deps.readUserAgentIds = vi.fn(async () => [COACH]);
    const op = mkOp({ id, input: { uid: "uid-alice", toGatewayId: VM }, ...(attempts === undefined ? {} : { attempts }) });
    const { id: _id, ...row } = op;
    vm.journal(id, { ...row, origin: "automatic", inputUid: "uid-alice", gatewayId: VM });
    vi.mocked(h.ctx.persistCutoverCommitted!).mockImplementation(async committedAt => {
      vm.records[`glmOperations/${id}`].cutoverCommittedAt = committedAt;
    });
    const result = await createMigrateUserHandler(h.deps)(op, h.ctx);
    const logs = [...vi.mocked(h.deps.log).mock.calls.flat(), ...vm.log.mock.calls.flat()].map(String);
    return { h, result, logs };
  }

  function restoredOnVm(custody: CronCustodyGateways, watch: CustodyJob): void {
    const onVm = custody.store(VM);
    expect(onVm.fences.has(COACH)).toBe(false);
    expect(onVm.agentJobs(COACH).map(job => job.name).sort()).toEqual([WATCH, CHECK].sort());
    expect(onVm.agentJobs(COACH).every(job => onVm.runnable(job.id))).toBe(true);
    expect(onVm.runnable(watch.id)).toBe(true);
    expect(custody.store(SHARED).agentJobs(COACH)).toEqual([]);
  }

  it.each(["running", "stopped", "unmount-fails"] as const)(
    "restores the agent's schedules on the VM and frees its host-bound job when it activates after a return from a %s source", async source => {
      const { custody, watch } = custodyGateways();
      const vm = retainedVm();
      await returnToShared(custody, vm, source);
      expect(custody.store(SHARED).agentJobs(COACH)).toEqual([expect.objectContaining({ name: CHECK, enabled: true })]);
      expect(custody.store(VM).fences.get(COACH)).toBe(RETURN_SCHEDULER);
      expect(custody.store(VM).status(RETURN_SCHEDULER)).toBe(source === "stopped" ? "exported" : "retired");
      expect(custody.store(VM).runnable(watch.id)).toBe(false);

      const { result, logs } = await activateOntoVm(custody, vm);

      expect(result).toMatchObject({ success: true, rolledBack: false });
      expect(result.output).toBeUndefined();
      restoredOnVm(custody, watch);
      expect(vm.pending()).toBeUndefined();
      expect(custody.store(VM).status(RELEASE)).toBe("activated");
      expect(logs).toContainEqual(`[migrate-customer] alice: retired exported native schedules ${RETURN_SCHEDULER} on retained VM 1234`);
      expect(logs).toContainEqual(`[scheduler-custody] alice: released the scheduler custody of ${COACH} on ${VM} with ${RELEASE} op=${ACTIVATION_ID}`);
      expect(logs.filter(line => /⚠|❌/.test(line))).toEqual([]);
    },
  );

  it.each([
    ["retired", "journaled"],
    ["retired", "pruned from the journal"],
    ["exported", "journaled"],
  ] as const)("releases a leftover %s fence whose return is %s, without a pending retirement", async (row, journal) => {
    const { custody, watch } = custodyGateways();
    const vm = retainedVm();
    await returnToShared(custody, vm, row === "retired" ? "running" : "stopped");
    vm.forgetPending();
    if (journal === "pruned from the journal") delete vm.records[`glmOperations/${RETURN_ID}`];

    const { result, logs } = await activateOntoVm(custody, vm);

    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(result.output).toBeUndefined();
    restoredOnVm(custody, watch);
    expect(custody.store(VM).status(RETURN_SCHEDULER)).toBe("retired");
    expect(logs).toContainEqual(expect.stringContaining(`released the scheduler custody of ${COACH} on ${VM}`));
    expect(logs.filter(line => /⚠|❌/.test(line))).toEqual([]);
  });

  it("releases a leftover retired fence when there is nothing to restore, and the host-bound job runs", async () => {
    const custody = createCronCustodyGateways({ alice: [COACH] });
    const onVm = custody.store(VM);
    const watch = onVm.add({ agentId: COACH, name: WATCH, enabled: true, schedule: { kind: "event" } });
    onVm.migrate({ operationId: RETURN_SCHEDULER, phase: "hold", agentIds: [COACH], retainNonportable: true });
    onVm.migrate({ operationId: RETURN_SCHEDULER, phase: "export", retainNonportable: true });
    onVm.migrate({ operationId: RETURN_SCHEDULER, phase: "retire" });
    const vm = retainedVm();

    const { result, logs } = await activateOntoVm(custody, vm);

    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(result.output).toBeUndefined();
    expect(logs).toContainEqual(expect.stringContaining(`released the scheduler custody of ${COACH} on ${VM}`));
    expect(onVm.fences.has(COACH)).toBe(false);
    expect(onVm.runnable(watch.id)).toBe(true);
  });

  it("keeps the jobs of a rolled-back return's exported fence once that return has left the journal", async () => {
    const custody = createCronCustodyGateways({ alice: [COACH] });
    const onVm = custody.store(VM);
    const check = onVm.add({ agentId: COACH, name: CHECK, enabled: true });
    const watch = onVm.add({ agentId: COACH, name: WATCH, enabled: true, schedule: { kind: "event" } });
    onVm.migrate({ operationId: RETURN_SCHEDULER, phase: "hold", agentIds: [COACH], retainNonportable: true });
    onVm.migrate({ operationId: RETURN_SCHEDULER, phase: "export", retainNonportable: true });
    const vm = retainedVm();
    const reason = `${RETURN_SCHEDULER} is not retired and ${RETURN_ID} has left the journal`;

    const { result, logs } = await activateOntoVm(custody, vm);

    expect(result).toMatchObject({
      success: false, rolledBack: false, failedAfterCutover: true,
      error: `schedules were not restored after the cutover onto ${VM}: 0 schedules not restored, 1 scheduler fence kept`,
    });
    expect(result.output).toEqual({ unreleasedSchedulerFences: [{ gatewayId: VM, agentId: COACH, holder: RETURN_SCHEDULER, reason }] });
    expect(custody.calls.filter(call => call.includes(":retire:"))).toEqual([]);
    expect(onVm.status(RETURN_SCHEDULER)).toBe("exported");
    expect(onVm.fences.get(COACH)).toBe(RETURN_SCHEDULER);
    expect([...onVm.jobs.keys()].sort()).toEqual([check.id, watch.id].sort());
    expect(logs).toContainEqual(
      `[scheduler-custody] ⚠ alice: kept the scheduler fence of ${COACH} on ${VM} held by ${RETURN_SCHEDULER}: ${reason} op=${ACTIVATION_ID}`);
  });

  it("leaves the transfer unrestored when the activation keeps a fence but every schedule restores, and a rerun creates nothing", async () => {
    const SITE = "octogee-alice-site", DIGEST = "Site digest";
    const custody = createCronCustodyGateways({ alice: [COACH, SITE] });
    const onVm = custody.store(VM);
    const watch = onVm.add({ agentId: COACH, name: WATCH, enabled: true, schedule: { kind: "event" } });
    onVm.migrate({ operationId: RETURN_SCHEDULER, phase: "hold", agentIds: [COACH], retainNonportable: true });
    onVm.migrate({ operationId: RETURN_SCHEDULER, phase: "export", retainNonportable: true });
    custody.store(SHARED).add({ agentId: SITE, name: DIGEST, enabled: true });
    const vm = retainedVm();
    const reason = `${RETURN_SCHEDULER} is not retired and ${RETURN_ID} has left the journal`;
    const transfer = `mig-${ACTIVATION_ID}`;
    const restores = () => custody.calls.filter(call => call === `schedules:${VM}:restore`).length;

    const { result, logs, h } = await activateOntoVm(custody, vm);

    expect(result).toMatchObject({
      success: false, rolledBack: false, failedAfterCutover: true,
      error: `schedules were not restored after the cutover onto ${VM}: 0 schedules not restored, 1 scheduler fence kept`,
    });
    expect(result.output).toEqual({ unreleasedSchedulerFences: [{ gatewayId: VM, agentId: COACH, holder: RETURN_SCHEDULER, reason }] });
    expect(onVm.fences.get(COACH)).toBe(RETURN_SCHEDULER);
    expect(onVm.runnable(watch.id)).toBe(false);
    expect(onVm.agentJobs(SITE).map(job => job.name)).toEqual([DIGEST]);
    expect(logs).toContainEqual(
      `[scheduler-custody] ⚠ alice: kept the scheduler fence of ${COACH} on ${VM} held by ${RETURN_SCHEDULER}: ${reason} op=${ACTIVATION_ID}`);
    expect(logs).toContainEqual(
      `[migrate-customer] ❌ alice: schedules were not restored after the cutover onto ${VM}: 0 schedules not restored, 1 scheduler fence kept op=${ACTIVATION_ID}`);
    expect(h.transfers.get(`uid-alice/${transfer}`)).toMatchObject({ restoreAttemptedTo: VM, restoreFailures: [] });
    expect(h.transfers.get(`uid-alice/${transfer}`)).not.toHaveProperty("restoredTo");
    expect(restores()).toBe(1);

    const rerun = {
      client: custody.client(h.client, gateway => `http://${gateway}.fixture:3003`),
      log: vi.fn(),
      now: () => ACTIVATED_AT + 1,
      readScheduleTransfer: (migrationId: string) => h.deps.readScheduleTransfer("uid-alice", migrationId),
      recordScheduleRestore: (migrationId: string, restore: ScheduleRestoreRecord) => h.deps.recordScheduleRestore("uid-alice", migrationId, restore),
    };
    expect(await restoreScheduleTransfer(rerun, { migrationId: transfer, slug: "alice", gatewayId: VM, custodyReleased: false })).toEqual([]);

    expect(restores()).toBe(1);
    expect(onVm.agentJobs(SITE)).toHaveLength(1);
    expect(h.transfers.get(`uid-alice/${transfer}`)).not.toHaveProperty("restoredTo");
  });

  function liveHold(custody: CronCustodyGateways, vm: RetainedVm) {
    const liveScheduler = "mig-op-live:scheduler:1:claim:3000";
    custody.store(VM).jobs.clear();
    custody.store(SHARED).add({ agentId: COACH, name: CHECK, enabled: true });
    custody.store(VM).migrate({ operationId: liveScheduler, phase: "hold", agentIds: [COACH] });
    vm.journal("op-live", { kind: "migrate-user", status: "running", createdBy: "admin@example.com", createdAt: 2_000, startedAt: 3_000,
      input: { uid: "uid-alice", fromGatewayId: VM, toGatewayId: SHARED }, steps: [] });
    return liveScheduler;
  }

  it("keeps a fence whose owning operation is still running, and records the schedule it blocked", async () => {
    const { custody } = custodyGateways();
    const vm = retainedVm();
    const liveScheduler = liveHold(custody, vm);

    const { result, logs, h } = await activateOntoVm(custody, vm);

    expect(result).toMatchObject({ success: false, rolledBack: false, failedAfterCutover: true });
    expect(custody.store(VM).fences.get(COACH)).toBe(liveScheduler);
    expect(custody.store(VM).status(liveScheduler)).toBe("held");
    expect(custody.store(VM).agentJobs(COACH)).toEqual([]);
    expect(custody.calls.filter(call => call.includes(liveScheduler))).toEqual([]);
    expect(result.output).toEqual({
      scheduleRestoreFailures: [{
        gatewayId: VM, agentId: COACH, sourceJobId: expect.any(String), job: CHECK,
        error: `CronAgentMigrationHeldError: Cron agent ${COACH} is held for migration ${liveScheduler} (fence kept: op-live is still running)`,
      }],
      unreleasedSchedulerFences: [{ gatewayId: VM, agentId: COACH, holder: liveScheduler, reason: "op-live is still running" }],
    });
    expect(logs).toContainEqual(
      `[scheduler-custody] ⚠ alice: kept the scheduler fence of ${COACH} on ${VM} held by ${liveScheduler}: op-live is still running op=${ACTIVATION_ID}`);
    expect(logs).toContainEqual(
      `[migrate-customer] ❌ alice: schedules were not restored after the cutover onto ${VM}: 1 schedule not restored, 1 scheduler fence kept op=${ACTIVATION_ID}`);
    expect(logs).toContainEqual(expect.stringMatching(
      new RegExp(`^\\[user-migration-v2\\] ⚠ schedule "${CHECK}" of ${COACH} was not restored on ${VM} migrationId=mig-${ACTIVATION_ID} slug=alice: CronAgentMigrationHeldError`),
    ));
    expect(h.transfers.get(`uid-alice/mig-${ACTIVATION_ID}`)).toMatchObject({
      restoreAttemptedTo: VM, restoreFailures: [{ name: CHECK, error: expect.stringContaining(liveScheduler) }],
    });
    expect(h.transfers.get(`uid-alice/mig-${ACTIVATION_ID}`)?.restoredTo).toBeUndefined();
  });

  function settledReturn(custody: CronCustodyGateways) {
    const onVm = custody.store(VM);
    onVm.jobs.clear();
    custody.store(SHARED).add({ agentId: COACH, name: CHECK, enabled: true });
    onVm.migrate({ operationId: RETURN_SCHEDULER, phase: "hold", agentIds: [COACH], retainNonportable: true });
    onVm.migrate({ operationId: RETURN_SCHEDULER, phase: "export", retainNonportable: true });
    onVm.migrate({ operationId: RETURN_SCHEDULER, phase: "retire" });
    return onVm;
  }

  it("fails the move after its cutover, recording the fence, when the VM refuses the release outright", async () => {
    const custody = createCronCustodyGateways({ alice: [COACH] });
    settledReturn(custody);
    const vm = retainedVm();
    const refusal = '/scheduler/gw-blue: 500 {"error":"scheduler migration failed","message":"Cron migration requires an explicit owner for legacy default-agent jobs","retryable":false}';
    const refusing = (base: MigrationClient): MigrationClient => ({
      ...base,
      scheduler: async request => {
        if (request.phase === "stage" && request.migrationId === RELEASE) throw new MigrationRpcError(refusal, { status: 500, retryable: false });
        return base.scheduler(request);
      },
    });

    const { result, logs, h } = await activateOntoVm(custody, vm, { wrap: refusing });

    expect(result).toMatchObject({ success: false, rolledBack: false, failedAfterCutover: true });
    expect(result.output?.unreleasedSchedulerFences).toEqual([{ gatewayId: VM, agentId: COACH, holder: null, reason: refusal }]);
    expect(result.output?.scheduleRestoreFailures).toEqual([expect.objectContaining({ agentId: COACH, job: CHECK })]);
    expect(logs).toContainEqual(
      `[migrate-customer] ❌ alice: could not release the scheduler fence of ${COACH} on ${VM}: ${refusal} op=${ACTIVATION_ID}`);
    expect(h.client.unmount).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: SHARED }));
    const completion = buildOperationCompletionUpdate({
      op: { id: ACTIVATION_ID, kind: "migrate-user", attempts: 0, cutoverCommittedAt: ACTIVATED_AT, schedulerHandoff: vi.mocked(h.ctx.persistSchedulerHandoff!).mock.calls.at(-1)?.[0] },
      result, steps: [], now: ACTIVATED_AT + 1,
    });
    expect(completion).toMatchObject({ status: "failed", rolledBack: false, schedulerHandoffReleased: true, output: result.output });
  });

  it.each([0, 2, 9])("keeps the move in forward recovery while the VM may yet accept the release (prior attempts %i)", async (attempts) => {
    const custody = createCronCustodyGateways({ alice: [COACH] });
    const onVm = settledReturn(custody);
    onVm.runningAgents.add(COACH);
    const vm = retainedVm();

    const { result, logs, h } = await activateOntoVm(custody, vm, { attempts });

    expect(onVm.fences.get(COACH)).toBe(RETURN_SCHEDULER);
    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(result.failedAfterCutover).toBeUndefined();
    expect(result.error).toContain("migration cutover committed; destination recovery pending: status 503");
    expect(result.error).toContain("unsettled runs");
    expect(buildOperationCompletionUpdate({
      op: { kind: "migrate-user", attempts, cutoverCommittedAt: ACTIVATED_AT, schedulerHandoff: vi.mocked(h.ctx.persistSchedulerHandoff!).mock.calls.at(-1)?.[0] },
      result, steps: [], now: ACTIVATED_AT + 1,
    })).toMatchObject({ status: "pending", attempts: attempts + 1 });
    expect(h.transfers.get(`uid-alice/mig-${ACTIVATION_ID}`)?.restoreAttemptedTo).toBeUndefined();
    expect(logs.filter(line => line.includes("❌"))).toEqual([]);
  });

  it("keeps the move in forward recovery when the VM's scheduler connection closes during the release", async () => {
    const custody = createCronCustodyGateways({ alice: [COACH] });
    const onVm = settledReturn(custody);
    const vm = retainedVm();
    const closed = `/scheduler/${VM}: 500 {"error":"scheduler migration failed","message":"socket closed before cron.migration response","retryable":true}`;
    const closing = (base: MigrationClient): MigrationClient => ({
      ...base,
      scheduler: async request => {
        if (request.phase === "stage" && request.migrationId === RELEASE) throw new MigrationRpcError(closed, { status: 500, retryable: true });
        return base.scheduler(request);
      },
    });

    const { result, logs, h } = await activateOntoVm(custody, vm, { wrap: closing });

    expect(onVm.fences.get(COACH)).toBe(RETURN_SCHEDULER);
    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(result.failedAfterCutover).toBeUndefined();
    expect(result.error).toContain("migration cutover committed; destination recovery pending: status 503");
    expect(result.error).toContain("socket closed before cron.migration response");
    expect(buildOperationCompletionUpdate({
      op: { kind: "migrate-user", attempts: 0, cutoverCommittedAt: ACTIVATED_AT, schedulerHandoff: vi.mocked(h.ctx.persistSchedulerHandoff!).mock.calls.at(-1)?.[0] },
      result, steps: [], now: ACTIVATED_AT + 1,
    })).toMatchObject({ status: "pending", attempts: 1 });
    expect(logs.filter(line => line.includes("❌"))).toEqual([]);
  });

  describe("over a round trip from shared to the VM, back to shared, and onto the same retained VM", () => {
    const FIRST = "op-activate-1", SECOND = "op-activate-2";

    function failOnce(fails: (request: Record<string, unknown>) => boolean, error: () => Error) {
      let failed = false;
      return (request: Record<string, unknown>) => {
        if (failed || !fails(request)) return;
        failed = true;
        throw error();
      };
    }

    function ownership(custody: CronCustodyGateways) {
      const side = (gatewayId: string) => {
        const cron = custody.store(gatewayId);
        return {
          fence: cron.fences.get(COACH) ?? null,
          jobs: cron.agentJobs(COACH).map(job => `${job.name}${cron.runnable(job.id) ? "" : " (dormant)"}`).sort(),
        };
      };
      return { vm: side(VM), shared: side(SHARED) };
    }

    async function retryActivation(h: ReturnType<typeof mkDeps>, vm: RetainedVm, id: string, attempts: number) {
      const cutoverCommittedAt = vm.records[`glmOperations/${id}`].cutoverCommittedAt as number;
      const schedulerHandoff = vi.mocked(h.ctx.persistSchedulerHandoff!).mock.calls.at(-1)?.[0];
      const op = mkOp({ id, input: { uid: "uid-alice", toGatewayId: VM }, schedulerHandoff, cutoverCommittedAt, attempts });
      const result = await createMigrateUserHandler(h.deps)(op, h.ctx);
      if (result.success) Object.assign(vm.records[`glmOperations/${id}`], { status: "succeeded", completedAt: cutoverCommittedAt + 50 });
      return result;
    }

    async function returnWithRetry(custody: CronCustodyGateways, vm: RetainedVm) {
      const h = mkDeps();
      const activateFails = failOnce(
        request => request.gatewayId === SHARED && request.phase === "activate",
        () => new MigrationRpcError(`/scheduler/${SHARED}: 503 restarting`, { status: 503 }),
      );
      onCustody(h, custody, base => ({ ...base, scheduler: async request => {
        activateFails(request as unknown as Record<string, unknown>);
        return base.scheduler(request);
      } }));
      const native = mockNativeReturn();
      h.deps.prepareNativeVmReturn = vi.fn(async () => native);
      let handoff: Operation["schedulerHandoff"];
      let cutoverCommittedAt = 0;
      vi.mocked(h.ctx.persistSchedulerHandoff!).mockImplementation(async state => { handoff = { ...state }; });
      vi.mocked(h.ctx.persistCutoverCommitted!).mockImplementation(async at => { cutoverCommittedAt = at; });
      vi.mocked(h.deps.commitCutover).mockImplementation(async () => {
        vi.mocked(h.deps.readUser).mockResolvedValue({ slug: "alice", currentGatewayId: SHARED });
      });
      const park = native.park.getMockImplementation()!;
      native.park.mockImplementation(async request => {
        vm.park(handoff!.migrationId);
        return park(request);
      });
      native.acknowledgeCompletedSchedulerHandoff.mockImplementation(async () => vm.completeReturn(cutoverCommittedAt));
      const input = { uid: "uid-alice", fromGatewayId: VM, toGatewayId: SHARED };
      const first = await createMigrateUserHandler(h.deps)(mkOp({ id: RETURN_ID, input }), h.ctx);
      const afterFirst = ownership(custody);
      const retried = await createMigrateUserHandler(h.deps)(
        mkOp({ id: RETURN_ID, input, schedulerHandoff: handoff, attempts: 1, cutoverCommittedAt }), h.ctx);
      const { id: _id, ...row } = mkOp({ id: RETURN_ID, input });
      vm.journal(RETURN_ID, {
        ...row, origin: "automatic", inputUid: "uid-alice", gatewayId: SHARED, status: "succeeded", completedAt: cutoverCommittedAt + 100,
        cutoverCommittedAt, schedulerHandoff: handoff, schedulerHandoffReleased: true,
      });
      return { first, afterFirst, retried };
    }

    it("keeps every schedule on exactly one side, and never fails after a cutover, when each step fails once and retries", async () => {
      const custody = createCronCustodyGateways({ alice: [COACH] });
      custody.store(SHARED).add({ agentId: COACH, name: CHECK, enabled: true });
      const vm = retainedVm();
      const forwardRecovery = /^migration cutover committed; destination recovery pending: status 503: /u;

      const restoreFails = failOnce(
        request => request.gatewayId === VM && request.op === "restore",
        () => new MigrationRpcError(`/schedules/${VM}: 503 OpenClaw is starting`, { status: 503 }),
      );
      const moveIn = await activateOntoVm(custody, vm, { id: FIRST, at: 3_000, wrap: base => ({ ...base, schedules: (async request => {
        restoreFails(request as unknown as Record<string, unknown>);
        return base.schedules(request);
      }) as MigrationClient["schedules"] }) });
      expect(moveIn.result).toMatchObject({ success: false, rolledBack: false, error: expect.stringMatching(forwardRecovery) });
      expect(ownership(custody)).toEqual({ vm: { fence: null, jobs: [] }, shared: { fence: null, jobs: [] } });
      expect(moveIn.h.transfers.get(`uid-alice/mig-${FIRST}`)).toMatchObject({ restoreAttemptedTo: VM, records: [expect.objectContaining({ agentId: COACH })] });

      expect(await retryActivation(moveIn.h, vm, FIRST, 1)).toEqual({ steps: [], success: true, rolledBack: false });
      expect(ownership(custody)).toEqual({ vm: { fence: null, jobs: [CHECK] }, shared: { fence: null, jobs: [] } });
      expect(moveIn.h.transfers.get(`uid-alice/mig-${FIRST}`)).toMatchObject({ restoredTo: VM, restoreFailures: [] });
      custody.store(VM).add({ agentId: COACH, name: WATCH, enabled: true, schedule: { kind: "event" } });

      const back = await returnWithRetry(custody, vm);
      expect(back.first).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("503 restarting") });
      expect(classifyOperationFailure(back.first.error)).toBe("transient");
      expect(back.afterFirst).toEqual({
        vm: { fence: RETURN_SCHEDULER, jobs: [`${WATCH} (dormant)`] }, shared: { fence: RETURN_SCHEDULER, jobs: [`${CHECK} (dormant)`] },
      });
      expect(back.retried).toMatchObject({ success: true, rolledBack: false });
      expect(ownership(custody)).toEqual({ vm: { fence: RETURN_SCHEDULER, jobs: [`${WATCH} (dormant)`] }, shared: { fence: null, jobs: [CHECK] } });

      const releaseFails = failOnce(
        request => request.gatewayId === VM && request.phase === "stage",
        () => new MigrationRpcError(`/scheduler/${VM}: 503 restarting`, { status: 503 }),
      );
      const moveBack = await activateOntoVm(custody, vm, { id: SECOND, wrap: base => ({ ...base, scheduler: async request => {
        releaseFails(request as unknown as Record<string, unknown>);
        return base.scheduler(request);
      } }) });
      expect(moveBack.result).toMatchObject({ success: false, rolledBack: false, error: expect.stringMatching(forwardRecovery) });
      expect(vm.pending()).toBeUndefined();
      expect(ownership(custody)).toEqual({ vm: { fence: RETURN_SCHEDULER, jobs: [`${WATCH} (dormant)`] }, shared: { fence: null, jobs: [] } });
      expect(moveBack.h.transfers.get(`uid-alice/mig-${SECOND}`)?.restoreAttemptedTo).toBeUndefined();

      expect(await retryActivation(moveBack.h, vm, SECOND, 1)).toEqual({ steps: [], success: true, rolledBack: false });
      expect(ownership(custody)).toEqual({ vm: { fence: null, jobs: [WATCH, CHECK].sort() }, shared: { fence: null, jobs: [] } });
      expect(custody.store(VM).status(`mig-${SECOND}:release:${COACH}`)).toBe("activated");
      expect(moveBack.h.transfers.get(`uid-alice/mig-${SECOND}`)).toMatchObject({ restoredTo: VM, restoreFailures: [] });
    });
  });

  it("releases nothing once the user is no longer assigned to the VM", async () => {
    const custody = createCronCustodyGateways({ alice: [COACH] });
    const onVm = settledReturn(custody);
    const vm = retainedVm();
    const h = mkDeps({ sourceGatewayId: VM });
    onCustody(h, custody);
    h.deps.readOperation = vi.fn(async (operationId: string) => vm.store.journal.operations.get(operationId));
    h.deps.readUserAgentIds = vi.fn(async () => [COACH]);
    h.deps.retireNativeSchedulerBeforeStage = vi.fn(async () => {
      vi.mocked(h.deps.readUser).mockResolvedValue({ slug: "alice", currentGatewayId: SHARED });
    });
    h.transfers.set(`uid-alice/mig-${ACTIVATION_ID}`, { ...PENDING_SCHEDULES, migrationId: `mig-${ACTIVATION_ID}`, sourceGatewayId: SHARED, targetGatewayId: VM });
    const handoff = {
      migrationId: `mig-${ACTIVATION_ID}:scheduler:1:claim:4000`, fromGatewayId: SHARED, toGatewayId: VM, uid: "uid-alice", slug: "alice",
      stageAfterCutover: true as const, scheduleTransfer: true as const,
    };
    const op = mkOp({ id: ACTIVATION_ID, input: { uid: "uid-alice", toGatewayId: VM }, schedulerHandoff: handoff, attempts: 1, cutoverCommittedAt: 4_500 });

    const result = await createMigrateUserHandler(h.deps)(op, h.ctx);

    expect(custody.calls.filter(call => call.startsWith(`scheduler:${VM}:`))).toEqual([]);
    expect(onVm.fences.get(COACH)).toBe(RETURN_SCHEDULER);
    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(result.failedAfterCutover).toBeUndefined();
    expect(result.error).toBe(`migration cutover committed; destination recovery pending: status 503: alice is no longer assigned to ${VM}`);
    expect(h.transfers.get(`uid-alice/mig-${ACTIVATION_ID}`)?.restoreAttemptedTo).toBeUndefined();
  });
});

describe("migrate-customer — input validation", () => {
  it.each([
    [{ toGatewayId: "gw-green" }, /missing uid/u],
    [{ uid: "uid-alice" }, /missing toGatewayId/u],
  ])("rejects malformed input %j", async (input, message) => {
    const { deps, ctx } = mkDeps();
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({ input: input as Operation["input"] }), ctx);

    expect(result.success).toBe(false);
    expect(result.error).toMatch(message);
  });

  it("rejects a migration whose declared source no longer matches the user's gateway", async () => {
    const { deps, ctx } = mkDeps();
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({
      input: { uid: "uid-alice", toGatewayId: "gw-green", fromGatewayId: "gw-stale" },
    }), ctx);

    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(result.error).toMatch(/declared source gw-stale does not match resolved source gw-blue/u);
  });

  it("binds legacy source roster gates to the migration operation", async () => {
    const { deps, ctx } = mkDeps();
    const handler = createMigrateUserHandler(deps);

    await handler(mkOp({}), ctx);

    expect(deps.setAssignmentState).toHaveBeenCalledWith(expect.objectContaining({
      gatewayId: "gw-blue",
      uid: "uid-alice",
      updatedByOperationId: "op-1",
    }));
  });

  it("rejects a same-gateway migration — simple-roll has one pod per gateway", async () => {
    const { deps, ctx } = mkDeps({ sourceGatewayId: "gw-green" });
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({}), ctx);

    expect(result.success).toBe(false);
    expect(result.error).toMatch(/already on gw-green/u);
  });

  it("converges a stale user activation migration after another controller reaches its target", async () => {
    const { deps, ctx, client } = mkDeps({ sourceGatewayId: "gw-green" });
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({
      input: {
        uid: "uid-alice",
        fromGatewayId: "gw-blue",
        toGatewayId: "gw-green",
        source: "builder-activation-lease",
      },
    }), ctx);

    expect(result).toEqual({ steps: [], success: true, rolledBack: false });
    expect(client.calls).toEqual([]);
  });

  it("fails when the target placement is rejected", async () => {
    const { deps, ctx } = mkDeps();
    (deps.resolveTargetPlacement as ReturnType<typeof vi.fn>).mockResolvedValue({
      ok: false,
      reason: "revision-not-ready",
    });
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({}), ctx);

    expect(result.success).toBe(false);
    expect(result.error).toMatch(/placement rejected for gw-green: revision-not-ready/u);
  });

  it("names what blocks a rejected target", async () => {
    const { deps, ctx } = mkDeps();
    (deps.resolveTargetPlacement as ReturnType<typeof vi.fn>).mockResolvedValue({
      ok: false,
      reason: "no-live-revision",
      blocker: "home claim octogee-gateway-gw-green-data has been pending for 7 minutes",
    });
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({}), ctx);

    expect(result.error).toBe(
      "placement rejected for gw-green: no-live-revision (home claim octogee-gateway-gw-green-data has been pending for 7 minutes)",
    );
  });
});

describe("migrate-customer — legacy data-plane migration (shared class)", () => {
  it("keeps the migration marker after final transfer failure", async () => {
    const h = mkDeps();
    h.deps.clearMigrationPreparation = vi.fn(async () => undefined);
    vi.mocked(h.client.transferState).mockImplementation(async request => {
      if (request.mode === "final") throw new Error("native maintenance required");
      return { migrationId: request.migrationId, slug: request.slug, imported: true };
    });
    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(h.deps.clearMigrationPreparation).not.toHaveBeenCalled();
  });
  it.each([true, false])("clears a failed idle probe only after target cleanup (%s)", async (cleanupConfirmed) => {
    const h = mkDeps();
    h.deps.clearMigrationPreparation = vi.fn(async () => undefined);
    vi.mocked(h.client.quiesce).mockRejectedValueOnce(new Error("agent startup inspection failed"));
    if (!cleanupConfirmed) vi.mocked(h.client.unmount).mockRejectedValue(new Error("target cleanup unknown"));
    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
    expect(result.success).toBe(false);
    expect(h.client.flushGateway).not.toHaveBeenCalled();
    if (cleanupConfirmed) expect(h.deps.clearMigrationPreparation).toHaveBeenCalledWith({ uid: "uid-alice", sourceGatewayId: "gw-blue", operationId: "op-1", sourceAssignmentMode: "assigned", sourceRelease: 1, sourceEpoch: 4 });
    else expect(h.deps.clearMigrationPreparation).not.toHaveBeenCalled();
  });

  it("clears preparation when key transfer fails before source quiescence", async () => {
    const h = mkDeps();
    h.deps.clearMigrationPreparation = vi.fn(async () => undefined);
    vi.mocked(h.client.transferState).mockRejectedValueOnce(new Error("key transfer failed"));
    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.deps.clearMigrationPreparation).toHaveBeenCalledWith({ uid: "uid-alice", sourceGatewayId: "gw-blue", operationId: "op-1", sourceAssignmentMode: "assigned", sourceRelease: 1, sourceEpoch: 4 });
  });

  it.each([true, false])("clears failed preparation only after target unmount is confirmed (%s)", async (cleanupConfirmed) => {
    const h = mkDeps();
    h.deps.clearMigrationPreparation = vi.fn(async () => undefined);
    vi.mocked(h.client.transferState).mockImplementation(async (request) => {
      if (request.mode === "pre") throw new Error("staged snapshot rejected");
      return { migrationId: request.migrationId, slug: request.slug, imported: true };
    });
    if (!cleanupConfirmed) vi.mocked(h.client.unmount).mockRejectedValue(new Error("target cleanup unknown"));
    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
    expect(result.success).toBe(false);
    expect(h.client.quiesce).not.toHaveBeenCalled();
    if (cleanupConfirmed) expect(h.deps.clearMigrationPreparation).toHaveBeenCalledWith({ uid: "uid-alice", sourceGatewayId: "gw-blue", operationId: "op-1", sourceAssignmentMode: "assigned", sourceRelease: 1, sourceEpoch: 4 });
    else expect(h.deps.clearMigrationPreparation).not.toHaveBeenCalled();
  });

  it("retains the unassigned live source fence when clearing a rolled-back preparation", async () => {
    const h = mkDeps();
    h.deps.clearMigrationPreparation = vi.fn(async () => undefined);
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, assignmentMode: "unassigned-live", rootUpdatedAt: 17 });
    vi.mocked(h.client.transferState).mockImplementation(async (request) => {
      if (request.mode === "pre") throw new Error("staged snapshot rejected");
      return { migrationId: request.migrationId, slug: request.slug, imported: true };
    });
    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
    expect(result).toMatchObject({ success: false, rolledBack: true, error: "staged snapshot rejected" });
    expect(h.deps.clearMigrationPreparation).toHaveBeenCalledWith({
      uid: "uid-alice", sourceGatewayId: "gw-blue", operationId: "op-1",
      sourceAssignmentMode: "unassigned-live", sourceRelease: 1, sourceEpoch: 0, sourceRootUpdatedAt: 17,
    });
    expect(h.client.quiesce).not.toHaveBeenCalled();
  });

  it("runs the full flow with the roster gate and no config steps", async () => {
    const { deps, ctx, client, events } = mkDeps();
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({}), ctx);

    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(client.calls).toEqual([
      "transfer:keys:gw-blue->gw-green",
      "transfer:pre:gw-blue->gw-green",
      "quiesce:gw-blue",
      "quiesce:gw-blue",
      "schedules:gw-blue:snapshot",
      "schedules:gw-blue:remove",
      "transfer:final:gw-blue->gw-green",
      "verify:gw-green",
      "schedules:gw-green:restore",
      "unmount:gw-blue",
    ]);
    expect(events).toContain("assignment:gw-blue:quiescing");
    expect(events).toContain("cutover:gw-blue->gw-green:mirror=true");
    expect(client.calls.every((call) => !/config/u.test(call))).toBe(true);
    expect(client.restoreTarget).not.toHaveBeenCalled();
    expect(deps.readUserSnapshot).toHaveBeenCalledWith("uid-alice", "gw-green");
  });

  it("records the committed cutover before source cleanup so the serial lock releases while cleanup runs", async () => {
    const { deps, ctx, client, events } = mkDeps();
    vi.mocked(client.unmount).mockImplementation(async ({ gatewayId, slug }) => {
      events.push(`unmount:${gatewayId}`);
      return { migrationId: "mig-op-1", slug, unmounted: true };
    });

    const result = await createMigrateUserHandler(deps)(mkOp({}), ctx);

    expect(result).toMatchObject({ success: true });
    expect(events.slice(events.indexOf("cutover:gw-blue->gw-green:mirror=true"))).toEqual([
      "cutover:gw-blue->gw-green:mirror=true",
      "cutover-recorded:5000",
      "schedules-restored:uid-alice/mig-op-1:gw-green",
      "unmount:gw-blue",
    ]);
  });

  it("keeps the migration complete and the lock held when the cutover record cannot be written", async () => {
    const { deps, ctx, client } = mkDeps();
    vi.mocked(ctx.persistCutoverCommitted!).mockRejectedValue(new Error("journal unavailable"));

    const result = await createMigrateUserHandler(deps)(mkOp({}), ctx);

    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(client.unmount).toHaveBeenCalledTimes(1);
    expect(vi.mocked(deps.log).mock.calls.some(([message]) => /❌.*cutover.*journal unavailable/u.test(message))).toBe(true);
  });

  it("never re-drives a migration whose cutover already committed once the user has moved on", async () => {
    const { deps, ctx, client, events } = mkDeps({ sourceGatewayId: "gw-purple" });
    const schedulerHandoff = { migrationId: "mig-op-1:scheduler:1", fromGatewayId: "gw-blue", toGatewayId: "gw-green", uid: "uid-alice", slug: "alice" };

    const result = await createMigrateUserHandler(deps)(mkOp({ schedulerHandoff, attempts: 1, cutoverCommittedAt: 4_000 }), ctx);

    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(result.error).toMatch(/cutover already committed to gw-green; customer now owned by gw-purple/u);
    expect(client.calls).toEqual([]);
    expect(client.scheduler).not.toHaveBeenCalled();
    expect(events.some((event) => event.startsWith("cutover:") || event.startsWith("assignment:"))).toBe(false);
  });

  it("moves a user with an active scheduled run without a cron.migration hold on the source", async () => {
    const client = happyClient();
    vi.mocked(client.scheduler).mockRejectedValue(new Error("scheduler hold did not prove a drained matching operation"));
    const { deps, ctx, events } = mkDeps({ client });

    const result = await createMigrateUserHandler(deps)(mkOp({}), ctx);

    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(client.scheduler).not.toHaveBeenCalled();
    expect(vi.mocked(client.quiesce).mock.calls[1][0]).toEqual({ migrationId: "mig-op-1", gatewayId: "gw-blue", slug: "alice" });
    expect(events.some((event) => event.startsWith("cutover:"))).toBe(true);
  });

  it("moves a durable user with an active scheduled run: the source's quiesce owns the hold, so a 409 hold never reaches the runner", async () => {
    const client = happyClient();
    vi.mocked(client.scheduler).mockImplementation(async ({ migrationId, phase }) => {
      if (phase === "hold") throw new Error("scheduler hold did not prove a drained matching operation");
      return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true, snapshot: {} };
    });
    const { deps, ctx, events } = mkDeps({ client, durable: true });

    const result = await createMigrateUserHandler(deps)(mkOp({}), ctx);

    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(vi.mocked(client.scheduler).mock.calls.map(([request]) => request.phase)).not.toContain("hold");
    expect(vi.mocked(client.quiesce).mock.calls[1][0]).toMatchObject({ gatewayId: "gw-blue", schedulerHandoff: true });
    expect(events.some((event) => event.startsWith("v2-cutover:"))).toBe(true);
  });

  it("reports failure with rollback when quiesce cannot drain", async () => {
    const client = happyClient();
    (client.quiesce as ReturnType<typeof vi.fn>).mockResolvedValueOnce({ migrationId: "mig-op-1", slug: "alice", drained: true, runningCount: 0 }).mockRejectedValue(new Error("agents busy"));
    const { deps, ctx, events } = mkDeps({ client });
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({}), ctx);

    expect(result).toMatchObject({ success: false, rolledBack: true });
    expect(result.error).toMatch(/agents busy/u);
    expect(events.some((event) => event.startsWith("cutover:"))).toBe(false);
    expect(events).toContain("assignment:gw-blue:serving");
  });
});

describe("planned durable rebuild", () => {
  function fixture() {
    const h = mkDeps();
    const order: string[] = [];
    const writers = {
      source: { instanceId: "1", name: "source", zone: "zone" },
      target: { instanceId: "2", name: "target", zone: "zone" },
    };
    const agentIds = ["octogee-alice-coach"];
    const schedule = { version: 1 as const, operationId: "mig-op-1", agentIds, jobs: [], scratch: [] };
    const workspaceCommits = { workspace: "c".repeat(40) };
    const rebuild: NonNullable<MigrateUserDeps["plannedRebuild"]> = {
      sourceClient: vi.fn(async () => h.client),
      readProgress: vi.fn(async () => ({ saved: false, reserved: false, restorePending: true, writers })),
      setSourceAdmission: vi.fn(async () => undefined),
      verifyFreshCandidate: vi.fn(async () => {
        order.push("fresh-candidate");
        return { sourceHomeDiskId: "1", sourceBootDiskId: "2", targetHomeDiskId: "3", targetBootDiskId: "4" };
      }),
      releaseFailedCandidate: vi.fn(async () => { order.push("release-failed-candidate"); }),
      save: vi.fn(async () => { order.push("save"); }),
      excludeAndReserve: vi.fn(async () => {
        order.push("exclude-and-reserve");
        await h.deps.saveScheduleTransfer("uid-alice", { migrationId: "mig-op-1", slug: "alice", sourceGatewayId: "gw-blue",
          targetGatewayId: "gw-green", records: [], skipped: [], snapshotAt: 4_800 });
        return { restorePending: true, targetEpoch: 5, expectedSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT, workspaceCommits, schedule,
          schedulerMigrationId: "mig-op-1-declarations" };
      }),
      verifyFreshStoreReceipt: vi.fn(async () => { order.push("fresh-stores"); }),
      recordTargetProgress: vi.fn(async () => undefined),
    };
    h.deps.plannedRebuild = rebuild;
    vi.mocked(h.deps.readUserSnapshot).mockResolvedValue({ ...SNAPSHOT, gatewayId: "gw-blue" });
    h.deps.readDisklessRestoreAuthority = vi.fn(async () => ({
      uid: "uid-alice", slug: "alice", fromGatewayId: "gw-blue", gatewayId: "gw-green", assignmentEpoch: 5,
      migrationId: "mig-op-1", operationId: "op-1", attemptId: "attempt", claimStartedAt: 4_000,
      dispatchClaimStartedAt: 4_000, dispatchedAt: 4_500, phase: "dispatched" as const,
      freshRuntimeStores: true as const, expectedSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT,
    }));
    h.ctx.withUserRestoreFence = vi.fn(async (_, work) => {
      order.push("restore-fenced");
      await work();
      order.push("restore-acknowledged");
    });
    vi.mocked(h.client.scheduler).mockImplementation(async request => {
      order.push(request.phase);
      return { operationId: request.migrationId, phase: request.phase, agentIds, drained: true, snapshot: schedule };
    });
    vi.mocked(h.client.resumeFreshTarget).mockImplementation(async request => {
      order.push(`resume-${request.phase}`);
    });
    const op = mkOp({ input: {
      uid: "uid-alice", userSlug: "alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", expectedSourceEpoch: 4,
      durableRebuild: true, targetRelease: { release: 2, openclawSourceSha: "d".repeat(40), payloadHash: "f".repeat(64) },
      sourceInstanceId: "1", targetInstanceId: "2",
      approvedDurableInputs: {
        configRevision: SOURCE_SYSTEM_CONFIG_COMMIT, workspaceCheckpoint: "1".repeat(64),
        scheduleCheckpoint: "2".repeat(64), configOmissions: [], heldScheduleIds: [],
      },
    } });
    return { ...h, rebuild, op, order, workspaceCommits, schedule, writers };
  }

  it("saves before exclusion, restores fresh stores, then activates schedules after durable acknowledgement", async () => {
    const h = fixture();
    await expect(createMigrateUserHandler(h.deps)(h.op, h.ctx)).resolves.toMatchObject({ success: true });
    expect(h.order).toEqual(["resume-check-support", "fresh-candidate", "export", "save", "exclude-and-reserve",
      "restore-fenced", "fresh-stores", "abort", "stage", "restore-acknowledged", "fresh-stores", "resume-ensure-process", "activate", "resume-activate"]);
    expect(h.client.restoreTarget).toHaveBeenCalledWith(expect.objectContaining({
      snapshot: expect.objectContaining({ gatewayId: "gw-green", runtimeMutationFenced: true }),
      freshRuntimeStores: true, expectedSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT, workspaceCommits: h.workspaceCommits,
    }));
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.deps.resolveGatewayUrl).toHaveBeenCalledWith("gw-green", { allowUnready: true });
    expect(h.deps.readOpenClawBuild).toHaveBeenCalledWith("gw-green", 2, false, { phase: "restoring", migrationId: "mig-op-1" });
  });

  it("executes an operator Builder rebuild via real core durable-rebuild transactions when the user has a parked activation lease", async () => {
    const h = fixture();
    const openclawSourceSha = "d".repeat(40);
    const targetPayload = {
      imageRepository: "us-central1-docker.pkg.dev/octogee/octogee/octogee-gateway",
      imageTag: `ddddddd-oc2026.12.7@sha256:${"a".repeat(64)}`,
      openclawSourceSha,
      profileImages: {
        builder: {
          imageRepository: "us-central1-docker.pkg.dev/octogee/octogee/octogee-gateway-builder",
          imageTag: `ddddddd-oc2026.12.7@sha256:${"b".repeat(64)}`,
        },
      },
      gatewayEdgeImage: {
        imageRepository: "us-central1-docker.pkg.dev/octogee/octogee/gateway-edge",
        imageTag: `ddddddd-oc2026.12.7@sha256:${"c".repeat(64)}`,
      },
    };
    const targetPayloadHash = releasePayloadHash(targetPayload);
    const sourceHome = {
      projectId: "test", zone: "zone", name: "source-home", id: "1",
      source: "projects/test/zones/zone/disks/source-home", sizeGb: 20, diskType: "pd-ssd" as const,
    };
    const candidateHome = {
      projectId: "test", zone: "zone", name: "target-home", id: "3",
      source: "projects/test/zones/zone/disks/target-home", sizeGb: 20, diskType: "pd-ssd" as const,
    };
    const targetRelease = { release: 2, openclawSourceSha, payloadHash: targetPayloadHash };
    const op = mkOp({
      startedAt: 4_000,
      origin: "operator",
      input: {
        uid: "uid-alice", userSlug: "alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", expectedSourceEpoch: 4,
        source: "operator-durable-rebuild", durableRebuild: true, targetRelease,
        sourceInstanceId: "1", targetInstanceId: "2",
        approvedDurableInputs: {
          configRevision: SOURCE_SYSTEM_CONFIG_COMMIT,
          workspaceCheckpoint: durableWorkspaceApprovalHash(h.workspaceCommits),
          scheduleCheckpoint: durableScheduleApprovalHash(h.schedule),
          configOmissions: [],
          heldScheduleIds: [],
        },
      },
    });
    const store = createDocumentFixtureStore({
      "users/uid-alice": {
        username: "alice",
        provisioning: {
          status: "complete",
          openclaw: {
            slug: "alice", status: "complete", gatewayId: "gw-blue",
            activationLease: { leaseId: "lease-parked", generation: 3, status: "parked", targetGatewayId: "older-gw" },
          },
          homeDisk: sourceHome,
        },
        workspaceCheckpoint: { gatewayId: "gw-blue", assignmentEpoch: 4, commits: h.workspaceCommits, observedAt: 5_000 },
      },
      "gateways/gw-blue": {
        gatewayId: "gw-blue", gatewayClass: "isolated", ownerUid: "uid-alice", builderSlug: "alice",
        desiredStatus: "running", liveRelease: 1, desiredRelease: 1, latestRelease: 1,
        allocation: { kind: "disposable-builder", schemaVersion: 1, leaseId: "operator-11111111-1111-4111-8111-111111111111", generation: 1, claimedByUid: "uid-alice" },
      },
      "gateways/gw-green": {
        gatewayId: "gw-green", gatewayClass: "isolated", ownerUid: "uid-alice", builderSlug: "alice",
        desiredStatus: "running", liveRelease: 2, desiredRelease: 2, latestRelease: 2,
        allocation: { kind: "disposable-builder", schemaVersion: 1, leaseId: "lease-parked", generation: 3, claimedByUid: "uid-alice" },
      },
      "gateways/gw-green/releases/2": { gatewayId: "gw-green", release: 2, payload: targetPayload, payloadHash: targetPayloadHash, createdBy: "test", createdAt: 1, sourceRelease: null, note: null },
      "gateways/gw-blue/assignments/uid-alice": { uid: "uid-alice", slug: "alice", gatewayId: "gw-blue", state: "serving", source: "migrate-user", epoch: 4, createdAt: 1, updatedAt: 1, updatedByOperationId: null },
      "glmGateways/gw-blue": { docKind: "runtime", gatewayId: "gw-blue", release: 1, lifecycle: "serving", runtime: "gce-vm",
        vm: { instanceName: "source", zone: "zone", instanceId: "1", status: "RUNNING" }, heartbeat: { status: "ready", mountedCustomers: ["alice"] } },
      "glmGateways/gw-green": { docKind: "runtime", gatewayId: "gw-green", release: 2, lifecycle: "provisioning", runtime: "gce-vm",
        vm: { instanceName: "target", zone: "zone", instanceId: "2", status: "RUNNING" },
        heartbeat: { status: "booting", mountedCustomers: [], openclawProcess: { state: "held", migrationId: null } },
        vmHome: { durableRebuildCandidate: { uid: "uid-alice", sourceGatewayId: "gw-blue", sourceAssignmentEpoch: 4, phase: "preparing", targetRelease, home: candidateHome, instanceId: "2" } } },
    }, { serializeTransactions: true });
    await store.journal.operations.create({ ...op, inputUid: "uid-alice", gatewayId: "gw-green" });
    vi.mocked(h.deps.readOpenClawBuild!).mockResolvedValue({ ...verifiedBuild(2), openclawSourceSha, payloadHash: targetPayloadHash });
    h.deps.plannedRebuild = {
      ...h.rebuild,
      readProgress: (input, allowCancelled) => readDurableRebuildProgress(store, input, allowCancelled),
      setSourceAdmission: (input, source, state) => setDurableRebuildSourceAdmission(store, input, source, state, 4_500),
      save: (input, checkpoint) => saveDurableRebuild(store, input, { ...checkpoint, flushStartedAt: 4_900 }, 5_000),
      excludeAndReserve: (input, source) => {
        if (!("instanceId" in source)) throw new Error("expected VM source");
        return reserveDurableRebuild(store, input, source, 5_100);
      },
      recordTargetProgress: (input, phase) => recordDurableRebuildTargetProgress(store, input, phase, 5_300),
    };
    h.deps.readScheduleTransfer = (uid, migrationId) => store.users.scheduleTransfers.get(uid, migrationId);
    h.deps.saveScheduleTransfer = (uid, doc) => store.users.scheduleTransfers.put(uid, doc);
    h.deps.recordScheduleRestore = (uid, migrationId, restore) => store.users.scheduleTransfers.patch(uid, migrationId, restore);
    h.ctx.withUserRestoreFence = vi.fn(async (_fence, work) => {
      await work();
      const current = (await store.journal.operations.get("op-1"))!;
      const intent = current.restoreAttempt!;
      await store.journal.operations.patch("op-1", {
        restoreAttempt: { ...intent, freshRuntimeStoreReceipt: { boundAt: 5_200, anchors: [{ storeId: "fresh" }] } },
      });
      await acknowledgeUserRestore({ store, now: () => new Date(5_250) }, {
        uid: "uid-alice", slug: "alice", gatewayId: "gw-green", fromGatewayId: "gw-blue",
        assignmentEpoch: 5, operationId: "op-1", claimStartedAt: 4_000, attemptId: String(intent.attemptId),
      });
    });

    const result = await createMigrateUserHandler(h.deps)(op, h.ctx);

    expect(result.error).toBeUndefined();
    expect(result).toMatchObject({ success: true });
    const user = await store.users.records.get("uid-alice");
    expect(user?.gateway?.gatewayId).toBe("gw-green");
    expect(user?.activationLease).toMatchObject({ leaseId: "lease-parked", generation: 3, status: "parked", targetGatewayId: "gw-green" });
    expect(await store.gateways.roots.get("gw-blue")).toMatchObject({ desiredStatus: "paused" });
  });

  it("proves the privately restored process before acknowledgement and waits for the serving roster after publication", async () => {
    const h = fixture();
    const reserve = vi.mocked(h.rebuild.excludeAndReserve).getMockImplementation()!;
    vi.mocked(h.rebuild.excludeAndReserve).mockImplementation(async (...args) => ({ ...await reserve(...args), schedulerMigrationId: "mig-op-1-declarations" }));
    const build = { ...verifiedBuild(2), openclawSourceSha: "d".repeat(40), payloadHash: "f".repeat(64) };
    let servingReads = 0;
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (_id, _release, _held, proof) => {
      if (h.order.includes("fresh-stores") && !h.order.includes("restore-acknowledged")) {
        if (proof?.phase !== "resuming" || !proof.requireRestoredProcess) return null;
        h.order.push("private-process-verified");
      }
      if (h.order.includes("restore-acknowledged") && proof?.phase === "restoring") {
        if (!h.order.includes("resume-activate") || ++servingReads === 1) return null;
        h.order.push("serving-build-verified");
      }
      return build;
    });
    await expect(createMigrateUserHandler(h.deps)(h.op, h.ctx)).resolves.toMatchObject({ success: true });
    expect(servingReads).toBe(2);
    expect(h.order.slice(-11)).toEqual(["restore-fenced", "fresh-stores", "abort", "stage", "private-process-verified",
      "restore-acknowledged", "fresh-stores", "resume-ensure-process", "activate", "resume-activate", "serving-build-verified"]);
  });

  it("replaces the exact legacy stage with disabled declarations and reauthorizes only after serving", async () => {
    const h = fixture();
    const agentId = "octogee-alice-coach";
    const schedulerMigrationId = "mig-op-1-declarations";
    const native = { ...h.schedule, jobs: [{
      id: "saved-coach-monitor", agentId, name: "Coach monitor", enabled: true,
      declarationKey: `octogee:coach-monitor:${agentId}`, schedule: { kind: "every", everyMs: 1800000 },
    }] };
    vi.mocked(h.deps.readUserSnapshot).mockResolvedValue({
      ...SNAPSHOT, gatewayId: "gw-blue",
      channels: [{ scope: "workspace", kind: "coach-dm", channelId: "a".repeat(26) }],
    });
    const reserve = vi.mocked(h.rebuild.excludeAndReserve).getMockImplementation()!;
    vi.mocked(h.rebuild.excludeAndReserve).mockImplementation(async (...args) => ({
      ...await reserve(...args), schedule: native, schedulerMigrationId,
    }));
    vi.mocked(h.client.schedules).mockImplementation(async request => {
      h.order.push("reauthorize-declaration");
      expect(request).toMatchObject({ op: "restore", migrationId: "mig-op-1", reconcileDeclarations: true,
        records: [{ sourceJobId: "saved-coach-monitor", job: { enabled: true } }] });
      return { migrationId: request.migrationId, slug: request.slug, op: "restore", created: 0, existing: 1, failed: [] };
    });
    await expect(createMigrateUserHandler(h.deps)(h.op, h.ctx)).resolves.toMatchObject({ success: true });
    expect(h.client.scheduler).toHaveBeenCalledWith(expect.objectContaining({
      gatewayId: "gw-green", migrationId: "mig-op-1", phase: "abort", agentIds: [agentId],
    }));
    expect(h.client.scheduler).toHaveBeenCalledWith(expect.objectContaining({
      gatewayId: "gw-green", migrationId: schedulerMigrationId, phase: "stage",
      snapshot: expect.objectContaining({ operationId: schedulerMigrationId,
        jobs: [expect.objectContaining({ id: "saved-coach-monitor", agentId, enabled: false })] }),
    }));
    expect(h.client.scheduler).toHaveBeenCalledWith(expect.objectContaining({
      gatewayId: "gw-green", migrationId: schedulerMigrationId, phase: "activate",
    }));
    expect(h.order.slice(-6)).toEqual(["restore-acknowledged", "fresh-stores", "resume-ensure-process",
      "activate", "resume-activate", "reauthorize-declaration"]);
    expect(h.client.schedules).toHaveBeenCalledTimes(1);
  });

  it("reauthorizes schedule declarations only after release-target-ingress even when schedulerMigrationId is undefined", async () => {
    const h = fixture();
    const agentId = "octogee-alice-coach";
    const coachChannelId = "a".repeat(26);
    const native = { ...h.schedule, jobs: [{
      id: "saved-coach-monitor", agentId, name: "Coach monitor", enabled: true,
      declarationKey: `octogee:coach-monitor:${agentId}`, schedule: { kind: "every", everyMs: 1800000 },
    }] };
    vi.mocked(h.rebuild.readProgress).mockResolvedValue({ saved: true, reserved: true, restorePending: false, writers: h.writers });
    vi.mocked(h.deps.readUserSnapshot).mockResolvedValue({
      ...SNAPSHOT, gatewayId: "gw-green",
      channels: [{ scope: "workspace", kind: "coach-dm", channelId: coachChannelId }],
    });
    const reserve = vi.mocked(h.rebuild.excludeAndReserve).getMockImplementation()!;
    vi.mocked(h.rebuild.excludeAndReserve).mockImplementation(async (...args) => {
      const reserved = await reserve(...args);
      return { ...reserved, restorePending: false, schedule: native, schedulerMigrationId: undefined };
    });
    vi.mocked(h.client.schedules).mockImplementation(async request => {
      h.order.push("reauthorize-declaration");
      expect(request).toMatchObject({
        op: "restore",
        migrationId: "mig-op-1",
        reconcileDeclarations: true,
        records: [{
          sourceJobId: "saved-coach-monitor",
          job: {
            enabled: true,
            delivery: { mode: "announce", channel: "mattermost", accountId: "alice-coach", to: `channel:${coachChannelId}` },
          },
        }],
      });
      return { migrationId: request.migrationId, slug: request.slug, op: "restore", created: 0, existing: 1, failed: [] };
    });
    await expect(createMigrateUserHandler(h.deps)(h.op, h.ctx)).resolves.toMatchObject({ success: true });
    expect(h.order.indexOf("resume-activate")).toBeGreaterThan(-1);
    expect(h.order.indexOf("reauthorize-declaration")).toBeGreaterThan(h.order.indexOf("resume-activate"));
    expect(h.client.schedules).toHaveBeenCalledTimes(1);
  });

  it.each(["transport", "http", "lost-authority"] as const)(
    "adds sanitized isolated startup evidence only for active-authority %s failure", async scenario => {
      const h = fixture();
      const response = Response.json({
        ready: false, openclawUp: true, brokerProfilesSettled: false, dashboardBridgeReady: true,
        projectedTokenFresh: true, runtimeStatus: "booting", prelaunchState: "starting",
        error: "private-detail", unrelated: "private-detail",
      }, { status: 503 });
      const fetchStartup = vi.fn(async () => response);
      vi.stubGlobal("fetch", fetchStartup);
      try {
        const original = scenario === "http" ? new MigrationRpcError("existing RPC rejection", { status: 500 }) :
          new MigrationTransportError("existing restore transport failure", { cause: new Error("private transport cause") });
        vi.mocked(h.client.restoreTarget).mockImplementation(async request => {
          if (scenario === "lost-authority") vi.mocked(h.deps.readDisklessRestoreAuthority!).mockResolvedValue(undefined);
          expect(request.gatewayId).toBe("gw-green");
          throw original;
        });
        const result = await createMigrateUserHandler(h.deps)(h.op, h.ctx);
        expect(result).toMatchObject({ success: false, output: { durableRebuildFencePending: true } });
        expect(result.error).toContain(original.message);
        expect(result.error).not.toContain("private");
        if (scenario === "transport") {
          expect(fetchStartup).toHaveBeenCalledExactlyOnceWith(new URL("http://gw-green.svc:3003/startup-ready"),
            expect.objectContaining({ method: "GET", redirect: "error", signal: expect.any(AbortSignal) }));
          expect(result.error).toContain("startup-ready HTTP 503");
          expect(result.error).toContain("brokerProfilesSettled=false");
          expect(result.error).toContain("prelaunchState=starting");
          expect(result.error).toContain("runtimeStatus=booting");
        } else {
          expect(fetchStartup).not.toHaveBeenCalled();
          expect(result.error).not.toContain("startup-ready");
        }
      } finally {
        vi.unstubAllGlobals();
      }
    },
  );

  it.each([true, false])("uses the private retry proof only after exact restore authority (%s)", async sameClaim => {
    const h = fixture();
    vi.mocked(h.rebuild.readProgress).mockResolvedValue({ saved: true, reserved: true, restorePending: true, writers: h.writers });
    let restored = false;
    vi.mocked(h.client.restoreTarget).mockImplementation(async request => {
      restored = true;
      h.order.push("restore-rpc");
      return { migrationId: request.migrationId, slug: request.slug, restored: true, steps: [] };
    });
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (_id, _release, _held, proof) => {
      if (proof?.phase === "resuming") h.order.push("resuming-build");
      if (proof?.phase !== "resuming" && !restored) return null;
      return { ...verifiedBuild(2), openclawSourceSha: "d".repeat(40), payloadHash: "f".repeat(64) };
    });
    const authority = await h.deps.readDisklessRestoreAuthority!({ uid: "uid-alice", slug: "alice", gatewayId: "gw-green" });
    vi.mocked(h.deps.readDisklessRestoreAuthority!).mockImplementation(async () => {
      h.order.push("authority");
      return authority && { ...authority, claimStartedAt: sameClaim ? authority.claimStartedAt : authority.claimStartedAt - 1 };
    });

    const result = await createMigrateUserHandler(h.deps)(h.op, h.ctx);
    expect(result.success).toBe(sameClaim);
    expect(h.order.slice(0, 7)).toEqual(sameClaim
      ? ["resume-check-support", "exclude-and-reserve", "restore-fenced", "authority", "resuming-build", "restore-rpc", "fresh-stores"]
      : ["resume-check-support", "exclude-and-reserve", "restore-fenced", "authority"]);
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.rebuild.save).not.toHaveBeenCalled();
  });

  it("reopens the source and refuses custody without a verified Builder workspace receipt", async () => {
    const h = fixture();
    vi.mocked(h.client.flushGateway).mockResolvedValueOnce({
      migrationId: "mig-op-1", slug: "alice", ok: true, durationMs: 1, systemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT, steps: [],
    });
    await expect(createMigrateUserHandler(h.deps)(h.op, h.ctx)).resolves.toMatchObject({
      success: false, error: expect.stringMatching(/verified workspace checkpoint/),
    });
    expect(h.rebuild.save).not.toHaveBeenCalled();
    expect(h.rebuild.excludeAndReserve).not.toHaveBeenCalled();
    expect(h.rebuild.setSourceAdmission).toHaveBeenLastCalledWith(expect.anything(), h.writers.source, "serving");
  });

  it("leaves the source serving when the older target lacks signed activation support", async () => {
    const h = fixture();
    vi.mocked(h.client.resumeFreshTarget).mockRejectedValueOnce(new Error("signed readiness route: 404"));
    await expect(createMigrateUserHandler(h.deps)(h.op, h.ctx)).resolves.toMatchObject({
      success: false, error: expect.stringContaining("signed readiness route: 404"),
    });
    expect(h.rebuild.setSourceAdmission).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.rebuild.excludeAndReserve).not.toHaveBeenCalled();
  });

  it("does not publish the target if its post-ack scheduler readback fails", async () => {
    const h = fixture();
    const scheduler = vi.mocked(h.client.scheduler).getMockImplementation()!;
    vi.mocked(h.client.scheduler).mockImplementation(async request => {
      if (request.phase === "activate") throw new Error("scheduler acknowledgement unavailable");
      return scheduler(request);
    });
    await expect(createMigrateUserHandler(h.deps)(h.op, h.ctx)).resolves.toMatchObject({
      success: false, error: expect.stringContaining("scheduler acknowledgement unavailable"),
    });
    expect(h.client.resumeFreshTarget).toHaveBeenCalledTimes(2);
    expect(h.client.resumeFreshTarget).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "ensure-process" }));
    expect(h.client.resume).not.toHaveBeenCalled();
  });

  it("continues post-ack activation without repeating the scheduler once durably settled", async () => {
    const h = fixture();
    vi.mocked(h.rebuild.readProgress).mockResolvedValue({
      saved: true, reserved: true, restorePending: false, writers: h.writers,
    });
    vi.mocked(h.rebuild.excludeAndReserve).mockResolvedValue({ restorePending: false, targetEpoch: 5,
      expectedSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT, workspaceCommits: h.workspaceCommits, schedule: h.schedule });
    vi.mocked(h.deps.readUserSnapshot).mockResolvedValue({ ...SNAPSHOT, gatewayId: "gw-green" });
    vi.mocked(h.deps.readScheduleTransfer).mockResolvedValue({ migrationId: "mig-op-1", slug: "alice", sourceGatewayId: "gw-blue", targetGatewayId: "gw-green",
      records: [], skipped: [], snapshotAt: 5_000, restoreAttemptedTo: "gw-green", restoredTo: "gw-green", restoredAt: 6_000 });
    await expect(createMigrateUserHandler(h.deps)(h.op, h.ctx)).resolves.toMatchObject({ success: true });
    expect(h.client.scheduler).not.toHaveBeenCalled();
    expect(h.client.resumeFreshTarget).toHaveBeenCalledTimes(2);
    expect(h.client.resumeFreshTarget).toHaveBeenLastCalledWith(expect.objectContaining({ phase: "activate" }));
  });

  it("replays signed publication after a lost post-config reply without requiring an already public roster or repeating activation", async () => {
    const h = fixture();
    vi.mocked(h.rebuild.readProgress).mockResolvedValue({ saved: true, reserved: true, restorePending: false, writers: h.writers });
    vi.mocked(h.deps.readUserSnapshot).mockResolvedValue({ ...SNAPSHOT, gatewayId: "gw-green" });
    vi.mocked(h.deps.readScheduleTransfer).mockResolvedValue({ migrationId: "mig-op-1", slug: "alice", sourceGatewayId: "gw-blue",
      targetGatewayId: "gw-green", records: [], skipped: [], snapshotAt: 5_000 });
    let activationSaved = false;
    vi.mocked(h.rebuild.excludeAndReserve).mockImplementation(async () => ({ restorePending: false, targetEpoch: 5,
      expectedSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT, workspaceCommits: h.workspaceCommits, schedule: h.schedule,
      schedulerMigrationId: "mig-op-1-declarations", ...(activationSaved ? { schedulerActivated: true } : {}) }));
    vi.mocked(h.rebuild.recordTargetProgress).mockImplementation(async (_, phase) => { if (phase === "scheduler-activated") activationSaved = true; });
    let published = false;
    let effectsOn = false;
    vi.mocked(h.client.resumeFreshTarget).mockImplementation(async request => {
      if (request.phase === "ensure-process" && effectsOn) throw new Error("already applying target effects");
      if (request.phase !== "activate") return;
      if (!effectsOn) { effectsOn = true; throw new Error("lost response before publication"); }
      published = true;
    });
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (_id, _release, _held, proof) =>
      proof?.phase === "restoring" && !published ? null :
        { ...verifiedBuild(2), openclawSourceSha: "d".repeat(40), payloadHash: "f".repeat(64) });
    const run = createMigrateUserHandler(h.deps);
    await expect(run(h.op, h.ctx)).resolves.toMatchObject({ success: false, error: expect.stringContaining("lost response before publication") });
    expect(activationSaved).toBe(true);
    await expect(run(h.op, h.ctx)).resolves.toMatchObject({ success: true });
    expect(h.client.scheduler).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ phase: "activate", migrationId: "mig-op-1-declarations" }));
    expect(vi.mocked(h.client.resumeFreshTarget).mock.calls.map(([request]) => request.phase)).toEqual([
      "check-support", "ensure-process", "activate", "check-support", "activate",
    ]);
    expect(h.rebuild.recordTargetProgress).toHaveBeenLastCalledWith(expect.anything(), "serving");
    expect(h.client.restoreTarget).not.toHaveBeenCalled();
  });

  it("resumes the source and releases the held candidate when final save changes the approved data", async () => {
    const h = fixture();
    vi.mocked(h.rebuild.save).mockRejectedValue(new DurableRebuildApprovalChangedError("durable rebuild source data changed since preview"));
    await expect(createMigrateUserHandler(h.deps)(h.op, h.ctx)).resolves.toMatchObject({ success: false, rolledBack: true });
    expect(h.order).toEqual(["resume-check-support", "fresh-candidate", "export", "release-failed-candidate", "resume"]);
    expect(h.rebuild.setSourceAdmission).toHaveBeenLastCalledWith(expect.anything(), expect.anything(), "serving");
    expect(h.rebuild.excludeAndReserve).not.toHaveBeenCalled();
  });

  it("keeps destination effects fenced when restore discovers an omission absent from preview", async () => {
    const h = fixture();
    vi.mocked(h.client.restoreTarget).mockResolvedValue({ slug: "alice", migrationId: "mig-op-1", restored: true,
      steps: [], configOmissions: [{ path: "agents.defaults.optionalField", reason: "target_rejected" }] });
    const outcome = await createMigrateUserHandler(h.deps)(h.op, h.ctx);
    expect(outcome).toMatchObject({ success: false, rolledBack: false, output: { durableRebuildFencePending: true } });
    expect(h.order).not.toContain("stage");
    expect(h.order).not.toContain("activate");
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(buildOperationCompletionUpdate({ op: { ...h.op, attempts: 12 }, result: outcome, steps: [], now: 5_000 })).toMatchObject({
      status: "pending", output: { durableRebuildFencePending: true },
    });
  });

  it("does not stage or activate schedules if destination store allocation has no durable receipt", async () => {
    const h = fixture();
    vi.mocked(h.rebuild.verifyFreshStoreReceipt).mockRejectedValue(new Error("fresh store receipt missing"));
    await expect(createMigrateUserHandler(h.deps)(h.op, h.ctx)).resolves.toMatchObject({ success: false, rolledBack: false,
      error: expect.stringContaining("fresh store receipt missing") });
    expect(h.order).not.toContain("stage");
    expect(h.order).not.toContain("activate");
    expect(h.order).not.toContain("restore-acknowledged");
  });
});

function createOpenClawMigrationHoldMock(initial?: {
  migrations?: Array<{ operationId: string; status: "staged" | "activated" | "aborted"; agentIds: string[]; snapshotDigest?: string }>;
}) {
  const migrations = new Map<string, { status: "staged" | "activated" | "aborted"; agentIds: string[]; snapshotDigest?: string }>();
  const fences = new Map<string, string>();
  for (const row of initial?.migrations ?? []) {
    migrations.set(row.operationId, { status: row.status, agentIds: [...row.agentIds], snapshotDigest: row.snapshotDigest });
    if (row.status === "staged") {
      for (const agentId of row.agentIds) fences.set(agentId, row.operationId);
    }
  }
  return {
    fences,
    migrations,
    handleScheduler(request: Parameters<MigrationClient["scheduler"]>[0]) {
      const { migrationId: opId, phase } = request;
      if (phase === "stage-requester") {
        return { operationId: opId, phase, agentIds: [], drained: true, stageRequesterProfileId: "shared-service" };
      }
      const existing = migrations.get(opId);
      if (phase === "abort") {
        if (existing) {
          if (existing.status === "activated") throw new Error("Cannot abort activated cron migration");
          existing.status = "aborted";
          for (const agentId of existing.agentIds) {
            if (fences.get(agentId) === opId) fences.delete(agentId);
          }
          return { operationId: opId, phase, agentIds: existing.agentIds, drained: true };
        }
        const agentIds = request.agentIds ?? [];
        migrations.set(opId, { status: "aborted", agentIds: [...agentIds] });
        return { operationId: opId, phase, agentIds, drained: true };
      }
      if (phase === "stage") {
        const agentIds = request.agentIds ?? [];
        const snapshotDigest = JSON.stringify(request.snapshot);
        if (existing) {
          if (existing.status === "aborted") throw new Error("Cron migration already aborted");
          if (existing.status === "staged" || existing.status === "activated") {
            if (existing.snapshotDigest !== snapshotDigest) throw new Error("Cron migration snapshot changed");
            return { operationId: opId, phase, agentIds: existing.agentIds, drained: true };
          }
        }
        for (const agentId of agentIds) {
          const heldBy = fences.get(agentId);
          if (heldBy && heldBy !== opId) {
            throw new Error(`CronAgentMigrationHeldError: Cron agent ${agentId} is held for migration ${heldBy}`);
          }
        }
        migrations.set(opId, { status: "staged", agentIds: [...agentIds], snapshotDigest });
        for (const agentId of agentIds) fences.set(agentId, opId);
        return { operationId: opId, phase, agentIds, drained: true };
      }
      if (phase === "activate") {
        if (!existing) throw new Error("Cron migration must acquire hold before this phase");
        if (existing.status === "aborted") throw new Error("Cron migration already aborted");
        if (existing.status === "activated") return { operationId: opId, phase, agentIds: existing.agentIds, drained: true };
        existing.status = "activated";
        for (const agentId of existing.agentIds) {
          if (fences.get(agentId) === opId) fences.delete(agentId);
        }
        return { operationId: opId, phase, agentIds: existing.agentIds, drained: true };
      }
      return { operationId: opId, phase, agentIds: request.agentIds ?? [], drained: true };
    },
    assertNoHeldAgents(records: ReadonlyArray<{ agentId: string }>) {
      for (const rec of records) {
        const heldBy = fences.get(rec.agentId);
        if (heldBy) {
          throw new Error(`CronAgentMigrationHeldError: Cron agent ${rec.agentId} is held for migration ${heldBy}`);
        }
      }
    },
  };
}

describe("direct diskless Hobby return", () => {
  it("preserves Spot recovery fences when the Shared target cannot prove its runtime build", async () => {
    const { deps, client, ctx } = mkDeps();
    deps.commitDisklessSharedRecovery = vi.fn();
    ctx.withUserRestoreFence = vi.fn();
    vi.mocked(deps.readOpenClawBuild).mockResolvedValue(null);

    expect(await createMigrateUserHandler(deps)(mkOp({ input: {
      uid: "uid-alice", userSlug: "alice", fromGatewayId: "gw-blue", toGatewayId: "shared-green", durableRecovery: true,
    } }), ctx)).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("verified OpenClaw build") });
    expect(deps.commitDisklessSharedRecovery).not.toHaveBeenCalled();
    expect(ctx.withUserRestoreFence).not.toHaveBeenCalled();
    expect(client.restoreTarget).not.toHaveBeenCalled();
  });

  it("restores and stages native jobs plus disabled declarations on Shared without triggering migration hold", async () => {
    const { deps, client, ctx } = mkDeps();
    const order: string[] = [];
    const workspaceCommits = { workspace: "a".repeat(40) };
    const agentId = "octogee-alice-coach";
    const coachChannelId = "a".repeat(26);
    const nativeJob = { id: "native-1", agentId, enabled: true, name: "Native job",
      operatorSource: { source: { kind: "gateway", snapshot: { profileId: "shared-service" } } } };
    const declarationJob = { id: "monitor", agentId, enabled: true, declarationKey: `octogee:coach-monitor:${agentId}`,
      operatorSource: { source: { kind: "gateway", snapshot: { profileId: "old-provisioner" } } } };
    const scheduler = {
      agentIds: [agentId],
      snapshot: {
        version: 1, operationId: "mig-op-1", agentIds: [agentId], jobs: [nativeJob, declarationJob],
        scratch: [
          { jobId: "native-1", content: "native-notes", revision: 1, updatedAtMs: 1_000, sourceSha256: null },
          { jobId: "monitor", content: "monitor-notes", revision: 1, updatedAtMs: 1_000, sourceSha256: null },
        ],
      },
    };
    const schedulerMigrationId = "mig-op-1-declarations";
    const openclaw = createOpenClawMigrationHoldMock();
    deps.commitDisklessSharedRecovery = vi.fn(async ({ targetRelease }) => ({
      targetRelease, targetEpoch: 5, restorePending: true, workspaceCommits, scheduler, schedulerMigrationId,
    }));
    deps.readDisklessRestoreAuthority = vi.fn(async () => ({
      uid: "uid-alice", slug: "alice", fromGatewayId: "gw-blue", gatewayId: "shared-green",
      operationId: "op-1", assignmentEpoch: 5, migrationId: "mig-op-1", attemptId: "attempt", claimStartedAt: 4_000,
      dispatchClaimStartedAt: 4_000, dispatchedAt: 4_000, phase: "dispatched" as const,
    }));
    vi.mocked(deps.readUserSnapshot).mockResolvedValue({ ...SNAPSHOT, gatewayId: "shared-green",
      channels: [{ scope: "workspace", kind: "coach-dm", channelId: coachChannelId }],
    });
    vi.mocked(deps.resolveGatewayUrl).mockImplementation(async gatewayId => {
      if (gatewayId !== "shared-green") throw new Error("the Spot writer is gone");
      return "http://shared-green";
    });
    vi.mocked(client.scheduler).mockImplementation(async request => {
      order.push(request.phase);
      return openclaw.handleScheduler(request);
    });
    const schedules = vi.mocked(client.schedules).getMockImplementation()!;
    vi.mocked(client.schedules).mockImplementation(async request => {
      order.push("restore-declarations");
      if (request.op === "restore") openclaw.assertNoHeldAgents(request.records);
      return schedules(request);
    });
    ctx.withUserRestoreFence = vi.fn(async (_, work) => {
      order.push("held");
      await work();
      order.push("released");
    });
    const result = await createMigrateUserHandler(deps)(mkOp({ input: {
      uid: "uid-alice", userSlug: "alice", fromGatewayId: "gw-blue", toGatewayId: "shared-green", durableRecovery: true,
    } }), ctx);
    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(client.restoreTarget).toHaveBeenCalledWith(expect.objectContaining({ workspaceCommits, resume: true, gatewayId: "shared-green" }));
    expect(client.calls).toEqual(["restore:shared-green", "verify:shared-green", "schedules:shared-green:restore"]);
    expect(order).toEqual(["stage-requester", "held", "abort", "stage", "activate", "restore-declarations", "released"]);
    expect(client.scheduler).toHaveBeenCalledWith(expect.objectContaining({
      migrationId: "mig-op-1", phase: "abort", agentIds: [agentId],
    }));
    expect(client.scheduler).toHaveBeenCalledWith(expect.objectContaining({
      migrationId: schedulerMigrationId,
      phase: "stage",
      snapshot: expect.objectContaining({
        operationId: schedulerMigrationId,
        jobs: [
          nativeJob,
          expect.objectContaining({ id: "monitor", agentId, enabled: false, declarationKey: `octogee:coach-monitor:${agentId}` }),
        ],
        scratch: [
          { jobId: "native-1", content: "native-notes", revision: 1, updatedAtMs: 1_000, sourceSha256: null },
          { jobId: "monitor", content: "monitor-notes", revision: 1, updatedAtMs: 1_000, sourceSha256: null },
        ],
      }),
    }));
    expect(client.scheduler).toHaveBeenCalledWith(expect.objectContaining({
      migrationId: schedulerMigrationId, phase: "activate",
    }));
    expect(client.schedules).toHaveBeenCalledTimes(1);
    expect(client.schedules).toHaveBeenCalledWith(expect.objectContaining({ records: [expect.objectContaining({
      sourceJobId: "monitor", agentId, scratch: "monitor-notes",
      job: expect.objectContaining({
        declarationKey: `octogee:coach-monitor:${agentId}`,
        enabled: true,
        delivery: { mode: "announce", channel: "mattermost", accountId: "alice-coach", to: `channel:${coachChannelId}` },
      }),
    })] }));
    expect(client.transferState).not.toHaveBeenCalled();
  });

  it("stages disabled declarations inside the scheduler snapshot (never calling cron.add while held) and reauthorizes after release-target-ingress and activate", async () => {
    const { deps, client, ctx } = mkDeps();
    const order: string[] = [];
    const workspaceCommits = { workspace: "a".repeat(40) };
    const agentId = "octogee-alice-coach";
    const coachChannelId = "b".repeat(26);
    const schedulerMigrationId = "mig-op-1-declarations";
    const job = {
      id: "monitor", agentId, enabled: true, declarationKey: `octogee:coach-monitor:${agentId}`,
      operatorSource: { source: { kind: "gateway", snapshot: { profileId: "old-provisioner" } } },
    };
    const scheduler = {
      agentIds: [agentId],
      snapshot: {
        version: 1, operationId: "mig-op-1", agentIds: [agentId], jobs: [job],
        scratch: [{ jobId: "monitor", content: "checklist", revision: 1, updatedAtMs: 1_000, sourceSha256: null }],
      },
    };
    // Simulate a prior attempt on older code that already staged mig-op-1 with jobs: [] and left the agent held.
    const openclaw = createOpenClawMigrationHoldMock({
      migrations: [{
        operationId: "mig-op-1",
        status: "staged",
        agentIds: [agentId],
        snapshotDigest: JSON.stringify({ version: 1, operationId: "mig-op-1", agentIds: [agentId], jobs: [], scratch: [] }),
      }],
    });
    deps.preflightDisklessSharedRecovery = vi.fn(async () => ({
      configRevision: SOURCE_SYSTEM_CONFIG_COMMIT, configOmissions: [], targetPodUid: "pod-target-1",
    }));
    deps.commitDisklessSharedRecovery = vi.fn(async ({ targetRelease, freshPreflight }) => ({
      targetRelease, targetEpoch: 5, restorePending: true, workspaceCommits, scheduler, schedulerMigrationId, freshPreflight,
    }));
    deps.readDisklessRestoreAuthority = vi.fn(async () => ({
      uid: "uid-alice", slug: "alice", fromGatewayId: "gw-blue", gatewayId: "shared-green",
      operationId: "op-1", assignmentEpoch: 5, migrationId: "mig-op-1", attemptId: "attempt", claimStartedAt: 4_000,
      dispatchClaimStartedAt: 4_000, dispatchedAt: 4_000, phase: "dispatched" as const,
    }));
    vi.mocked(deps.readUserSnapshot).mockResolvedValue({ ...SNAPSHOT, gatewayId: "shared-green",
      channels: [{ scope: "workspace", kind: "coach-dm", channelId: coachChannelId }],
    });
    let accountEnabled = false;
    vi.mocked(client.resume).mockImplementation(async () => {
      accountEnabled = true;
      order.push("release-target-ingress");
    });
    vi.mocked(client.scheduler).mockImplementation(async request => {
      if (request.phase !== "stage-requester") order.push(`scheduler:${request.phase}:${request.migrationId}`);
      return openclaw.handleScheduler(request);
    });
    const scheduleCalls: Array<{ accountEnabled: boolean; records: unknown }> = [];
    vi.mocked(client.schedules).mockImplementation(async request => {
      order.push(`schedules:${accountEnabled ? "active" : "dormant"}`);
      if (request.op === "restore") {
        openclaw.assertNoHeldAgents(request.records);
        scheduleCalls.push({ accountEnabled, records: structuredClone(request.records) });
        for (const rec of request.records) {
          const delivery = rec.job.delivery as { mode?: string; channel?: string; accountId?: string } | undefined;
          if (!accountEnabled && delivery?.mode === "announce") {
            return {
              migrationId: request.migrationId, slug: request.slug, op: "restore", created: 0, existing: 0,
              failed: [{ name: String(rec.job.name), agentId: rec.agentId, sourceJobId: rec.sourceJobId,
                error: `delivery.accountId: account "${String(delivery.accountId)}" is disabled for channel ${String(delivery.channel)}`, retryable: false }],
            };
          }
        }
      }
      return { migrationId: request.migrationId, slug: request.slug, op: "restore", created: 1, existing: 0, failed: [] };
    });
    ctx.withUserRestoreFence = vi.fn(async (_, work) => {
      order.push("held");
      await work();
      order.push("released");
    });

    const result = await createMigrateUserHandler(deps)(mkOp({ input: {
      uid: "uid-alice", userSlug: "alice", fromGatewayId: "gw-blue", toGatewayId: "shared-green", durableRecovery: true,
    } }), ctx);

    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(order).toEqual([
      "held",
      "scheduler:abort:mig-op-1",
      `scheduler:stage:${schedulerMigrationId}`,
      "released",
      "release-target-ingress",
      `scheduler:activate:${schedulerMigrationId}`,
      "schedules:active",
    ]);
    expect(client.scheduler).toHaveBeenCalledWith(expect.objectContaining({
      migrationId: schedulerMigrationId,
      phase: "stage",
      snapshot: expect.objectContaining({
        operationId: schedulerMigrationId,
        jobs: [expect.objectContaining({ id: "monitor", agentId, enabled: false })],
        scratch: [{ jobId: "monitor", content: "checklist", revision: 1, updatedAtMs: 1_000, sourceSha256: null }],
      }),
    }));
    expect(scheduleCalls).toHaveLength(1);
    expect(scheduleCalls[0]).toMatchObject({
      accountEnabled: true,
      records: [{
        sourceJobId: "monitor",
        scratch: "checklist",
        job: {
          enabled: true,
          delivery: { mode: "announce", channel: "mattermost", accountId: "alice-coach", to: `channel:${coachChannelId}` },
        },
      }],
    });
  });
});

describe("migrate-customer — durable V2 migration", () => {
  it("initializes durable state from exact root fences and drives to complete", async () => {
    const { deps, ctx, client, events, persisted } = mkDeps({ durable: true });
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({}), ctx);

    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(persisted[0]).toMatchObject({
      phase: "initialized",
      operationId: "op-1",
      migrationId: "mig-op-1",
      uid: "uid-alice",
      slug: "alice",
      sourceGatewayId: "gw-blue",
      sourceRelease: 1,
      sourceEpoch: 4,
      sourceAssignmentMode: "assigned",
      targetGatewayId: "gw-green",
      targetRelease: 2,
    });
    expect(persisted.map((state) => state.phase)).toEqual([
      "initialized", "keysSynced", "preSynced", "sourceQuiesced",
      "finalSynced", "targetVerified", "cutover", "cutover", "sourceRetired", "complete",
    ]);
    expect(client.calls).toEqual([
      "transfer:keys:gw-blue->gw-green",
      "transfer:pre:gw-blue->gw-green",
      "quiesce:gw-blue",
      "quiesce:gw-blue",
      "transfer:final:gw-blue->gw-green",
      "verify:gw-green",
      "unmount:gw-blue",
    ]);
    expect(client.restoreTarget).not.toHaveBeenCalled();
    expect(events).toContain("v2-cutover:gw-blue->gw-green");
    expect(deps.readUserSnapshot).not.toHaveBeenCalled();
    expect(client.flushGateway).toHaveBeenLastCalledWith(expect.objectContaining({
      gatewayId: "gw-green",
      expectedSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT,
      reason: "migration-converge",
    }));
  });

  it("moves a user onto a held VM: nothing reaches its scheduler until cutover releases it", async () => {
    const h = mkDeps({ durable: true });
    let cutOver = false;
    let staged = false;
    const order: string[] = [];
    vi.mocked(h.deps.commitV2Cutover).mockImplementation(async () => { cutOver = true; order.push("cutover"); });
    vi.mocked(h.deps.resolveGatewayUrl).mockImplementation(async gatewayId => {
      if (gatewayId === "gw-blue" && cutOver && !staged) throw new Error("source lookup unavailable after cutover");
      return `http://${gatewayId}`;
    });
    vi.mocked(h.client.scheduler).mockImplementation(async ({ migrationId, phase, gatewayId }) => {
      if (gatewayId === "gw-green" && !cutOver) {
        throw new Error('/scheduler/gw-green: 500 {"message":"OpenClaw workspace identities are not initialized for this boot"}');
      }
      if (phase === "stage") staged = true;
      order.push(`${gatewayId}:${phase}`);
      return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true, snapshot: {} };
    });

    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });

    expect(order).toEqual(["gw-blue:export", "cutover", "gw-green:stage", "gw-blue:retire", "gw-green:activate"]);
    expect(h.persisted.find((state) => state.phase === "cutover" && state.schedulerStagedAt !== undefined)).toBeDefined();
  });

  it.each([false, true])("retires the completed native return before V2 stage (cleanup fails: %s)", async fails => {
    const h = mkDeps({ durable: true });
    const order: string[] = [];
    vi.mocked(h.deps.commitV2Cutover).mockImplementation(async () => { order.push("cutover"); });
    const scheduler = vi.mocked(h.client.scheduler).getMockImplementation()!;
    vi.mocked(h.client.scheduler).mockImplementation(async request => {
      order.push(`${request.gatewayId}:${request.phase}`);
      return scheduler(request);
    });
    vi.mocked(h.deps.retireNativeSchedulerBeforeStage).mockImplementation(async (input, retire) => {
      expect(input).toEqual({ uid: "uid-alice", slug: "alice", gatewayId: "gw-green", operationId: "op-1", claimedStartedAt: 4_000 });
      expect(order).toContain("cutover");
      order.push("retire-completed-return");
      if (fails) throw new Error("native scheduler retirement authority changed");
      await retire({ migrationId: "completed-return", slug: "alice", gatewayId: "gw-green", phase: "retire" });
    });

    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);

    expect(result).toMatchObject({ success: !fails, rolledBack: false });
    expect(h.deps.retireNativeSchedulerBeforeStage).toHaveBeenCalledOnce();
    if (fails) {
      expect(result.error).toContain("status 503");
      expect(order).not.toContain("gw-green:stage");
      expect(order).not.toContain("gw-green:activate");
      expect(h.client.unmount).not.toHaveBeenCalled();
      expect(h.persisted.at(-1)).toMatchObject({ phase: "cutover" });
      expect(h.persisted.at(-1)?.schedulerStagedAt).toBeUndefined();
      vi.mocked(h.deps.retireNativeSchedulerBeforeStage).mockResolvedValue(undefined);
      expect(await createMigrateUserHandler(h.deps)(mkOp({ userMigrationV2: h.persisted.at(-1), cutoverCommittedAt: 5_000 }), h.ctx))
        .toMatchObject({ success: true, rolledBack: false });
      expect(order.filter(value => value === "gw-green:stage")).toHaveLength(1);
      expect(order.filter(value => value === "cutover")).toHaveLength(1);
    } else {
      expect(order.indexOf("gw-green:retire")).toBeLessThan(order.indexOf("gw-green:stage"));
      expect(order.indexOf("gw-green:stage")).toBeLessThan(order.indexOf("gw-green:activate"));
    }
  });

  it("refuses initialization when the source root ownership changed", async () => {
    const { deps, ctx } = mkDeps({ durable: true });
    (deps.readGatewayRootFence as ReturnType<typeof vi.fn>).mockImplementation(
      async (gatewayId: string) => gatewayId === "gw-blue"
        ? { ...gatewayRootFence("gw-blue"), ownerUid: "someone-else" }
        : gatewayRootFence("gw-green", 2),
    );
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({}), ctx);

    expect(result.success).toBe(false);
    expect(result.error).toMatch(/source root ownership changed/u);
  });

  it("keeps a resumed quiescent source fenced if its target runtime changed before final transfer", async () => {
    const { deps, ctx, client } = mkDeps({ durable: true });
    vi.mocked(deps.readOpenClawBuild).mockImplementation(async (gatewayId, release) =>
      gatewayId === "gw-blue" ? verifiedBuild(release) : verifiedBuild(release, "c".repeat(40)));
    const state = {
      phase: "sourceQuiesced" as const, operationId: "op-1", migrationId: "mig-op-1",
      uid: "uid-alice", slug: "alice", sourceGatewayId: "gw-blue", sourceRelease: 1, sourceEpoch: 4,
      sourceAssignmentMode: "assigned" as const, sourceSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT,
      sourceRootFence: gatewayRootFence("gw-blue"), targetGatewayId: "gw-green", targetRelease: 2,
      targetRootFence: gatewayRootFence("gw-green", 2),
    };
    expect(await createMigrateUserHandler(deps)(mkOp({ userMigrationV2: state }), ctx)).toMatchObject({
      success: false, rolledBack: false, error: expect.stringContaining("same verified OpenClaw build"),
    });
    expect(client.transferState).not.toHaveBeenCalled();
    expect(client.resume).not.toHaveBeenCalled();
    expect(deps.commitV2Cutover).not.toHaveBeenCalled();
  });

  it("resumes a durable migration from its persisted phase without re-running earlier steps", async () => {
    const { deps, ctx, client } = mkDeps({ durable: true });
    const handler = createMigrateUserHandler(deps);
    const state = {
      phase: "sourceQuiesced" as const,
      operationId: "op-1",
      migrationId: "mig-op-1",
      uid: "uid-alice",
      slug: "alice",
      sourceGatewayId: "gw-blue",
      sourceRelease: 1,
      sourceEpoch: 4,
      sourceAssignmentMode: "assigned" as const,
      sourceSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT,
      sourceRootFence: gatewayRootFence("gw-blue"),
      targetGatewayId: "gw-green",
      targetRelease: 2,
      targetRootFence: gatewayRootFence("gw-green", 2),
    };

    const result = await handler(mkOp({ userMigrationV2: state }), ctx);

    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(client.calls).toEqual([
      "transfer:final:gw-blue->gw-green",
      "verify:gw-green",
      "unmount:gw-blue",
    ]);
  });

  it("re-checks the initial bindings when resuming from initialized and refuses drift", async () => {
    const { deps, ctx } = mkDeps({ durable: true });
    (deps.resolveSourcePlacement as ReturnType<typeof vi.fn>).mockResolvedValue({
      release: 9,
      epoch: 4,
      assignmentMode: "assigned",
    });
    const handler = createMigrateUserHandler(deps);
    const state = {
      phase: "initialized" as const,
      operationId: "op-1",
      migrationId: "mig-op-1",
      uid: "uid-alice",
      slug: "alice",
      sourceGatewayId: "gw-blue",
      sourceRelease: 1,
      sourceEpoch: 4,
      sourceAssignmentMode: "assigned" as const,
      sourceRootFence: gatewayRootFence("gw-blue"),
      targetGatewayId: "gw-green",
      targetRelease: 2,
      targetRootFence: gatewayRootFence("gw-green", 2),
    };

    const result = await handler(mkOp({ userMigrationV2: state }), ctx);

    expect(result.success).toBe(false);
    expect(result.error).toMatch(/source placement changed/u);
  });

  it("classifies a transport failure as a 503 retry without aborting durable state", async () => {
    const client = happyClient();
    (client.transferState as ReturnType<typeof vi.fn>).mockRejectedValue(
      Object.assign(new Error("fetch failed"), { retryable: true }),
    );
    const { deps, ctx, persisted } = mkDeps({ durable: true, client });
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({}), ctx);

    expect(result.success).toBe(false);
    expect(result.error).toMatch(/retry pending: status 503/u);
    expect(persisted.map((state) => state.phase)).toEqual(["initialized"]);
  });

  it("retains the source fence after a transient final-sync failure", async () => {
    const client = happyClient();
    (client.transferState as ReturnType<typeof vi.fn>).mockImplementation(async ({ mode }) => {
      if (mode === "final") {
        throw Object.assign(
          new Error("system config mutation unavailable: writer-lock-busy"),
          { retryable: true },
        );
      }
      return { migrationId: "mig-op-1", slug: "alice", imported: true };
    });
    const { deps, ctx, events, persisted } = mkDeps({ durable: true, client });
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({}), ctx);

    expect(result).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("status 503") });
    expect(persisted.map((state) => state.phase)).toEqual([
      "initialized", "keysSynced", "preSynced", "sourceQuiesced",
    ]);
    expect(client.calls.filter((call) => call.startsWith("unmount:"))).toEqual([]);
    expect(events).not.toContain("assignment:gw-blue:serving");
  });

  it("replays an ambiguous cutover commit instead of aborting the canonical target", async () => {
    const { deps, ctx, client, persisted } = mkDeps({ durable: true });
    const commitV2Cutover = deps.commitV2Cutover as ReturnType<typeof vi.fn>;
    commitV2Cutover.mockRejectedValueOnce(
      Object.assign(new Error("cutover response unavailable"), { retryable: true }),
    );
    const handler = createMigrateUserHandler(deps);

    const first = await handler(mkOp({}), ctx);

    expect(first).toMatchObject({ success: false, rolledBack: false });
    expect(first.error).toMatch(/retry pending: status 503/u);
    expect(persisted.at(-1)?.phase).toBe("targetVerified");
    expect(client.calls.filter((call) => call.startsWith("unmount:"))).toEqual([]);

    const replay = await handler(mkOp({
      userMigrationV2: persisted.at(-1),
    }), ctx);

    expect(replay).toMatchObject({ success: true, rolledBack: false });
    expect(commitV2Cutover).toHaveBeenCalledTimes(2);
    expect(client.calls.filter((call) => call.startsWith("unmount:"))).toEqual([
      "unmount:gw-blue",
    ]);
  });

  it("requires forward recovery after a terminal target verification failure", async () => {
    const client = happyClient();
    (client.verifyTarget as ReturnType<typeof vi.fn>).mockRejectedValue(
      Object.assign(new Error("target verify failed"), { status: 409 }),
    );
    const { deps, ctx, client: c, events, persisted } = mkDeps({ durable: true, client });
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({}), ctx);

    expect(result).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("status 503") });
    expect(persisted.map((state) => state.phase)).toEqual([
      "initialized", "keysSynced", "preSynced", "sourceQuiesced", "finalSynced",
    ]);
    expect(c.calls.filter((call) => call.startsWith("unmount:"))).toEqual([]);
    expect(events).not.toContain("assignment:gw-blue:serving");
  });

  it("replays a completed durable migration idempotently and refuses changed input", async () => {
    const { deps, ctx } = mkDeps({ durable: true });
    const handler = createMigrateUserHandler(deps);
    const state = {
      phase: "complete" as const,
      operationId: "op-1",
      migrationId: "mig-op-1",
      uid: "uid-alice",
      slug: "alice",
      sourceGatewayId: "gw-blue",
      sourceRelease: 1,
      sourceEpoch: 4,
      sourceAssignmentMode: "assigned" as const,
      sourceRootFence: gatewayRootFence("gw-blue"),
      targetGatewayId: "gw-green",
      targetRelease: 2,
      targetRootFence: gatewayRootFence("gw-green", 2),
    };

    await expect(handler(mkOp({ userMigrationV2: state }), ctx)).resolves.toMatchObject({
      success: true,
      rolledBack: false,
    });
    await expect(handler(mkOp({
      userMigrationV2: state,
      input: { uid: "uid-alice", toGatewayId: "gw-other" },
    }), ctx)).resolves.toMatchObject({
      success: false,
      error: expect.stringMatching(/input changed/u),
    });
  });

  it("turns a cancellation request into a durable abort once transfer started", async () => {
    const { deps, client, events } = mkDeps({ durable: true });
    const persisted: Array<NonNullable<Operation["userMigrationV2"]>> = [];
    let cancelRequested = false;
    const ctx: OperationContext = {
      persistSchedulerHandoff: vi.fn(async () => undefined),
    reportStep: vi.fn(async () => undefined),
      persistUserMigrationV2: vi.fn(async (state) => {
        persisted.push(state);
        if (state.phase === "keysSynced") cancelRequested = true;
      }),
      cancellationRequested: vi.fn(async () => cancelRequested),
    } as unknown as OperationContext;
    const handler = createMigrateUserHandler(deps);

    const result = await handler(mkOp({}), ctx);

    expect(result).toMatchObject({ success: false, rolledBack: true });
    expect(result.error).toMatch(/superseded/u);
    expect(deps.reportMigrationProgress).toHaveBeenCalledWith("gw-green", expect.objectContaining({ phase: "keysSynced", status: "skipped" }));
    expect(deps.reportMigrationProgress).toHaveBeenCalledWith("gw-green", expect.objectContaining({ phase: "abortIntent", status: "running" }));
    expect(persisted.map((state) => state.phase)).toContain("abortIntent");
    expect(client.calls.filter((call) => call.startsWith("unmount:"))).toEqual(["unmount:gw-green"]);
    expect(events).toContain("assignment:gw-blue:serving");
  });
});

describe("scheduler handoff recovery", () => {
  const schedulerHandoff = { scheduleTransfer: true as const, migrationId: "mig-op-1:scheduler:1", fromGatewayId: "gw-blue", toGatewayId: "gw-green", uid: "uid-alice", slug: "alice" };

  it.each([true, false, undefined])("retries a retargeted return only after its old scheduler handoff is released (%s)", async (released) => {
    const h = mkDeps();
    const previous = { ...schedulerHandoff, toGatewayId: "shared-retired" };
    vi.mocked(h.deps.resolveGatewayUrl).mockImplementation(async (gatewayId) => {
      if (gatewayId === previous.toGatewayId) throw new Error(`gateway not registered in glmGateways: ${gatewayId}`);
      return `http://${gatewayId}.svc:3003`;
    });

    const result = await createMigrateUserHandler(h.deps)(mkOp({
      schedulerHandoff: previous,
      schedulerHandoffReleased: released,
      attempts: 2,
      input: { uid: "uid-alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", source: "builder-activation-lease" },
    }), h.ctx);

    if (released === true) {
      expect(result).toMatchObject({ success: true });
      expect(h.deps.resolveGatewayUrl).not.toHaveBeenCalledWith(previous.toGatewayId);
      expect(h.ctx.persistSchedulerHandoff).toHaveBeenCalledWith({ ...schedulerHandoff, migrationId: "mig-op-1:scheduler:3:claim:4000" });
      expect(h.deps.commitCutover).toHaveBeenCalledWith(expect.objectContaining({ toGatewayId: "gw-green" }));
    } else {
      expect(result).toMatchObject({ success: false, error: `gateway not registered in glmGateways: ${previous.toGatewayId}` });
      expect(h.ctx.persistSchedulerHandoff).not.toHaveBeenCalled();
      expect(h.client.quiesce).not.toHaveBeenCalled();
      expect(h.deps.commitCutover).not.toHaveBeenCalled();
    }
  });

  it("requires a current operation claim before creating scheduler custody", async () => {
    const h = mkDeps();
    await expect(createMigrateUserHandler(h.deps)(mkOp({ startedAt: null }), h.ctx))
      .rejects.toThrow("migration requires a current claim timestamp");
    expect(h.ctx.persistSchedulerHandoff).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.client.scheduler).not.toHaveBeenCalled();
  });

  it("persists its scheduler attempt before snapshotting the source's schedules", async () => {
    const h = mkDeps();
    const schedules = vi.mocked(h.client.schedules).getMockImplementation()!;
    vi.mocked(h.client.schedules).mockImplementation(async (request) => {
      expect(h.ctx.persistSchedulerHandoff).toHaveBeenCalledWith({ ...schedulerHandoff, migrationId: "mig-op-1:scheduler:1:claim:4000" });
      return schedules(request);
    });
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });
    expect(h.client.schedules).toHaveBeenCalledTimes(3);
  });

  it("recovers committed cutover by restoring the persisted schedules instead of copying state again", async () => {
    const h = mkDeps({ sourceGatewayId: "gw-green" });
    h.transfers.set("uid-alice/mig-op-1", PENDING_SCHEDULES);
    expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff, attempts: 1 }), h.ctx)).toMatchObject({ success: true });
    expect(h.client.calls).toEqual(["schedules:gw-green:restore", "unmount:gw-blue"]);
    expect(h.client.scheduler).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
    expect(h.client.resume).not.toHaveBeenCalled();
  });

  it.each([false, true])("finishes an old native user handoff without blocking activation (stage fails=%s)", async fails => {
    const h = mkDeps({ sourceGatewayId: "gw-green" });
    const legacy = { ...schedulerHandoff, scheduleTransfer: undefined, stageAfterCutover: true as const };
    if (fails) {
      const scheduler = vi.mocked(h.client.scheduler).getMockImplementation()!;
      vi.mocked(h.client.scheduler).mockImplementation(async request => {
        if (request.phase === "stage") throw new Error("target job already exists");
        return scheduler(request);
      });
    }
    expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: legacy, attempts: 1 }), h.ctx))
      .toMatchObject({ success: true, rolledBack: false });
    expect(h.client.schedules).not.toHaveBeenCalled();
    expect(h.client.scheduler).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "gw-blue", phase: "export" }));
    if (!fails) expect(h.client.scheduler).toHaveBeenLastCalledWith(expect.objectContaining({ gatewayId: "gw-green", phase: "activate" }));
    else expect(h.deps.log).toHaveBeenCalledWith(expect.stringContaining("legacy schedule transfer failed"));
    expect(h.client.unmount).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "gw-blue" }));
  });

  it("resumes a previously committed Shared-to-Builder move without a heartbeat or config flush", async () => {
    const h = mkDeps({ sourceGatewayId: "gw-green" });
    const fromShared = { ...schedulerHandoff, scheduleTransfer: undefined, stageAfterCutover: true as const, fromGatewayId: "shared-blue" };

    expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: fromShared, attempts: 1 }), h.ctx))
      .toMatchObject({ success: true, rolledBack: false });

    expect(h.client.resume).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "gw-green", role: "target" }));
    expect(h.client.flushGateway).not.toHaveBeenCalled();
    expect(h.client.unmount).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "shared-blue" }));
  });

  it("leaves postcutover recovery pending if the attempt loses its claim during Builder resume", async () => {
    const h = mkDeps({ sourceGatewayId: "gw-green" });
    const fromShared = { ...schedulerHandoff, scheduleTransfer: undefined, stageAfterCutover: true as const, fromGatewayId: "shared-blue" };
    vi.mocked(h.client.resume).mockImplementation(async () => {
      vi.mocked(h.ctx.assertActiveClaim!).mockRejectedValue(new Error("operation op-1 claim lost"));
    });

    expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: fromShared, attempts: 1 }), h.ctx)).toMatchObject({
      success: false, rolledBack: false,
      error: expect.stringContaining("destination recovery pending: status 503: operation op-1 claim lost"),
    });
    expect(h.client.flushGateway).not.toHaveBeenCalled();
    expect(h.client.unmount).not.toHaveBeenCalled();
  });

  it("completes committed cutover when the schedule restore fails", async () => {
    const h = mkDeps({ sourceGatewayId: "gw-green" });
    h.transfers.set("uid-alice/mig-op-1", PENDING_SCHEDULES);
    vi.mocked(h.client.schedules).mockRejectedValue(new Error("timeout"));
    expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff }), h.ctx)).toMatchObject({ success: true, rolledBack: false });
    expect(h.client.schedules).toHaveBeenCalledTimes(1);
    expect(h.client.unmount).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "gw-blue" }));
  });

  it("completes a cut-over handoff whose source unmount is refused on held agent files, leaving source cleanup to eviction", async () => {
    const h = mkDeps({ sourceGatewayId: "gw-green" });
    const heldOpen = "/unmount/gw-blue: 500 {\"error\":\"unmount failed\",\"message\":\"agent database files are still held open: /home/node/.openclaw/agents/octogee-alice-coach/openclaw-agent.sqlite\"}";
    vi.mocked(h.client.unmount).mockRejectedValue(new Error(heldOpen));

    expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff, attempts: 6 }), h.ctx)).toMatchObject({ success: true, rolledBack: false });
    expect(h.client.scheduler).not.toHaveBeenCalled();
    expect(h.client.unmount).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "gw-blue", slug: "alice" }));
    expect(h.deps.log).toHaveBeenCalledWith(expect.stringMatching(/unmount-source cleanup failed after durable cutover.*alice.*held open.*target remains serving op=op-1$/u));
  });

  it("closes a failed scheduler attempt before reusing the user on a new attempt", async () => {
    const h = mkDeps();
    expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff, attempts: 1 }), h.ctx)).toMatchObject({ success: true });
    expect(vi.mocked(h.client.scheduler).mock.calls.map(([request]) => [request.gatewayId, request.phase, request.migrationId])).toEqual([
      ["gw-green", "abort", schedulerHandoff.migrationId], ["gw-blue", "resume", schedulerHandoff.migrationId],
    ]);
    expect(h.client.calls.filter((call) => call.startsWith("schedules:"))).toEqual(["schedules:gw-blue:snapshot", "schedules:gw-blue:remove", "schedules:gw-green:restore"]);
    expect(h.ctx.persistSchedulerHandoff).toHaveBeenCalledWith(expect.objectContaining({ migrationId: "mig-op-1:scheduler:2:claim:4000" }));
  });

  it("finishes handoff cleanup for a migration whose serial lock was already released", async () => {
    const h = mkDeps({ sourceGatewayId: "gw-green" });
    expect(await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff, attempts: 1, cutoverCommittedAt: 4_000 }), h.ctx)).toMatchObject({ success: true });
    expect(h.client.scheduler).not.toHaveBeenCalled();
    expect(h.client.unmount).toHaveBeenCalledTimes(1);
  });

  it("cannot start scheduling handoff when its durable identity cannot be saved", async () => {
    const h = mkDeps();
    vi.mocked(h.ctx.persistSchedulerHandoff!).mockRejectedValue(new Error("journal unavailable"));
    await expect(createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).rejects.toThrow("journal unavailable");
    expect(h.client.schedules).not.toHaveBeenCalled();
  });
});

describe("migrate-customer — preempted VMs", () => {
  const rsyncReset = "push-rsync-state: 500 rsync code=12 errno=104 Connection reset";

  function finalTransferFails(): MigrationClient & { calls: string[] } {
    const client = happyClient();
    const transfer = vi.mocked(client.transferState);
    const happy = transfer.getMockImplementation()!;
    transfer.mockImplementation(async (request) => {
      if (request.mode === "final") throw Object.assign(new Error(rsyncReset), { status: 500 });
      return happy(request);
    });
    return client;
  }

  const activation = () => mkOp({
    id: "builder-activate-gw-green-g1",
    startedAt: 7_000,
    firstStartedAt: 6_000,
    input: { uid: "uid-alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", source: "builder-activation-lease" },
  });

  it("retains the source fence and blames the target VM Compute preempted since the migration first started", async () => {
    const h = mkDeps({ durable: true, client: finalTransferFails() });
    (h.deps.findPreemptedVm as ReturnType<typeof vi.fn>).mockImplementation(async (gatewayId: string) =>
      gatewayId === "gw-green" ? "octogee-pool-44847785" : null);

    const result = await createMigrateUserHandler(h.deps)(activation(), h.ctx);

    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(result.error).toContain(`target computer octogee-pool-44847785 was preempted:`);
    expect(result.error).toContain(rsyncReset);
    expect(h.persisted.at(-1)?.phase).toBe("sourceQuiesced");
    expect(h.events).not.toContain("assignment:gw-blue:serving");
    expect(h.deps.findPreemptedVm).toHaveBeenCalledWith("gw-green", 6_000);
  });

  it("blames the source VM when the user's own VM was preempted mid-return", async () => {
    const h = mkDeps({ durable: true, client: finalTransferFails() });
    (h.deps.findPreemptedVm as ReturnType<typeof vi.fn>).mockImplementation(async (gatewayId: string) =>
      gatewayId === "gw-blue" ? "octogee-computer-prod-uida" : null);

    const result = await createMigrateUserHandler(h.deps)(activation(), h.ctx);

    expect(result.error).toContain(`source computer octogee-computer-prod-uida was preempted:`);
    expect(result.error).toContain(rsyncReset);
  });

  it("leaves the failure as it was when neither VM was preempted, and never asks on success", async () => {
    const failed = mkDeps({ durable: true, client: finalTransferFails() });
    const result = await createMigrateUserHandler(failed.deps)(activation(), failed.ctx);
    expect(result.error).toContain(rsyncReset);
    expect(failed.deps.findPreemptedVm).toHaveBeenCalledTimes(2);

    const succeeded = mkDeps({ durable: true });
    await createMigrateUserHandler(succeeded.deps)(activation(), succeeded.ctx);
    expect(succeeded.deps.findPreemptedVm).not.toHaveBeenCalled();
  });

  it("keeps the original failure and logs when Compute cannot say whether a VM was preempted", async () => {
    const h = mkDeps({ durable: true, client: finalTransferFails() });
    (h.deps.findPreemptedVm as ReturnType<typeof vi.fn>).mockRejectedValue(new Error("http 403"));

    const result = await createMigrateUserHandler(h.deps)(activation(), h.ctx);

    expect(result.error).toContain(rsyncReset);
    expect(h.deps.log).toHaveBeenCalledWith(expect.stringMatching(/could not check whether gw-green's VM was preempted: http 403 op=builder-activate-gw-green-g1$/u));
  });
});


describe("retained source cancellation", () => {
  it("does not resume or advance a saved migration from a stale claim", async () => {
    const h=mkDeps({durable:true,sourceGatewayId:"shared-one"});
    h.ctx.assertActiveClaim=vi.fn(async()=>{throw new Error("operation claim changed");});
    h.deps.observeSourceTransfer=vi.fn(async()=>undefined);
    const state={phase:"sourceQuiesced",operationId:"op-1",migrationId:"mig-op-1",uid:"uid-alice",slug:"alice",sourceGatewayId:"shared-one",sourceRelease:1,sourceEpoch:4,sourceAssignmentMode:"assigned",sourceRootFence:gatewayRootFence("shared-one"),targetGatewayId:"gw-green",targetRelease:2,targetRootFence:gatewayRootFence("gw-green",2)} as NonNullable<Operation["userMigrationV2"]>;
    await expect(createMigrateUserHandler(h.deps)(mkOp({input:{uid:"uid-alice",fromGatewayId:"shared-one",toGatewayId:"gw-green",sourceTransferMode:"retained-pod"},userMigrationV2:state}),h.ctx)).rejects.toThrow("operation claim changed");
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.persisted).toEqual([]);
  });
  it("keeps source quiescent and skips abort when cancellation races an unobserved helper", async () => {
    const h=mkDeps({durable:true,sourceGatewayId:"shared-one"});
    h.ctx.assertActiveClaim=vi.fn(async()=>{});
    h.deps.observeSourceTransfer=vi.fn(async()=>({status:"reserved"} as NonNullable<Operation["sourceTransferExecution"]>));
    h.ctx.cancellationRequested=vi.fn(async()=>true);
    const state={phase:"sourceQuiesced",operationId:"op-1",migrationId:"mig-op-1",uid:"uid-alice",slug:"alice",sourceGatewayId:"shared-one",sourceRelease:1,sourceEpoch:4,sourceAssignmentMode:"assigned",sourceRootFence:gatewayRootFence("shared-one"),targetGatewayId:"gw-green",targetRelease:2,targetRootFence:gatewayRootFence("gw-green",2)} as NonNullable<Operation["userMigrationV2"]>;
    const result=await createMigrateUserHandler(h.deps)(mkOp({input:{uid:"uid-alice",fromGatewayId:"shared-one",toGatewayId:"gw-green",sourceTransferMode:"retained-pod"},userMigrationV2:state}),h.ctx);
    expect(result).toMatchObject({success:false,rolledBack:false,error:expect.stringContaining("observation pending")});
    expect(h.client.resume).not.toHaveBeenCalled();expect(h.client.unmount).not.toHaveBeenCalled();expect(h.deps.setAssignmentState).not.toHaveBeenCalled();
    expect(h.persisted).toEqual([]);
  });
});

describe("waiting for active user work", () => {
  it.each(["wait-for-active-work", "quiesce-source"])("keeps the isolated target held when reclaiming an activation deferred at %s", async step => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const target = "alice-s-12345678";
    const first = mkOp({
      id: `builder-activate-${target}-g1`,
      input: { uid: "uid-alice", userSlug: "alice", fromGatewayId: "shared-blue", toGatewayId: target, source: "builder-activation-lease" },
    });
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "isolated" });
    const quiesce = vi.mocked(h.client.quiesce);
    if (step === "quiesce-source") {
      quiesce.mockImplementationOnce(quiesce.getMockImplementation()!);
    }
    quiesce.mockRejectedValueOnce(new MigrationDrainPendingError("coach still active"));
    const released = new Set<string>();
    const unmount = h.client.unmount;
    h.client.unmount = vi.fn(async request => {
      if (request.gatewayId === target) released.add(request.migrationId);
      return unmount(request);
    });
    const transfer = h.client.transferState;
    h.client.transferState = vi.fn(async request => {
      if (request.mode === "pre" && released.has(request.migrationId)) {
        throw new Error("surge OpenClaw process gate target migration already released");
      }
      return transfer(request);
    });

    const handler = createMigrateUserHandler(h.deps);
    const waiting = await handler(first, h.ctx);
    expect(waiting).toMatchObject({ waitingForUserIdle: true });
    expect(h.steps.at(-1)).toMatchObject({ name: step, status: "skipped" });
    const update = buildOperationCompletionUpdate({ op: first, result: waiting, steps: [...h.steps], now: 5_000 });
    const previous = vi.mocked(h.ctx.persistSchedulerHandoff!).mock.calls.at(-1)![0];
    const next = { ...first, ...update, status: "running", startedAt: 6_000,
      schedulerHandoff: previous, schedulerHandoffReleased: false } as Operation;

    expect(await handler(next, h.ctx)).toMatchObject({ success: true });
    expect(released.size).toBe(0);
    expect(h.deps.commitCutover).toHaveBeenCalledOnce();
  });

  it("completes on the next claim after an idle deferral without consuming a failure attempt or snapshotting early", async () => {
    const h = mkDeps();
    vi.mocked(h.client.quiesce)
      .mockResolvedValueOnce({ migrationId: "mig-op-1", slug: "alice", drained: true, runningCount: 0 })
      .mockRejectedValueOnce(new MigrationDrainPendingError("coach still active"));
    const handler = createMigrateUserHandler(h.deps);
    const first = mkOp({ status: "running", startedAt: 4_000, attempts: 1 });
    const waiting = await handler(first, h.ctx);
    expect(waiting).toMatchObject({ waitingForUserIdle: true });
    expect(h.client.schedules).not.toHaveBeenCalled();
    const update = buildOperationCompletionUpdate({ op: first, result: waiting, steps: h.steps, now: 5_000 });
    expect(update).not.toHaveProperty("attempts");
    const previous = vi.mocked(h.ctx.persistSchedulerHandoff!).mock.calls.at(-1)![0];
    const next = { ...first, ...update, status: "running", startedAt: 6_000,
      schedulerHandoff: previous, schedulerHandoffReleased: false } as Operation;
    const result = await handler(next, h.ctx);
    expect(result.error).toBeUndefined();
    expect(result).toMatchObject({ success: true });
    expect(h.client.calls.filter((call) => call.startsWith("schedules:"))).toEqual(["schedules:gw-blue:snapshot", "schedules:gw-blue:remove", "schedules:gw-green:restore"]);
  });

  it.each([false, true])("keeps prepared targets and resumes source ingress without failing migration (durable=%s)", async (durable) => {
    const h = mkDeps({ durable });
    vi.mocked(h.client.quiesce).mockRejectedValue(new MigrationDrainPendingError("coach still active"));
    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
    expect(result).toMatchObject({ success: false, waitingForUserIdle: true, rolledBack: false });
    expect(h.client.unmount).not.toHaveBeenCalled();
    expect(h.client.resume).toHaveBeenCalled();
    expect(h.deps.setAssignmentState).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
    expect(h.deps.commitV2Cutover).not.toHaveBeenCalled();
    if (durable) expect(h.persisted.at(-1)?.phase).toBe("preSynced");
  });
  it("defers native VM return before checkpointing or fencing an active voice call", async () => {
    const h = mkDeps();
    const native = mockNativeReturn();
    h.deps.prepareNativeVmReturn = vi.fn(async () => native);
    vi.mocked(h.client.quiesce).mockRejectedValue(new MigrationDrainPendingError("voice call active"));
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ waitingForUserIdle: true, rolledBack: false });
    expect(native.requestCheckpoint).not.toHaveBeenCalled();
    expect(h.deps.setAssignmentState).not.toHaveBeenCalled();
    expect(h.client.resume).toHaveBeenCalled();
    expect(h.client.unmount).not.toHaveBeenCalled();
  });
});

it("migrates without reading version metadata or a release artifact for a fixed strategy", async () => {
  const h = mkDeps();
  Object.assign(h.deps, {
    readGatewayOpenclawVersion: vi.fn(async () => { throw new Error("version unavailable"); }),
    readGatewayReleaseArtifact: vi.fn(async () => { throw new Error("artifact unavailable"); }),
  });
  const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
  expect(result.success).toBe(true);
  expect(h.client.quiesce).toHaveBeenCalled();
});

describe("legacy migration forward recovery", () => {
  it.each(["released", "observed-release", "held", "committed", "source-moved", "other-target", "other-rpc"] as const)("settles a forward-only user activation only after its target released before cutover: %s", async scenario => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const target = "alice-s-12345678", id = `builder-activate-${target}-g1`;
    const op = mkOp({ id, attempts: 1,
      input: { uid: "uid-alice", userSlug: "alice", fromGatewayId: "shared-blue", toGatewayId: target, source: "builder-activation-lease" },
      schedulerHandoff: { migrationId: `mig-${id}:scheduler:1:claim:1000`, uid: "uid-alice", slug: "alice",
        fromGatewayId: "shared-blue", toGatewayId: target, stageAfterCutover: true,
        forwardRecovery: { schemaVersion: 1, phase: "source-flushed", sourceEpoch: 4 } },
    });
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "isolated" });
    let saved: Operation["schedulerHandoff"];
    vi.mocked(h.ctx.persistSchedulerHandoff!).mockImplementation(async state => { saved = structuredClone(state); });
    const transfer = h.client.transferState;
    h.client.transferState = vi.fn(async request => {
      if (request.mode !== "final") return transfer(request);
      if (scenario === "committed") op.cutoverCommittedAt = 4_500;
      if (scenario === "source-moved") vi.mocked(h.deps.readUser).mockResolvedValue({ slug: "alice", currentGatewayId: "shared-other" });
      if (scenario === "observed-release") throw new Error(`target import already released for migration mig-${id} on ${target}`);
      const path = scenario === "other-rpc" ? "finish-rsync-import" : "prepare-rsync-import";
      const body = { error: "prepare-rsync-import failed", message: scenario === "held"
        ? "surge OpenClaw process gate is held for migration other" : "surge OpenClaw process gate target migration already released" };
      throw new Error(`/${path}/${scenario === "other-target" ? "other" : target}: 500 ${JSON.stringify(body)}`);
    });
    const handler = createMigrateUserHandler(h.deps);
    const result = await handler(op, h.ctx);
    expect(result).toMatchObject({ success: false, rolledBack: false });
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
    const released = scenario === "released" || scenario === "observed-release";
    expect(classifyOperationFailure(result.error)).toBe(released || scenario === "source-moved" ? "terminal" : "transient");
    if (!released) return;
    expect(buildOperationCompletionUpdate({ op, result, steps: h.steps, now: 5_000 })).toMatchObject({ status: "failed" });
    expect(saved?.forwardRecovery).toMatchObject({ targetReleased: true });
    const transferCount = vi.mocked(h.client.transferState).mock.calls.length;
    expect(await handler({ ...op, schedulerHandoff: saved!, attempts: 50, startedAt: 5_500 }, h.ctx))
      .toMatchObject({ success: false, rolledBack: false, error: result.error });
    expect(h.client.transferState).toHaveBeenCalledTimes(transferCount);
    const recovery = mkOp({ ...op, startedAt: 6_000, attempts: 2, steps: [],
      input: { ...op.input, recoverSourceOnly: true },
      schedulerHandoff: { ...saved!, sourceRecovery: { migrationId: saved!.migrationId, sourceEpoch: 4, steps: h.steps } },
    });
    const order: string[] = [];
    h.deps.prepareMigrationAgentStores = vi.fn(async gatewayId => { order.push(`stores:${gatewayId}`); });
    h.client.scheduler = vi.fn(async ({ migrationId, phase }) => {
      order.push(`scheduler:${phase}`);
      return { operationId: migrationId, phase, agentIds: [], drained: true };
    });
    const resume = h.client.resume;
    h.client.resume = vi.fn(async request => { order.push("resume"); return resume(request); });
    expect(await handler(recovery, h.ctx)).toMatchObject({ success: false, rolledBack: true });
    expect(order).toEqual([`stores:${target}`, "stores:shared-blue", "scheduler:resume", "resume"]);
    expect(h.deps.completeMigrationRecovery).toHaveBeenCalledOnce();
    expect(vi.mocked(h.client.transferState).mock.calls.filter(([request]) => request.mode === "final")).toHaveLength(1);
  });

  it.each(["held", "committed", "epoch-changed", "cleanup-failed"] as const)("keeps the source fenced when released-target recovery is unsafe: %s", async scenario => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const target = "alice-s-12345678", id = `builder-activate-${target}-g1`;
    const migrationId = `mig-${id}:scheduler:1:claim:1000`;
    const op = mkOp({ id, attempts: 2, startedAt: 6_000,
      input: { uid: "uid-alice", userSlug: "alice", source: "builder-activation-lease", fromGatewayId: "shared-blue", toGatewayId: target, recoverSourceOnly: true },
      schedulerHandoff: { migrationId, uid: "uid-alice", slug: "alice", fromGatewayId: "shared-blue", toGatewayId: target, stageAfterCutover: true,
        forwardRecovery: { schemaVersion: 1, phase: "source-flushed", sourceEpoch: 4, ...(scenario === "held" ? {} : { targetReleased: true }) },
        sourceRecovery: { migrationId, sourceEpoch: scenario === "epoch-changed" ? 5 : 4, steps: [{ name: "final-sync-state", status: "failed" }] } },
    });
    if (scenario === "committed") op.cutoverCommittedAt = 5_000;
    if (scenario === "cleanup-failed") vi.mocked(h.client.unmount).mockRejectedValue(new Error("target cleanup failed"));
    expect(await createMigrateUserHandler(h.deps)(op, h.ctx)).toMatchObject({ success: false, rolledBack: false });
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.client.scheduler).not.toHaveBeenCalled();
    expect(h.deps.completeMigrationRecovery).not.toHaveBeenCalled();
    expect(h.deps.prepareMigrationAgentStores).not.toHaveBeenCalledWith("shared-blue", expect.anything(), expect.anything());
    if (scenario !== "cleanup-failed") expect(h.deps.prepareIsolatedRecoveryTarget).not.toHaveBeenCalled();
  });

  it("keeps a fenced forward recovery retryable while its target is draining", async () => {
    const h = mkDeps();
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: false, reason: "revision-not-ready" });
    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: {
      migrationId: "mig-op-1:scheduler:1:claim:4000", uid: "uid-alice", slug: "alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green",
      forwardRecovery: { schemaVersion: 1, phase: "source-flushed", sourceEpoch: 4 },
    } }), h.ctx);
    expect(result).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("status 503") });
  });

  it("restarts a lost final import response with the original scheduler ID and never reopens the old Native writer", async () => {
    const h = mkDeps();
    let saved: Operation["schedulerHandoff"];
    vi.mocked(h.ctx.persistSchedulerHandoff!).mockImplementation(async state => { saved = structuredClone(state); });
    const original = h.client.transferState;
    let upgradeAttempted = false;
    h.client.transferState = vi.fn(async request => {
      if (request.mode === "final" && !upgradeAttempted) {
        upgradeAttempted = true;
        expect(saved?.forwardRecovery).toMatchObject({ schemaVersion: 1, phase: "source-flushed", sourceEpoch: 4 });
        throw new MigrationTransportError("Native Doctor upgraded agent schema; response lost");
      }
      return original(request);
    });
    const handler = createMigrateUserHandler(h.deps);
    expect(await handler(mkOp({}), h.ctx)).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("status 503") });
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.client.unmount).not.toHaveBeenCalled();
    const schedulerId = saved!.migrationId;
    vi.mocked(h.client.transferState).mockClear();
    vi.mocked(h.client.quiesce).mockClear();
    vi.mocked(h.client.scheduler).mockClear();
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 3, epoch: 4, assignmentMode: "assigned" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 4, gatewayClass: "shared" });
    const result = await handler(mkOp({ schedulerHandoff: saved!, attempts: 1, startedAt: 6000, cancellationRequestedAt: 5500 }), h.ctx);
    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(vi.mocked(h.client.transferState).mock.calls.map(([request]) => request.mode)).toEqual(["keys", "final"]);
    expect(vi.mocked(h.client.scheduler).mock.calls.every(([request]) => request.migrationId === schedulerId)).toBe(true);
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.client.unmount).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ gatewayId: "gw-blue" }));
    expect(h.ctx.assertActiveClaim).toHaveBeenCalledWith(true);
  });

  it("keeps an in-flight old-protocol move on its scheduler handoff and finishes it before unmounting the source", async () => {
    const h = mkDeps();
    const persisted: Array<Operation["schedulerHandoff"]> = [];
    vi.mocked(h.ctx.persistSchedulerHandoff!).mockImplementation(async state => { persisted.push(structuredClone(state)); });
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 3, epoch: 4, assignmentMode: "assigned" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 4, gatewayClass: "shared" });
    const legacy = { migrationId: "mig-op-1:scheduler:1:claim:4000", uid: "uid-alice", slug: "alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green",
      forwardRecovery: { schemaVersion: 1 as const, phase: "source-flushed" as const, sourceEpoch: 4 } };

    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: legacy, attempts: 1 }), h.ctx);

    expect(result).toMatchObject({ success: true, rolledBack: false });
    expect(persisted.length).toBeGreaterThan(0);
    expect(persisted.every(state => state?.scheduleTransfer === undefined)).toBe(true);
    expect(h.client.schedules).not.toHaveBeenCalled();
    const scheduler = vi.mocked(h.client.scheduler).mock;
    expect(scheduler.calls.map(([request]) => `${request.phase}:${request.gatewayId}:${request.migrationId}`))
      .toEqual(["retire:gw-blue:mig-op-1:scheduler:1:claim:4000", "activate:gw-green:mig-op-1:scheduler:1:claim:4000"]);
    expect(scheduler.invocationCallOrder[1]).toBeLessThan(vi.mocked(h.client.unmount).mock.invocationCallOrder[0]!);
  });

  it.each(["sourceEpoch", "schemaVersion"] as const)("withholds cleanup and transfer when the durable %s fence changed", async field => {
    const h = mkDeps();
    const checkpoint = { schemaVersion: 1, phase: "source-flushed", sourceEpoch: 4, [field]: 9 };
    const op = mkOp({ schedulerHandoff: { migrationId: "mig-op-1:scheduler:1:claim:4000", uid: "uid-alice", slug: "alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", forwardRecovery: checkpoint } as NonNullable<Operation["schedulerHandoff"]> });
    expect(await createMigrateUserHandler(h.deps)(op, h.ctx)).toMatchObject({ success: false, rolledBack: false });
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(h.client.unmount).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
  });
});

it.each(["final-transfer", "checkpoint-claim"])("keeps Native writers held across %s failure and replays the same durable handoff", async failureAt => {
  const h = mkDeps();
  const native = mockNativeReturn();
  h.deps.prepareNativeVmReturn = vi.fn(async () => native);
  let saved: Operation["schedulerHandoff"];
  vi.mocked(h.ctx.persistSchedulerHandoff!).mockImplementation(async state => { saved = structuredClone(state); });
  const transfer = h.client.transferState;
  let failed = false;
  h.client.transferState = vi.fn(async request => {
    if (failureAt === "final-transfer" && request.mode === "final" && !failed) {
      failed = true;
      expect(saved?.forwardRecovery?.schemaVersion).toBe(1);
      throw new MigrationTransportError("upgrade completed; final transfer response lost");
    }
    return transfer(request);
  });
  if (failureAt === "checkpoint-claim") native.requestCheckpoint.mockRejectedValueOnce(new Error("checkpoint claim response lost"));
  const handler = createMigrateUserHandler(h.deps);
  expect(await handler(mkOp({}), h.ctx)).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("status 503") });
  expect(native.release).not.toHaveBeenCalled();
  expect(h.client.resume).not.toHaveBeenCalled();
  expect(h.client.unmount).not.toHaveBeenCalled();
  const originalSchedulerId = saved!.migrationId;
  vi.mocked(h.client.quiesce).mockClear();
  vi.mocked(h.client.transferState).mockClear();
  vi.mocked(h.client.scheduler).mockClear();
  expect(await handler(mkOp({ schedulerHandoff: saved!, attempts: 1, startedAt: 6000 }), h.ctx)).toMatchObject({ success: true, rolledBack: false });
  expect(h.client.quiesce).not.toHaveBeenCalled();
  expect(vi.mocked(h.client.transferState).mock.calls.map(([request]) => request.mode)).toEqual(["keys", "final"]);
  expect(vi.mocked(h.client.scheduler).mock.calls.every(([request]) => request.migrationId === originalSchedulerId)).toBe(true);
  expect(native.release).not.toHaveBeenCalled();
  expect(h.client.resume).not.toHaveBeenCalled();
});


describe("source-owned user activation", () => {
  function activation() {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "isolated" });
    const operation = mkOp({ id: "builder-activate-gw-green-g1", input: { uid: "uid-alice", userSlug: "alice", fromGatewayId: "shared-blue", toGatewayId: "gw-green", source: "builder-activation-lease" } });
    return { ...h, operation };
  }

  it("cleans the target and restores Shared after a failed final import without a forward-only checkpoint", async () => {
    const h = activation();
    h.deps.clearMigrationPreparation = vi.fn(async () => undefined);
    const transfer = vi.mocked(h.client.transferState).getMockImplementation()!;
    vi.mocked(h.client.transferState).mockImplementation(async request => {
      if (request.mode === "final") throw new Error("native agent creation failed");
      return transfer(request);
    });
    const result = await createMigrateUserHandler(h.deps)(h.operation, h.ctx);
    expect(result).toMatchObject({ success: false, rolledBack: true, error: "native agent creation failed" });
    expect(h.deps.completeMigrationRecovery).toHaveBeenCalledWith({
      uid: "uid-alice", sourceGatewayId: "shared-blue", operationId: h.operation.id,
      sourceEpoch: 4, claimStartedAt: 4_000,
    });
    expect(h.deps.clearMigrationPreparation).not.toHaveBeenCalled();
    expect(h.client.unmount).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "gw-green" }));
    expect(h.client.resume).toHaveBeenCalledWith(expect.objectContaining({ gatewayId: "shared-blue" }));
    expect(h.deps.setAssignmentState).toHaveBeenLastCalledWith(expect.objectContaining({ gatewayId: "shared-blue", state: "serving" }));
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
    expect(buildOperationCompletionUpdate({ op: h.operation, result: { ...result, error: "status 503: native agent creation failed" }, steps: h.steps, now: 5_000 })).toMatchObject({ status: "failed", rolledBack: true });
    expect(vi.mocked(h.client.transferState).mock.calls.find(([request]) => request.mode === "final")?.[0].preserveSource).toBe(true);
    expect(vi.mocked(h.ctx.persistSchedulerHandoff!).mock.calls.every(([state]) => !state.forwardRecovery)).toBe(true);
  });

  it("hands the stores back to the shared source gateway before it resumes after a failed final export", async () => {
    const h = activation();
    const order: string[] = [];
    const transfer = vi.mocked(h.client.transferState).getMockImplementation()!;
    vi.mocked(h.client.transferState).mockImplementation(async request => {
      if (request.mode === "final") throw new Error("/push-rsync-state/shared-blue: 500 Timed out waiting for an OpenClaw runtime update");
      return transfer(request);
    });
    h.deps.prepareMigrationAgentStores = vi.fn(async (gatewayId, slug, authority) => {
      expect({ slug, uid: authority?.expectedUserUid }).toEqual({ slug: "alice", uid: "uid-alice" });
      await authority!.assertCurrent();
      order.push(`stores:${gatewayId}`);
    });
    const unmount = vi.mocked(h.client.unmount).getMockImplementation()!;
    vi.mocked(h.client.unmount).mockImplementation(async request => { order.push(`unmount:${request.gatewayId}`); return unmount(request); });
    vi.mocked(h.client.resume).mockImplementation(async request => { order.push(`resume:${request.gatewayId}`); });

    expect(await createMigrateUserHandler(h.deps)(h.operation, h.ctx)).toMatchObject({ success: false, rolledBack: true });

    expect(order.slice(order.indexOf("stores:gw-green"))).toEqual(["stores:gw-green", "unmount:gw-green", "stores:shared-blue", "resume:shared-blue"]);
  });

  it("keeps Shared serving when the target uses another OpenClaw build", async () => {
    const h = activation();
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (gateway, release) => verifiedBuild(release, (gateway === "shared-blue" ? "a" : "b").repeat(40)));
    expect(await createMigrateUserHandler(h.deps)(h.operation, h.ctx)).toMatchObject({ success: false, error: expect.stringContaining("same verified OpenClaw build") });
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.deps.setAssignmentState).not.toHaveBeenCalled();
  });
});

describe("live handoff runtime identity", () => {
  function builderReturn() {
    const h = mkDeps();
    const native = mockNativeReturn();
    vi.mocked(h.deps.prepareNativeVmReturn).mockResolvedValue(native);
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "isolated" });
    const operation = mkOp({
      id: builderReturnOperationId("gw-blue", 26), origin: "automatic",
      input: { uid: "uid-alice", userSlug: "alice", source: "builder-activation-lease", fromGatewayId: "gw-blue", toGatewayId: "gw-green" },
    });
    const source = verifiedBuild(1);
    const target = { ...verifiedBuild(2, source.openclawSourceSha, `sha256:${"a".repeat(64)}`),
      isolatedImageDigest: `sha256:${"b".repeat(64)}`, payloadHash: "c".repeat(64) };
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async id => id === "gw-blue" ? source : target);
    return { ...h, operation, native, source, target };
  }

  it("returns a Builder to replacement Shared images running the same verified OpenClaw revision", async () => {
    const h = builderReturn();
    expect(await createMigrateUserHandler(h.deps)(h.operation, h.ctx)).toMatchObject({ success: true });
    expect(h.client.transferState).toHaveBeenCalledWith(expect.objectContaining({ mode: "final", includeActivationManifest: true }));
    expect(h.deps.commitCutover).toHaveBeenCalledOnce();
    expect(h.native.park).toHaveBeenCalledOnce();
  });

  it.each(["different revision", "invalid revision", "operator move", "foreign return", "unassigned source"])("refuses a cross-image return with %s before quiesce", async scenario => {
    const h = builderReturn();
    if (scenario === "different revision") h.target.openclawSourceSha = "a".repeat(40);
    if (scenario === "invalid revision") {
      h.source.openclawSourceSha = "2026.12.10";
      h.target.openclawSourceSha = "2026.12.10";
    }
    if (scenario === "foreign return") h.operation.id = builderReturnOperationId("other", 26);
    if (scenario === "operator move") h.operation.origin = "operator";
    if (scenario === "unassigned source") vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({
      release: 1, epoch: 4, assignmentMode: "unassigned-live", gatewayClass: "isolated",
    });
    expect(await createMigrateUserHandler(h.deps)(h.operation, h.ctx)).toMatchObject({
      success: false, error: expect.stringContaining("same verified OpenClaw build"),
    });
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });

  it.each(["transfer", "cutover"])("rechecks the returning Builder and Shared revision before %s", async phase => {
    const h = builderReturn();
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async id => {
      if (id === "gw-blue") return h.source;
      const changed = phase === "transfer" ? vi.mocked(h.client.flushGateway).mock.calls.length : h.native.requestCheckpoint.mock.calls.length;
      return changed ? verifiedBuild(2, "a".repeat(40)) : h.target;
    });
    expect(await createMigrateUserHandler(h.deps)(h.operation, h.ctx)).toMatchObject({
      success: false, error: expect.stringContaining("same verified OpenClaw build"),
    });
    expect(h.native.requestCheckpoint).toHaveBeenCalledTimes(phase === "transfer" ? 0 : 1);
    expect(h.client.transferState).toHaveBeenCalledTimes(phase === "transfer" ? 1 : 2);
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
    expect(h.native.park).not.toHaveBeenCalled();
  });

  it.each(["same", "unknown"] as const)("keeps the paired measurement result %s after the registry budget is exceeded", async result => {
    const h = mkDeps();
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    h.deps.compareInstalledOpenClaw = vi.fn(async () => "budget-exceeded" as const);
    h.deps.comparePairedSharedRuntime = vi.fn(async () => result);
    h.deps.readSharedOpenClawLaunch = vi.fn(async () => "equal-launch");
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (gatewayId, release) => {
      const digest = `sha256:${(gatewayId === "gw-blue" ? "a" : "b").repeat(64)}`;
      return { ...verifiedBuild(release, "d".repeat(40), digest), observedImageReference: `central/gateway@${digest}`,
        observedSharedPod: { uid: gatewayId, name: gatewayId }, observedSharedContainerId: `runtime-${gatewayId}` };
    });
    const outcome = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);
    expect(h.deps.comparePairedSharedRuntime).toHaveBeenCalledWith(expect.objectContaining({ fromGatewayId: "gw-blue", toGatewayId: "gw-green" }));
    expect(outcome.success).toBe(result === "same");
    expect(h.deps.commitCutover).toHaveBeenCalledTimes(result === "same" ? 1 : 0);
  });

  it("hands off across image envelopes when both measured OpenClaw runtime identities match", async () => {
    const h = mkDeps();
    h.deps.compareInstalledOpenClaw = vi.fn(async () => "same" as const);
    h.deps.readSharedOpenClawLaunch = vi.fn(async () => "equal-launch");
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (gatewayId, release) => ({
      ...verifiedBuild(release, "d".repeat(40), `sha256:${(gatewayId === "gw-blue" ? "a" : "b").repeat(64)}`),
      observedImageReference: `central/gateway@sha256:${(gatewayId === "gw-blue" ? "a" : "b").repeat(64)}`,
      observedSharedPod: { uid: gatewayId, name: gatewayId },
    }));
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({ success: true });
    expect(h.client.quiesce).toHaveBeenCalled();
    expect(h.deps.commitCutover).toHaveBeenCalled();
  });

  it("leaves the source untouched when the target running image changes during registry verification", async () => {
    const h = mkDeps();
    let verified = false;
    h.deps.readSharedOpenClawLaunch = vi.fn(async () => "equal-launch");
    h.deps.compareInstalledOpenClaw = vi.fn(async () => {
      verified = true;
      return "same" as const;
    });
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (gatewayId, release) => {
      const hex = gatewayId === "gw-blue" ? "a" : verified ? "c" : "b";
      const digest = `sha256:${hex.repeat(64)}`;
      return {
        ...verifiedBuild(release, "d".repeat(40), digest), observedImageReference: `central/gateway@${digest}`,
        observedSharedPod: { uid: gatewayId, name: gatewayId },
      };
    });
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({
      success: false, error: expect.stringContaining("observed OpenClaw runtime changed during verification"),
    });
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });

  it("leaves matching packages untouched when the Shared launch environment differs", async () => {
    const h = mkDeps();
    h.deps.compareInstalledOpenClaw = vi.fn(async () => "same" as const);
    h.deps.readSharedOpenClawLaunch = vi.fn(async pod => pod.uid);
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (gatewayId, release) => {
      const digest = `sha256:${(gatewayId === "gw-blue" ? "a" : "b").repeat(64)}`;
      return {
        ...verifiedBuild(release, "d".repeat(40), digest), observedImageReference: `central/gateway@${digest}`,
        observedSharedPod: { uid: gatewayId, name: gatewayId },
      };
    });
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({
      success: false, error: expect.stringContaining("same verified OpenClaw build"),
    });
    expect(h.client.quiesce).not.toHaveBeenCalled();
  });

  it("keeps a temporary registry outage pending before custody and permits the same move once proof returns", async () => {
    const h = mkDeps();
    let available = false;
    h.deps.compareInstalledOpenClaw = vi.fn(async () => available ? "same" as const : "unavailable" as const);
    h.deps.readSharedOpenClawLaunch = vi.fn(async () => "equal-launch");
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (gatewayId, release) => {
      const digest = `sha256:${(gatewayId === "gw-blue" ? "a" : "b").repeat(64)}`;
      return {
        ...verifiedBuild(release, "d".repeat(40), digest), observedImageReference: `central/gateway@${digest}`,
        observedSharedPod: { uid: gatewayId, name: gatewayId },
      };
    });
    const handler = createMigrateUserHandler(h.deps);
    const result = await handler(mkOp({}), h.ctx);
    expect(result).toMatchObject({
      success: false, error: expect.stringContaining("installed OpenClaw runtime verification is temporarily unavailable"),
      output: { gatewayCompatibilityPending: true },
    });
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.deps.setAssignmentState).not.toHaveBeenCalled();
    const resumed = await handler(mkOp({ schedulerHandoff: {
      migrationId: "existing-handoff", uid: "uid-alice", slug: "alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green",
    } }), h.ctx);
    expect(resumed).toMatchObject({ success: false, error: expect.stringContaining("same verified OpenClaw build") });
    expect(resumed.output?.gatewayCompatibilityPending).toBeUndefined();
    expect(h.client.quiesce).not.toHaveBeenCalled();
    available = true;
    await expect(handler(mkOp({}), h.ctx)).resolves.toMatchObject({ success: true });
    expect(h.deps.commitCutover).toHaveBeenCalledOnce();
  });

  it("routes a continuous Shared move across verified OpenClaw builds through the durable placement owner", async () => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const sourceBuild = { ...verifiedBuild(1, "a".repeat(40)),
      observedSharedPod: { uid: "blue-pod", name: "blue-pod" }, observedImageReference: "blue-image" };
    const targetBuild = { ...verifiedBuild(2, "b".repeat(40)),
      observedSharedPod: { uid: "green-pod", name: "green-pod" }, observedImageReference: "green-image" };
    const automaticSharedRebuild = vi.fn(async () => ({ success: true, rolledBack: false, steps: [] }));
    const operation = mkOp({ origin: "automatic", input: {
      uid: "uid-alice", userSlug: "alice", fromGatewayId: "shared-blue", toGatewayId: "shared-green",
      source: "continuous-placement-policy",
    } });
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "shared" });
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async gatewayId => gatewayId === "shared-blue" ? sourceBuild : targetBuild);
    const deps = { ...h.deps, automaticSharedRebuild };

    await expect(createMigrateUserHandler(deps)(operation, h.ctx)).resolves.toMatchObject({ success: true });
    expect(automaticSharedRebuild).toHaveBeenCalledWith(expect.objectContaining({
      operation, sourceAssignmentEpoch: 4, sourceBuild, targetBuild,
    }), h.ctx);
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });

  it.each(["unavailable", "unknown"] as const)("keeps automatic Shared placement pending on comparator %s without taking custody or triggering durable rebuild", async comparison => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const automaticSharedRebuild = vi.fn(async () => ({ success: true, steps: [] }));
    h.deps.compareInstalledOpenClaw = vi.fn(async () => comparison);
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "shared" });
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (id, release) => {
      const digest = `sha256:${(id === "shared-blue" ? "a" : "b").repeat(64)}`;
      return { ...verifiedBuild(release, "c".repeat(40), digest),
        observedSharedPod: { uid: id, name: id }, observedImageReference: `central/gateway@${digest}` };
    });
    const op = mkOp({ origin: "automatic", input: { uid: "uid-alice", userSlug: "alice",
      fromGatewayId: "shared-blue", toGatewayId: "shared-green", source: "continuous-placement-policy" } });
    await expect(createMigrateUserHandler({ ...h.deps, automaticSharedRebuild })(op, h.ctx)).resolves.toMatchObject({
      success: false,
      error: "gateway compatibility pending: status 503: Shared runtime comparison is unavailable",
      output: { gatewayCompatibilityPending: true },
    });
    expect(automaticSharedRebuild).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
  });

  it.each([
    { label: "missing comparator", configureComparator: false, observedImageReference: true, sourceSha: "c".repeat(40) },
    { label: "missing observedImageReference", configureComparator: true, observedImageReference: false, sourceSha: "c".repeat(40) },
    { label: "invalid openclawSourceSha", configureComparator: true, observedImageReference: true, sourceSha: "not-a-sha" },
  ])("keeps automatic Shared placement pending on $label instead of selecting durable rebuild", async scenario => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const automaticSharedRebuild = vi.fn(async () => ({ success: true, steps: [] }));
    if (scenario.configureComparator) h.deps.compareInstalledOpenClaw = vi.fn(async () => "unknown" as const);
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "shared" });
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (id, release) => {
      const digest = `sha256:${(id === "shared-blue" ? "a" : "b").repeat(64)}`;
      return {
        ...verifiedBuild(release, id === "shared-blue" ? scenario.sourceSha : "c".repeat(40), digest),
        observedSharedPod: { uid: id, name: id },
        ...(scenario.observedImageReference ? { observedImageReference: `central/gateway@${digest}` } : {}),
      };
    });
    const op = mkOp({ origin: "automatic", input: { uid: "uid-alice", userSlug: "alice",
      fromGatewayId: "shared-blue", toGatewayId: "shared-green", source: "continuous-placement-policy" } });
    await expect(createMigrateUserHandler({ ...h.deps, automaticSharedRebuild })(op, h.ctx)).resolves.toMatchObject({
      success: false,
      error: "gateway compatibility pending: status 503: Shared runtime comparison is unavailable",
      output: { gatewayCompatibilityPending: true },
    });
    expect(automaticSharedRebuild).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
  });

  it.each([
    { label: "budget-exceeded without paired comparator", comparison: "budget-exceeded" as const, paired: undefined },
    { label: "budget-exceeded with unapproved paired comparator", comparison: "budget-exceeded" as const, paired: "unknown" as const },
    { label: "different installed runtime or launch identity", comparison: "different" as const, paired: undefined },
  ])("routes automatic Shared placement to durable rebuild on $label", async scenario => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const automaticSharedRebuild = vi.fn(async () => ({ success: true, rolledBack: false, steps: [] }));
    h.deps.compareInstalledOpenClaw = vi.fn(async () => scenario.comparison);
    if (scenario.paired !== undefined) h.deps.comparePairedSharedRuntime = vi.fn(async () => scenario.paired);
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "shared" });
    const builds = new Map<string, ReturnType<typeof verifiedBuild> & { observedSharedPod: { uid: string; name: string }; observedImageReference: string }>();
    for (const [id, release, hex] of [["shared-blue", 1, "a"], ["shared-green", 2, "b"]] as const) {
      const digest = `sha256:${hex.repeat(64)}`;
      builds.set(id, {
        ...verifiedBuild(release, "c".repeat(40), digest),
        observedSharedPod: { uid: id, name: id },
        observedImageReference: `central/gateway@${digest}`,
      });
    }
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async id => builds.get(id) ?? null);
    const op = mkOp({ origin: "automatic", input: { uid: "uid-alice", userSlug: "alice",
      fromGatewayId: "shared-blue", toGatewayId: "shared-green", source: "continuous-placement-policy" } });
    await expect(createMigrateUserHandler({ ...h.deps, automaticSharedRebuild })(op, h.ctx)).resolves.toMatchObject({ success: true });
    expect(automaticSharedRebuild).toHaveBeenCalledWith(expect.objectContaining({
      operation: op, sourceAssignmentEpoch: 4,
      sourceBuild: builds.get("shared-blue"), targetBuild: builds.get("shared-green"),
    }), h.ctx);
    if (scenario.paired !== undefined) {
      expect(h.deps.comparePairedSharedRuntime).toHaveBeenCalledWith(expect.objectContaining({
        fromGatewayId: "shared-blue", toGatewayId: "shared-green",
      }));
    }
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });

  it("keeps automatic Shared live handoff when paired recovery proves same after budget-exceeded", async () => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const automaticSharedRebuild = vi.fn(async () => ({ success: true, steps: [] }));
    h.deps.compareInstalledOpenClaw = vi.fn(async () => "budget-exceeded" as const);
    h.deps.comparePairedSharedRuntime = vi.fn(async () => "same" as const);
    h.deps.readSharedOpenClawLaunch = vi.fn(async () => "equal-launch");
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "shared" });
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (id, release) => {
      const digest = `sha256:${(id === "shared-blue" ? "a" : "b").repeat(64)}`;
      return { ...verifiedBuild(release, "c".repeat(40), digest),
        observedSharedPod: { uid: id, name: id }, observedImageReference: `central/gateway@${digest}`,
        observedSharedContainerId: `runtime-${id}` };
    });
    const op = mkOp({ origin: "automatic", input: { uid: "uid-alice", userSlug: "alice",
      fromGatewayId: "shared-blue", toGatewayId: "shared-green", source: "continuous-placement-policy" } });
    await expect(createMigrateUserHandler({ ...h.deps, automaticSharedRebuild })(op, h.ctx)).resolves.toMatchObject({ success: true });
    expect(h.deps.comparePairedSharedRuntime).toHaveBeenCalledWith(expect.objectContaining({
      fromGatewayId: "shared-blue", toGatewayId: "shared-green",
    }));
    expect(automaticSharedRebuild).not.toHaveBeenCalled();
    expect(h.client.quiesce).toHaveBeenCalled();
    expect(h.deps.commitCutover).toHaveBeenCalledOnce();
  });

  it("retries automatic Shared placement when paired recovery measurement is unavailable after budget-exceeded", async () => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    const automaticSharedRebuild = vi.fn(async () => ({ success: true, steps: [] }));
    h.deps.compareInstalledOpenClaw = vi.fn(async () => "budget-exceeded" as const);
    h.deps.comparePairedSharedRuntime = vi.fn(async () => "unavailable" as const);
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "shared" });
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (id, release) => {
      const digest = `sha256:${(id === "shared-blue" ? "a" : "b").repeat(64)}`;
      return { ...verifiedBuild(release, "c".repeat(40), digest),
        observedSharedPod: { uid: id, name: id }, observedImageReference: `central/gateway@${digest}` };
    });
    const op = mkOp({ origin: "automatic", input: { uid: "uid-alice", userSlug: "alice",
      fromGatewayId: "shared-blue", toGatewayId: "shared-green", source: "continuous-placement-policy" } });
    await expect(createMigrateUserHandler({ ...h.deps, automaticSharedRebuild })(op, h.ctx)).resolves.toMatchObject({
      success: false,
      error: "gateway compatibility pending: status 503: Shared runtime comparison is unavailable",
      output: { gatewayCompatibilityPending: true },
    });
    expect(automaticSharedRebuild).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
  });

  it.each(["budget-exceeded", "different", "unknown"] as const)("strictly refuses manual live handoff when installed runtime comparison returns %s", async comparison => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    h.deps.compareInstalledOpenClaw = vi.fn(async () => comparison);
    h.deps.readSharedOpenClawLaunch = vi.fn(async () => "equal-launch");
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "shared" });
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (id, release) => {
      const digest = `sha256:${(id === "shared-blue" ? "a" : "b").repeat(64)}`;
      return { ...verifiedBuild(release, "c".repeat(40), digest),
        observedSharedPod: { uid: id, name: id }, observedImageReference: `central/gateway@${digest}` };
    });
    const op = mkOp({ origin: "operator", input: { uid: "uid-alice", userSlug: "alice",
      fromGatewayId: "shared-blue", toGatewayId: "shared-green" } });
    await expect(createMigrateUserHandler(h.deps)(op, h.ctx)).resolves.toMatchObject({
      success: false,
      error: expect.stringContaining("same verified OpenClaw build"),
    });
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });

  it("resumes an armed Shared move without looking up a new source", async () => {
    const h = mkDeps();
    const resumeAutomaticSharedRebuild = vi.fn(async () => ({ success: true, steps: [] }));
    const operation = mkOp({ origin: "automatic", input: { durableRebuild: true, plannedSharedRestore: { targetPodUid: "pod" } } });
    await expect(createMigrateUserHandler({ ...h.deps, resumeAutomaticSharedRebuild })(operation, h.ctx)).resolves.toMatchObject({ success: true });
    expect(resumeAutomaticSharedRebuild).toHaveBeenCalledWith(operation, h.ctx);
    expect(h.deps.resolveSourcePlacement).not.toHaveBeenCalled();
  });

  it("does not interpret an unavailable planned durable rebuild as live migration", async () => {
    const h = mkDeps();
    const operation = mkOp({ input: {
      uid: "uid-alice", userSlug: "alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green",
      durableRebuild: true, expectedSourceEpoch: 4, targetRelease: verifiedBuild(2),
    } });
    expect(await createMigrateUserHandler(h.deps)(operation, h.ctx)).toMatchObject({
      success: false, error: expect.stringContaining("durable rebuild"),
    });
    expect(h.client.transferState).not.toHaveBeenCalled();
  });

  it.each(["gw-blue", "gw-green"])("waits without taking custody until %s reports its verified build", async unproven => {
    const h = mkDeps();
    let reported = false;
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (gatewayId, release) =>
      gatewayId === unproven && !reported ? null : verifiedBuild(release));
    const handler = createMigrateUserHandler(h.deps);

    const result = await handler(mkOp({}), h.ctx);

    expect(result).toMatchObject({
      success: false,
      error: `gateway compatibility pending: status 503: live handoff waits for ${unproven} to report a verified OpenClaw build`,
      output: { gatewayCompatibilityPending: true },
    });
    expect(classifyOperationFailure(result.error)).toBe("transient");
    expect(h.deps.prepareNativeVmReturn).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.deps.setAssignmentState).not.toHaveBeenCalled();

    reported = true;
    expect(await handler(mkOp({}), h.ctx)).toMatchObject({ success: true });
    expect(h.deps.commitCutover).toHaveBeenCalledOnce();
  });

  const schedulerHandoff = { migrationId: "mig-op-1:scheduler:1:claim:4000", uid: "uid-alice", slug: "alice",
    fromGatewayId: "gw-blue", toGatewayId: "gw-green" };
  it.each([
    ["a scheduler handoff", schedulerHandoff],
    ["a forward recovery", { ...schedulerHandoff, forwardRecovery: { schemaVersion: 1 as const, phase: "source-flushed" as const, sourceEpoch: 4 } }],
  ])("keeps refusing an unproven build when the attempt resumes %s", async (_name, handoff) => {
    const h = mkDeps();
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (gatewayId, release) =>
      gatewayId === "gw-green" ? null : verifiedBuild(release));

    const result = await createMigrateUserHandler(h.deps)(mkOp({ schedulerHandoff: handoff }), h.ctx);

    expect(result).toMatchObject({ success: false, error: expect.stringContaining("same verified OpenClaw build") });
    expect(result.output?.gatewayCompatibilityPending).toBeUndefined();
    expect(h.deps.prepareNativeVmReturn).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.deps.setAssignmentState).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });

  it("refuses a target without a release instead of waiting for its build", async () => {
    const h = mkDeps();
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: null, gatewayClass: "isolated" });

    const result = await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx);

    expect(result).toMatchObject({ success: false, error: expect.stringContaining("same verified OpenClaw build") });
    expect(result.output?.gatewayCompatibilityPending).toBeUndefined();
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });

  it.each([
    verifiedBuild(2, "2026.7.1"), verifiedBuild(2, "a".repeat(40)),
    verifiedBuild(2, "d".repeat(40), `sha256:${"b".repeat(64)}`),
    { ...verifiedBuild(2), isolatedImageDigest: `sha256:${"a".repeat(64)}` },
  ])("refuses unknown or different builds before native or ordinary migration with target %j", async targetBuild => {
    const h = mkDeps();
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async (gatewayId, release) =>
      gatewayId === "gw-blue" ? verifiedBuild(release) : targetBuild);
    expect(await createMigrateUserHandler(h.deps)(mkOp({}), h.ctx)).toMatchObject({
      success: false, error: expect.stringContaining("verified OpenClaw build"),
    });
    expect(h.deps.prepareNativeVmReturn).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });
});

describe("the move an operator's give starts", () => {
  const giveMove = (attempts: number) => mkOp({ id: "op-give", attempts, input: {
    uid: "uid-alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green", source: "operator-isolated-gateway",
  } });

  const refused = "workspace migration recovery target authority changed";
  const sharedSource = () => {
    const h = mkDeps({ sourceGatewayId: "shared-blue" });
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ release: 1, epoch: 4, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "isolated" });
    h.deps.prepareMigrationAgentStores = vi.fn(async () => undefined);
    h.deps.clearMigrationPreparation = vi.fn(async () => undefined);
    h.deps.assertMigrationSourcePreparationAuthority = vi.fn(async () => { throw new Error(refused); });
    return h;
  };
  const fromShared = (op: Operation): Operation => ({ ...op, input: { ...op.input, fromGatewayId: "shared-blue" } });

  it("clears its preparation fence when source preparation fails, so a second give is not blocked by the first", async () => {
    const h = sharedSource();

    const failed = await createMigrateUserHandler(h.deps)(fromShared(giveMove(0)), h.ctx);

    expect(failed).toMatchObject({ success: false, error: refused });
    expect(h.deps.setMigrationPhase).toHaveBeenCalledWith(expect.objectContaining({ operationId: "op-give", phase: "preparing" }));
    expect(h.deps.clearMigrationPreparation).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
      uid: "uid-alice", sourceGatewayId: "shared-blue", operationId: "op-give", sourceEpoch: 4,
    }));
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });

  it("clears the fence when the user's snapshot is missing after source preparation, and the second give then moves the user", async () => {
    const h = sharedSource();
    h.deps.assertMigrationSourcePreparationAuthority = vi.fn(async () => undefined);
    vi.mocked(h.deps.readUserSnapshot).mockResolvedValueOnce(null);
    const handler = createMigrateUserHandler(h.deps);

    const first = await handler(fromShared(giveMove(0)), h.ctx);

    expect(first).toMatchObject({ success: false, error: "durable snapshot not found for uid-alice" });
    expect(h.deps.clearMigrationPreparation).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ operationId: "op-give", sourceGatewayId: "shared-blue" }));

    const second = await handler({ ...fromShared(giveMove(0)), id: "op-give-2" }, h.ctx);

    expect(second).toMatchObject({ success: true });
    expect(h.deps.commitCutover).toHaveBeenCalledOnce();
  });

  it.each([
    ["the gateway address cannot be resolved", (h: ReturnType<typeof sharedSource>) => { vi.mocked(h.deps.resolveGatewayUrl).mockRejectedValueOnce(new Error("no route to shared-blue")); }, "no route to shared-blue"],
    ["the run throws before its first step", (h: ReturnType<typeof sharedSource>) => { h.ctx.persistSchedulerHandoff = vi.fn(async () => { throw new Error("journal unavailable"); }); }, "journal unavailable"],
  ])("clears the fence when %s", async (_name, arrange, message) => {
    const h = sharedSource();
    h.deps.assertMigrationSourcePreparationAuthority = vi.fn(async () => undefined);
    arrange(h);

    const outcome = await createMigrateUserHandler(h.deps)(fromShared(giveMove(0)), h.ctx).catch((error: Error) => ({ success: false, error: error.message }));

    expect(outcome).toMatchObject({ success: false, error: expect.stringContaining(message) });
    expect(h.deps.clearMigrationPreparation).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ operationId: "op-give" }));
  });

  it("says so when the fence cannot be cleared", async () => {
    const h = sharedSource();
    h.deps.clearMigrationPreparation = vi.fn(async () => { throw new Error("workspace preparation cleanup authority changed"); });

    const failed = await createMigrateUserHandler(h.deps)(fromShared(giveMove(0)), h.ctx);

    expect(failed.error).toBe(`${refused}; the preparation fence could not be cleared: workspace preparation cleanup authority changed`);
  });

  it("leaves the fence of a move the product tagged with its lease source to the product's own cleanup", async () => {
    const h = sharedSource();
    const leaseMove = mkOp({ id: "builder-activate-gw-green-g1", attempts: 0, origin: "automatic", input: {
      uid: "uid-alice", fromGatewayId: "shared-blue", toGatewayId: "gw-green", source: "builder-activation-lease",
    } });

    expect(await createMigrateUserHandler(h.deps)(leaseMove, h.ctx)).toMatchObject({ success: false });
    expect(h.deps.setMigrationPhase).toHaveBeenCalledWith(expect.objectContaining({ phase: "preparing" }));
    expect(h.deps.clearMigrationPreparation).not.toHaveBeenCalled();
  });

  it("waits through several readiness checks, retries one transient failure in source preparation, then moves the user", async () => {
    const h = sharedSource();
    const transient = "connect ETIMEDOUT 10.0.0.9:8080";
    vi.mocked(h.deps.resolveTargetPlacement)
      .mockResolvedValueOnce({ ok: false, reason: "no-live-revision" })
      .mockResolvedValueOnce({ ok: false, reason: "no-live-revision" })
      .mockResolvedValueOnce({ ok: false, reason: "no-live-revision" });
    h.deps.assertMigrationSourcePreparationAuthority = vi.fn()
      .mockRejectedValueOnce(new Error(transient))
      .mockResolvedValue(undefined);
    const handler = createMigrateUserHandler(h.deps);
    let op = fromShared(giveMove(0));
    const settle = async (now: number) => {
      const result = await handler({ ...op, status: "running", startedAt: now }, h.ctx);
      const patch = buildOperationCompletionUpdate({ op, result, steps: [...h.steps], now }) as Record<string, unknown>;
      const kept = Object.fromEntries(Object.entries(patch).filter(([, value]) => !(value !== null && typeof value === "object" && "clear" in value)));
      op = { ...op, ...kept } as Operation;
      return patch;
    };

    for (const check of [1, 2, 3]) {
      expect(await settle(5_000 + check)).toMatchObject({ status: "pending", output: { isolatedGatewayReadinessChecks: check } });
    }
    expect(op.attempts).toBe(0);

    expect(await settle(6_000)).toMatchObject({ status: "pending", attempts: 1, error: expect.stringContaining(`attempt 1 failed (transient): ${transient}`) });
    expect(await settle(7_000)).toMatchObject({ status: "succeeded" });
    expect(h.deps.commitCutover).toHaveBeenCalledOnce();
  });

  it.each(["no-live-revision", "revision-not-ready"] as const)("is picked up while the new gateway is %s, waits, then moves the user once it is ready", async (reason) => {
    const h = mkDeps();
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValueOnce({ ok: false, reason });
    const handler = createMigrateUserHandler(h.deps);

    const early = await handler(giveMove(0), h.ctx);
    const waiting = buildOperationCompletionUpdate({ op: giveMove(0), result: early, steps: [...h.steps], now: 5_000 });

    expect(early).toMatchObject({ success: false, error: `placement rejected for gw-green: ${reason}` });
    expect(waiting).toMatchObject({ status: "pending", nextAttemptAt: 5_000 + OPERATOR_ISOLATED_GATEWAY_WAIT_MS });
    expect(waiting.error).toContain(`waiting for isolated gateway gw-green to become ready (check 1 of ${MAX_OPERATOR_ISOLATED_GATEWAY_WAIT_ATTEMPTS})`);
    expect(h.deps.commitCutover).not.toHaveBeenCalled();

    const ready = await handler(giveMove(1), h.ctx);

    expect(ready).toMatchObject({ success: true });
    expect(h.deps.commitCutover).toHaveBeenCalledOnce();
  });
});

describe("a return requested right after its isolated gateway resumes", () => {
  const absent = "source gateway gw-blue has no durable placement";

  function resumedIsolatedGateway() {
    const root = {
      gatewayId: "gw-blue", createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test",
      latestRelease: 1, desiredRelease: 1, liveRelease: 1, desiredStatus: "running",
      configSchemaVersion: 1, profile: null, gatewayClass: "isolated", imageProfile: "isolated", sizingTier: "s",
      gcpProject: null, gatewayContainerSecurityContext: null, serviceAccountName: null, serviceAccount: null,
      builderAccess: null, ownerUid: "uid-alice", builderSlug: "alice", modelBrokerLimits: null, preemption: null,
    };
    const store = createDocumentFixtureStore({
      "gateways/gw-blue": root,
      "gateways/gw-blue/assignments/uid-alice": {
        uid: "uid-alice", slug: "alice", gatewayId: "gw-blue", source: "migrate-user", state: "serving", epoch: 4,
      },
      "glmGateways/gw-blue": {
        docKind: "runtime", gatewayId: "gw-blue", release: 1, lifecycle: "provisioning", runtime: "cluster",
        createdAt: 1, createdByOperationId: null, helm: { replicas: 1, availableReplicas: 1 },
        heartbeat: { status: "ready", lastHeartbeatAt: 4_900, mountedCustomers: ["alice"], migratingIn: [] },
        lastError: { message: null, at: null },
      },
    });
    const h = mkDeps();
    h.deps.resolveSourcePlacement = async (uid, gatewayId) => {
      const source = await resolveSourceRevision(store, uid, gatewayId);
      return source && {
        release: source.release, epoch: source.epoch, assignmentMode: source.assignmentMode,
        ...(source.gatewayClass ? { gatewayClass: source.gatewayClass } : {}),
      };
    };
    const markLive = () => markGatewayLive({ store, log: vi.fn() }, root as DurableGateway, {
      imageRepository: "localhost:5001/octogee/octogee-gateway", imageTag: "build-1",
      profileImages: { builder: { imageRepository: "localhost:5001/octogee/octogee-gateway-builder", imageTag: "build-1" } },
    });
    return { h, store, markLive };
  }

  function applied(op: Operation, patch: Record<string, unknown>): Operation {
    const next: Record<string, unknown> = { ...op };
    for (const [field, value] of Object.entries(patch)) {
      if (value !== null && typeof value === "object" && (value as { clear?: unknown }).clear === true) delete next[field];
      else next[field] = value;
    }
    return { ...(next as unknown as Operation), status: "running", startedAt: 4_000 };
  }

  const returnOp = () => mkOp({ id: "op-return", input: { uid: "uid-alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green" } });

  it("retries while the resumed gateway is not yet marked live, then returns the user", async () => {
    const { h, store, markLive } = resumedIsolatedGateway();
    const handler = createMigrateUserHandler(h.deps);
    let op: Operation = returnOp();

    const early = await handler(op, h.ctx);
    const waiting = buildOperationCompletionUpdate({ op, result: early, steps: [...h.steps], now: 5_000 });

    expect(early).toMatchObject({ success: false, error: absent });
    expect(waiting).toMatchObject({
      status: "pending", attempts: 1, nextAttemptAt: 35_000,
      error: `attempt 1 failed (transient): ${absent} — retrying in 30s`,
      attemptHistory: [expect.objectContaining({ attempt: 1, error: absent, classification: "transient" })],
    });
    expect(h.deps.commitCutover).not.toHaveBeenCalled();

    await markLive();
    expect(await store.fleetRegistry.get("gw-blue")).toMatchObject({ lifecycle: "serving" });
    op = applied(op, waiting as Record<string, unknown>);

    const retried = await handler(op, h.ctx);

    expect(retried).toMatchObject({ success: true });
    expect(h.deps.commitCutover).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
      uid: "uid-alice", fromGatewayId: "gw-blue", toGatewayId: "gw-green",
    }));
    expect(buildOperationCompletionUpdate({ op, result: retried, steps: [], now: 36_000 })).toMatchObject({ status: "succeeded", attempts: 2 });
  });

  it("fails with the same message after the attempt cap when the gateway is never marked live", async () => {
    const { h } = resumedIsolatedGateway();
    const handler = createMigrateUserHandler(h.deps);
    let op: Operation = returnOp();
    let update: Record<string, unknown> = {};

    for (let attempt = 1; attempt <= MAX_OPERATION_ATTEMPTS; attempt += 1) {
      const result = await handler(op, h.ctx);
      expect(result).toMatchObject({ success: false, error: absent });
      update = buildOperationCompletionUpdate({ op, result, steps: [...h.steps], now: 5_000 * attempt }) as Record<string, unknown>;
      op = applied(op, update);
    }

    expect(update).toMatchObject({ status: "failed", attempts: MAX_OPERATION_ATTEMPTS, error: absent });
    expect(update.attemptHistory).toEqual([1, 2, 3].map((attempt) => expect.objectContaining({
      attempt, error: absent, classification: "transient",
    })));
    expect(h.deps.commitCutover).not.toHaveBeenCalled();
  });
});

describe("automatic unequal-runtime Shared rebuild", () => {
  async function fixture() {
    const h = mkDeps();
    const uid = "uid-alice";
    const slug = "alice";
    const fromGatewayId = "gw-blue";
    const toGatewayId = "gw-green";
    const operationId = "op-1";
    const workspaceCommits = { workspace: "b".repeat(40) };
    const sourceArtifact = { imageRepository: "registry.example/gateway", imageTag: `b1e0123@sha256:${"1".repeat(64)}`, openclawSourceSha: "b".repeat(40) };
    const targetArtifact = { imageRepository: "registry.example/gateway", imageTag: `c0e0123@sha256:${"2".repeat(64)}`, openclawSourceSha: "c".repeat(40) };
    const sourceRelease = { release: 1, openclawSourceSha: sourceArtifact.openclawSourceSha, payloadHash: releasePayloadHash(sourceArtifact) };
    const targetRelease = { release: 2, openclawSourceSha: targetArtifact.openclawSourceSha, payloadHash: releasePayloadHash(targetArtifact) };
    const source = { uid: "source-pod", name: "blue-pod" };
    const target = { uid: "target-pod", name: "green-pod" };
    const root = (gatewayId: string, release: number) => ({ gatewayId, gatewayClass: "shared", imageProfile: "standard",
      desiredStatus: "running", latestRelease: release, liveRelease: release, desiredRelease: release, createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test",
      configSchemaVersion: 1, sizingTier: "s", sizingProfile: "hobby", profile: null, gcpProject: null,
      gatewayContainerSecurityContext: null, serviceAccountName: null, serviceAccount: null, builderAccess: null,
      ownerUid: null, builderSlug: null, modelBrokerLimits: null });
    const runtime = (gatewayId: string, pod: typeof source, build: typeof sourceRelease) => ({ docKind: "runtime", gatewayId, runtime: "cluster",
      release: build.release, lifecycle: "serving", heartbeat: { status: "ready", lastHeartbeatAt: 4_900, mountedCustomers: [] }, openclawHealthyBuild: build.openclawSourceSha, kubernetes: {
        observedAt: 4_900, status: "ready", totalPods: 1, readyPods: 1,
        pods: [{ ...pod, nodeName: "node", replicaSetUid: "rs", instanceId: null, nodePool: null }],
      },
    });
    const assign = (gatewayId: string, owner: string, ownerSlug: string, moving = false) => ({ uid: owner, slug: ownerSlug, gatewayId, source: "migrate-user",
      state: moving ? "quiescing" : "serving", epoch: 4, createdAt: 1, updatedAt: 4_200, updatedByOperationId: moving ? operationId : null });
    const store = createDocumentFixtureStore({
      [`gateways/${fromGatewayId}`]: root(fromGatewayId, 1),
      [`gateways/${toGatewayId}`]: root(toGatewayId, 2),
      [`gateways/${fromGatewayId}/releases/1`]: { gatewayId: fromGatewayId, release: 1, payload: sourceArtifact, payloadHash: sourceRelease.payloadHash },
      [`gateways/${toGatewayId}/releases/2`]: { gatewayId: toGatewayId, release: 2, payload: targetArtifact, payloadHash: targetRelease.payloadHash },
      [`glmGateways/${fromGatewayId}`]: runtime(fromGatewayId, source, sourceRelease),
      [`glmGateways/${toGatewayId}`]: runtime(toGatewayId, target, targetRelease),
      [`gateways/${fromGatewayId}/assignments/${uid}`]: assign(fromGatewayId, uid, slug, true),
      [`gateways/${fromGatewayId}/assignments/uid-bob`]: assign(fromGatewayId, "uid-bob", "bob"),
      [`gateways/${toGatewayId}/assignments/uid-joe`]: assign(toGatewayId, "uid-joe", "joe"),
      [`users/${uid}`]: { username: slug, provisioning: { status: "complete", openclaw: { slug, status: "complete", gatewayId: fromGatewayId } },
        workspaceCheckpoint: { gatewayId: fromGatewayId, assignmentEpoch: 4, observedAt: 5_000, commits: workspaceCommits },
      },
    });
    const operation = mkOp({ origin: "automatic", input: { uid, userSlug: slug, fromGatewayId, toGatewayId, expectedSourceEpoch: 4,
      source: "continuous-placement-policy", durableRebuild: true, sourcePodUid: source.uid, sourcePodName: source.name,
      targetRelease, sourceRelease, plannedSharedRestore: { targetPodUid: target.uid, targetPodName: target.name },
    } });
    await store.journal.operations.create(operation);
    await store.users.records.setFence(uid, "migration", { state: "moving", operationId, startedAt: 4_200 }, "absent");
    const order: string[] = [];
    await store.users.agentStores.put(uid, { kind: "agent", agentId: "octogee-alice-coach", storeId: "old",
      schema: "old_schema", gatewayId: fromGatewayId, assignmentEpoch: 4, generation: null, recordedAt: 1 });
    const owner: NonNullable<MigrateUserDeps["automaticSharedRuntime"]> = {
      verifySharedStores: vi.fn(async (_proof, commit) => commit()),
      store, withRuntimeLock: work => work(), assertSourceCapability: vi.fn(async () => undefined), assertTargetEligibility: vi.fn(async () => undefined), podUrl: vi.fn(async gatewayId => gatewayId), sourceRecoveryUrl: vi.fn(async gatewayId => gatewayId),
      preflight: vi.fn(async () => { order.push("preflight"); return { configRevision: SOURCE_SYSTEM_CONFIG_COMMIT, skippedSettings: [] }; }),
      exclude: vi.fn(async () => {
        const journal = await store.journal.operations.get(operationId);
        expect(journal?.sourceRuntimeRecovery?.sharedSourceExclusionStarted).toEqual({ podUid: source.uid, excludedAgentIds: ["octogee-alice-coach"] });
        order.push("exclude");
      }),
    };
    h.deps.automaticSharedRuntime = owner;
    h.deps.readDisklessRestoreAuthority = scope => readUserRestoreAuthoritySnapshot({ store, now: () => new Date(5_000) }, scope);
    vi.mocked(h.deps.readUserSnapshot).mockImplementation(async () => ({ ...SNAPSHOT, gatewayId: (await store.users.records.get(uid))!.gateway!.gatewayId }));
    vi.mocked(h.deps.readOpenClawBuild).mockImplementation(async gatewayId => gatewayId === fromGatewayId
      ? { ...verifiedBuild(1), ...sourceRelease, observedSharedPod: source }
      : { ...verifiedBuild(2), ...targetRelease, observedSharedPod: target });
    vi.mocked(h.client.scheduler).mockImplementation(async ({ migrationId, phase }) => {
      order.push(phase);
      return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true,
        snapshot: { version: 1, operationId: migrationId, agentIds: ["octogee-alice-coach"], jobs: [], scratch: [] } };
    });
    vi.mocked(h.client.resume).mockImplementation(async ({ role }) => { if (role === "target") order.push("ingress"); });
    const onRestore = async () => {
      order.push("restore");
      expect(await store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing" });
      expect(await store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "migrating" });
      const journal = (await store.journal.operations.get(operationId))!;
      await store.journal.operations.patch(operationId, { restoreAttempt: { ...journal.restoreAttempt,
        freshRuntimeStoreReceipt: { podUid: target.uid, boundAt: 5_000, anchors: [{ storeId: "fresh" }] },
      } });
      return { migrationId: "mig-op-1", slug, restored: true, steps: [] };
    };
    vi.mocked(h.client.restoreTarget).mockImplementation(onRestore);
    h.ctx.withUserRestoreFence = async (scope, work) => {
      const state = { store, now: () => new Date(5_000) };
      const dispatch = await beginUserRestore(state, { ...scope, operationId, claimStartedAt: 4_000, attemptId: "resume" }, { resume: true });
      await work();
      await acknowledgeUserRestore(state, dispatch);
      order.push("ack");
    };
    return { h, owner, operation, store, uid, fromGatewayId, toGatewayId, order };
  }

  it.each([false, true])("repairs a legacy Builder return and finishes the original Shared restore (parked=%s)", async parked => {
    const { h, owner, operation, store, uid, fromGatewayId, toGatewayId } = await fixture();
    const { runStalledOperationObserverTick } = await import("../operation-stall.js");
    const { waitingForSharedStores } = await import("../operation-queue.js");
    const handler = createMigrateUserHandler(h.deps);
    const error = "409 fresh_runtime_store_conflict";
    vi.mocked(h.client.restoreTarget).mockRejectedValueOnce(new Error(error));
    expect(await handler(operation, h.ctx)).toMatchObject({ success: false });
    const dispatch = (await store.journal.operations.get(operation.id))!.restoreAttempt!;
    const builder = "builder-alice";
    const slug = "alice";
    await store.journal.operations.create(mkOp({ id: "return", inputUid: uid, origin: "automatic", status: "succeeded",
      createdAt: 100, startedAt: 200, completedAt: 600, cutoverCommittedAt: 510,
      input: { uid, userSlug: slug, source: "builder-activation-lease", fromGatewayId: builder, toGatewayId: fromGatewayId },
      schedulerHandoff: { uid, slug, migrationId: "mig-return:scheduler:1:claim:200", fromGatewayId: builder, toGatewayId: fromGatewayId,
        forwardRecovery: { phase: "source-flushed", schemaVersion: 1, sourceEpoch: 3 } },
      steps: [{ name: "transfer-agent-store", status: "done", startedAt: 300, completedAt: 450 }] }));
    const source = (await store.gateways.assignments.get(fromGatewayId, uid))!;
    await store.gateways.assignments.put({ ...source, createdAt: 500 });
    await store.users.agentStores.put(uid, { kind: "agent", agentId: "octogee-alice-coach", storeId: "old",
      schema: "old_schema", gatewayId: builder, assignmentEpoch: 3, generation: null, recordedAt: 400 });
    if (parked) {
      await store.journal.operations.patch(operation.id, { status: "pending", startedAt: null, firstStartedAt: 4_000, attempts: 4,
        attemptHistory: [{ attempt: 4, startedAt: 4_000, completedAt: 4_500, error, classification: "transient", steps: [] }],
        stallPark: { parkedAt: 4_900, reason: "repeated-failure", repeatedError: error, lastError: error, attempts: 4,
          consecutiveFailures: 4, stuckSince: 4_000, stalledSince: 4_500, queuedBehind: [], auditId: "park" } });
      const messages: string[] = [];
      const observe = () => runStalledOperationObserverTick({ store, namespace: "test", now: () => 5_000,
        log: message => messages.push(message), verifySharedStores: owner.verifySharedStores });
      const blocked = (await store.journal.operations.get(operation.id))!;
      expect(waitingForSharedStores(blocked, 5_000)).toBe(true);
      expect(waitingForSharedStores({ ...blocked, restoreAttempt: { ...dispatch, freshRuntimeStoreReceipt: {} } }, 5_000)).toBe(false);
      expect(await observe(), messages.join(" ")).toEqual([]);
      const resumed = (await store.journal.operations.get(operation.id))!;
      expect(resumed.stallPark).toMatchObject({ resumedBy: "fleet-controller", resumedAt: 5_000 });
      expect(await store.journal.audits.get(resumed.stallPark!.resumeAuditId!)).toMatchObject({ status: "completed" });
      await observe();
      await store.journal.operations.patch(operation.id, { status: "running", startedAt: 4_000 });
    }
    expect(await handler(operation, h.ctx)).toMatchObject({ success: true });
    expect(owner.verifySharedStores).toHaveBeenCalledTimes(1);
    expect(owner.exclude).toHaveBeenCalledTimes(1);
    expect((await store.journal.operations.get(operation.id))?.restoreAttempt?.attemptId).toBe(dispatch.attemptId);
    expect(await store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "serving", epoch: 5 });
  });

  it("stages disabled declarations inside the scheduler snapshot without calling cron.add while held and restores full delivery after ingress and activate", async () => {
    const { h, operation, store, uid, order } = await fixture();
    const agentId = "octogee-alice-coach";
    const coachChannelId = "c".repeat(26);
    const monitorKey = `octogee:coach-monitor:${agentId}`;
    const schedulerMigrationId = "mig-op-1-declarations";
    const savedJobs = [
      { id: "monitor-enabled", agentId, enabled: true, declarationKey: monitorKey },
    ];
    const openclaw = createOpenClawMigrationHoldMock();
    vi.mocked(h.deps.readUserSnapshot).mockImplementation(async () => ({
      ...SNAPSHOT,
      gatewayId: (await store.users.records.get(uid))!.gateway!.gatewayId,
      channels: [{ scope: "workspace", kind: "coach-dm", channelId: coachChannelId }],
    }));
    vi.mocked(h.client.scheduler).mockImplementation(async request => {
      order.push(request.phase);
      if (request.phase === "export") {
        return {
          operationId: request.migrationId, phase: request.phase, agentIds: [agentId], drained: true,
          snapshot: {
            version: 1, operationId: request.migrationId, agentIds: [agentId], jobs: savedJobs,
            scratch: [{ jobId: "monitor-enabled", content: "state-1", revision: 1, updatedAtMs: 1_000, sourceSha256: null }],
          },
        };
      }
      return openclaw.handleScheduler(request);
    });
    let accountEnabled = false;
    vi.mocked(h.client.resume).mockImplementation(async ({ role }) => {
      if (role === "target") {
        accountEnabled = true;
        order.push("ingress");
      }
    });
    const scheduleRequests: Array<{ accountEnabled: boolean; records: unknown }> = [];
    vi.mocked(h.client.schedules).mockImplementation(async request => {
      order.push(`schedules:${accountEnabled ? "active" : "dormant"}`);
      if (request.op === "restore") {
        openclaw.assertNoHeldAgents(request.records);
        scheduleRequests.push({ accountEnabled, records: structuredClone(request.records) });
        for (const rec of request.records) {
          const delivery = rec.job.delivery as { mode?: string } | undefined;
          if (!accountEnabled && delivery?.mode === "announce") {
            return {
              migrationId: request.migrationId, slug: request.slug, op: "restore", created: 0, existing: 0,
              failed: [{ name: String(rec.job.name), agentId: rec.agentId, sourceJobId: rec.sourceJobId,
                error: 'delivery.accountId: account "alice-coach" is disabled for channel mattermost', retryable: false }],
            };
          }
        }
      }
      return { migrationId: request.migrationId, slug: request.slug, op: "restore", created: 1, existing: 0, failed: [] };
    });

    await expect(createMigrateUserHandler(h.deps)(operation, h.ctx)).resolves.toMatchObject({ success: true, rolledBack: false });

    expect(order).toEqual(["export", "preflight", "exclude", "restore", "abort", "stage", "ack", "ingress", "activate", "schedules:active"]);
    expect(h.client.scheduler).toHaveBeenCalledWith(expect.objectContaining({
      migrationId: "mig-op-1", phase: "abort", agentIds: [agentId],
    }));
    expect(h.client.scheduler).toHaveBeenCalledWith(expect.objectContaining({
      migrationId: schedulerMigrationId,
      phase: "stage",
      snapshot: expect.objectContaining({
        operationId: schedulerMigrationId,
        jobs: [expect.objectContaining({ id: "monitor-enabled", agentId, enabled: false, declarationKey: monitorKey })],
        scratch: [{ jobId: "monitor-enabled", content: "state-1", revision: 1, updatedAtMs: 1_000, sourceSha256: null }],
      }),
    }));
    expect(h.client.scheduler).toHaveBeenCalledWith(expect.objectContaining({
      migrationId: schedulerMigrationId, phase: "activate",
    }));
    expect(scheduleRequests).toHaveLength(1);
    expect(scheduleRequests[0]).toMatchObject({
      accountEnabled: true,
      records: [{
        sourceJobId: "monitor-enabled",
        scratch: "state-1",
        job: {
          enabled: true,
          delivery: { mode: "announce", channel: "mattermost", accountId: "alice-coach", to: `channel:${coachChannelId}` },
        },
      }],
    });
  });

  it("recovers cleanly when retrying an automatic Shared rebuild whose prior attempt already staged a legacy mig-op-1 hold", async () => {
    const { h, operation, store, uid, order } = await fixture();
    const agentId = "octogee-alice-coach";
    const coachChannelId = "d".repeat(26);
    const monitorKey = `octogee:coach-monitor:${agentId}`;
    const schedulerMigrationId = "mig-op-1-declarations";
    const savedJobs = [{ id: "monitor-enabled", agentId, enabled: true, declarationKey: monitorKey }];
    // Pre-seed target OpenClaw with the exact stale state left by a pre-fix attempt:
    // mig-op-1 was staged with jobs: [] and still holds octogee-alice-coach.
    const openclaw = createOpenClawMigrationHoldMock({
      migrations: [{
        operationId: "mig-op-1",
        status: "staged",
        agentIds: [agentId],
        snapshotDigest: JSON.stringify({ version: 1, operationId: "mig-op-1", agentIds: [agentId], jobs: [], scratch: [] }),
      }],
    });
    vi.mocked(h.deps.readUserSnapshot).mockImplementation(async () => ({
      ...SNAPSHOT,
      gatewayId: (await store.users.records.get(uid))!.gateway!.gatewayId,
      channels: [{ scope: "workspace", kind: "coach-dm", channelId: coachChannelId }],
    }));
    vi.mocked(h.client.scheduler).mockImplementation(async request => {
      order.push(`${request.phase}:${request.migrationId}`);
      if (request.phase === "export") {
        return {
          operationId: request.migrationId, phase: request.phase, agentIds: [agentId], drained: true,
          snapshot: {
            version: 1, operationId: request.migrationId, agentIds: [agentId], jobs: savedJobs,
            scratch: [{ jobId: "monitor-enabled", content: "state-1", revision: 1, updatedAtMs: 1_000, sourceSha256: null }],
          },
        };
      }
      return openclaw.handleScheduler(request);
    });
    vi.mocked(h.client.schedules).mockImplementation(async request => {
      order.push("schedules");
      if (request.op === "restore") openclaw.assertNoHeldAgents(request.records);
      return { migrationId: request.migrationId, slug: request.slug, op: "restore", created: 1, existing: 0, failed: [] };
    });
    // Fail verifyTarget once right after stage-durable-scheduler to also prove same-id stage retry idempotency.
    const checks = { customerDir: true, coachWired: true, mountMarked: true };
    vi.mocked(h.client.verifyTarget)
      .mockResolvedValueOnce({ migrationId: "mig-op-1", slug: "alice", ready: false, checks })
      .mockResolvedValue({ migrationId: "mig-op-1", slug: "alice", ready: true, checks });

    const handler = createMigrateUserHandler(h.deps);
    const first = await handler(operation, h.ctx);
    expect(first).toMatchObject({ success: false, rolledBack: false, error: expect.stringContaining("target is not ready") });
    expect(openclaw.fences.get(agentId)).toBe(schedulerMigrationId);
    expect(openclaw.migrations.get("mig-op-1")?.status).toBe("aborted");

    // Simulate legacy retry where targetSchedulerMigrationId wasn't saved yet before the retry, then retry again.
    const pendingOp = (await store.journal.operations.get(operation.id))!;
    const { targetSchedulerMigrationId: _omitted, ...legacyRecovery } = pendingOp.sourceRuntimeRecovery!;
    await store.journal.operations.patch(operation.id, { sourceRuntimeRecovery: legacyRecovery });
    order.length = 0;

    const second = await handler((await store.journal.operations.get(operation.id))!, h.ctx);
    expect(second).toMatchObject({ success: true, rolledBack: false });
    expect(order).toEqual([
      "restore",
      "abort:mig-op-1",
      `stage:${schedulerMigrationId}`,
      "ack",
      "ingress",
      `activate:${schedulerMigrationId}`,
      "schedules",
    ]);
    expect(openclaw.fences.size).toBe(0);
    expect(openclaw.migrations.get(schedulerMigrationId)?.status).toBe("activated");
  });

  it.each(["old source", "ineligible target"] as const)("refuses an %s before writing or quiescing the source", async (refusal) => {
    const { h, owner, operation, store, uid, fromGatewayId, toGatewayId } = await fixture();
    await store.gateways.assignments.patch(fromGatewayId, uid, { state: "serving", updatedByOperationId: null });
    await store.users.records.setFence(uid, "migration", { clear: true });
    const unarmed = { ...operation, input: { uid, userSlug: "alice", fromGatewayId, toGatewayId, source: "continuous-placement-policy" } };
    await store.journal.operations.patch(operation.id, { input: unarmed.input });
    vi.mocked(h.deps.readUser).mockResolvedValue({ slug: "alice", currentGatewayId: fromGatewayId });
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ epoch: 4, release: 1, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "shared" });
    if (refusal === "old source") {
      vi.mocked(owner.assertSourceCapability).mockRejectedValueOnce(new Error("source lacks durable exclusion receipt support"));
    } else {
      vi.mocked(owner.assertTargetEligibility).mockRejectedValueOnce(new SharedRuntimeReentryUnavailableError("Shared destination already released this tenant's local runtime"));
    }
    await expect(createMigrateUserHandler(h.deps)(unarmed, h.ctx)).resolves.toMatchObject({
      success: false, error: expect.stringContaining(refusal === "old source" ? "durable exclusion receipt support" : "already released"),
    });
    expect(owner.assertSourceCapability).toHaveBeenCalledTimes(1);
    expect(owner.assertTargetEligibility).toHaveBeenCalledTimes(refusal === "old source" ? 0 : 1);
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(owner.exclude).not.toHaveBeenCalled();
    expect((await store.journal.operations.get(operation.id))?.input.durableRebuild).toBeUndefined();
    expect(await store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "serving" });
  });

  it("does not fall through into live handoff when an operator-authorized retry now sees matching builds", async () => {
    const { h, owner, operation, store, uid, fromGatewayId, toGatewayId } = await fixture();
    await store.gateways.assignments.patch(fromGatewayId, uid, { state: "serving" });
    await store.users.records.setFence(uid, "migration", { clear: true });
    const unarmed = { ...operation, input: { uid, userSlug: "alice", fromGatewayId, toGatewayId,
      source: "continuous-placement-policy", sharedRebuildRetryOf: "previous-placement" } };
    await store.journal.operations.patch(operation.id, { input: unarmed.input });
    vi.mocked(h.deps.readUser).mockResolvedValue({ slug: "alice", currentGatewayId: fromGatewayId });
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ epoch: 4, release: 1, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "shared" });
    const pair = (await h.deps.readOpenClawBuild(fromGatewayId, 1))!;
    vi.mocked(h.deps.readOpenClawBuild).mockResolvedValue(pair);
    await expect(createMigrateUserHandler(h.deps)(unarmed, h.ctx)).resolves.toMatchObject({
      success: false, error: "Shared rebuild retry requires the exact durable-rebuild writer pair",
    });
    expect(owner.assertSourceCapability).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect(h.client.transferState).not.toHaveBeenCalled();
    expect((await store.gateways.assignments.get(fromGatewayId, uid))?.state).toBe("serving");
  });

  it("classifies missing historical native authority as terminal before taking custody", async () => {
    const { h, owner, operation, store, uid, fromGatewayId, toGatewayId } = await fixture();
    const slug = "alice";
    const id = continuousPlacementMigrationOperationId({ uid, builderSlug: slug, fromGatewayId, toGatewayId, sourceAssignmentEpoch: 4 });
    await store.gateways.assignments.patch(fromGatewayId, uid, { state: "serving", updatedByOperationId: null });
    await store.users.records.setFence(uid, "migration", { clear: true });
    const disk = { id: "100", projectId: "fixture", zone: "test-zone", name: "home", sizeGb: 20,
      diskType: "pd-balanced" as const, source: "projects/fixture/zones/test-zone/disks/home" };
    await store.users.records.patch(uid, { home: { homeDisk: disk } });
    await store.users.records.setFence(uid, "pendingNativeSchedulerRetirement", {
      uid, slug, returnOperationId: "missing-prior-return", migrationId: "mig-missing-prior-return",
      sourceGatewayId: "prior-native", sharedGatewayId: "prior-shared", instanceName: "prior-vm", instanceId: "200",
      zone: disk.zone, homeDiskId: disk.id, homeDiskSource: disk.source, completedAt: 200, cutoverCommittedAt: 100,
    });
    const unarmed = { ...operation, id, input: { uid, userSlug: slug, fromGatewayId, toGatewayId, source: "continuous-placement-policy" } };
    await store.journal.operations.create(unarmed);
    vi.mocked(h.deps.readUser).mockResolvedValue({ slug, currentGatewayId: fromGatewayId });
    vi.mocked(h.deps.resolveSourcePlacement).mockResolvedValue({ epoch: 4, release: 1, assignmentMode: "assigned", gatewayClass: "shared" });
    vi.mocked(h.deps.resolveTargetPlacement).mockResolvedValue({ ok: true, release: 2, gatewayClass: "shared" });

    const result = await createMigrateUserHandler(h.deps)(unarmed, h.ctx);
    expect(result.error).toBe("automatic Shared rebuild requires the prior native retirement journal");
    expect(classifyOperationFailure(result.error)).toBe("terminal");
    expect(buildOperationCompletionUpdate({ op: unarmed, result, steps: [], now: 5_000 })).toMatchObject({ status: "failed" });
    expect(owner.exclude).not.toHaveBeenCalled();
    expect(h.client.quiesce).not.toHaveBeenCalled();
    expect((await store.journal.operations.get(id))?.input.durableRebuild).toBeUndefined();
    expect(await store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "serving", epoch: 4 });
  });

  it.each(["ineligible", "existing", "created", "changed-authority", "changed-head"] as const)(
    "keeps the signed flush authoritative for %s initial config",
    async (scenario) => {
      const { h, owner, operation, uid } = await fixture();
      const original = { startedAt: 1_000, gitCreatedAt: 2_000 };
      const admission = vi.spyOn(initialConfigAdmission, "readInitialSharedConfigSource")
        .mockResolvedValueOnce(scenario === "ineligible" ? null : original)
        .mockResolvedValueOnce(scenario === "changed-authority" ? null : original);
      owner.initializeSharedSystemConfig = vi.fn(async () => {
        if (scenario === "existing") return null;
        return scenario === "changed-head" ? "f".repeat(40) : SOURCE_SYSTEM_CONFIG_COMMIT;
      });
      try {
        const result = await createMigrateUserHandler(h.deps)(operation, h.ctx);
        if (scenario === "changed-authority" || scenario === "changed-head") {
          expect(result).toMatchObject({ success: false, rolledBack: true, output: {
            sourceRecoveryReason: expect.stringContaining(scenario === "changed-authority" ? "authority changed" : "canonical config"),
          } });
          expect(owner.exclude).not.toHaveBeenCalled();
        } else {
          expect(result).toMatchObject({ success: true });
        }
        if (scenario === "ineligible") expect(owner.initializeSharedSystemConfig).not.toHaveBeenCalled();
        else expect(owner.initializeSharedSystemConfig).toHaveBeenCalledExactlyOnceWith(uid, { slug: "alice", ...original });
        expect(h.client.flushGateway).toHaveBeenCalledTimes(scenario === "changed-authority" ? 0 : 1);
      } finally {
        admission.mockRestore();
      }
    },
  );

  it("restores only the selected tenant and releases effects after atomic acknowledgement", async () => {
    const { h, operation, store, uid, fromGatewayId, toGatewayId, order } = await fixture();
    const result = await createMigrateUserHandler(h.deps)(operation, h.ctx);
    expect(result.error).toBeUndefined();
    expect(result).toMatchObject({ success: true });
    expect(order).toEqual(["export", "preflight", "exclude", "restore", "abort", "stage", "ack", "ingress", "activate"]);
    expect(await store.gateways.assignments.get(fromGatewayId, uid)).toBeNull();
    expect(await store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "serving", epoch: 5 });
    expect(await store.gateways.assignments.get(fromGatewayId, "uid-bob")).toMatchObject({ state: "serving", epoch: 4 });
    expect(await store.gateways.assignments.get(toGatewayId, "uid-joe")).toMatchObject({ state: "serving", epoch: 4 });
  });

  it("keeps ingress and schedules fenced when the destination pod is replaced after source exclusion", async () => {
    const { h, owner, operation, store, uid, fromGatewayId, toGatewayId, order } = await fixture();
    const exclude = owner.exclude;
    const original = (await store.fleetRegistry.get(toGatewayId))!.kubernetes!;
    owner.exclude = async request => {
      await exclude(request);
      const current = (await store.fleetRegistry.get(toGatewayId))!.kubernetes!;
      await store.fleetRegistry.patch(toGatewayId, { kubernetes: { ...current, pods: current.pods!.map(pod => ({ ...pod, uid: "replacement" })) } });
    };
    await expect(createMigrateUserHandler(h.deps)(operation, h.ctx)).resolves.toMatchObject({
      success: false, rolledBack: false, output: { durableRebuildFencePending: true },
    });
    expect(order).toEqual(["export", "preflight", "exclude"]);
    expect(await store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing" });
    expect(await store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
    expect(h.client.resume).not.toHaveBeenCalled();
    const pending = (await store.journal.operations.get(operation.id))!;
    expect(pending.sourceRuntimeRecovery?.sharedSourceExclusionConfirmed).toBeDefined();
    await store.fleetRegistry.patch(toGatewayId, { kubernetes: original });
    owner.exclude = vi.fn(async () => { throw new Error("the completed exclusion must not be dispatched again"); });
    await expect(createMigrateUserHandler(h.deps)(pending, h.ctx)).resolves.toMatchObject({ success: true });
    expect(owner.exclude).not.toHaveBeenCalled();
  });

  it("restores only the original source when the target preflight fails before exclusion", async () => {
    const { h, owner, operation, store, uid, fromGatewayId, toGatewayId, order } = await fixture();
    vi.mocked(owner.preflight).mockRejectedValueOnce(new Error("stale destination baseline"));
    await expect(createMigrateUserHandler(h.deps)(operation, h.ctx)).resolves.toMatchObject({
      success: false, rolledBack: true, output: { sourceRecoveryReason: expect.stringContaining("stale destination baseline") },
    });
    expect(order).toEqual(["export", "resume"]);
    expect(await store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "serving", epoch: 4 });
    expect(await store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
    expect(owner.exclude).not.toHaveBeenCalled();
  });

  it("leaves the target non-serving on restore failure and retraces no source work on retry", async () => {
    const { h, operation, store, uid, fromGatewayId, toGatewayId, order } = await fixture();
    vi.mocked(h.client.restoreTarget).mockRejectedValueOnce(new Error("native restoration unavailable"));
    const run = createMigrateUserHandler(h.deps);
    await expect(run(operation, h.ctx)).resolves.toMatchObject({ success: false, rolledBack: false });
    expect(order).toEqual(["export", "preflight", "exclude"]);
    expect(await store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing" });
    expect(await store.gateways.assignments.get(toGatewayId, uid)).toMatchObject({ state: "migrating" });
    await expect(run((await store.journal.operations.get(operation.id))!, h.ctx)).resolves.toMatchObject({ success: true });
    expect(order).toEqual(["export", "preflight", "exclude", "restore", "abort", "stage", "ack", "ingress", "activate"]);
  });

  it("restores source agent-store ownership during pre-exclusion recovery when the source pod is not-ready", async () => {
    const { h, owner, operation, store, uid, fromGatewayId, toGatewayId, order } = await fixture();
    const originalK8s = (await store.fleetRegistry.get(fromGatewayId))!.kubernetes!;
    await store.fleetRegistry.patch(fromGatewayId, {
      kubernetes: { ...originalK8s, status: "not-ready", readyPods: 0 },
    });
    vi.mocked(h.client.flushGateway).mockRejectedValueOnce(new Error("permission denied for schema octogee_agent_test"));
    h.deps.prepareMigrationAgentStores = vi.fn(async (gatewayId, slug, authority) => {
      await authority?.assertCurrent();
      order.push(`restore-stores:${gatewayId}:${slug}`);
      await store.fleetRegistry.patch(fromGatewayId, {
        kubernetes: { ...originalK8s, status: "ready", readyPods: 1 },
      });
    });

    await expect(createMigrateUserHandler(h.deps)(operation, h.ctx)).resolves.toMatchObject({
      success: false,
      rolledBack: true,
      output: { sourceRecoveryReason: expect.stringContaining("permission denied") },
    });
    expect(h.deps.prepareMigrationAgentStores).toHaveBeenCalledWith(
      fromGatewayId,
      "alice",
      expect.objectContaining({ expectedUserUid: uid, assertCurrent: expect.any(Function) }),
    );
    expect(order).toEqual(["export", `restore-stores:${fromGatewayId}:alice`, "resume"]);
    expect(await store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "serving", epoch: 4 });
    expect(await store.gateways.assignments.get(toGatewayId, uid)).toBeNull();
    expect(owner.exclude).not.toHaveBeenCalled();
  });

  it("keeps strict readiness on rollback start while still healing source agent-store ownership when readyPods stays 0", async () => {
    const { h, operation, store, uid, fromGatewayId } = await fixture();
    const originalK8s = (await store.fleetRegistry.get(fromGatewayId))!.kubernetes!;
    await store.fleetRegistry.patch(fromGatewayId, {
      kubernetes: { ...originalK8s, status: "not-ready", readyPods: 0 },
    });
    vi.mocked(h.client.flushGateway).mockRejectedValueOnce(new Error("permission denied for schema octogee_agent_test"));
    h.deps.prepareMigrationAgentStores = vi.fn(async (_gatewayId, _slug, authority) => {
      await authority?.assertCurrent();
    });

    await expect(createMigrateUserHandler(h.deps)(operation, h.ctx)).resolves.toMatchObject({
      success: false,
      rolledBack: false,
      output: { durableRebuildFencePending: true },
    });
    expect(h.deps.prepareMigrationAgentStores).toHaveBeenCalledWith(
      fromGatewayId,
      "alice",
      expect.objectContaining({ expectedUserUid: uid }),
    );
    expect(h.client.resume).not.toHaveBeenCalled();
    expect(await store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing", epoch: 4 });
  });

  it.each(["sharedSourceExclusionStarted", "restoreAttempt", "cutoverCommittedAt"] as const)(
    "does not call prepareMigrationAgentStores during recovery after %s is set",
    async boundary => {
      const { h, owner, operation, store, uid, fromGatewayId } = await fixture();
      const prepare = vi.fn(async () => undefined);
      h.deps.prepareMigrationAgentStores = prepare;

      if (boundary === "sharedSourceExclusionStarted") {
        owner.exclude = vi.fn(async () => {
          throw new Error("source exclude rpc failed after start");
        });
      } else if (boundary === "restoreAttempt") {
        vi.mocked(h.client.restoreTarget).mockRejectedValueOnce(new Error("restore failed"));
      } else {
        vi.mocked(h.client.resume).mockImplementationOnce(async ({ role }) => {
          if (role === "target") throw new Error("target ingress release failed after cutover");
        });
      }

      await expect(createMigrateUserHandler(h.deps)(operation, h.ctx)).resolves.toMatchObject({
        success: false,
        rolledBack: false,
        output: { durableRebuildFencePending: true },
      });
      expect(prepare).not.toHaveBeenCalled();
      if (boundary === "cutoverCommittedAt") {
        expect((await store.journal.operations.get(operation.id))?.cutoverCommittedAt).toBeDefined();
      } else if (boundary === "restoreAttempt") {
        expect((await store.journal.operations.get(operation.id))?.restoreAttempt).toBeDefined();
      } else {
        expect((await store.journal.operations.get(operation.id))?.sourceRuntimeRecovery?.sharedSourceExclusionStarted).toBeDefined();
        expect(await store.gateways.assignments.get(fromGatewayId, uid)).toMatchObject({ state: "quiescing" });
      }
    },
  );

  it("completes full arm -> save -> preflight(A) -> exclude -> reserve(A) -> restore-fail -> stall-park -> HTTP retarget(B) -> resume -> cutover(B) and frees A to retire", async () => {
    const h = mkDeps();
    const now = Date.now();
    const uid = "uid-alice";
    const slug = "alice";
    const fromGatewayId = "shared-src";
    const brokenTargetId = "shared-target-a";
    const healthyTargetId = "shared-target-b";
    const sourceEpoch = 4;
    const operationId = continuousPlacementMigrationOperationId({
      uid, builderSlug: slug, fromGatewayId, toGatewayId: brokenTargetId, sourceAssignmentEpoch: sourceEpoch,
    });
    const migrationId = `mig-${operationId}`;
    const workspaceCommits = { workspace: "b".repeat(40) };
    const sourceArtifact = { imageRepository: "registry.example/gateway", imageTag: `b1e0123@sha256:${"1".repeat(64)}`, openclawSourceSha: "b".repeat(40) };
    const brokenArtifact = { imageRepository: "registry.example/gateway", imageTag: `c0e0123@sha256:${"2".repeat(64)}`, openclawSourceSha: "c".repeat(40) };
    const healthyArtifact = { imageRepository: "registry.example/gateway", imageTag: `d0e0123@sha256:${"3".repeat(64)}`, openclawSourceSha: "d".repeat(40) };
    const sourceRelease = { release: 1, openclawSourceSha: sourceArtifact.openclawSourceSha, payloadHash: releasePayloadHash(sourceArtifact) };
    const brokenRelease = { release: 2, openclawSourceSha: brokenArtifact.openclawSourceSha, payloadHash: releasePayloadHash(brokenArtifact) };
    const healthyRelease = { release: 3, openclawSourceSha: healthyArtifact.openclawSourceSha, payloadHash: releasePayloadHash(healthyArtifact) };
    const sourcePod = { uid: "source-pod", name: "src-pod-0" };
    const brokenPod = { uid: "broken-pod", name: "target-a-pod-0" };
    const healthyPod = { uid: "healthy-pod", name: "target-b-pod-0" };
    const rootDoc = (gatewayId: string, release: number, desiredStatus = "running") => ({
      gatewayId, gatewayClass: "shared", imageProfile: "standard", desiredStatus,
      latestRelease: release, liveRelease: release, desiredRelease: release,
      createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test",
      configSchemaVersion: 1, sizingTier: "s", sizingProfile: "hobby", profile: null, gcpProject: null,
      gatewayContainerSecurityContext: null, serviceAccountName: null, serviceAccount: null, builderAccess: null,
      ownerUid: null, builderSlug: null, modelBrokerLimits: null,
    });
    const runtimeDoc = (gatewayId: string, pod: typeof sourcePod, build: typeof sourceRelease) => ({
      docKind: "runtime", gatewayId, runtime: "cluster", release: build.release, lifecycle: "serving",
      heartbeat: { status: "ready", lastHeartbeatAt: now - 100, mountedCustomers: [] },
      openclawHealthyBuild: build.openclawSourceSha,
      kubernetes: {
        observedAt: now - 100, status: "ready", totalPods: 1, readyPods: 1,
        pods: [{ ...pod, nodeName: "node", replicaSetUid: "rs", instanceId: null, nodePool: null }],
      },
    });
    const store = createDocumentFixtureStore({
      [`gateways/${fromGatewayId}`]: rootDoc(fromGatewayId, 1, "draining"),
      [`gateways/${brokenTargetId}`]: rootDoc(brokenTargetId, 2),
      [`gateways/${healthyTargetId}`]: rootDoc(healthyTargetId, 3),
      [`gateways/${fromGatewayId}/releases/1`]: { gatewayId: fromGatewayId, release: 1, payload: sourceArtifact, payloadHash: sourceRelease.payloadHash },
      [`gateways/${brokenTargetId}/releases/2`]: { gatewayId: brokenTargetId, release: 2, payload: brokenArtifact, payloadHash: brokenRelease.payloadHash },
      [`gateways/${healthyTargetId}/releases/3`]: { gatewayId: healthyTargetId, release: 3, payload: healthyArtifact, payloadHash: healthyRelease.payloadHash },
      [`glmGateways/${fromGatewayId}`]: runtimeDoc(fromGatewayId, sourcePod, sourceRelease),
      [`glmGateways/${brokenTargetId}`]: runtimeDoc(brokenTargetId, brokenPod, brokenRelease),
      [`glmGateways/${healthyTargetId}`]: runtimeDoc(healthyTargetId, healthyPod, healthyRelease),
      [`gateways/${fromGatewayId}/assignments/${uid}`]: {
        uid, slug, gatewayId: fromGatewayId, source: "migrate-user", state: "serving",
        epoch: sourceEpoch, createdAt: 1, updatedAt: now - 1_000, updatedByOperationId: null,
      },
      [`users/${uid}`]: {
        username: slug,
        provisioning: { status: "complete", openclaw: { slug, status: "complete", gatewayId: fromGatewayId } },
        workspaceCheckpoint: { gatewayId: fromGatewayId, assignmentEpoch: sourceEpoch, observedAt: now, commits: workspaceCommits },
      },
    });
    const attempt1StartedAt = now - 500;
    const unarmedOp = mkOp({
      id: operationId, gatewayId: brokenTargetId, inputUid: uid, origin: "automatic",
      createdBy: "glm-controller-placement-policy", status: "running", createdAt: now - 600,
      startedAt: attempt1StartedAt,
      input: { uid, userSlug: slug, fromGatewayId, toGatewayId: brokenTargetId, source: "continuous-placement-policy" },
    });
    await store.journal.operations.create(unarmedOp);

    let clock = now;
    let activeClaimStartedAt = attempt1StartedAt;
    const events: string[] = [];
    await store.users.agentStores.put(uid, { kind: "agent", agentId: "octogee-alice-coach", storeId: "old",
      schema: "old_schema", gatewayId: fromGatewayId, assignmentEpoch: sourceEpoch, generation: null, recordedAt: 1 });
    const owner: NonNullable<MigrateUserDeps["automaticSharedRuntime"]> = {
      verifySharedStores: vi.fn(async (_proof, commit) => commit()),
      store,
      withRuntimeLock: work => work(),
      assertSourceCapability: vi.fn(async () => undefined),
      assertTargetEligibility: vi.fn(async () => undefined),
      podUrl: vi.fn(async gatewayId => gatewayId),
      sourceRecoveryUrl: vi.fn(async gatewayId => gatewayId),
      preflight: vi.fn(async ({ gatewayId }) => {
        events.push(`preflight:${gatewayId}`);
        return { configRevision: SOURCE_SYSTEM_CONFIG_COMMIT, skippedSettings: [] };
      }),
      exclude: vi.fn(async ({ gatewayId }) => {
        events.push(`exclude:${gatewayId}`);
      }),
    };
    h.deps.automaticSharedRuntime = owner;
    h.deps.now = () => clock;
    h.deps.genMigrationId = id => `mig-${id}`;
    h.deps.readUser = vi.fn(async () => ({ slug, currentGatewayId: fromGatewayId }));
    h.deps.resolveSourcePlacement = vi.fn(async () => ({ epoch: sourceEpoch, release: 1, assignmentMode: "assigned" as const, gatewayClass: "shared" as const }));
    h.deps.resolveTargetPlacement = vi.fn(async () => ({ ok: true as const, release: 2, gatewayClass: "shared" as const }));
    h.deps.readDisklessRestoreAuthority = scope => readUserRestoreAuthoritySnapshot({ store, now: () => new Date(clock) }, scope);
    h.deps.readUserSnapshot = vi.fn(async () => ({ ...SNAPSHOT, gatewayId: (await store.users.records.get(uid))!.gateway!.gatewayId }));
    h.deps.readOpenClawBuild = vi.fn(async gatewayId => {
      if (gatewayId === fromGatewayId) return { ...verifiedBuild(1), ...sourceRelease, observedSharedPod: sourcePod };
      if (gatewayId === brokenTargetId) return { ...verifiedBuild(2), ...brokenRelease, observedSharedPod: brokenPod };
      return { ...verifiedBuild(3), ...healthyRelease, observedSharedPod: healthyPod };
    });
    h.client.quiesce = vi.fn(async ({ gatewayId }) => {
      events.push(`quiesce:${gatewayId}`);
      return { migrationId, slug, drained: true, runningCount: 0 };
    });
    h.client.flushGateway = vi.fn(async ({ gatewayId }) => {
      events.push(`flush:${gatewayId}`);
      await store.users.records.patch(uid, { workspaceCheckpoint: { gatewayId: fromGatewayId, assignmentEpoch: sourceEpoch, observedAt: clock, commits: workspaceCommits } });
      return { ok: true, migrationId, slug, durationMs: 1, systemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT, steps: [] };
    });
    h.client.scheduler = vi.fn(async ({ gatewayId, phase }) => {
      events.push(`scheduler:${phase}:${gatewayId}`);
      return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true,
        snapshot: { version: 1, operationId: migrationId, agentIds: ["octogee-alice-coach"], jobs: [], scratch: [] } };
    });
    h.client.verifyTarget = vi.fn(async ({ gatewayId }) => {
      events.push(`verify:${gatewayId}`);
      return { migrationId, slug, ready: true, checks: { customerDir: true, coachWired: true, mountMarked: true } };
    });
    h.client.resume = vi.fn(async ({ gatewayId, role }) => {
      events.push(`resume:${role ?? "source"}:${gatewayId}`);
    });
    h.client.restoreTarget = vi.fn(async ({ gatewayId }) => {
      events.push(`restore:${gatewayId}`);
      if (gatewayId === brokenTargetId) {
        throw new Error("broken build on target A: .released-shared-runtime");
      }
      const journal = (await store.journal.operations.get(operationId))!;
      await store.journal.operations.patch(operationId, {
        restoreAttempt: {
          ...journal.restoreAttempt,
          freshRuntimeStoreReceipt: { podUid: healthyPod.uid, boundAt: clock, anchors: [{ storeId: "fresh-b" }] },
        },
      });
      return { migrationId, slug, restored: true, steps: [] };
    });
    h.ctx.withUserRestoreFence = async (scope, work) => {
      const state = { store, now: () => new Date(clock) };
      const dispatch = await beginUserRestore(state, { ...scope, operationId, claimStartedAt: activeClaimStartedAt, attemptId: "resume" }, { resume: true });
      await work();
      await acknowledgeUserRestore(state, dispatch);
      events.push(`ack:${scope.gatewayId}`);
    };

    // 1. First attempt arms, saves source, preflights target A, excludes source, reserves target A, then fails restore-target on A.
    const firstResult = await createMigrateUserHandler(h.deps)(unarmedOp, h.ctx);
    expect(firstResult).toMatchObject({ success: false, rolledBack: false, output: { durableRebuildFencePending: true } });
    expect(events).toEqual([
      `quiesce:${fromGatewayId}`, `scheduler:export:${fromGatewayId}`, `flush:${fromGatewayId}`,
      `preflight:${brokenTargetId}`, `exclude:${fromGatewayId}`, `restore:${brokenTargetId}`,
    ]);
    expect(await store.gateways.assignments.get(brokenTargetId, uid)).toMatchObject({ state: "migrating", epoch: sourceEpoch + 1 });

    // 2. Operation hits stall-park after repeated failures on target A.
    const parkedAt = now + 50;
    await store.journal.operations.patch(operationId, {
      status: "pending", startedAt: null, attempts: 3, waitingOn: PARKED_OPERATION_WAITING_ON,
      stallPark: {
        parkedAt, reason: "repeated-failure", repeatedError: "broken build on target A",
        lastError: "broken build on target A", attempts: 3, consecutiveFailures: 3,
        stuckSince: attempt1StartedAt, stalledSince: now, queuedBehind: [], auditId: "audit-stall-park",
      },
    });

    // Target A cannot retire yet while migration is parked on it.
    await expect(claimGatewayRetirementInStore({
      store, gatewayId: brokenTargetId, operationId: "retire-a-blocked", now: now + 60, updatedBy: "operator",
      operation: { kind: "retire-gateway", status: "pending", origin: "operator", createdBy: "operator", createdAt: now + 60,
        startedAt: null, completedAt: null, steps: [], input: { gatewayId: brokenTargetId } },
    })).rejects.toThrow("user migration is in flight");

    // 3. Operator calls sanctioned POST /operations/:id/retarget-shared-rebuild via Admin Fleet Router.
    const app = express();
    app.use(express.json());
    app.use((req, _res, next) => { (req as { uid?: string }).uid = "operator-alice"; next(); });
    addAdminFleetRoutes(app, {
      accounts: noUserAccounts, store, logger: { info: vi.fn(), warn: vi.fn() },
      provisionGatewayAuthSecret: vi.fn(), listGatewayBuilds: vi.fn(),
      suspendAuthUser: vi.fn(), revokeConnectorGrantsForUser: vi.fn(),
    });
    const dryRes = await request(app).post(`/operations/${operationId}/retarget-shared-rebuild?dryRun=true`)
      .send({ toGatewayId: healthyTargetId, reason: "broken build on target A" }).expect(200);
    expect(dryRes.body).toMatchObject({ dryRun: true, plans: [{ kind: "retarget-shared-rebuild" }] });
    expect(await store.gateways.assignments.get(brokenTargetId, uid)).toMatchObject({ state: "migrating" });

    const retargetRes = await request(app).post(`/operations/${operationId}/retarget-shared-rebuild`)
      .send({ toGatewayId: healthyTargetId, reason: "broken build on target A" }).expect(202);
    expect(retargetRes.body).toMatchObject({
      operationId, oldTargetGatewayId: brokenTargetId, toGatewayId: healthyTargetId,
      park: { resumedBy: "operator-alice" },
    });

    // 4. Target A now has 0 assignments & 0 active operations and is free to retire!
    expect(await store.gateways.assignments.list(brokenTargetId)).toEqual([]);
    expect(await store.journal.operations.listByGateway(brokenTargetId)).toEqual([]);
    await expect(claimGatewayRetirementInStore({
      store, gatewayId: brokenTargetId, operationId: "retire-a-now", now: now + 80, updatedBy: "operator-alice",
      operation: { kind: "retire-gateway", status: "pending", origin: "operator", createdBy: "operator-alice", createdAt: now + 80,
        startedAt: null, completedAt: null, steps: [], input: { gatewayId: brokenTargetId } },
    })).resolves.toMatchObject({ version: 1 });

    // 5. Controller claims the resumed operation and runs resumeAutomaticSharedRebuild against target B.
    clock = now + 200;
    activeClaimStartedAt = clock;
    await store.journal.operations.patch(operationId, { status: "running", startedAt: activeClaimStartedAt });
    const resumedRecord = (await store.journal.operations.get(operationId))!;
    events.length = 0;
    const resumedResult = await createMigrateUserHandler(h.deps)(resumedRecord, h.ctx);
    expect(resumedResult.error).toBeUndefined();
    expect(resumedResult).toMatchObject({ success: true, rolledBack: false });
    expect(events).toEqual([
      `preflight:${healthyTargetId}`,
      `restore:${healthyTargetId}`,
      `scheduler:abort:${healthyTargetId}`,
      `scheduler:stage:${healthyTargetId}`,
      `verify:${healthyTargetId}`,
      `ack:${healthyTargetId}`,
      `resume:target:${healthyTargetId}`,
      `scheduler:activate:${healthyTargetId}`,
    ]);
    expect(await store.gateways.assignments.get(fromGatewayId, uid)).toBeNull();
    expect(await store.gateways.assignments.get(brokenTargetId, uid)).toBeNull();
    expect(await store.gateways.assignments.get(healthyTargetId, uid)).toMatchObject({ state: "serving", epoch: sourceEpoch + 1 });
    expect((await store.users.records.get(uid))?.gateway?.gatewayId).toBe(healthyTargetId);
    expect((await store.journal.operations.get(operationId))?.cutoverCommittedAt).toBe(clock);
  });

  it("retargets a parked automatic Shared rebuild after uncommitted freshRuntimeStoreReceipt reservation, cleans up old target stores, and completes on a healthy target", async () => {
    const h = mkDeps();
    const now = Date.now();
    const uid = "uid-alice";
    const slug = "alice";
    const fromGatewayId = "shared-source";
    const brokenTargetId = "shared-broken";
    const healthyTargetId = "shared-healthy";
    const sourceEpoch = 4;
    const operationId = continuousPlacementMigrationOperationId({
      uid, builderSlug: slug, fromGatewayId, toGatewayId: brokenTargetId, sourceAssignmentEpoch: sourceEpoch,
    });
    const migrationId = `mig-${operationId}`;
    const workspaceCommits = { workspace: "1".repeat(40) };
    const sourceArtifact = { imageRepository: "registry.example/gateway", imageTag: `b1e0123@sha256:${"1".repeat(64)}`, openclawSourceSha: "a".repeat(40) };
    const brokenArtifact = { imageRepository: "registry.example/gateway", imageTag: `c0e0123@sha256:${"2".repeat(64)}`, openclawSourceSha: "b".repeat(40) };
    const healthyArtifact = { imageRepository: "registry.example/gateway", imageTag: `d0e0123@sha256:${"3".repeat(64)}`, openclawSourceSha: "c".repeat(40) };
    const releaseOf = (release: number, a: typeof sourceArtifact) => ({ release, openclawSourceSha: a.openclawSourceSha, payloadHash: releasePayloadHash(a) });
    const sourceRelease = releaseOf(1, sourceArtifact);
    const brokenRelease = releaseOf(2, brokenArtifact);
    const healthyRelease = releaseOf(3, healthyArtifact);
    const sourcePod = { uid: "pod-source", name: "octogee-gateway-shared-source-0" };
    const brokenPod = { uid: "pod-broken", name: "octogee-gateway-shared-broken-0" };
    const healthyPod = { uid: "pod-healthy", name: "octogee-gateway-shared-healthy-0" };
    const sourceAnchorDoc = {
      agentId: "octogee-alice-coach",
      storeId: "11111111-2222-4333-8444-555555555555",
      schema: "octogee_agent_source1111111111",
      gatewayId: fromGatewayId,
      assignmentEpoch: sourceEpoch,
      recordedAt: now - 1_000,
    };
    const sourceAnchor = { kind: "agent" as const, ...sourceAnchorDoc, generation: null };
    const rootDoc = (gatewayId: string, release: number, desiredStatus = "running") => ({
      gatewayId, gatewayClass: "shared", imageProfile: "standard", desiredStatus,
      latestRelease: release, liveRelease: release, desiredRelease: release,
      createdAt: 1, createdBy: "test", updatedAt: 1, updatedBy: "test",
      configSchemaVersion: 1, sizingTier: "s", sizingProfile: "hobby", profile: null, gcpProject: null,
      gatewayContainerSecurityContext: null, serviceAccountName: null, serviceAccount: null, builderAccess: null,
      ownerUid: null, builderSlug: null, modelBrokerLimits: null,
    });
    const runtimeDoc = (gatewayId: string, pod: typeof sourcePod, rel: typeof sourceRelease) => ({
      docKind: "runtime", gatewayId, runtime: "cluster", release: rel.release, lifecycle: "serving",
      openclawHealthyBuild: rel.openclawSourceSha,
      heartbeat: { status: "ready", lastHeartbeatAt: now - 100, mountedCustomers: [] },
      kubernetes: {
        observedAt: now - 100, status: "ready", totalPods: 1, readyPods: 1,
        pods: [{ ...pod, nodeName: "node", replicaSetUid: "rs", instanceId: null, nodePool: null }],
      },
    });
    const store = createDocumentFixtureStore({
      [`gateways/${fromGatewayId}`]: rootDoc(fromGatewayId, 1, "draining"),
      [`gateways/${brokenTargetId}`]: rootDoc(brokenTargetId, 2),
      [`gateways/${healthyTargetId}`]: rootDoc(healthyTargetId, 3),
      [`gateways/${fromGatewayId}/releases/1`]: { gatewayId: fromGatewayId, release: 1, payload: sourceArtifact, payloadHash: sourceRelease.payloadHash },
      [`gateways/${brokenTargetId}/releases/2`]: { gatewayId: brokenTargetId, release: 2, payload: brokenArtifact, payloadHash: brokenRelease.payloadHash },
      [`gateways/${healthyTargetId}/releases/3`]: { gatewayId: healthyTargetId, release: 3, payload: healthyArtifact, payloadHash: healthyRelease.payloadHash },
      [`glmGateways/${fromGatewayId}`]: runtimeDoc(fromGatewayId, sourcePod, sourceRelease),
      [`glmGateways/${brokenTargetId}`]: runtimeDoc(brokenTargetId, brokenPod, brokenRelease),
      [`glmGateways/${healthyTargetId}`]: runtimeDoc(healthyTargetId, healthyPod, healthyRelease),
      [`gateways/${fromGatewayId}/assignments/${uid}`]: {
        uid, slug, gatewayId: fromGatewayId, source: "migrate-user", state: "serving",
        epoch: sourceEpoch, createdAt: 1, updatedAt: now - 1_000, updatedByOperationId: null,
      },
      [`users/${uid}`]: {
        username: slug,
        provisioning: { status: "complete", openclaw: { slug, status: "complete", gatewayId: fromGatewayId } },
        workspaceCheckpoint: { gatewayId: fromGatewayId, assignmentEpoch: sourceEpoch, observedAt: now, commits: workspaceCommits },
      },
      [`users/${uid}/agentStores/${sourceAnchor.agentId}`]: sourceAnchorDoc,
    });
    const attempt1StartedAt = now - 500;
    const unarmedOp = mkOp({
      id: operationId, gatewayId: brokenTargetId, inputUid: uid, origin: "automatic",
      createdBy: "glm-controller-placement-policy", status: "running", createdAt: now - 600,
      startedAt: attempt1StartedAt,
      input: { uid, userSlug: slug, fromGatewayId, toGatewayId: brokenTargetId, source: "continuous-placement-policy" },
    });
    await store.journal.operations.create(unarmedOp);

    let clock = now;
    let activeClaimStartedAt = attempt1StartedAt;
    const events: string[] = [];
    h.deps.automaticSharedRuntime = {
      verifySharedStores: vi.fn(async (_proof, commit) => commit()),
      store,
      withRuntimeLock: work => work(),
      assertSourceCapability: vi.fn(async () => undefined),
      assertTargetEligibility: vi.fn(async () => undefined),
      podUrl: vi.fn(async gatewayId => gatewayId),
      sourceRecoveryUrl: vi.fn(async gatewayId => gatewayId),
      preflight: vi.fn(async ({ gatewayId }) => {
        events.push(`preflight:${gatewayId}`);
        return { configRevision: SOURCE_SYSTEM_CONFIG_COMMIT, skippedSettings: [] };
      }),
      exclude: vi.fn(async ({ gatewayId }) => {
        events.push(`exclude:${gatewayId}`);
      }),
    };
    h.deps.now = () => clock;
    h.deps.genMigrationId = id => `mig-${id}`;
    h.deps.readUser = vi.fn(async () => ({ slug, currentGatewayId: fromGatewayId }));
    h.deps.resolveSourcePlacement = vi.fn(async () => ({ epoch: sourceEpoch, release: 1, assignmentMode: "assigned" as const, gatewayClass: "shared" as const }));
    h.deps.resolveTargetPlacement = vi.fn(async () => ({ ok: true as const, release: 2, gatewayClass: "shared" as const }));
    h.deps.readDisklessRestoreAuthority = scope => readUserRestoreAuthoritySnapshot({ store, now: () => new Date(clock) }, scope);
    h.deps.readUserSnapshot = vi.fn(async () => ({ ...SNAPSHOT, gatewayId: (await store.users.records.get(uid))!.gateway!.gatewayId }));
    h.deps.readOpenClawBuild = vi.fn(async gatewayId => {
      if (gatewayId === fromGatewayId) return { ...verifiedBuild(1), ...sourceRelease, observedSharedPod: sourcePod };
      if (gatewayId === brokenTargetId) return { ...verifiedBuild(2), ...brokenRelease, observedSharedPod: brokenPod };
      return { ...verifiedBuild(3), ...healthyRelease, observedSharedPod: healthyPod };
    });
    h.client.quiesce = vi.fn(async ({ gatewayId }) => {
      events.push(`quiesce:${gatewayId}`);
      return { migrationId, slug, drained: true, runningCount: 0 };
    });
    h.client.flushGateway = vi.fn(async ({ gatewayId }) => {
      events.push(`flush:${gatewayId}`);
      await store.users.records.patch(uid, { workspaceCheckpoint: { gatewayId: fromGatewayId, assignmentEpoch: sourceEpoch, observedAt: clock, commits: workspaceCommits } });
      return { ok: true, migrationId, slug, durationMs: 1, systemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT, steps: [] };
    });
    h.client.scheduler = vi.fn(async ({ gatewayId, phase }) => {
      events.push(`scheduler:${phase}:${gatewayId}`);
      return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true,
        snapshot: { version: 1, operationId: migrationId, agentIds: ["octogee-alice-coach"], jobs: [], scratch: [] } };
    });
    h.client.verifyTarget = vi.fn(async ({ gatewayId }) => {
      events.push(`verify:${gatewayId}`);
      return { migrationId, slug, ready: true, checks: { customerDir: true, coachWired: true, mountMarked: true } };
    });
    h.client.resume = vi.fn(async ({ gatewayId, role }) => {
      events.push(`resume:${role ?? "source"}:${gatewayId}`);
    });
    h.client.restoreTarget = vi.fn(async ({ gatewayId }) => {
      events.push(`restore:${gatewayId}`);
      const journal = (await store.journal.operations.get(operationId))!;
      if (gatewayId === brokenTargetId) {
        // Simulates real fleet-broker reserving uncommitted freshRuntimeStoreReceipt before restore fails.
        await store.journal.operations.patch(operationId, {
          restoreAttempt: {
            ...journal.restoreAttempt,
            freshRuntimeStoreReceipt: {
              podUid: brokenPod.uid,
              roster: [sourceAnchor.agentId],
              sourceAnchors: [sourceAnchor],
              reservedAt: clock,
            },
          },
        });
        throw new Error("broken build on target A after reserving fresh stores");
      }
      await store.journal.operations.patch(operationId, {
        restoreAttempt: {
          ...journal.restoreAttempt,
          freshRuntimeStoreReceipt: { podUid: healthyPod.uid, boundAt: clock, anchors: [{ storeId: "fresh-b" }] },
        },
      });
      return { migrationId, slug, restored: true, steps: [] };
    });
    h.ctx.withUserRestoreFence = async (scope, work) => {
      const state = { store, now: () => new Date(clock) };
      const dispatch = await beginUserRestore(state, { ...scope, operationId, claimStartedAt: activeClaimStartedAt, attemptId: "resume" }, { resume: true });
      await work();
      await acknowledgeUserRestore(state, dispatch);
      events.push(`ack:${scope.gatewayId}`);
    };

    const firstResult = await createMigrateUserHandler(h.deps)(unarmedOp, h.ctx);
    expect(firstResult).toMatchObject({ success: false, rolledBack: false, output: { durableRebuildFencePending: true } });

    const parkedAt = now + 50;
    await store.journal.operations.patch(operationId, {
      status: "pending", startedAt: null, attempts: 3, waitingOn: PARKED_OPERATION_WAITING_ON,
      stallPark: {
        parkedAt, reason: "repeated-failure", repeatedError: "broken build on target A after reserving fresh stores",
        lastError: "broken build on target A after reserving fresh stores", attempts: 3, consecutiveFailures: 3,
        stuckSince: attempt1StartedAt, stalledSince: now, queuedBehind: [], auditId: "audit-stall-park",
      },
    });

    const cleanup = vi.fn(async (scope: { assertCurrent: () => Promise<void> }) => {
      await scope.assertCurrent();
      return { droppedSchemas: ["octogee_agent_staged_old"], revokedSourceSchemas: [sourceAnchor.schema] };
    });
    const app = express();
    app.use(express.json());
    app.use((req, _res, next) => { (req as { uid?: string }).uid = "operator-alice"; next(); });
    addAdminFleetRoutes(app, {
      accounts: noUserAccounts, store, logger: { info: vi.fn(), warn: vi.fn() },
      provisionGatewayAuthSecret: vi.fn(), listGatewayBuilds: vi.fn(),
      suspendAuthUser: vi.fn(), revokeConnectorGrantsForUser: vi.fn(),
      cleanupUncommittedSharedRebuildStores: cleanup,
    });

    const dryRes = await request(app).post(`/operations/${operationId}/retarget-shared-rebuild?dryRun=true`)
      .send({ toGatewayId: healthyTargetId, reason: "broken target after fresh store reserve" }).expect(200);
    expect(dryRes.body).toMatchObject({
      dryRun: true,
      plans: [{
        kind: "retarget-shared-rebuild",
        target: {
          uncommittedFreshStoreCleanup: {
            oldTargetGatewayId: brokenTargetId,
            oldTargetPodUid: brokenPod.uid,
            sourceSchemas: [sourceAnchor.schema],
          },
        },
      }],
    });
    expect(cleanup).not.toHaveBeenCalled();

    const retargetRes = await request(app).post(`/operations/${operationId}/retarget-shared-rebuild`)
      .send({ toGatewayId: healthyTargetId, reason: "broken target after fresh store reserve" }).expect(202);
    expect(cleanup).toHaveBeenCalledTimes(1);
    expect(retargetRes.body).toMatchObject({
      operationId,
      oldTargetGatewayId: brokenTargetId,
      toGatewayId: healthyTargetId,
      uncommittedFreshStoreCleanupResult: {
        droppedSchemas: ["octogee_agent_staged_old"],
        revokedSourceSchemas: [sourceAnchor.schema],
      },
    });
    expect((await store.journal.operations.get(operationId))?.restoreAttempt).toBeUndefined();

    clock = now + 200;
    activeClaimStartedAt = clock;
    await store.journal.operations.patch(operationId, { status: "running", startedAt: activeClaimStartedAt });
    const resumedRecord = (await store.journal.operations.get(operationId))!;
    events.length = 0;
    const resumedResult = await createMigrateUserHandler(h.deps)(resumedRecord, h.ctx);
    expect(resumedResult.error).toBeUndefined();
    expect(resumedResult).toMatchObject({ success: true, rolledBack: false });
    expect(events).toEqual([
      `preflight:${healthyTargetId}`,
      `restore:${healthyTargetId}`,
      `scheduler:abort:${healthyTargetId}`,
      `scheduler:stage:${healthyTargetId}`,
      `verify:${healthyTargetId}`,
      `ack:${healthyTargetId}`,
      `resume:target:${healthyTargetId}`,
      `scheduler:activate:${healthyTargetId}`,
    ]);
    expect((await store.users.records.get(uid))?.gateway?.gatewayId).toBe(healthyTargetId);
    expect((await store.journal.operations.get(operationId))?.cutoverCommittedAt).toBe(clock);
  });
});
