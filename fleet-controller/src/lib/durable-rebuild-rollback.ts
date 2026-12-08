import {
  advanceDurableRebuildRollback, readDurableRebuildRollback, recordDurableRebuildRollbackSourceBoot,
  type DurableRebuildDisks, type DurableRebuildRequest, type DurableRebuildVm,
} from "@octogee/core/durable-user-rebuild";
import type { MigrationClient } from "@octogee/core/fleet-migration-client";
import type { PlatformStateStore } from "@octogee/core/platform-state";
import type { OperationHandler } from "../operation-router.js";
import type { GatewayVmClient, GatewayVmDescription } from "./compute-vm.js";
import { runGatewayRuntimeExclusive } from "./gateway-runtime-mutation.js";
import { readVerifiedRollbackSource } from "./verified-openclaw-build.js";

type RollbackVmClient = Pick<GatewayVmClient, "describe" | "readAttachedGuestDisks" | "start" | "stop">;
type RollbackState = Awaited<ReturnType<typeof readDurableRebuildRollback>>;
type ResumeClient = Pick<MigrationClient, "scheduler" | "resume" | "verifyTarget">;

function verifyOwnedVm(vm: GatewayVmDescription | null, expected: DurableRebuildVm, gatewayId: string, uid: string) {
  if (!vm || vm.instanceId !== expected.instanceId || vm.name !== expected.name || vm.zone !== expected.zone ||
      vm.gatewayId !== gatewayId || vm.labels["octogee-owner-uid"] !== uid.toLowerCase()) {
    throw new Error("durable rebuild rollback virtual machine custody changed");
  }
  return vm;
}

async function observeRollbackVm(
  vm: RollbackVmClient, input: DurableRebuildRequest, expected: DurableRebuildVm, disks: DurableRebuildDisks,
  role: "source" | "target",
) {
  const gatewayId = role === "source" ? input.fromGatewayId : input.toGatewayId;
  const describe = async () => verifyOwnedVm(await vm.describe(expected.name, expected.zone), expected, gatewayId, input.uid);
  const before = await describe();
  const attached = await vm.readAttachedGuestDisks(expected.name, expected.zone, input.uid, expected.instanceId);
  if (attached.homeDiskId !== (role === "source" ? disks.sourceHomeDiskId : disks.targetHomeDiskId) ||
      attached.bootDiskId !== (role === "source" ? disks.sourceBootDiskId : disks.targetBootDiskId)) {
    throw new Error("durable rebuild rollback attached disk custody changed");
  }
  const after = await describe();
  if (before.status !== after.status || before.lastStartedAt !== after.lastStartedAt || before.internalIp !== after.internalIp) {
    throw new Error("durable rebuild rollback physical state changed during verification");
  }
  return after;
}

