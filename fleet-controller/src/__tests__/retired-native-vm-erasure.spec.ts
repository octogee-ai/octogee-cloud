import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { describe, expect, it, vi } from "vitest";
import { rebuildVmName } from "../vm-lifecycle.js";
import type { GatewayVmDescription } from "../lib/compute-vm.js";
import { isInactiveRetiredNativeVmForSuspension, readRetiredNativeVmEvidence } from "../lib/user-ops/retired-native-vm-erasure.js";

const retirement = { gatewayId: "builder-old", operationId: "retire-old", version: 1, completedAt: 4, runtime: "gce-vm" } as const;
const scope = { uid: "UidOwner", retirement, deletionId: "delete-1" };
const environment = "test";
const vm = {
  instanceId: "140", name: "user-computer", zone: "us-central1-b", status: "SUSPENDED",
  gatewayId: retirement.gatewayId, labels: {
    "octogee-owner-uid": scope.uid.toLowerCase(), "octogee-environment": environment,
    "octogee-gateway-id": retirement.gatewayId, purpose: "octogee-computer",
  },
  metadata: { "octogee-owner-uid": scope.uid }, machineType: null, internalIp: null, lastStartedAt: null,
  provisioningModel: null, serviceAccounts: [],
} satisfies GatewayVmDescription;
const home = { projectId: "test", zone: vm.zone, name: "owner-home", id: "200",
  sizeGb: 20, diskType: "pd-balanced", source: "projects/test/zones/us-central1-b/disks/owner-home" };

function fixture() {
  const docs: Record<string, Record<string, unknown>> = {
    [`customerDeletionJobs/${scope.deletionId}`]: { uid: scope.uid, status: "hibernating", retiredGatewayProofs: { [retirement.gatewayId]: retirement } },
    [`users/${scope.uid}`]: { username: "owner", accountLifecycle: {
      status: "deletion_scheduled", deletionId: scope.deletionId, eraseAfter: 1,
    }, provisioning: {
      homeDisk: home,
      computer: { instanceName: vm.name, gatewayId: retirement.gatewayId, zone: vm.zone, instanceId: vm.instanceId, parkedAt: 2,
        checkpoint: { outcome: "stale", requestedAt: null, completedAt: null },
      },
    } },
  };
  const store = createDocumentFixtureStore(docs);
  const compute = {
    list: vi.fn<() => Promise<GatewayVmDescription[]>>(async () => [vm]),
    describe: vi.fn<(_name: string, _zone: string) => Promise<GatewayVmDescription | null>>(async () => vm),
    readAttachedGuestDisks: vi.fn(async () => ({ bootImageId: "70", bootDiskId: "199", homeDiskId: home.id })),
  };
  return { docs, store, compute, run: () => readRetiredNativeVmEvidence({ store, vm: compute, environment }, scope) };
}

