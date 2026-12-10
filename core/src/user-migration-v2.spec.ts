import { describe, expect, it, vi } from "vitest";
import { MigrationDrainPendingError, MigrationRpcError, MigrationTransportError, type MigrationClient } from "./fleet-migration-client.js";
import {
  advanceUserMigrationV2,
  beginUserMigrationV2Abort,
  classifyUserMigrationV2Error,
  restoreScheduleTransfer,
  runUserMigrationV2,
  userMigrationV2GatewayRootFence,
  isUserMigrationV2PostIntent,
  isUserMigrationV2Transition,
  type UserMigrationV2Deps,
  type UserMigrationV2RunDeps,
  type UserMigrationV2RunInput,
} from "./user-migration-v2.js";
import type {
  ScheduleRecord,
  ScheduleRestoreResult,
  ScheduleTransferDoc,
} from "@octogee/shared/types/fleet-controller";
import type {
  UserMigrationV2Phase,
  UserMigrationV2State,
} from "@octogee/shared/types/glm";

const SOURCE_SYSTEM_CONFIG_COMMIT = "a".repeat(40);

function gatewayRootFence(
  gatewayId: string,
  release: number,
): UserMigrationV2State["sourceRootFence"] {
  return {
    gatewayId,
    updatedAt: release * 10,
    latestRelease: release,
    desiredRelease: release,
    liveRelease: release,
    gatewayClass: "isolated",
    ownerUid: "uid-1",
    builderSlug: "alice",
    configHash: gatewayId === "source" ? "1".repeat(64) : "2".repeat(64),
  };
}

function state(
  phase: UserMigrationV2State["phase"] = "initialized",
): UserMigrationV2State {
  const value: UserMigrationV2State = {
    phase,
    operationId: "op-1",
    migrationId: "mig-op-1",
    uid: "uid-1",
    slug: "alice",
    sourceGatewayId: "source",
    sourceRelease: 1,
    sourceEpoch: 7,
    sourceAssignmentMode: "assigned",
    sourceRootFence: gatewayRootFence("source", 1),
    targetGatewayId: "target",
    targetRelease: 3,
    targetRootFence: gatewayRootFence("target", 3),
  };
  if (["sourceQuiesced", "finalSynced", "targetVerified", "cutover", "sourceRetired", "complete"].includes(phase)) {
    value.sourceSystemConfigCommit = SOURCE_SYSTEM_CONFIG_COMMIT;
  }
  return value;
}

function deps(): UserMigrationV2Deps {
  const client = {
    scheduler: vi.fn(async ({ migrationId, phase }) => ({ operationId: migrationId, agentIds: ["octogee-alice-coach"], phase, drained: true, snapshot: {} })),
    transferState: vi.fn(async () => ({ migrationId: "mig-op-1", slug: "alice", imported: true })),
    restoreTarget: vi.fn(async () => ({ migrationId: "mig-op-1", slug: "alice", restored: true })),
    resume: vi.fn(async () => undefined),
    quiesce: vi.fn(async () => ({ migrationId: "mig-op-1", slug: "alice", drained: true, runningCount: 0 })),
    flushGateway: vi.fn(async () => ({
      migrationId: "mig-op-1",
      slug: "alice",
      ok: true,
      durationMs: 1,
      steps: [],
      systemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT,
    })),
    verifyTarget: vi.fn(async () => ({ migrationId: "mig-op-1", slug: "alice", ready: true })),
    unmount: vi.fn(async () => ({ migrationId: "mig-op-1", slug: "alice", unmounted: true })),
  } as unknown as MigrationClient;
  return {
    client,
    readScheduleTransfer: vi.fn(async () => null),
    saveScheduleTransfer: vi.fn(async () => undefined),
    setSourceAssignmentState: vi.fn(async () => undefined),
    commitCutover: vi.fn(async () => undefined),
    now: vi.fn(() => 1_000),
    log: vi.fn(),
  };
}

describe("userMigrationV2GatewayRootFence", () => {
  const root = (coOwnerUids: string[]) => ({
    gatewayId: "source",
    createdAt: 1,
    createdBy: "test",
    updatedAt: 10,
    updatedBy: "test",
    latestRelease: 1,
    desiredRelease: 1,
    liveRelease: 1,
    desiredStatus: "running",
    configSchemaVersion: 1,
    profile: "isolated",
    gatewayClass: "isolated",
    imageProfile: "isolated",
    sizingTier: "l",
    gcpProject: null,
    gatewayContainerSecurityContext: null,
    serviceAccountName: null,
    serviceAccount: null,
    builderAccess: { controlUiEnabled: true },
    ownerUid: "uid-1",
    builderSlug: "alice",
    modelBrokerLimits: null,
    preemption: null,
    allocation: null,
    coOwnerUids,
  });

  it("admits only Isolated-class roots, so every V2 target boots hold-capable and stages its schedules after cutover", () => {
    expect(userMigrationV2GatewayRootFence({ ...root([]), gatewayClass: "shared", profile: "standard", imageProfile: "standard" }, "source")).toBeNull();
    expect(userMigrationV2GatewayRootFence(root([]), "source")).toMatchObject({ gatewayClass: "isolated" });
  });

  it("projects an empty retired co-owner mirror and rejects non-empty legacy authority", () => {
    expect(userMigrationV2GatewayRootFence(root([]), "source")).toMatchObject({
      gatewayId: "source",
      ownerUid: "uid-1",
    });
    expect(userMigrationV2GatewayRootFence(
      root(["uid-former-helper"]),
      "source",
    )).toBeNull();
  });
});

