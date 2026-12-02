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