export function createDurableRebuildRollbackHandler(deps: {
  store: PlatformStateStore;
  vm: RollbackVmClient;
  now: () => number;
  buildClient: (sourceIp: string, authority: { expectedUserUid: string; assertCurrent: () => Promise<void> }) => ResumeClient;
}): OperationHandler {
  const { store, vm, now } = deps;
  return async (op, ctx) => {
    const claimStartedAt = op.startedAt;
    if (claimStartedAt === null || !ctx.assertActiveClaim) {
      return { success: false, rolledBack: false, steps: [], error: "durable rebuild rollback requires an active claim" };
    }
    const current = () => readDurableRebuildRollback(store, op.id, claimStartedAt);
    const advance = (phase: RollbackState["receipt"]["phase"]) => advanceDurableRebuildRollback(store, { operationId: op.id, claimStartedAt, observedPhase: phase, now: now() });
    const moved = () => ({ success: false, rolledBack: true, steps: [],
      error: "durable rebuild rolled back to the original serving Builder", output: { durableRebuildRollbackCompleted: true } });
    try {
      let state = await current();
      if (state.receipt.phase === "complete") return moved();
      if (state.receipt.phase === "armed") {
        await runGatewayRuntimeExclusive(async () => {
          const scope = await current();
          const stoppedSource = await observeRollbackVm(vm, scope.input, scope.writers.source, scope.disks, "source");
          if (stoppedSource.status !== "TERMINATED") throw new Error("durable rebuild rollback original source is not stopped");
          const target = await observeRollbackVm(vm, scope.input, scope.writers.target, scope.disks, "target");
          if (target.status === "RUNNING" || target.status === "SUSPENDED") {
            await ctx.assertActiveClaim!();
            await vm.stop(target.name, target.zone);
          }
          await requireTargetStopped(scope);
          const observedAt = now();
          await advanceDurableRebuildRollback(store, { operationId: op.id, claimStartedAt, observedPhase: "armed",
            now: observedAt, targetExclusion: { instanceId: scope.writers.target.instanceId, bootDiskId: scope.disks.targetBootDiskId,
              homeDiskId: scope.disks.targetHomeDiskId, status: "TERMINATED", observedAt } });
        });
        state = await current();
      }
      await runGatewayRuntimeExclusive(async () => {
          const scope = await current();
          await requireTargetStopped(scope);
          let original = await observeRollbackVm(vm, scope.input, scope.writers.source, scope.disks, "source");
          if (original.status === "TERMINATED") {
            await ctx.assertActiveClaim!();
            await vm.start(original.name, original.zone);
            original = await observeRollbackVm(vm, scope.input, scope.writers.source, scope.disks, "source");
          }
          if (original.status === "RUNNING" && original.lastStartedAt !== null && original.internalIp) {
            await requireTargetStopped(scope);
            await recordDurableRebuildRollbackSourceBoot(store, op.id, claimStartedAt,
              { ...scope.writers.source, status: "RUNNING", startedAt: original.lastStartedAt,
                internalIp: original.internalIp, provisioningModel: original.provisioningModel }, now());
          }
      });
      if (state.receipt.phase === "target-excluded") {
        await resumeOneStep("target-excluded", async (client, request) => {
          await client.scheduler({ ...request, phase: "resume" });
        });
        state = await current();
      }
      if (state.receipt.phase === "scheduler-resumed") {
        await resumeOneStep("scheduler-resumed", (client, request) => client.resume({ ...request, requireExactAcknowledgement: true }));
      }
      await resumeOneStep("ingress-resumed", async (client, request) => {
        if (!(await client.verifyTarget(request)).ready) throw new Error("durable rebuild rollback original source is not ready");
      });
      return moved();
    } catch (error) {
      return { success: false, rolledBack: false, steps: [], output: { durableRebuildFencePending: true },
        error: `durable rebuild rollback pending: status 503: ${error instanceof Error ? error.message : String(error)}` };
    }

    async function requireTargetStopped(state: RollbackState) {
      if ((await observeRollbackVm(vm, state.input, state.writers.target, state.disks, "target")).status !== "TERMINATED") {
        throw new Error("durable rebuild rollback target is not physically excluded");
      }
      await current();
    }

    async function resumeOneStep(phase: RollbackState["receipt"]["phase"], action: (
      client: ResumeClient, request: { gatewayId: string; slug: string; migrationId: string },
    ) => Promise<void>) {
      const state = await current();
      if (state.receipt.phase !== phase) throw new Error("durable rebuild rollback phase changed");
      await requireTargetStopped(state);
      const { input, receipt } = state;
      const original = await observeRollbackVm(vm, input, state.writers.source, state.disks, "source");
      if (original.status !== "RUNNING" || !original.internalIp || original.lastStartedAt === null ||
          !receipt.targetExclusion || original.lastStartedAt < receipt.targetExclusion.observedAt ||
          !await readVerifiedRollbackSource(store, input.fromGatewayId, { operationId: input.operationId,
            ownerSlug: input.slug, instanceId: state.writers.source.instanceId, lastStartedAt: original.lastStartedAt,
            release: receipt.sourceRelease, payloadHash: receipt.sourcePayloadHash, openclawSourceSha: receipt.sourceOpenClawBuild }, now())) {
        throw new Error("durable rebuild rollback is waiting for verified original Builder boot");
      }
      const assertCurrent = async () => {
        await ctx.assertActiveClaim!();
        await requireTargetStopped(state);
        const confirmed = await observeRollbackVm(vm, input, state.writers.source, state.disks, "source");
        if (confirmed.status !== "RUNNING" || confirmed.lastStartedAt !== original.lastStartedAt ||
            confirmed.internalIp !== original.internalIp || (await current()).receipt.phase !== phase) {
          throw new Error("durable rebuild rollback source changed during recovery");
        }
      };
      await assertCurrent();
      await action(deps.buildClient(original.internalIp, { expectedUserUid: input.uid, assertCurrent }),
        { gatewayId: input.fromGatewayId, slug: input.slug, migrationId: `mig-${op.id}` });
      await assertCurrent();
      await advance(phase);
    }
  };
}
