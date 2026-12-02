import type { PlatformStateStore, PlatformStateTransaction } from "@octogee/core/platform-state";

interface RevisionConfigStatusInput {
  gatewayId: string;
  revisionId: string;
  status: Record<string, unknown>;
  writer?: { uid: string; podUid: string; podName: string };
  now?: number;
}

function cleanAcceptedCommit(status: Record<string, unknown>): string | undefined {
  const { acceptedCommit } = status;
  if (status.state === "clean" && typeof acceptedCommit === "string" && /^[a-f0-9]{40}$/.test(acceptedCommit)) return acceptedCommit;
}

async function acceptedWriterCheckpoint(tx: PlatformStateTransaction, input: RevisionConfigStatusInput) {
  const { writer, gatewayId } = input;
  const commit = cleanAcceptedCommit(input.status);
  if (!writer || !commit) return;
  const [root, assignment] = await Promise.all([
    tx.gateways.roots.get(gatewayId), tx.gateways.assignments.get(gatewayId, writer.uid),
  ]);
  const source = root?.ephemeralWriter;
  if (root?.ownerUid === writer.uid && source && !source.exclusion && source.podUid === writer.podUid &&
      source.podName === writer.podName && assignment?.state === "serving" && assignment.slug === root.builderSlug) {
    return { uid: writer.uid, assignmentEpoch: assignment.epoch, podUid: writer.podUid,
      commit, observedAt: input.now ?? Date.now() };
  }
}

export async function recordRevisionSystemConfigStatus(store: PlatformStateStore, input: RevisionConfigStatusInput): Promise<boolean> {
  if (input.revisionId !== input.gatewayId) return false;
  return store.transaction({ label: "fleet-broker.system-config-status" }, async (tx) => {
    const runtime = await tx.fleetRegistry.get(input.gatewayId);
    if (runtime === null) return false;
    const checkpoint = await acceptedWriterCheckpoint(tx, input) ?? runtime.heartbeat.configStatus?.acceptedCheckpoint;
    await tx.fleetRegistry.patch(input.gatewayId, {
      heartbeat: {
        ...runtime.heartbeat,
        configStatus: { ...input.status, ...(checkpoint ? { acceptedCheckpoint: checkpoint } : {}), observedAt: { serverNow: true } },
      },
    }, { revision: runtime.revision });
    return true;
  });
}
