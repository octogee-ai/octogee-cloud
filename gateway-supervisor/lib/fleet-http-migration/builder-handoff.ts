import { randomUUID } from "node:crypto";
import * as fs from "node:fs/promises";
import path from "node:path";
import { isDeepStrictEqual } from "node:util";
import type { BuilderHandoffAcknowledgment, FinishRsyncImportRequestBody } from "@octogee/shared/types/fleet-controller";
import { ensureBuilderHandoffSystemConfigCommit } from "../system-config.js";
import type { UserLifecycleAdapter } from "../user-lifecycle.js";
import { resolveOpenClawStateDir, type MigrationHandlerDeps } from "./shared.js";

type Authority = Awaited<ReturnType<NonNullable<UserLifecycleAdapter["targetMigrationIdentityCustody"]>>>;

function builderHandoffPath(): string {
  return path.join(resolveOpenClawStateDir(), ".builder-handoff.json");
}

async function readCurrentAuthority(deps: MigrationHandlerDeps, body: FinishRsyncImportRequestBody): Promise<Authority> {
  const authority = await deps.adapter.targetMigrationIdentityCustody?.(body.slug, body.migrationId);
  if (authority?.migration.migrationId !== body.migrationId || authority.custody.gatewayId !== deps.gatewayId ||
      authority.custody.podUid !== process.env.POD_UID?.trim()) {
    throw new Error("Builder handoff requires current migration authority");
  }
  return authority;
}

export async function recordBuilderHandoff(
  deps: MigrationHandlerDeps,
  body: FinishRsyncImportRequestBody,
  imported: Authority | undefined,
  signal: AbortSignal,
): Promise<BuilderHandoffAcknowledgment> {
  const authority = await readCurrentAuthority(deps, body);
  if (!body.transferAttemptId || !imported || !isDeepStrictEqual(authority, imported)) {
    throw new Error("Builder handoff authority changed after installing agent anchors");
  }
  signal.throwIfAborted();
  const systemConfigCommit = ensureBuilderHandoffSystemConfigCommit(body.slug, resolveOpenClawStateDir());
  signal.throwIfAborted();
  const acknowledgment: BuilderHandoffAcknowledgment = {
    ...authority.migration,
    uid: authority.custody.uid,
    slug: body.slug,
    gatewayId: deps.gatewayId,
    targetPodUid: authority.custody.podUid,
    transferAttemptId: body.transferAttemptId,
    systemConfigCommit,
    anchors: authority.anchors,
  };
  const file = builderHandoffPath();
  const temporary = `${file}.${randomUUID()}.tmp`;
  try {
    await fs.writeFile(temporary, JSON.stringify(acknowledgment), { mode: 0o600, flag: "wx", flush: true });
    signal.throwIfAborted();
    await fs.rename(temporary, file);
    const directory = await fs.open(path.dirname(file), "r");
    try {
      await directory.sync();
    } finally {
      await directory.close();
    }
  } finally {
    await fs.rm(temporary, { force: true });
  }
  deps.log?.(`[migration-rsync] Builder acknowledged migrationId=${body.migrationId} epoch=${acknowledgment.sourceEpoch} config=${systemConfigCommit}`);
  return acknowledgment;
}

export async function readBuilderHandoff(
  deps: MigrationHandlerDeps,
  body: FinishRsyncImportRequestBody,
): Promise<BuilderHandoffAcknowledgment | undefined> {
  let acknowledgment: BuilderHandoffAcknowledgment;
  try {
    acknowledgment = JSON.parse(await fs.readFile(builderHandoffPath(), "utf8")) as BuilderHandoffAcknowledgment;
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code === "ENOENT") return undefined;
    throw err;
  }
  if (acknowledgment.migrationId !== body.migrationId || acknowledgment.slug !== body.slug ||
      acknowledgment.transferAttemptId !== body.transferAttemptId ||
      acknowledgment.gatewayId !== deps.gatewayId || acknowledgment.targetPodUid !== process.env.POD_UID?.trim()) {
    return undefined;
  }
  const current = await readCurrentAuthority(deps, body);
  if (acknowledgment.uid !== current.custody.uid || acknowledgment.claimStartedAt !== current.migration.claimStartedAt ||
      acknowledgment.sourceGatewayId !== current.migration.sourceGatewayId || acknowledgment.sourceEpoch !== current.migration.sourceEpoch ||
      !isDeepStrictEqual(acknowledgment.anchors, current.anchors)) return undefined;
  return acknowledgment;
}
