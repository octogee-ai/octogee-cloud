import type { GatewayRoot, PlatformStateStore, PlatformStateTransaction } from "@octogee/core/platform-state";

interface RevisionConfigStatusInput {
  gatewayId: string;
  revisionId: string;
  status: Record<string, unknown>;
  writer?: { uid?: string; podUid: string; podName: string };
  now?: number;
}

function cleanAcceptedCommit(status: Record<string, unknown>): string | undefined {
  const { acceptedCommit } = status;
  if (status.state === "clean" && typeof acceptedCommit === "string" && /^[a-f0-9]{40}$/.test(acceptedCommit)) return acceptedCommit;
}

async function readSoleSharedWriterAssignment(tx: PlatformStateTransaction, gatewayId: string, mounted: readonly string[]) {
  const rows = await tx.gateways.assignments.list(gatewayId);
  const assignment = rows[0];
  if (rows.length !== 1 || assignment?.state !== "serving" || mounted.length !== 1 || mounted[0] !== assignment.slug) return;
  const owner = await tx.users.records.get(assignment.uid);
  if (owner?.gateway?.gatewayId === gatewayId && owner.slug === assignment.slug) return assignment;
}

async function readIsolatedWriterAssignment(tx: PlatformStateTransaction, root: GatewayRoot, uid?: string) {
  if (!uid || root.gatewayClass !== "isolated" || root.ownerUid !== uid) return;
  const assignment = await tx.gateways.assignments.get(root.gatewayId, uid);
  return assignment?.state === "serving" && assignment.slug === root.builderSlug ? assignment : undefined;
}

async function acceptedWriterCheckpoint(tx: PlatformStateTransaction, input: RevisionConfigStatusInput, mounted: readonly string[]) {
  const { writer, gatewayId } = input;
  const commit = cleanAcceptedCommit(input.status);
  if (!writer || !commit) return;
  const root = await tx.gateways.roots.get(gatewayId);
  const source = root?.ephemeralWriter;
  if (!root || !source || source.exclusion || source.podUid !== writer.podUid || source.podName !== writer.podName) return;
  const assignment = root.gatewayClass === "shared" && !root.ownerUid && !writer.uid
    ? await readSoleSharedWriterAssignment(tx, gatewayId, mounted)
    : await readIsolatedWriterAssignment(tx, root, writer.uid);
  if (!assignment) return;
  return { uid: assignment.uid, assignmentEpoch: assignment.epoch, podUid: writer.podUid,
    commit, observedAt: input.now ?? Date.now() };
}

export async function recordRevisionSystemConfigStatus(store: PlatformStateStore, input: RevisionConfigStatusInput): Promise<boolean> {
  if (input.revisionId !== input.gatewayId) return false;
  return store.transaction({ label: "fleet-broker.system-config-status" }, async (tx) => {
    const runtime = await tx.fleetRegistry.get(input.gatewayId);
    if (runtime === null) return false;
    const checkpoint = await acceptedWriterCheckpoint(tx, input, runtime.heartbeat.mountedCustomers) ?? runtime.heartbeat.configStatus?.acceptedCheckpoint;
    await tx.fleetRegistry.patch(input.gatewayId, {
      heartbeat: {
        ...runtime.heartbeat,
        configStatus: { ...input.status, ...(checkpoint ? { acceptedCheckpoint: checkpoint } : {}), observedAt: { serverNow: true } },
      },
    }, { revision: runtime.revision });
    return true;
  });
}
