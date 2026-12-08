import { beforeEach, describe, expect, it, vi } from "vitest";
import type { PlatformStateStore } from "@octogee/core/platform-state";
import type { Operation } from "@octogee/shared/types/glm";
import { createDurableRebuildRollbackHandler } from "./durable-rebuild-rollback.js";
import type { GatewayVmDescription } from "./compute-vm.js";

const core = vi.hoisted(() => ({
  read: vi.fn(), advance: vi.fn(), recordBoot: vi.fn(), readVerified: vi.fn(),
}));
vi.mock("@octogee/core/durable-user-rebuild", () => ({
  readDurableRebuildRollback: core.read, advanceDurableRebuildRollback: core.advance,
  recordDurableRebuildRollbackSourceBoot: core.recordBoot,
}));
vi.mock("./verified-openclaw-build.js", () => ({ readVerifiedRollbackSource: core.readVerified }));

const uid = "alice";
const id = "operation";
const original = { name: "old-vm", zone: "local", instanceId: "1" };
const candidate = { name: "new-vm", zone: "local", instanceId: "2" };
const scope = {
  input: { uid, slug: uid, operationId: id, fromGatewayId: "original", toGatewayId: "candidate" },
  writers: { source: original, target: candidate },
  disks: { sourceHomeDiskId: "21", sourceBootDiskId: "22", targetHomeDiskId: "31", targetBootDiskId: "32" },
};
const operation = { id, startedAt: 10_001 } as Operation;
function vmDescription(writer: typeof original, gatewayId: string, status: string): GatewayVmDescription {
  return { ...writer, gatewayId, status, machineType: null, internalIp: "10.0.0.2", provisioningModel: "STANDARD",
    labels: { "octogee-owner-uid": uid }, metadata: {}, lastStartedAt: 100, serviceAccounts: [] };
}

function fixture() {
  const source = vmDescription(original, "original", "TERMINATED");
  const target = vmDescription(candidate, "candidate", "RUNNING");
  const events: string[] = [];
  let phase = "armed";
  let targetStopAckLost = false;
  let schedulerReplyLost = false;
  let credentialsScopeUnavailable = false;
  let targetExclusion: unknown;
  const vm = {
    describe: vi.fn(async name => ({ ...(name === original.name ? source : target) })),
    readAttachedGuestDisks: vi.fn(async name => name === original.name ?
      { homeDiskId: "21", bootDiskId: "22", bootImageId: "42" } : { homeDiskId: "31", bootDiskId: "32", bootImageId: "43" }),
    start: vi.fn(async () => {
      events.push("source-start");
      source.status = "RUNNING";
      source.lastStartedAt = 10_100;
      return { fellBackToStandard: false };
    }),
    stop: vi.fn(async () => {
      target.status = "TERMINATED";
      events.push("target-stop");
      if (targetStopAckLost) throw new Error("lost provider stop acknowledgment");
    }),
  };
  core.read.mockImplementation(async () => ({ ...scope, receipt: { phase, targetExclusion, sourceRelease: 1,
    sourcePayloadHash: "approved", sourceOpenClawBuild: "original-build" } }));
  core.advance.mockImplementation(async (_store, { observedPhase: expected, targetExclusion: exclusion }) => {
    expect(expected).toBe(phase);
    if (phase === "armed") {
      expect(target.status).toBe("TERMINATED");
      expect(exclusion).toMatchObject({ instanceId: candidate.instanceId, homeDiskId: "31", bootDiskId: "32", status: "TERMINATED" });
      targetExclusion = exclusion;
      events.push("source-regrant");
    }
    phase = ({ armed: "target-excluded", "target-excluded": "scheduler-resumed", "scheduler-resumed": "ingress-resumed",
      "ingress-resumed": "complete" } as Record<string, string>)[phase];
  });
  core.recordBoot.mockImplementation(async () => { events.push("record-source-boot"); });
  core.readVerified.mockResolvedValue(true);
  const run = createDurableRebuildRollbackHandler({
    store: {} as PlatformStateStore, vm, now: () => phase === "armed" ? 10_010 : 10_200,
    buildClient: (_sourceIp, authority) => ({
      scheduler: vi.fn(async () => {
        events.push("resume-scheduler");
        if (schedulerReplyLost) throw new Error("lost scheduler response");
        return { ok: true };
      }) as never,
      resume: vi.fn(async () => {
        expect(authority.expectedUserUid).toBe(uid);
        if (credentialsScopeUnavailable) target.status = "RUNNING";
        await authority.assertCurrent();
        events.push("resume-ingress");
      }),
      verifyTarget: vi.fn(async () => { events.push("verify"); return { ready: true }; }) as never,
    }),
  });
  return { events, vm, target,
    loseStop: (value: boolean) => { targetStopAckLost = value; },
    loseScheduler: (value: boolean) => { schedulerReplyLost = value; },
    loseCredentialScope: (value: boolean) => { credentialsScopeUnavailable = value; },
    run: () => run(operation, { reportStep: vi.fn(), assertActiveClaim: vi.fn() }) };
}

describe("durable rebuild rollback worker", () => {
  beforeEach(() => vi.clearAllMocks());

  it("observes a lost target stop acknowledgment on replay before readmission, and repeats only the lost source scheduler phase", async () => {
    const h = fixture();
    h.loseStop(true);
    expect(await h.run()).toMatchObject({ rolledBack: false, output: { durableRebuildFencePending: true } });
    expect(h.events).toEqual(["target-stop"]);
    h.loseScheduler(true);
    expect(await h.run()).toMatchObject({ rolledBack: false, output: { durableRebuildFencePending: true } });
    expect(h.events).toEqual(["target-stop", "source-regrant", "source-start", "record-source-boot", "resume-scheduler"]);
    h.loseScheduler(false);
    expect(await h.run()).toMatchObject({ rolledBack: true });
    expect(h.events.slice(5)).toEqual(["record-source-boot", "resume-scheduler", "resume-ingress", "verify"]);
    expect(await h.run()).toMatchObject({ rolledBack: true });
    expect(h.vm.stop).toHaveBeenCalledTimes(1);
    expect(h.vm.start).toHaveBeenCalledTimes(1);
    expect(h.events.filter(event => event === "resume-ingress")).toHaveLength(1);
  });

  it("refuses to touch source admission or start if target disk identity is wrong", async () => {
    const h = fixture();
    h.vm.readAttachedGuestDisks.mockImplementation(async () => ({ homeDiskId: "unknown", bootDiskId: "unknown", bootImageId: "1" }));
    expect(await h.run()).toMatchObject({ rolledBack: false, output: { durableRebuildFencePending: true } });
    expect(h.events).toEqual([]);
  });

  it("passes exact owner and rechecks physical target custody inside source credential preparation", async () => {
    const h = fixture();
    h.loseCredentialScope(true);
    expect(await h.run()).toMatchObject({ rolledBack: false, output: { durableRebuildFencePending: true } });
    expect(h.events).toContain("resume-scheduler");
    expect(h.events).not.toContain("resume-ingress");
  });
});
