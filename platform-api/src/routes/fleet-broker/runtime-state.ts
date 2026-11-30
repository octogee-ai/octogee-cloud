import type { PlatformStateRepositories } from "@octogee/core/platform-state";
import { Router } from "express";
import { logger } from "@octogee/core/http/logging";
import { gcsBucket } from "@octogee/core/workspace/gcs-bucket";
import type { BuilderRuntimeStateRecoveryTier, FleetBrokerIsolatedRuntimeStatePruneResult, FleetBrokerIsolatedRuntimeStateSnapshotUrls } from "@octogee/shared/types/fleet-broker";
import { BUILDER_RUNTIME_STATE_RECOVERY_TIERS } from "@octogee/shared/types/fleet-broker";
import { type IsolatedRuntimeStateScope, readIsolatedRuntimeStateScope, requireConfiguredIsolatedRuntimeState } from "./auth.js";
import type { PruneIsolatedRuntimeState, ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { finiteNonNegative, objectBody, runBrokered } from "./shared.js";

const ISOLATED_RUNTIME_STATE_MAX_SIZE = 64 * 1024 * 1024;
const ISOLATED_RUNTIME_STATE_CONTENT_TYPE = "application/gzip";
const ISOLATED_RUNTIME_STATE_MINUTE_RETENTION_MS = 10 * 60_000;
const ISOLATED_RUNTIME_STATE_HOUR_RETENTION_MS = 24 * 60 * 60_000;
const ISOLATED_RUNTIME_STATE_DAY_RETENTION_MS = 30 * 24 * 60 * 60_000;

function validBuilderRuntimeStateRecoveryTiers(
  value: unknown,
): BuilderRuntimeStateRecoveryTier[] | null {
  if (!Array.isArray(value) || value.length === 0 || value.length > BUILDER_RUNTIME_STATE_RECOVERY_TIERS.length) {
    return null;
  }
  if (!value.every((tier) => typeof tier === "string" && BUILDER_RUNTIME_STATE_RECOVERY_TIERS.includes(
    tier as BuilderRuntimeStateRecoveryTier,
  ))) return null;
  const tiers = value as BuilderRuntimeStateRecoveryTier[];
  if (!tiers.includes("minute") || new Set(tiers).size !== tiers.length) return null;
  return tiers;
}

function gcsPathForIsolatedRuntimeStateRoot(slug: string): string {
  return `customers/${slug}/runtime-state`;
}

function gcsPathForIsolatedRuntimeState(scope: IsolatedRuntimeStateScope): string {
  return `${gcsPathForIsolatedRuntimeStateRoot(scope.slug)}/allocations/${scope.gatewayId}-g${scope.generation}/checkpoint.tar.gz`;
}

const ALLOCATION_RUNTIME_STATE_PATH = /^allocations\/[^/]+-g([1-9]\d*)\/checkpoint\.tar\.gz$/u;

function allocationRuntimeStateGeneration(runtimeStatePrefix: string, gcsPath: string): number | null {
  if (!gcsPath.startsWith(`${runtimeStatePrefix}/`)) return null;
  const match = ALLOCATION_RUNTIME_STATE_PATH.exec(gcsPath.slice(runtimeStatePrefix.length + 1));
  const generation = match ? Number(match[1]) : Number.NaN;
  return Number.isSafeInteger(generation) ? generation : null;
}

export class IsolatedRuntimeStateAllocationSupersededError extends Error {
  constructor(readonly scope: IsolatedRuntimeStateScope) {
    super(`runtime-state allocation ${scope.gatewayId}-g${scope.generation} is no longer current`);
    this.name = "IsolatedRuntimeStateAllocationSupersededError";
  }
}

function padUtcPart(value: number): string {
  return String(value).padStart(2, "0");
}

function runtimeStateSnapshotDate(now: number): Date {
  const date = new Date(now);
  if (!Number.isFinite(date.getTime())) throw new Error("runtime-state snapshot time is invalid");
  return date;
}

function runtimeStateRecoveryTimestampValue(
  tier: BuilderRuntimeStateRecoveryTier,
  day: string,
  hour: string,
  minute: string,
): string {
  if (tier === "minute") return `${day}T${hour}${minute}Z`;
  if (tier === "hour") return `${day}T${hour}Z`;
  return day;
}

function runtimeStateRecoveryObjectPath(
  slug: string,
  tier: BuilderRuntimeStateRecoveryTier,
  now: number,
): string {
  const date = runtimeStateSnapshotDate(now);
  const day = `${date.getUTCFullYear()}${padUtcPart(date.getUTCMonth() + 1)}${padUtcPart(date.getUTCDate())}`;
  const timestamp = runtimeStateRecoveryTimestampValue(
    tier,
    day,
    padUtcPart(date.getUTCHours()),
    padUtcPart(date.getUTCMinutes()),
  );
  return `${gcsPathForIsolatedRuntimeStateRoot(slug)}/recovery/${tier}/${timestamp}.tar.gz`;
}

function runtimeStateRecoveryTimestampMatch(
  tier: BuilderRuntimeStateRecoveryTier,
  value: string,
): RegExpExecArray | null {
  if (tier === "minute") return /^(\d{8})T(\d{2})(\d{2})Z$/u.exec(value);
  if (tier === "hour") return /^(\d{8})T(\d{2})Z$/u.exec(value);
  return /^(\d{8})$/u.exec(value);
}

function runtimeStateRecoveryTimestamp(
  runtimeStatePrefix: string,
  gcsPath: string,
): { tier: BuilderRuntimeStateRecoveryTier; timestamp: number } | null {
  const relative = gcsPath.startsWith(`${runtimeStatePrefix}/`)
    ? gcsPath.slice(runtimeStatePrefix.length + 1)
    : "";
  const match = /^recovery\/(minute|hour|day)\/(.+)\.tar\.gz$/u.exec(relative);
  if (!match) return null;
  const tier = match[1] as BuilderRuntimeStateRecoveryTier;
  const timestampValue = match[2] ?? "";
  const timestampMatch = runtimeStateRecoveryTimestampMatch(tier, timestampValue);
  if (!timestampMatch) return null;
  const day = timestampMatch[1] ?? "";
  const hour = timestampMatch[2];
  const minute = timestampMatch[3];
  const year = Number(day.slice(0, 4));
  const month = Number(day.slice(4, 6));
  const date = Number(day.slice(6, 8));
  const parsedHour = hour === undefined ? 0 : Number(hour);
  const parsedMinute = minute === undefined ? 0 : Number(minute);
  const timestamp = Date.UTC(year, month - 1, date, parsedHour, parsedMinute);
  const parsed = new Date(timestamp);
  if (
    parsed.getUTCFullYear() !== year ||
    parsed.getUTCMonth() + 1 !== month ||
    parsed.getUTCDate() !== date ||
    parsed.getUTCHours() !== parsedHour ||
    parsed.getUTCMinutes() !== parsedMinute
  ) return null;
  return { tier, timestamp };
}

function runtimeStateRetentionMs(tier: BuilderRuntimeStateRecoveryTier): number {
  if (tier === "minute") return ISOLATED_RUNTIME_STATE_MINUTE_RETENTION_MS;
  if (tier === "hour") return ISOLATED_RUNTIME_STATE_HOUR_RETENTION_MS;
  return ISOLATED_RUNTIME_STATE_DAY_RETENTION_MS;
}

export interface IsolatedRuntimeStateStoredGeneration {
  gcsPath: string;
  generation: string;
  timeCreated: string | null;
}

function expiredCanonicalRuntimeStateGeneration(input: {
  generation: IsolatedRuntimeStateStoredGeneration;
  liveCanonicalGeneration: string | null;
  cutoff: number;
}): boolean {
  if (
    input.liveCanonicalGeneration === null ||
    input.generation.generation === input.liveCanonicalGeneration
  ) return false;
  const created = input.generation.timeCreated === null
    ? Number.NaN
    : Date.parse(input.generation.timeCreated);
  if (!Number.isFinite(created)) {
    throw new Error("runtime-state noncurrent canonical generation lacks a valid creation time");
  }
  if (created > input.cutoff) return false;
  if (!input.generation.generation) {
    throw new Error("runtime-state canonical generation is missing its generation identifier");
  }
  return true;
}

function expiredRecoveryRuntimeStateGeneration(input: {
  generation: IsolatedRuntimeStateStoredGeneration;
  runtimeStatePrefix: string;
  now: number;
}): boolean {
  const recovery = runtimeStateRecoveryTimestamp(
    input.runtimeStatePrefix,
    input.generation.gcsPath,
  );
  if (!recovery || recovery.timestamp > input.now - runtimeStateRetentionMs(recovery.tier)) {
    return false;
  }
  if (!input.generation.generation) {
    throw new Error("runtime-state recovery generation is missing its generation identifier");
  }
  return true;
}

export function isolatedRuntimeStatePruneCandidates(input: {
  canonicalPath: string;
  runtimeStatePrefix: string;
  allocationGeneration: number;
  liveCanonicalGeneration: string | null;
  now: number;
  generations: readonly IsolatedRuntimeStateStoredGeneration[];
}): IsolatedRuntimeStateStoredGeneration[] {
  if (!Number.isFinite(input.now)) throw new Error("runtime-state prune time is invalid");
  const candidates: IsolatedRuntimeStateStoredGeneration[] = [];
  for (const generation of input.generations) {
    if (generation.gcsPath === input.canonicalPath) {
      if (expiredCanonicalRuntimeStateGeneration({
        generation,
        liveCanonicalGeneration: input.liveCanonicalGeneration,
        cutoff: input.now - ISOLATED_RUNTIME_STATE_MINUTE_RETENTION_MS,
      })) candidates.push(generation);
      continue;
    }
    const allocationGeneration = allocationRuntimeStateGeneration(input.runtimeStatePrefix, generation.gcsPath);
    if (allocationGeneration !== null) {
      if (allocationGeneration >= input.allocationGeneration) continue;
      if (!generation.generation) {
        throw new Error("runtime-state earlier allocation object is missing its generation identifier");
      }
      candidates.push(generation);
      continue;
    }
    if (expiredRecoveryRuntimeStateGeneration({
      generation,
      runtimeStatePrefix: input.runtimeStatePrefix,
      now: input.now,
    })) candidates.push(generation);
  }
  return candidates;
}

export const defaultPruneIsolatedRuntimeState: PruneIsolatedRuntimeState = async (input) => {
  const bucket = gcsBucket();
  const [liveMetadata] = await bucket.file(input.canonicalPath).getMetadata();
  const liveGenerationValue = liveMetadata.generation;
  if (typeof liveGenerationValue !== "string" && typeof liveGenerationValue !== "number") {
    throw new Error("runtime-state live canonical object lacks a generation identifier");
  }
  const liveCanonicalGeneration = String(liveGenerationValue);
  const [files] = await bucket.getFiles({
    prefix: `${input.runtimeStatePrefix}/`,
    versions: true,
  });
  const candidates = isolatedRuntimeStatePruneCandidates({
    ...input,
    liveCanonicalGeneration,
    generations: files.map((file) => {
      const generationValue = file.generation ?? file.metadata.generation;
      return {
        gcsPath: file.name,
        generation: typeof generationValue === "string" || typeof generationValue === "number"
          ? String(generationValue)
          : "",
        timeCreated: typeof file.metadata.timeCreated === "string" ? file.metadata.timeCreated : null,
      };
    }),
  });
  await input.confirmAllocationCurrent();
  await Promise.all(candidates.map(async (candidate) => {
    await bucket.file(candidate.gcsPath, { generation: candidate.generation }).delete({
      ifGenerationMatch: candidate.generation,
    });
  }));
  return candidates.length;
};

async function confirmIsolatedRuntimeStateAllocationCurrent(
  store: PlatformStateRepositories,
  scope: IsolatedRuntimeStateScope,
): Promise<void> {
  const current = await readIsolatedRuntimeStateScope(store, scope);
  if (current?.leaseId !== scope.leaseId || current.generation !== scope.generation) {
    throw new IsolatedRuntimeStateAllocationSupersededError(scope);
  }
}

async function pruneIsolatedRuntimeStateForScope(
  store: PlatformStateRepositories,
  prune: PruneIsolatedRuntimeState,
  scope: IsolatedRuntimeStateScope,
  now: number,
): Promise<number | null> {
  try {
    return await prune({
      canonicalPath: gcsPathForIsolatedRuntimeState(scope),
      runtimeStatePrefix: gcsPathForIsolatedRuntimeStateRoot(scope.slug),
      allocationGeneration: scope.generation,
      now,
      confirmAllocationCurrent: () => confirmIsolatedRuntimeStateAllocationCurrent(store, scope),
    });
  } catch (error) {
    if (!(error instanceof IsolatedRuntimeStateAllocationSupersededError)) throw error;
    logger.warn("[fleet-broker] runtime-state prune refused: allocation superseded", {
      gatewayId: scope.gatewayId, slug: scope.slug, generation: scope.generation,
    });
    return null;
  }
}

export function installRuntimeStateRoutes(router: Router, deps: ResolvedFleetBrokerRouteDeps): void {
  const { pruneIsolatedRuntimeState, now } = deps;

  router.post("/builder-runtime-state/download-url", async (req, res) => {
    const configured = await requireConfiguredIsolatedRuntimeState(deps.store, req, res);
    if (!configured) return;
    await runBrokered(res, async () => {
      const signed = await deps.createIsolatedRuntimeStateSignedUrl({
        gcsPath: gcsPathForIsolatedRuntimeState(configured),
        action: "read",
      });
      res.json(signed);
    });
  });

  router.post("/builder-runtime-state/snapshot-urls", async (req, res) => {
    const configured = await requireConfiguredIsolatedRuntimeState(deps.store, req, res);
    if (!configured) return;
    const body = objectBody(req);
    const size = finiteNonNegative(body.size);
    if (size === null || size > ISOLATED_RUNTIME_STATE_MAX_SIZE) {
      res.status(400).json({ error: "invalid_size" });
      return;
    }
    const recoveryTiers = validBuilderRuntimeStateRecoveryTiers(body.recoveryTiers);
    if (!recoveryTiers) {
      res.status(400).json({ error: "invalid_recovery_tiers" });
      return;
    }
    await runBrokered(res, async () => {
      const snapshotAt = now();
      const live = await deps.createIsolatedRuntimeStateSignedUrl({
        gcsPath: gcsPathForIsolatedRuntimeState(configured),
        action: "write",
        contentType: ISOLATED_RUNTIME_STATE_CONTENT_TYPE,
      });
      const recovery = await Promise.all(recoveryTiers.map((tier) => deps.createIsolatedRuntimeStateSignedUrl({
        gcsPath: runtimeStateRecoveryObjectPath(configured.slug, tier, snapshotAt),
        action: "write",
        contentType: ISOLATED_RUNTIME_STATE_CONTENT_TYPE,
        ifGenerationMatch: 0,
      })));
      const response: FleetBrokerIsolatedRuntimeStateSnapshotUrls = { live, recovery };
      res.json(response);
    });
  });

  router.post("/builder-runtime-state/prune", async (req, res) => {
    const configured = await requireConfiguredIsolatedRuntimeState(deps.store, req, res);
    if (!configured) return;
    await runBrokered(res, async () => {
      const deleted = await pruneIsolatedRuntimeStateForScope(deps.store, pruneIsolatedRuntimeState, configured, now());
      if (deleted === null) {
        res.status(409).json({ error: "runtime_state_allocation_superseded" });
        return;
      }
      const response: FleetBrokerIsolatedRuntimeStatePruneResult = { deleted };
      res.json(response);
    });
  });
}
