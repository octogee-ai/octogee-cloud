import type { DurableRebuildDisks, DurableRebuildRequest, DurableRebuildVm, DurableRebuildWriters } from "@octogee/core/durable-user-rebuild";
import type { GatewayVmClient, GatewayVmDescription } from "./compute-vm.js";

type VmClient = Pick<GatewayVmClient, "describe" | "stop" | "readAttachedGuestDisks">;

function matchesOwner(description: GatewayVmDescription, expected: DurableRebuildVm, gatewayId: string, uid: string): boolean {
  return description.instanceId === expected.instanceId && description.name === expected.name &&
    description.zone === expected.zone && description.gatewayId === gatewayId &&
    description.labels["octogee-owner-uid"] === uid.toLowerCase();
}

async function assertLiveOwnedVm(vm: VmClient, expected: DurableRebuildVm, gatewayId: string, uid: string) {
  const description = await vm.describe(expected.name, expected.zone);
  if (!description || !matchesOwner(description, expected, gatewayId, uid) || description.status !== "RUNNING") {
    throw new Error("durable rebuild requires the observed owned virtual machine");
  }
}

export function createPlannedRebuildWriters(vm: VmClient) {
  return {
    async verifyFreshCandidate(input: DurableRebuildRequest, { source, target }: DurableRebuildWriters): Promise<DurableRebuildDisks> {
      const targetDisks = async () => {
        await assertLiveOwnedVm(vm, target, input.toGatewayId, input.uid);
        return vm.readAttachedGuestDisks(target.name, target.zone, input.uid, target.instanceId);
      };
      if ("podUid" in source) {
        const disks = await targetDisks();
        return { targetHomeDiskId: disks.homeDiskId, targetBootDiskId: disks.bootDiskId };
      }
      const [oldDisks, newDisks] = await Promise.all([(async () => {
        await assertLiveOwnedVm(vm, source, input.fromGatewayId, input.uid);
        return vm.readAttachedGuestDisks(source.name, source.zone, input.uid, source.instanceId);
      })(), targetDisks()]);
      const sourceDisks = [oldDisks.homeDiskId, oldDisks.bootDiskId];
      if (sourceDisks.includes(newDisks.homeDiskId) || sourceDisks.includes(newDisks.bootDiskId)) {
        throw new Error("durable rebuild target shares the source home or boot disk");
      }
      return { sourceHomeDiskId: oldDisks.homeDiskId, sourceBootDiskId: oldDisks.bootDiskId,
        targetHomeDiskId: newDisks.homeDiskId, targetBootDiskId: newDisks.bootDiskId };
    },
    async verifyTargetDisks(input: DurableRebuildRequest, target: DurableRebuildVm, disks: DurableRebuildDisks): Promise<void> {
      await assertLiveOwnedVm(vm, target, input.toGatewayId, input.uid);
      const attached = await vm.readAttachedGuestDisks(target.name, target.zone, input.uid, target.instanceId);
      if (attached.homeDiskId !== disks.targetHomeDiskId || attached.bootDiskId !== disks.targetBootDiskId) {
        throw new Error("durable rebuild target disks changed after source save");
      }
    },
    async excludeSource(input: DurableRebuildRequest, source: DurableRebuildVm): Promise<void> {
      const current = await vm.describe(source.name, source.zone);
      if (!current) return;
      if (!matchesOwner(current, source, input.fromGatewayId, input.uid)) {
        throw new Error("durable rebuild refuses to stop a different virtual machine");
      }
      if (current.status === "TERMINATED") return;
      if (current.status !== "RUNNING" && current.status !== "SUSPENDED") {
        throw new Error("durable rebuild source virtual machine is still transitioning");
      }
      await vm.stop(source.name, source.zone);
      const stopped = await vm.describe(source.name, source.zone);
      if (stopped && (!matchesOwner(stopped, source, input.fromGatewayId, input.uid) || stopped.status !== "TERMINATED")) {
        throw new Error("durable rebuild source writer exclusion was not confirmed");
      }
    },
  };
}