describe("advanceUserMigrationV2", () => {
  it("drives the lean data-plane migration with no config-protocol steps", async () => {
    const d = deps();
    let current = state();
    const phases: string[] = [];
    while (current.phase !== "complete") {
      current = await advanceUserMigrationV2(current, d);
      phases.push(current.phase);
    }

    expect(phases).toEqual([
      "keysSynced", "preSynced", "sourceQuiesced",
      "finalSynced", "targetVerified", "cutover", "cutover", "sourceRetired", "complete",
    ]);
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
    expect(client.transferState.mock.calls.map((call) => call[0].mode)).toEqual([
      "keys", "pre", "final",
    ]);
    expect(client.transferState.mock.calls.map((call) => call[0])).toEqual([
      expect.objectContaining({
        mode: "keys",
        fromTransportId: "source",
        toTransportId: "target",
        includeActivationManifest: false,
      }),
      expect.objectContaining({ mode: "pre", fromTransportId: "source", toTransportId: "target", includeActivationManifest: true }),
      expect.objectContaining({
        mode: "final",
        fromTransportId: "source",
        toTransportId: "target",
        includeActivationManifest: true,
      }),
    ]);
    expect(client.restoreTarget).not.toHaveBeenCalled();
    expect(d.setSourceAssignmentState).toHaveBeenCalledWith("quiescing");
    expect(client.quiesce).toHaveBeenCalledWith(expect.objectContaining({
      gatewayId: "source",
      transportId: "source",
    }));
    expect(client.flushGateway.mock.calls.map((call) => call[0])).toEqual([
      {
        migrationId: "mig-op-1",
        gatewayId: "source",
        transportId: "source",
        slug: "alice",
        reason: "migration-final",
      },
      {
        migrationId: "mig-op-1",
        gatewayId: "target",
        transportId: "target",
        slug: "alice",
        reason: "migration-converge",
        expectedSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT,
      },
    ]);
    expect(d.commitCutover).toHaveBeenCalledWith({
      operationId: "op-1",
      migrationId: "mig-op-1",
      sourceGatewayId: "source",
      sourceEpoch: 7,
      sourceRelease: 1,
      sourceAssignmentMode: "assigned",
      sourceRootFence: gatewayRootFence("source", 1),
      targetGatewayId: "target",
      targetRelease: 3,
      targetRootFence: gatewayRootFence("target", 3),
    });
    expect(client.unmount).toHaveBeenCalledWith(expect.objectContaining({
      gatewayId: "source",
      transportId: "source",
    }));
    expect(Object.keys(client).every((name) => !/config/iu.test(name))).toBe(true);
  });

  it("prepares the destination before fencing source writes", async () => {
    const d = deps();
    await expect(advanceUserMigrationV2(state("keysSynced"), d)).resolves.toMatchObject({ phase: "preSynced" });
    expect(d.client.transferState).toHaveBeenCalledWith(expect.objectContaining({ mode: "pre", includeActivationManifest: true }));
    expect(d.setSourceAssignmentState).not.toHaveBeenCalled();
    expect(d.client.quiesce).not.toHaveBeenCalled();
  });

  it("marks the source quiescing before the quiesce RPC so the edge blocks first", async () => {
    const d = deps();
    const order: string[] = [];
    (d.setSourceAssignmentState as ReturnType<typeof vi.fn>).mockImplementation(async () => {
      order.push("assignment-quiescing");
    });
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
    client.quiesce.mockImplementation(async () => {
      order.push("quiesce-rpc");
      return { migrationId: "mig-op-1", slug: "alice", drained: true, runningCount: 0 };
    });

    client.flushGateway.mockImplementation(async () => {
      order.push("source-flush");
      return {
        migrationId: "mig-op-1",
        slug: "alice",
        ok: true,
        durationMs: 1,
        steps: [],
        systemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT,
      };
    });

    await advanceUserMigrationV2(state("preSynced"), d);

    expect(order).toEqual(["quiesce-rpc", "assignment-quiescing", "quiesce-rpc", "source-flush"]);
    expect(client.scheduler.mock.calls.map((call) => call[0].phase)).not.toContain("hold");
    expect(client.quiesce).toHaveBeenCalledWith(expect.objectContaining({ schedulerHandoff: true }));
  });

  it("resumes an operation an older controller persisted at preSynced by quiescing next, without another copy", async () => {
    const d = deps();
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;

    await expect(advanceUserMigrationV2(state("preSynced"), d)).resolves.toMatchObject({ phase: "sourceQuiesced" });

    expect(client.transferState).not.toHaveBeenCalled();
    expect(client.quiesce).toHaveBeenCalledTimes(2);
    expect(isUserMigrationV2Transition("preSynced", "sourceQuiesced")).toBe(true);
    expect(isUserMigrationV2Transition("keysSynced", "preSynced")).toBe(true);
  });

  it("persists the source's exact accepted config commit before final transfer", async () => {
    const d = deps();

    await expect(advanceUserMigrationV2(state("preSynced"), d)).resolves.toMatchObject({
      phase: "sourceQuiesced",
      sourceSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT,
    });
  });

  it.each([undefined, "not-a-commit"])(
    "fails closed when source flush does not prove an accepted config commit (%s)",
    async (systemConfigCommit) => {
      const d = deps();
      const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
      client.flushGateway.mockResolvedValueOnce({
        migrationId: "mig-op-1",
        slug: "alice",
        ok: true,
        durationMs: 1,
        steps: [],
        ...(systemConfigCommit === undefined ? {} : { systemConfigCommit }),
      });

      await expect(advanceUserMigrationV2(state("preSynced"), d))
        .rejects.toThrow(/accepted system.config commit/iu);
    },
  );

  it("converges target config after final transfer and before target verification", async () => {
    const d = deps();
    const order: string[] = [];
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
    client.transferState.mockImplementation(async () => {
      order.push("final-transfer");
      return { migrationId: "mig-op-1", slug: "alice", imported: true };
    });
    client.flushGateway.mockImplementation(async () => {
      order.push("target-flush");
      return { migrationId: "mig-op-1", slug: "alice", ok: true, durationMs: 1, steps: [] };
    });
    client.verifyTarget.mockImplementation(async () => {
      order.push("target-verify");
      return { migrationId: "mig-op-1", slug: "alice", ready: true };
    });

    const finalSynced = await advanceUserMigrationV2(state("sourceQuiesced"), d);
    await advanceUserMigrationV2(finalSynced, d);

    expect(order).toEqual(["final-transfer", "target-flush", "target-verify"]);
  });

  it.each([
    ["source", "preSynced" as const, "quiesce"],
    ["target", "sourceQuiesced" as const, "transferState"],
  ])("replays the %s handoff phase after a lost flush response", async (_name, phase, priorRpc) => {
    const d = deps();
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
    client.flushGateway.mockRejectedValueOnce(new MigrationTransportError("flush response lost"));

    await expect(advanceUserMigrationV2(state(phase), d)).rejects.toThrow(/response lost/u);
    await expect(advanceUserMigrationV2(state(phase), d)).resolves.toBeDefined();

    expect(client.flushGateway).toHaveBeenCalledTimes(2);
    expect(client[priorRpc]).toHaveBeenCalledTimes(priorRpc === "quiesce" ? 4 : 2);
  });

  it("advances state only after the RPC response so a lost response is reissued", async () => {
    const d = deps();
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
    client.transferState.mockRejectedValueOnce(new MigrationTransportError("response lost"));

    await expect(advanceUserMigrationV2(state("initialized"), d)).rejects.toThrow(
      /response lost/u,
    );
    const retried = await advanceUserMigrationV2(state("initialized"), d);
    expect(retried.phase).toBe("keysSynced");
    expect(client.transferState).toHaveBeenCalledTimes(2);
  });

  it.each([
    [
      "MigrationRpcError",
      new MigrationRpcError("/push-rsync-state/source: 404", {
        status: 404,
        details: { error: "no export paths", message: "nothing to push for slug=alice" },
      }),
    ],
    [
      "HTTP push error",
      new Error('/push-rsync-state/source: 404 {"error":"no export paths","message":"nothing to push for slug=alice"}'),
    ],
  ])("advances initialized past keys-sync-state when source has no SSH keys (%s)", async (_label, emptyError) => {
    const d = deps();
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
    client.transferState.mockRejectedValueOnce(emptyError);

    const next = await advanceUserMigrationV2(state("initialized"), d);

    expect(next.phase).toBe("keysSynced");
    expect(client.transferState).toHaveBeenCalledWith(expect.objectContaining({ mode: "keys" }));
  });

  it("still fails pre-sync-state when source returns 404 no export paths", async () => {
    const d = deps();
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
    client.transferState.mockRejectedValueOnce(
      new Error('/push-rsync-state/source: 404 {"error":"no export paths","message":"nothing to push for slug=alice"}'),
    );

    await expect(advanceUserMigrationV2(state("keysSynced"), d)).rejects.toThrow(/no export paths/u);
  });

  it("drives the abort path: unmount target, restore source serving", async () => {
    const d = deps();
    let current = state("abortIntent");
    current = await advanceUserMigrationV2(current, d);
    expect(current.phase).toBe("abortTargetUnmounted");
    expect(d.client.resume).toHaveBeenCalledWith({ migrationId: "mig-op-1", gatewayId: "source", slug: "alice" });
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
    expect(client.unmount).toHaveBeenCalledWith(expect.objectContaining({
      gatewayId: "target",
      transportId: "target",
    }));

    current = await advanceUserMigrationV2(current, d);
    expect(current.phase).toBe("aborted");
    expect(current.abortedAt).toBe(1_000);
    expect(d.setSourceAssignmentState).toHaveBeenCalledWith("serving");
  });

  it("restores source serving before a retryable target-unmount failure can return", async () => {
    const d = deps();
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
    client.unmount.mockRejectedValueOnce(new Error("target unavailable"));

    await expect(advanceUserMigrationV2(state("abortIntent"), d))
      .rejects.toThrow(/target unavailable/u);

    expect(d.setSourceAssignmentState).toHaveBeenCalledWith("serving");
  });
});

