import { durableRebuildPreparationExpired, readDurableRebuildCandidateHome } from "./durable-rebuild-home.js";
import type { PlatformStateTransaction } from "./platform-state/index.js";

const ACTIVE = ["pending", "running"] as const;

export class EnvironmentBuilderRolloutConflictError extends Error {}

export async function builderHasDurableReleaseSelection(tx: PlatformStateTransaction, uid: string): Promise<boolean> {
  const migrations = await tx.journal.operations.listForUid(uid, { kind: "migrate-user" });
  return migrations.some(operation => operation.input.source === "operator-durable-rebuild" &&
    operation.input.durableRebuild === true &&
    (operation.origin === "operator" || operation.status === "pending" || operation.status === "running"));
}

export async function builderHasActiveEnvironmentRollout(tx: PlatformStateTransaction, uid: string): Promise<boolean> {
  const operations = await tx.journal.operations.listForUid(uid, { statuses: ACTIVE });
  return operations.some(operation => (operation.kind === "rollout" || operation.kind === "prewarm-gateway") &&
    operation.input.environmentRollout === true);
}


export async function builderHasPreparedRebuildDestination(tx: PlatformStateTransaction, uid: string, sourceGatewayId: string, now = Date.now()): Promise<boolean> {
  const owned = await tx.gateways.roots.list({ gatewayClass: "isolated", ownerUid: uid });
  const candidates = owned.filter(root => root.gatewayId !== sourceGatewayId && root.desiredStatus !== "retired" && !durableRebuildPreparationExpired(root.createdAt, now)).map(root => root.gatewayId);
  const runtimes = await tx.fleetRegistry.getMany(candidates);
  return [...runtimes.values()].some(runtime => readDurableRebuildCandidateHome(runtime)?.phase === "preparing");
}
