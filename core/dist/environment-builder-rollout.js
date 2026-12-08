import { durableRebuildPreparationExpired, readDurableRebuildCandidateHome } from "./durable-rebuild-home.js";
const ACTIVE = ["pending", "running"];
export class EnvironmentBuilderRolloutConflictError extends Error {
}
export async function builderHasDurableReleaseSelection(tx, uid) {
    const migrations = await tx.journal.operations.listForUid(uid, { kind: "migrate-user" });
    return migrations.some(operation => operation.input.source === "operator-durable-rebuild" &&
        operation.input.durableRebuild === true &&
        (operation.origin === "operator" || operation.status === "pending" || operation.status === "running"));
}
export async function builderHasActiveEnvironmentRollout(tx, uid) {
    const operations = await tx.journal.operations.listForUid(uid, { statuses: ACTIVE });
    return operations.some(operation => (operation.kind === "rollout" || operation.kind === "prewarm-gateway") &&
        operation.input.environmentRollout === true);
}
export async function builderHasPreparedRebuildDestination(tx, uid, sourceGatewayId, now = Date.now()) {
    const owned = await tx.gateways.roots.list({ gatewayClass: "isolated", ownerUid: uid });
    const candidates = owned.filter(root => root.gatewayId !== sourceGatewayId && root.desiredStatus !== "retired" && !durableRebuildPreparationExpired(root.createdAt, now)).map(root => root.gatewayId);
    const runtimes = await tx.fleetRegistry.getMany(candidates);
    return [...runtimes.values()].some(runtime => readDurableRebuildCandidateHome(runtime)?.phase === "preparing");
}