describe("user migration V2 failure boundary", () => {
  it("persists abort intent before cutover and never aborts after it", () => {
    const aborted = beginUserMigrationV2Abort(state("preSynced"), "target broke", 42);
    expect(aborted).toMatchObject({
      phase: "abortIntent",
      abortFromPhase: "preSynced",
      abortReason: "target broke",
      abortIntentAt: 42,
    });

    expect(() => beginUserMigrationV2Abort(state("initialized"), "nothing durable", 42))
      .toThrow(/no durable target footprint/u);
    for (const phase of ["cutover", "sourceRetired", "complete"] as const) {
      expect(isUserMigrationV2PostIntent(state(phase))).toBe(true);
      expect(() => beginUserMigrationV2Abort(state(phase), "too late", 42))
        .toThrow(/must roll forward/u);
    }
    for (const phase of ["sourceQuiesced", "finalSynced", "targetVerified"] as const) {
      expect(() => beginUserMigrationV2Abort(state(phase), "ambiguous upgrade", 42)).toThrow(/must roll forward/u);
      expect(isUserMigrationV2Transition(phase, "abortIntent")).toBe(false);
    }
    const alreadyAborting = state("abortIntent");
    expect(beginUserMigrationV2Abort(alreadyAborting, "again", 42)).toBe(alreadyAborting);
  });

  it("accepts only the next durable phase or the legal pre-cutover abort branch", () => {
    const forward: UserMigrationV2Phase[] = [
      "initialized", "keysSynced", "preSynced", "sourceQuiesced",
      "finalSynced", "targetVerified", "cutover", "sourceRetired", "complete",
    ];
    for (let index = 0; index < forward.length - 1; index += 1) {
      expect(isUserMigrationV2Transition(forward[index], forward[index + 1])).toBe(true);
      expect(isUserMigrationV2Transition(forward[index], forward[index])).toBe(true);
    }
    expect(isUserMigrationV2Transition("initialized", "abortIntent")).toBe(false);
    expect(isUserMigrationV2Transition("preSynced", "abortIntent")).toBe(true);
    expect(isUserMigrationV2Transition("cutover", "abortIntent")).toBe(false);
    expect(isUserMigrationV2Transition("abortIntent", "abortTargetUnmounted")).toBe(true);
    expect(isUserMigrationV2Transition("abortTargetUnmounted", "aborted")).toBe(true);
  });
});

