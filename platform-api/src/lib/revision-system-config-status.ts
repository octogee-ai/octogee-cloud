import type { PlatformStateStore } from "@octogee/core/platform-state";

export async function recordRevisionSystemConfigStatus(
  store: PlatformStateStore,
  input: {
    gatewayId: string;
    revisionId: string;
    status: Record<string, unknown>;
    writer?: { uid: string; podUid: string; podName: string };
    now?: number;
  },
): Promise<boolean> {
  if (input.revisionId !== input.gatewayId) return false;
  return store.transaction({ label: "fleet-broker.system-config-status" }, async (tx) => {
    const runtime = await tx.fleetRegistry.get(input.gatewayId);
    if (runtime === null) return false;
    let checkpoint = runtime.heartbeat.configStatus?.acceptedCheckpoint;
    const { writer, gatewayId, status } = input;
    if (writer && status.state === "clean" && typeof status.acceptedCommit === "string" && /^[a-f0-9]{40}$/.test(status.acceptedCommit)) {
      const [root, assignment] = await Promise.all([
        tx.gateways.roots.get(gatewayId), tx.gateways.assignments.get(gatewayId, writer.uid),
      ]);
      const source = root?.ephemeralWriter;
      if (root?.ownerUid === writer.uid && source && !source.exclusion && source.podUid === writer.podUid &&
          source.podName === writer.podName && assignment?.state === "serving" && assignment.slug === root.builderSlug) {
        checkpoint = { uid: writer.uid, assignmentEpoch: assignment.epoch, podUid: writer.podUid,
          commit: status.acceptedCommit, observedAt: input.now ?? Date.now() };
      }
    }
    await tx.fleetRegistry.patch(input.gatewayId, {
      heartbeat: {
        ...runtime.heartbeat,
        configStatus: { ...input.status, ...(checkpoint ? { acceptedCheckpoint: checkpoint } : {}), observedAt: { serverNow: true } },
      },
    }, { revision: runtime.revision });
    return true;
  });
}
