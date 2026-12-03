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