describe("classifyUserMigrationV2Error", () => {
  it("classifies transport loss and server unavailability as retry", () => {
    expect(classifyUserMigrationV2Error(new MigrationTransportError("fetch failed"))).toBe("retry");
    expect(classifyUserMigrationV2Error({ status: 503 })).toBe("retry");
    expect(classifyUserMigrationV2Error({ status: 429 })).toBe("retry");
    expect(classifyUserMigrationV2Error({ code: "ECONNRESET" })).toBe("retry");
    expect(classifyUserMigrationV2Error(new Error("socket hang up"))).toBe("retry");
  });

  it("classifies definitive rejections as terminal", () => {
    expect(classifyUserMigrationV2Error({ status: 400 })).toBe("terminal");
    expect(classifyUserMigrationV2Error({ status: 409 })).toBe("terminal");
    expect(classifyUserMigrationV2Error(new Error("target verify failed checks"))).toBe("terminal");
  });
});

describe("durable scheduler handoff onto a held gateway VM", () => {
  const HELD = '/scheduler/target: 500 {"error":"scheduler migration failed","message":"OpenClaw workspace identities are not initialized for this boot"}';

  function heldTarget(d: UserMigrationV2Deps, options: { readyAfter?: number } = {}) {
    const calls: string[] = [];
    let targetCalls = 0;
    vi.mocked(d.client.scheduler).mockImplementation(async ({ migrationId, phase, gatewayId, agentIds, snapshot }) => {
      if (gatewayId === "target" && ++targetCalls <= (options.readyAfter ?? 0)) {
        calls.push(`target:${phase}:held`);
        throw new Error(HELD);
      }
      calls.push(`${gatewayId}:${phase}${snapshot ? `:${JSON.stringify({ agentIds, snapshot })}` : ""}`);
      return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true, snapshot: phase === "export" ? { jobs: ["daily"] } : undefined };
    });
    let clock = 1_000;
    d.now = vi.fn(() => clock);
    d.wait = vi.fn(async (delayMs: number) => { clock += delayMs; });
    d.log = vi.fn();
    return calls;
  }

  it("exports on the source at final sync and sends nothing to the target's scheduler before cutover", async () => {
    const d = deps();
    const calls = heldTarget(d, { readyAfter: Number.POSITIVE_INFINITY });

    expect(await advanceUserMigrationV2(state("sourceQuiesced"), d)).toMatchObject({ phase: "finalSynced" });

    expect(calls).toEqual(["source:export"]);
  });

  it("stages the source's exported copy on the released target after cutover and records it before retiring", async () => {
    const d = deps();
    const calls = heldTarget(d);

    const staged = await advanceUserMigrationV2(state("cutover"), d);

    expect(staged).toMatchObject({ phase: "cutover", schedulerStagedAt: 1_000 });
    expect(calls).toEqual([
      "source:export",
      `target:stage:${JSON.stringify({ agentIds: ["octogee-alice-coach"], snapshot: { jobs: ["daily"] } })}`,
    ]);
    expect(d.client.unmount).not.toHaveBeenCalled();

    expect(await advanceUserMigrationV2(staged, d)).toMatchObject({ phase: "sourceRetired" });
    expect(calls.slice(2)).toEqual(["source:retire", "target:activate"]);
  });

  it("reuses the persisted fenced export across cutover without exporting from the old gateway again", async () => {
    const d = deps();
    const calls = heldTarget(d);
    let stored: Parameters<NonNullable<UserMigrationV2Deps["saveScheduleTransfer"]>>[0] | null = null;
    d.readScheduleTransfer = vi.fn(async () => stored);
    d.saveScheduleTransfer = vi.fn(async transfer => { stored = transfer; });

    const synced = await advanceUserMigrationV2(state("sourceQuiesced"), d);
    expect(synced.phase).toBe("finalSynced");
    expect(stored).toMatchObject({
      slug: "alice", sourceGatewayId: "source", targetGatewayId: "target",
      nativeExport: { agentIds: ["octogee-alice-coach"], snapshot: { jobs: ["daily"] } },
    });

    const staged = await advanceUserMigrationV2(state("cutover"), { ...d });

    expect(staged).toMatchObject({ phase: "cutover", schedulerStagedAt: 1_000 });
    expect(calls).toEqual([
      "source:export",
      `target:stage:${JSON.stringify({ agentIds: ["octogee-alice-coach"], snapshot: { jobs: ["daily"] } })}`,
    ]);
    expect(d.saveScheduleTransfer).toHaveBeenCalledTimes(1);
  });

  it("waits for the released target's OpenClaw before staging", async () => {
    const d = deps();
    const calls = heldTarget(d, { readyAfter: 3 });

    expect(await advanceUserMigrationV2(state("cutover"), d)).toMatchObject({ phase: "cutover", schedulerStagedAt: expect.any(Number) });

    expect(calls.filter((call) => call === "target:stage:held")).toHaveLength(3);
  });

  it("rolls forward retryably, never back, while the released target stays unready", async () => {
    const d = deps();
    heldTarget(d, { readyAfter: Number.POSITIVE_INFINITY });

    const error = await advanceUserMigrationV2(state("cutover"), d).then(() => null, (caught: unknown) => caught);

    expect(String(error)).toMatch(/target gateway target scheduler did not become ready within \d+ms/);
    expect(classifyUserMigrationV2Error(error)).toBe("retry");
    expect(d.client.resume).not.toHaveBeenCalled();
  });

  it("retires the source before activating target and retains cutover on failure", async () => {
    const d = deps();
    const current = { ...state("cutover"), schedulerStagedAt: 900 };
    const phases: string[] = [];
    vi.mocked(d.client.scheduler).mockImplementation(async ({ migrationId, phase }) => {
      phases.push(phase);
      if (phase === "activate") throw new Error("timeout activating");
      return { operationId: migrationId, phase, agentIds: ["octogee-alice-coach"], drained: true };
    });
    await expect(advanceUserMigrationV2(current, d)).rejects.toThrow("timeout activating");
    expect(current.phase).toBe("cutover");
    expect(phases).toEqual(["retire", "activate"]);
    expect(d.client.unmount).not.toHaveBeenCalled();
    expect(d.client.resume).not.toHaveBeenCalled();
  });

  it("aborts before cutover by resuming only the source: the held target never received a stage", async () => {
    const d = deps();
    const calls = heldTarget(d, { readyAfter: Number.POSITIVE_INFINITY });

    expect(await advanceUserMigrationV2(state("abortIntent"), d)).toMatchObject({ phase: "abortTargetUnmounted" });

    expect(calls).toEqual(["source:resume"]);
    expect(d.setSourceAssignmentState).toHaveBeenCalledWith("serving");
    expect(d.client.resume).toHaveBeenCalled();
  });
});

