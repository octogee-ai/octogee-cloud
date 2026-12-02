import type { DurableRebuildRequest } from "@octogee/core/durable-user-rebuild";
import { describe, expect, it, vi } from "vitest";
import type { GatewayVmDescription } from "./compute-vm.js";
import { createPlannedRebuildWriters } from "./planned-rebuild-writers.js";

const source = { name: "source", zone: "zone", instanceId: "1" };
const target = { name: "target", zone: "zone", instanceId: "2" };
const request = { uid: "uid-alice", fromGatewayId: "builder-source", toGatewayId: "builder-target" } as DurableRebuildRequest;

function vmDescription(writer: typeof source, gatewayId: string, status = "RUNNING"): GatewayVmDescription {
  return { ...writer, gatewayId, status, labels: { "octogee-owner-uid": request.uid },
    metadata: {}, internalIp: "10.0.0.2", machineType: null, provisioningModel: null, lastStartedAt: null, serviceAccounts: [] };
}

function fixture() {
  const vm = {
    describe: vi.fn(async name => name === source.name ? vmDescription(source, request.fromGatewayId) : vmDescription(target, request.toGatewayId)),
    readAttachedGuestDisks: vi.fn(async name => name === source.name
      ? { homeDiskId: "10", bootDiskId: "11", bootImageId: "12" }
      : { homeDiskId: "20", bootDiskId: "21", bootImageId: "22" }),
    stop: vi.fn(async () => undefined),
  };
  return { vm, writers: createPlannedRebuildWriters(vm) };
}

describe("planned rebuild writers", () => {
  it("refuses a candidate with the source's disk", async () => {
    const h = fixture();
    h.vm.readAttachedGuestDisks
      .mockResolvedValueOnce({ homeDiskId: "10", bootDiskId: "11", bootImageId: "12" })
      .mockResolvedValueOnce({ homeDiskId: "10", bootDiskId: "21", bootImageId: "22" });
    await expect(h.writers.verifyFreshCandidate(request, { source, target })).rejects.toThrow("shares the source home or boot disk");
  });

  it("refuses a new target disk attachment after source save", async () => {
    const h = fixture();
    const saved = await h.writers.verifyFreshCandidate(request, { source, target });
    h.vm.readAttachedGuestDisks.mockResolvedValueOnce({ homeDiskId: "10", bootDiskId: "21", bootImageId: "22" });
    await expect(h.writers.verifyTargetDisks(request, target, saved)).rejects.toThrow("target disks changed");
  });

  it("confirms termination of the exact source VM and makes a second exclusion idempotent", async () => {
    const h = fixture();
    h.vm.describe.mockResolvedValueOnce(vmDescription(source, request.fromGatewayId))
      .mockResolvedValue(vmDescription(source, request.fromGatewayId, "TERMINATED"));
    await h.writers.excludeSource(request, source);
    await h.writers.excludeSource(request, source);
    expect(h.vm.stop).toHaveBeenCalledExactlyOnceWith(source.name, source.zone);
  });

  it("leaves a replacement VM running and reports the ambiguity", async () => {
    const h = fixture();
    h.vm.describe.mockResolvedValueOnce(vmDescription({ ...source, instanceId: "3" }, request.fromGatewayId));
    await expect(h.writers.excludeSource(request, source)).rejects.toThrow("a different virtual machine");
    expect(h.vm.stop).not.toHaveBeenCalled();
  });
});
