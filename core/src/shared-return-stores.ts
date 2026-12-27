import { isDeepStrictEqual } from "node:util";
import { assertSameAgentStoreCell } from "@octogee/shared/types/agent-store-cells";
import { activeAgentProjectIds } from "@octogee/shared/types/fleet-broker";
import { readSchedulerMigrationIdentity } from "@octogee/shared/types/glm";
import { projectAgentId, workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { collectStoredProjectAgentStates } from "./user-snapshot-mapping.js";
import type { AgentStoreRecord, GatewayAssignment, OperationRecord, PlatformStateTransaction, Stored } from "./platform-state/index.js";

export interface AgentStoreHandoffIdentity {
  agentId: string;
  storeId: string;
  schema: string;
}

export interface SharedStoreProof {
  uid: string;
  slug: string;
  gatewayId: string;
  agentStoreShardId?: string;
  stores: readonly AgentStoreHandoffIdentity[];
}

export type VerifySharedStores = (proof: SharedStoreProof, commit: () => Promise<boolean>) => Promise<boolean>;

export class SharedStoreConflict extends Error {
  override name = "SharedStoreConflict";
}

export async function sharedTranscriptRoster(tx: PlatformStateTransaction, uid: string, slug: string) {
  const projects = await collectStoredProjectAgentStates(tx, uid, slug);
  return [workspaceDefaultAgentId(slug), ...[...activeAgentProjectIds(projects)].map(id => projectAgentId(slug, id))].sort();
}

type Agent = Stored<Extract<AgentStoreRecord, { kind: "agent" }>>;

export async function readSharedTranscriptStores(tx: PlatformStateTransaction, source: GatewayAssignment) {
  const { uid, slug, gatewayId, epoch } = source;
  const [roster, records] = await Promise.all([sharedTranscriptRoster(tx, uid, slug), tx.users.agentStores.list(uid)]);
  const stores = records.filter((row): row is Agent => row.kind === "agent" && roster.includes(row.agentId))
    .sort((a, b) => a.agentId.localeCompare(b.agentId));
  if (!isDeepStrictEqual(stores.map(row => row.agentId).sort(), roster) ||
      new Set(stores.map(row => row.storeId)).size !== roster.length || new Set(stores.map(row => row.schema)).size !== roster.length) {
    throw new SharedStoreConflict("Shared transcript inventory is incomplete or ambiguous");
  }
  const stale = stores.filter(row => row.gatewayId !== gatewayId || (row.assignmentEpoch !== null && row.assignmentEpoch !== epoch));
  return { stores, stale };
}

function provesReturn(op: OperationRecord, source: GatewayAssignment, stale: Agent[]) {
  const { uid, slug, gatewayId, epoch, createdAt } = source;
  const previous = stale[0]?.gatewayId;
  const handoff = op.schedulerHandoff;
  const recovery = handoff?.forwardRecovery;
  const transfer = op.steps.find(step => step.name === "transfer-agent-store" && step.status === "done");
  if (!previous || !handoff || !recovery || !transfer?.startedAt || !transfer.completedAt ||
      !op.cutoverCommittedAt || !op.completedAt) return false;
  const { startedAt, completedAt } = transfer;
  return [
    previous !== gatewayId, op.kind === "migrate-user", op.status === "succeeded", op.origin === "automatic",
    op.input.source === "builder-activation-lease", !op.rolledBack, op.input.uid === uid, op.input.userSlug === slug,
    op.input.fromGatewayId === previous, op.input.toGatewayId === gatewayId,
    handoff.uid === uid, handoff.slug === slug, handoff.fromGatewayId === previous, handoff.toGatewayId === gatewayId,
    readSchedulerMigrationIdentity(op.id, handoff.migrationId) !== null, recovery.phase === "source-flushed",
    recovery.sourceEpoch === epoch - 1, completedAt <= createdAt, createdAt <= op.cutoverCommittedAt,
    op.cutoverCommittedAt <= op.completedAt, stale.every(row => row.gatewayId === previous && row.assignmentEpoch === recovery.sourceEpoch &&
      row.recordedAt >= startedAt && row.recordedAt <= completedAt),
  ].every(Boolean);
}

export async function sharedReturnRepair(tx: PlatformStateTransaction, source: Stored<GatewayAssignment>) {
  const { uid, slug, gatewayId } = source;
  const { stores, stale } = await readSharedTranscriptStores(tx, source);
  if (!stale.length) return null;
  const [user, root, prior] = await Promise.all([tx.users.records.get(uid), tx.gateways.roots.get(gatewayId),
    tx.journal.operations.listForUid(uid, { kind: "migrate-user", statuses: ["succeeded"] })]);
  const returns = prior.filter(candidate => provesReturn(candidate, source, stale));
  if (!user || root?.gatewayClass !== "shared" || returns.length !== 1) {
    throw new SharedStoreConflict("Shared transcript custody has no unique completed Builder return");
  }
  const agentStoreShardId = assertSameAgentStoreCell({ uid, userShardId: user.agentStoreShardId,
    targetGatewayId: gatewayId, targetShardId: root.agentStoreShardId });
  return { proof: { uid, slug, gatewayId, agentStoreShardId, stores }, stale, source, returnId: returns[0]!.id };
}