describe("anchor-only fast quiesce in advanceUserMigrationV2", () => {
  const ANCHOR_COMMIT = "c".repeat(40);

  it("propagates attested clean workspace anchor from quiesce through flush to final transfer", async () => {
    const d = deps();
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
    client.quiesce
      .mockResolvedValueOnce({ migrationId: "mig-op-1", slug: "alice", drained: true, runningCount: 0 })
      .mockResolvedValueOnce({
        migrationId: "mig-op-1",
        slug: "alice",
        drained: true,
        runningCount: 0,
        cleanWorkspaceAnchor: { commit: ANCHOR_COMMIT, remoteCommit: ANCHOR_COMMIT, clean: true },
      });
    client.flushGateway.mockResolvedValueOnce({
      migrationId: "mig-op-1",
      slug: "alice",
      ok: true,
      durationMs: 1,
      steps: [],
      systemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT,
      anchorOnly: true,
      workspaceAnchorCommit: ANCHOR_COMMIT,
    });

    const quiesced = await advanceUserMigrationV2(state("preSynced"), d);
    expect(quiesced).toMatchObject({ phase: "sourceQuiesced", cleanWorkspaceAnchorCommit: ANCHOR_COMMIT });
    expect(client.flushGateway).toHaveBeenCalledWith(expect.objectContaining({
      reason: "migration-final",
      anchorOnly: true,
      expectedWorkspaceCommit: ANCHOR_COMMIT,
    }));

    const synced = await advanceUserMigrationV2(quiesced, d);
    expect(synced.phase).toBe("finalSynced");
    expect(client.transferState).toHaveBeenCalledWith(expect.objectContaining({
      mode: "final",
      anchorOnly: true,
      workspaceAnchorCommit: ANCHOR_COMMIT,
    }));
  });

  it("falls back to full delta transfer when target rejects anchor-only final transfer with 409 mismatch", async () => {
    const d = deps();
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
    client.transferState
      .mockRejectedValueOnce(new MigrationRpcError("/finish-rsync-import/target: 409 workspace anchor mismatch", { status: 409 }))
      .mockResolvedValueOnce({ migrationId: "mig-op-1", slug: "alice", imported: true });

    const synced = await advanceUserMigrationV2({ ...state("sourceQuiesced"), cleanWorkspaceAnchorCommit: ANCHOR_COMMIT }, d);
    expect(synced.phase).toBe("finalSynced");
    expect(client.transferState).toHaveBeenCalledTimes(2);
    expect(client.transferState.mock.calls[0]![0]).toMatchObject({ mode: "final", anchorOnly: true, workspaceAnchorCommit: ANCHOR_COMMIT });
    expect(client.transferState.mock.calls[1]![0].anchorOnly).toBeUndefined();
    expect(client.transferState.mock.calls[1]![0].workspaceAnchorCommit).toBeUndefined();
  });

  it("falls back to full delta transfer when quiesce anchor commit disagrees with remoteCommit", async () => {
    const d = deps();
    const client = d.client as unknown as Record<string, ReturnType<typeof vi.fn>>;
    client.quiesce
      .mockResolvedValueOnce({ migrationId: "mig-op-1", slug: "alice", drained: true, runningCount: 0 })
      .mockResolvedValueOnce({
        migrationId: "mig-op-1",
        slug: "alice",
        drained: true,
        runningCount: 0,
        cleanWorkspaceAnchor: { commit: ANCHOR_COMMIT, remoteCommit: "d".repeat(40), clean: true },
      });

    const quiesced = await advanceUserMigrationV2(state("preSynced"), d);
    expect(quiesced.cleanWorkspaceAnchorCommit).toBeUndefined();
    expect(client.flushGateway.mock.calls[0]![0].anchorOnly).toBeUndefined();
  });
});