describe("parked native VM authority before account erasure", () => {
  it("recognizes the exact locked owner's parked VM after its retired root and runtime row are gone", async () => {
    const h = fixture();
    await expect(h.run()).resolves.toBe("parked");
    expect(h.compute.list).toHaveBeenCalledExactlyOnceWith({ labels: {
      "octogee-gateway-id": retirement.gatewayId, "octogee-environment": environment,
    } });
    expect(h.compute.readAttachedGuestDisks).toHaveBeenCalledExactlyOnceWith(vm.name, vm.zone, scope.uid, vm.instanceId, home.name);
    expect(h.compute.describe.mock.calls).toEqual([[vm.name, vm.zone], [vm.name, vm.zone]]);
  });

  it.each(["succeeded", "failed", "missing", "changed-cutover"] as const)(
    "requires the exact completed scheduler return to prove a retired VM: %s", async scenario => {
      const h = fixture();
      const sourceGatewayId = "builder-returned";
      const sharedGatewayId = "shared-current";
      const migrationId = "scheduler-return";
      const returnOperationId = "owner-return";
      const receipt = {
        uid: scope.uid, slug: "owner", sourceGatewayId, sharedGatewayId, migrationId, returnOperationId,
        instanceName: "owner-previous-vm", instanceId: "135", zone: home.zone,
        homeDiskId: home.id, homeDiskSource: home.source, cutoverCommittedAt: 1, completedAt: 2,
      };
      await h.store.users.records.setFence(scope.uid, "pendingNativeSchedulerRetirement", receipt, "absent");
      if (scenario !== "missing") {
        h.docs[`glmOperations/${returnOperationId}`] = {
          kind: "migrate-user", status: scenario === "failed" ? "failed" : "succeeded",
          createdAt: 0, startedAt: 1, cutoverCommittedAt: scenario === "changed-cutover" ? 2 : 1, completedAt: 2,
          input: { uid: scope.uid, fromGatewayId: sourceGatewayId, toGatewayId: sharedGatewayId },
          schedulerHandoff: { migrationId, uid: scope.uid, slug: "owner", fromGatewayId: sourceGatewayId, toGatewayId: sharedGatewayId },
        };
      }
      await expect(h.run()).resolves.toBe(scenario === "succeeded" ? "parked" : "unverified");
      expect((await h.store.users.records.get(scope.uid))?.fences.pendingNativeSchedulerRetirement).toEqual(receipt);
    },
  );

  it.each(["parked", "running", "wrong-job", "missing-proof"])(
    "checks the suspending owner's retired native runtime without advancing erasure: %s", async scenario => {
      const h = fixture();
      const job = h.docs[`customerDeletionJobs/${scope.deletionId}`]!;
      job.version = 1;
      job.status = scenario === "wrong-job" ? "hibernating" : "suspending";
      job.requestedBy = "operator";
      job.currentGatewayId = retirement.gatewayId;
      if (scenario === "missing-proof") job.retiredGatewayProofs = {};
      if (scenario === "running") h.compute.describe.mockResolvedValue({ ...vm, status: "RUNNING" });
      const deps = { store: h.store, vm: h.compute, environment };
      await expect(isInactiveRetiredNativeVmForSuspension(deps, scope.uid, scope.deletionId, retirement.gatewayId)).resolves.toBe(scenario === "parked");
      if (scenario === "parked") await expect(h.run()).resolves.toBe("unverified");
    },
  );

  it("recognizes exact retired candidate custody with its own home", async () => {
    const h = fixture();
    const candidate = { ...vm, name: rebuildVmName(environment, scope.uid, retirement.gatewayId),
      labels: { ...vm.labels, purpose: "octogee-rebuild-candidate" } };
    const candidateHome = { ...home, id: "201", name: "candidate-home", source: "projects/test/zones/us-central1-b/disks/candidate-home" };
    h.compute.list.mockResolvedValueOnce([candidate]);
    h.compute.describe.mockResolvedValue(candidate);
    h.compute.readAttachedGuestDisks.mockResolvedValueOnce({ bootImageId: "70", bootDiskId: "199", homeDiskId: candidateHome.id });
    h.docs[`glmGateways/${retirement.gatewayId}`] = {
      docKind: "runtime", gatewayId: retirement.gatewayId, runtime: "gce-vm", lifecycle: "failed", retiredAt: 3, release: 1,
      vm: { instanceName: candidate.name, instanceId: candidate.instanceId, zone: candidate.zone, status: "SUSPENDED" },
      vmHome: { durableRebuildCandidate: { uid: scope.uid, sourceGatewayId: "builder-from", sourceAssignmentEpoch: 1,
        phase: "preparing", instanceId: vm.instanceId, home: candidateHome,
        targetRelease: { release: 1, payloadHash: "1".repeat(64), openclawSourceSha: "2".repeat(40) },
      } },
    };
    await expect(h.run()).resolves.toBe("parked");
  });

  it("proves a preparing candidate whose exact VM retirement was recorded before its home marker", async () => {
    const h = fixture();
    const candidate = { ...vm, name: rebuildVmName(environment, scope.uid, retirement.gatewayId),
      labels: { ...vm.labels, purpose: "octogee-rebuild-candidate" } };
    h.compute.list.mockResolvedValueOnce([candidate]);
    h.compute.describe.mockResolvedValue(candidate);
    h.docs[`glmGateways/${retirement.gatewayId}`] = {
      docKind: "runtime", gatewayId: retirement.gatewayId, runtime: "gce-vm", lifecycle: "failed", retiredAt: 3, release: 1,
      vm: { instanceName: candidate.name, instanceId: candidate.instanceId, zone: candidate.zone, status: "SUSPENDED" },
      vmHome: { durableRebuildCandidate: { uid: scope.uid, sourceGatewayId: "builder-from", sourceAssignmentEpoch: 1,
        phase: "preparing", targetRelease: { release: 1, payloadHash: "1".repeat(64), openclawSourceSha: "2".repeat(40) },
      } },
    };
    await expect(h.run()).resolves.toBe("parked");
    expect(h.compute.readAttachedGuestDisks).toHaveBeenCalledExactlyOnceWith(
      candidate.name, candidate.zone, scope.uid, candidate.instanceId, `${candidate.name}-home`,
    );
  });

  it.each<Partial<GatewayVmDescription>>([
    { instanceId: "141" },
    { name: "replacement" },
    { gatewayId: "builder-foreign" },
    { zone: "us-central1-c" },
    { status: "RUNNING" },
    { status: "SUSPENDING" },
    { status: "STOPPING" },
    { labels: { ...vm.labels, purpose: "unknown" } },
    { labels: { ...vm.labels, "octogee-owner-uid": "foreign" } },
    { metadata: { "octogee-owner-uid": "Foreign" } },
  ])("blocks unexpected Compute identity or state %j", async change => {
    const h = fixture();
    h.compute.list.mockResolvedValueOnce([{ ...vm, ...change }]);
    await expect(h.run()).resolves.toBe("unverified");
    expect(h.compute.readAttachedGuestDisks).not.toHaveBeenCalled();
  });

  it("blocks a second VM or a foreign home attachment", async () => {
    const h = fixture();
    h.compute.list.mockResolvedValueOnce([vm, { ...vm, instanceId: "141" }]);
    await expect(h.run()).resolves.toBe("unverified");
    h.compute.readAttachedGuestDisks.mockResolvedValueOnce({ bootImageId: "70", bootDiskId: "199", homeDiskId: "wrong-home" });
    await expect(h.run()).resolves.toBe("unverified");
  });

  it("rejects a replacement that appears after the attached home check", async () => {
    const h = fixture();
    h.compute.describe.mockResolvedValueOnce(vm).mockResolvedValueOnce({ ...vm, instanceId: "143" });
    await expect(h.run()).resolves.toBe("unverified");
  });

  it("rejects an assignment that appears during provider observation", async () => {
    const h = fixture();
    h.compute.describe.mockResolvedValueOnce(vm).mockImplementationOnce(async () => {
      h.docs[`gateways/shared-new/assignments/${scope.uid}`] = {
        uid: scope.uid, gatewayId: "shared-new", slug: "owner", state: "serving", source: "migrate-user", epoch: 3,
      };
      return vm;
    });
    await expect(h.run()).resolves.toBe("unverified");
  });

  it("does not mistake a lost gateway label or a replacement ordinary VM for absence", async () => {
    const h = fixture();
    h.compute.list.mockResolvedValueOnce([]);
    h.compute.describe.mockResolvedValueOnce({ ...vm, labels: { ...vm.labels, "octogee-gateway-id": "foreign" } });
    await expect(h.run()).resolves.toBe("unverified");

    h.compute.list.mockResolvedValueOnce([]).mockResolvedValueOnce([{ ...vm, instanceId: "141", name: "replacement" }]);
    h.compute.describe.mockResolvedValueOnce(null);
    await expect(h.run()).resolves.toBe("unverified");

    h.compute.list.mockResolvedValueOnce([]).mockResolvedValueOnce([]);
    h.compute.describe.mockResolvedValueOnce(null);
    await expect(h.run()).resolves.toBe("absent");
  });

  it("does not treat an absent candidate as settled while an unfamiliar owner VM remains", async () => {
    const h = fixture();
    const candidateName = rebuildVmName(environment, scope.uid, retirement.gatewayId);
    h.docs[`glmGateways/${retirement.gatewayId}`] = {
      docKind: "runtime", gatewayId: retirement.gatewayId, runtime: "gce-vm", lifecycle: "failed", retiredAt: 3, release: 1,
      vm: { instanceName: candidateName, instanceId: "141", zone: vm.zone, status: "SUSPENDED" },
      vmHome: { durableRebuildCandidate: { uid: scope.uid, sourceGatewayId: "builder-from", sourceAssignmentEpoch: 1,
        phase: "preparing", targetRelease: { release: 1, payloadHash: "1".repeat(64), openclawSourceSha: "2".repeat(40) },
      } },
    };
    h.compute.describe.mockResolvedValueOnce(null);
    h.compute.list.mockResolvedValueOnce([]).mockResolvedValueOnce([{ ...vm, instanceId: "142", gatewayId: "builder-foreign" }]);
    await expect(h.run()).resolves.toBe("unverified");
  });

  it.each([
    { phase: "hibernating", otherVmStatus: "SUSPENDED", expected: true },
    { phase: "suspending", otherVmStatus: "SUSPENDED", expected: true },
    { phase: "suspending", otherVmStatus: "RUNNING", expected: false },
  ])("checks an absent primary gateway with another retired owner VM during $phase ($otherVmStatus)", async ({ phase, otherVmStatus, expected }) => {
    const h = fixture();
    const otherGateway = "builder-other";
    const otherProof = { ...retirement, gatewayId: otherGateway, operationId: "retire-other" };
    const job = h.docs[`customerDeletionJobs/${scope.deletionId}`]!;
    Object.assign(job, {
      version: 1, status: phase, requestedBy: "operator", currentGatewayId: retirement.gatewayId,
      retiredGatewayProofs: { [retirement.gatewayId]: retirement, [otherGateway]: otherProof },
    });
    await h.store.users.records.patch(scope.uid, { home: { computer: {
      instanceName: vm.name, zone: vm.zone, instanceId: vm.instanceId, gatewayId: otherGateway, parkedAt: 2,
      checkpoint: { outcome: "stale", requestedAt: null, completedAt: null },
    } } });
    h.compute.list.mockResolvedValueOnce([]).mockResolvedValueOnce([{
      ...vm, status: otherVmStatus, gatewayId: otherGateway, labels: { ...vm.labels, "octogee-gateway-id": otherGateway },
    }]);
    if (phase === "suspending") {
      const deps = { store: h.store, vm: h.compute, environment };
      await expect(isInactiveRetiredNativeVmForSuspension(deps, scope.uid, scope.deletionId, retirement.gatewayId)).resolves.toBe(expected);
    } else {
      await expect(h.run()).resolves.toBe("absent");
    }
  });

  it("rejects when the deletion lock is replaced", async () => {
    const h = fixture();
    await h.store.users.records.patch(scope.uid, { accountLifecycle: { status: "deletion_scheduled", deletionId: "other", eraseAfter: 1 } });
    await expect(h.run()).resolves.toBe("unverified");
    expect(h.compute.list).not.toHaveBeenCalled();
  });
});