describe("runUserMigrationV2 and restoreScheduleTransfer", () => {
  const STANDUP: ScheduleRecord = {
    sourceJobId: "job-standup",
    agentId: "octogee-alice-coach",
    job: { name: "standup", schedule: { kind: "every", everyMs: 60_000 } },
  };
  const CHECK: ScheduleRecord = {
    sourceJobId: "job-check",
    agentId: "octogee-alice-proj-orbit",
    job: { name: "Proactive check", schedule: { kind: "every", everyMs: 60_000 } },
  };

  function runHarness() {
    const transfers = new Map<string, ScheduleTransferDoc>();
    const steps: Array<{ name: string; status: string }> = [];
    const logs: string[] = [];
    const client = {
      transferState: vi.fn(async ({ slug }) => ({ migrationId: "m1", slug, imported: true })),
      quiesce: vi.fn(async ({ slug }) => ({ migrationId: "m1", slug, drained: true, runningCount: 0 })),
      flushGateway: vi.fn(async ({ slug }) => ({ migrationId: "m1", slug, ok: true, durationMs: 1, steps: [], systemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT })),
      verifyTarget: vi.fn(async ({ slug }) => ({ migrationId: "m1", slug, ready: true })),
      unmount: vi.fn(async ({ slug }) => ({ migrationId: "m1", slug, unmounted: true })),
      resume: vi.fn(async () => undefined),
      schedules: vi.fn(async (body: { migrationId: string; slug: string; op: string }) => {
        if (body.op === "snapshot") return { migrationId: body.migrationId, slug: body.slug, op: "snapshot", records: [STANDUP], skipped: [] };
        if (body.op === "remove") return { migrationId: body.migrationId, slug: body.slug, op: "remove", removed: 1, failed: [] };
        return { migrationId: body.migrationId, slug: body.slug, op: "restore", created: 1, existing: 0, failed: [] };
      }),
      scheduler: vi.fn(async ({ migrationId, phase }) => ({ operationId: migrationId, agentIds: ["octogee-alice-coach"], phase, drained: true })),
    } as unknown as MigrationClient;
    const input: UserMigrationV2RunInput = {
      migrationId: "m1",
      operationId: "op-1",
      uid: "uid-1",
      slug: "alice",
      fromGatewayId: "shared-a",
      toGatewayId: "shared-b",
      gateAssignment: true,
      includeActivationManifest: true,
    };
    const runDeps: UserMigrationV2RunDeps = {
      client,
      commitCutover: vi.fn(async () => undefined),
      setAssignmentState: vi.fn(async () => undefined),
      readScheduleTransfer: vi.fn(async (id) => transfers.get(id) ?? null),
      saveScheduleTransfer: vi.fn(async (doc) => { transfers.set(doc.migrationId, doc); }),
      recordScheduleRestore: vi.fn(async (id, restore) => {
        const cur = transfers.get(id);
        if (cur) transfers.set(id, { ...cur, ...restore });
      }),
      reportStep: vi.fn((step) => { steps.push({ name: step.name, status: step.status }); }),
      log: vi.fn((msg) => { logs.push(msg); }),
      now: vi.fn(() => 1_000),
      wait: vi.fn(async () => undefined),
    };
    return { client, input, deps: runDeps, transfers, steps, logs };
  }

  it("completes a Shared-to-Shared drain on V2 phases with anchor-only fast quiesce", async () => {
    const h = runHarness();
    const anchor = "b".repeat(40);
    vi.mocked(h.client.quiesce)
      .mockResolvedValueOnce({ migrationId: "m1", slug: "alice", drained: true, runningCount: 0 })
      .mockResolvedValueOnce({ migrationId: "m1", slug: "alice", drained: true, runningCount: 0, cleanWorkspaceAnchor: { commit: anchor, remoteCommit: anchor, clean: true } });
    vi.mocked(h.client.flushGateway).mockResolvedValueOnce({
      migrationId: "m1", slug: "alice", ok: true, durationMs: 2, steps: [], anchorOnly: true, workspaceAnchorCommit: anchor,
    });

    const result = await runUserMigrationV2(h.input, h.deps);

    expect(result).toEqual({ success: true, finalPhase: "complete", rolledBack: false });
    expect(h.client.flushGateway).toHaveBeenCalledWith(expect.objectContaining({
      reason: "migration-final",
      anchorOnly: true,
      expectedWorkspaceCommit: anchor,
    }));
    expect(h.client.transferState).toHaveBeenCalledWith(expect.objectContaining({
      mode: "final",
      anchorOnly: true,
      workspaceAnchorCommit: anchor,
    }));
    expect(h.deps.commitCutover).toHaveBeenCalledWith({
      uid: "uid-1", slug: "alice", fromGatewayId: "shared-a", toGatewayId: "shared-b", flipMirror: true,
    });
  });

  it("defers cleanly when source work is still draining", async () => {
    const h = runHarness();
    vi.mocked(h.client.quiesce).mockRejectedValueOnce(new MigrationDrainPendingError("1 turn active"));

    const result = await runUserMigrationV2(h.input, h.deps);

    expect(result).toMatchObject({ success: false, rolledBack: false, waitingForUserIdle: true });
    expect(h.client.resume).toHaveBeenCalledWith({ migrationId: "m1", gatewayId: "shared-a", slug: "alice" });
  });

  it("rolls back target and resumes source when final transfer fails before cutover", async () => {
    const h = runHarness();
    vi.mocked(h.client.transferState).mockImplementation(async ({ mode, slug }) => {
      if (mode === "final") throw new Error("final sync boom");
      return { migrationId: "m1", slug, imported: true };
    });

    const result = await runUserMigrationV2(h.input, h.deps);

    expect(result).toMatchObject({ success: false, rolledBack: true, errorAt: { phase: "sourceQuiesced", error: "final sync boom" } });
    expect(h.client.unmount).toHaveBeenCalledWith({ migrationId: "m1", gatewayId: "shared-b", slug: "alice" });
    expect(h.client.resume).toHaveBeenCalledWith({ migrationId: "m1", gatewayId: "shared-a", slug: "alice" });
    expect(h.deps.setAssignmentState).toHaveBeenCalledWith({ gatewayId: "shared-a", uid: "uid-1", state: "serving" });
  });

  it("treats 404 no export paths on keys-sync-state as a clean no-op in both fresh and forward-recovery runs", async () => {
    const emptyKeysError = () => new Error(
      '/push-rsync-state/shared-a: 404 {"error":"no export paths","message":"nothing to push for slug=alice"}',
    );
    const fresh = runHarness();
    vi.mocked(fresh.client.transferState).mockImplementation(async ({ mode, slug }) => {
      if (mode === "keys") throw emptyKeysError();
      return { migrationId: "m1", slug, imported: true };
    });

    await expect(runUserMigrationV2(fresh.input, fresh.deps)).resolves.toEqual({
      success: true, finalPhase: "complete", rolledBack: false,
    });

    const recovery = runHarness();
    vi.mocked(recovery.client.transferState).mockImplementation(async ({ mode, slug }) => {
      if (mode === "keys") throw emptyKeysError();
      return { migrationId: "m1", slug, imported: true };
    });

    await expect(runUserMigrationV2({
      ...recovery.input,
      resumeForwardRecovery: { sourceSystemConfigCommit: SOURCE_SYSTEM_CONFIG_COMMIT },
    }, recovery.deps)).resolves.toEqual({
      success: true, finalPhase: "complete", rolledBack: false,
    });
  });

  it("still fails keys-sync-state on other 404 errors and fails pre-sync-state on 404 no export paths", async () => {
    const otherKeys404 = runHarness();
    vi.mocked(otherKeys404.client.transferState).mockImplementationOnce(async () => {
      throw new Error('/push-rsync-state/shared-a: 404 {"error":"rsync import session not found"}');
    });

    await expect(runUserMigrationV2(otherKeys404.input, otherKeys404.deps)).resolves.toMatchObject({
      success: false,
      finalPhase: "initialized",
      errorAt: { phase: "initialized", error: expect.stringContaining("rsync import session not found") },
    });

    const emptyPre = runHarness();
    vi.mocked(emptyPre.client.transferState).mockImplementation(async ({ mode, slug }) => {
      if (mode === "pre") {
        throw new Error('/push-rsync-state/shared-a: 404 {"error":"no export paths","message":"nothing to push for slug=alice"}');
      }
      return { migrationId: "m1", slug, imported: true };
    });

    await expect(runUserMigrationV2(emptyPre.input, emptyPre.deps)).resolves.toMatchObject({
      success: false,
      rolledBack: true,
      errorAt: { phase: "keysSynced", error: expect.stringContaining("no export paths") },
    });
  });

  it("restores schedules, attributes failures, and gates completion on custody release", async () => {
    const h = runHarness();
    const doc: ScheduleTransferDoc = {
      migrationId: "m1", slug: "alice", sourceGatewayId: "shared-a", targetGatewayId: "iso-b",
      records: [STANDUP, CHECK], skipped: [], snapshotAt: 1,
    };
    h.transfers.set("m1", doc);
    vi.mocked(h.client.schedules).mockResolvedValueOnce({
      migrationId: "m1", slug: "alice", op: "restore", created: 1, existing: 0,
      failed: [{ name: "Proactive check", agentId: CHECK.agentId, sourceJobId: CHECK.sourceJobId, error: "invalid cron", retryable: false }],
    } as ScheduleRestoreResult as never);

    const failures = await restoreScheduleTransfer(h.deps, { migrationId: "m1", slug: "alice", gatewayId: "iso-b" });
    expect(failures).toEqual([{ name: "Proactive check", agentId: CHECK.agentId, sourceJobId: CHECK.sourceJobId, error: "invalid cron", transient: false }]);
    expect(h.transfers.get("m1")?.restoredTo).toBeUndefined();

    h.transfers.set("m2", { ...doc, migrationId: "m2" });
    vi.mocked(h.client.schedules).mockResolvedValueOnce({
      migrationId: "m2", slug: "alice", op: "restore", created: 2, existing: 0, failed: [],
    } as ScheduleRestoreResult as never);
    expect(await restoreScheduleTransfer(h.deps, { migrationId: "m2", slug: "alice", gatewayId: "iso-b", custodyReleased: false })).toEqual([]);
    expect(h.transfers.get("m2")?.restoredTo).toBeUndefined();
    expect(await restoreScheduleTransfer(h.deps, { migrationId: "m2", slug: "alice", gatewayId: "iso-b", custodyReleased: true })).toEqual([]);
    expect(h.transfers.get("m2")?.restoredTo).toBe("iso-b");
    expect(h.client.schedules).toHaveBeenCalledTimes(2);
  });
});
