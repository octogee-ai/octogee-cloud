import {
  isReleasePayload,
  releasePayloadHash,
  type GatewayKubernetesReading,
  type ReleasePayload,
} from "@octogee/shared/types/gateway-releases";
import type { OperationKind, OperationStatus } from "@octogee/shared/types/glm";
import { isSharedPoolMemberRoot } from "@octogee/shared/types/shared-gateway-pool";
import type { GatewayArtifact } from "./gateway-live-release.js";
import { readReleaseAssessment, type AssessmentTarget } from "./gateway-release-assessment.js";
import { ACTIVE_PARKED_PREWARM_STATUSES, activeParkedPrewarmGatewayIds, PARKED_PREWARM_KIND } from "./isolated-gateway-lifecycle/prewarm.js";
import { readPlacementAutomationOwnership } from "./placement-automation-owner.js";
import { placementAutomationState } from "./placement-automation-handoff.js";
import { InvalidSharedGatewayAutoscalingConfigError, readSharedGatewayAutoscalingConfigInStore } from "./shared-gateway-pool-read.js";
import type { FleetRegistryRecord } from "./platform-state/fleet-registry.js";
import type { GatewayRoot } from "./platform-state/gateways.js";
import type { OperationRecord } from "./platform-state/operations.js";
import type { PlatformUserRecord } from "./platform-state/users.js";
import type { PlatformStateStore, PlatformStateTransaction, Stored } from "./platform-state/store.js";

export const FLEET_STATE_SECTIONS = [
  "config",
  "sharedPoolAutomation",
  "users",
  "gateways",
  "releases",
  "assignments",
  "runtimes",
  "operations",
  "migrations",
  "placementAutomation",
] as const;

export type FleetStateSection = (typeof FLEET_STATE_SECTIONS)[number];

export const FLEET_STATE_SECTIONS_ERROR = `sections must be a comma-separated list of ${FLEET_STATE_SECTIONS.join(", ")}`;

const MIGRATE_USER: OperationKind = "migrate-user";
const ACTIVE_MIGRATION_STATUSES = ["pending", "running"] as const satisfies readonly OperationStatus[];

export type GatewayKubernetesReader = (runtime: Stored<FleetRegistryRecord> | null, now: number) => GatewayKubernetesReading;

export const UNKNOWN_GATEWAY_KUBERNETES: GatewayKubernetesReading = {
  kubernetes: { status: "unknown", totalPods: null, readyPods: null, ageMs: null },
  kubernetesObservedAt: null,
};

export function parseFleetStateSections(raw: unknown): FleetStateSection[] | null {
  if (typeof raw !== "string") return null;
  const requested = raw.split(",").map((section) => section.trim());
  if (!requested.every((section): section is FleetStateSection => (FLEET_STATE_SECTIONS as readonly string[]).includes(section))) {
    return null;
  }
  return FLEET_STATE_SECTIONS.filter((section) => requested.includes(section));
}

export function platformArtifactHash(artifact: GatewayArtifact | undefined): string | null {
  return artifact ? releasePayloadHash({ ...artifact } as ReleasePayload) : null;
}

export async function latestReleasePayloadHash(transaction: PlatformStateTransaction, root: Stored<GatewayRoot>): Promise<string | null> {
  if (typeof root.latestRelease !== "number" || !Number.isSafeInteger(root.latestRelease) || root.latestRelease < 0) return null;
  const release = await transaction.gateways.releases.get(root.gatewayId, root.latestRelease);
  return release !== null && isReleasePayload(release.payload) ? releasePayloadHash(release.payload) : null;
}

export type InstalledSharedReleaseReader = {
  (gateway: GatewayRoot, current: ReleasePayload, requested: ReleasePayload): Promise<boolean>;
  installedPayloadHash?(gateway: GatewayRoot, latest: ReleasePayload): Promise<string | null | undefined>;
};

export interface GatewayReleaseSummary {
  readonly latestRelease: number;
  readonly liveRelease: number | null;
  readonly latestPayloadHash: string | null;
  readonly installedPayloadHash?: string | null;
  readonly livePayloadHash: string | null;
  readonly imageTag: string | null;
  readonly builderImageTag: string | null;
  readonly gatewayEdgeImageTag: string | null;
  readonly openclawSourceSha: string | null;
}

async function readReleasePayload(
  gateways: PlatformStateTransaction["gateways"],
  gatewayId: string,
  releaseNumber: number | null,
) {
  if (typeof releaseNumber !== "number" || !Number.isSafeInteger(releaseNumber) || releaseNumber < 0) {
    return { payload: null, hash: null, verified: false };
  }
  const release = await gateways.releases.get(gatewayId, releaseNumber);
  const payload = release && isReleasePayload(release.payload) ? release.payload : null;
  const hash = payload && releasePayloadHash(payload);
  const verified = release?.gatewayId === gatewayId && release.release === releaseNumber && release.payloadHash === hash;
  return { payload, hash, verified };
}

export async function readGatewayReleaseRows(
  gateways: PlatformStateTransaction["gateways"],
  roots: readonly Stored<GatewayRoot>[],
) {
  return Promise.all(roots.filter((root) => root.desiredStatus !== "retired").map(async (root) => {
    const latest = await readReleasePayload(gateways, root.gatewayId, root.latestRelease);
    const live = root.liveRelease === root.latestRelease
      ? latest
      : await readReleasePayload(gateways, root.gatewayId, root.liveRelease);
    const profileImages = latest.payload?.profileImages;
    let builderImageTag: string | null = null;
    if (profileImages) {
      builderImageTag = "isolated" in profileImages ? profileImages.isolated.imageTag : profileImages.builder.imageTag;
    }
    const summary: GatewayReleaseSummary = {
      latestRelease: root.latestRelease,
      liveRelease: root.liveRelease,
      latestPayloadHash: latest.verified ? latest.hash : null,
      livePayloadHash: live.verified ? live.hash : null,
      imageTag: latest.payload?.imageTag ?? null,
      builderImageTag,
      gatewayEdgeImageTag: latest.payload?.gatewayEdgeImage?.imageTag ?? null,
      openclawSourceSha: latest.payload?.openclawSourceSha ?? null,
    };
    return { root, payload: latest.payload, hash: latest.hash, verified: latest.verified, summary, live: live.verified ? live.payload : null };
  }));
}

export async function readSharedReleaseRows(
  gateways: PlatformStateTransaction["gateways"], roots: readonly Stored<GatewayRoot>[],
) {
  return (await readGatewayReleaseRows(gateways, roots.filter(isSharedPoolMemberRoot)));
}

export async function selectSharedReleases(
  rows: Awaited<ReturnType<typeof readSharedReleaseRows>>,
  artifact: GatewayArtifact | undefined,
  readInstalled?: InstalledSharedReleaseReader,
) {
  const sharedRows = rows.filter(({ root }) => isSharedPoolMemberRoot(root));
  const platformHash = platformArtifactHash(artifact);
  const current = await Promise.all(sharedRows.map(async ({ root, payload, hash, verified }) => {
    if (!artifact || !payload || !verified) return false;
    return hash === platformHash || (await readInstalled?.(root, payload, artifact)) === true;
  }));
  const summaries = await Promise.all(rows.map(async ({ root, payload, verified, summary }) => {
    const installedPayloadHash = verified && payload && isSharedPoolMemberRoot(root)
      ? await readInstalled?.installedPayloadHash?.(root, payload)
      : undefined;
    return [root.gatewayId, installedPayloadHash === undefined ? summary : { ...summary, installedPayloadHash }] as const;
  }));
  return {
    platformArtifactHash: platformHash,
    latestReleasePayloadHashes: Object.fromEntries(sharedRows.map(({ root, hash }) => [root.gatewayId, hash])),
    platformCurrentSharedGatewayIds: sharedRows.filter((_row, i) => current[i]).map(({ root }) => root.gatewayId),
    gatewayReleases: Object.fromEntries(summaries),
  };
}

export function readSharedGatewayAutoscalingOrNull(transaction: PlatformStateTransaction) {
  return readSharedGatewayAutoscalingConfigInStore(transaction).catch((error: unknown) => {
    if (error instanceof InvalidSharedGatewayAutoscalingConfigError) return null;
    throw error;
  });
}

function placementUser<Base extends { readonly provisioning: object; readonly openclaw: object }>(
  user: PlatformUserRecord,
  base: Base,
) {
  return {
    ...base,
    provisioning: {
      ...base.provisioning,
      ...(user.provisioning.startedAt === undefined ? {} : { startedAt: user.provisioning.startedAt }),
    },
    gateway: user.gateway,
    openclaw: { ...base.openclaw, ...(user.openclaw.status === undefined ? {} : { status: user.openclaw.status }) },
    activationLease: user.activationLease,
    fences: user.fences,
    home: user.home,
  };
}

export interface FleetStateSectionsInput<User extends { readonly provisioning: object; readonly openclaw: object }> {
  readonly sections: readonly FleetStateSection[];
  readonly target?: AssessmentTarget;
  readonly operationStatuses: readonly OperationStatus[];
  readonly platformArtifact?: GatewayArtifact | undefined;
  readonly readInstalledSharedRelease?: InstalledSharedReleaseReader | undefined;
  readonly controllerStartedAt?: number | undefined;
  readonly now: number;
  readonly projectUser: (user: PlatformUserRecord) => User;
  readonly readGatewayKubernetes?: GatewayKubernetesReader | undefined;
  readonly sourceRecoveryPending?: SourceRecoveryPendingReader | undefined;
}

export type SourceRecoveryPendingReader = (operation: Stored<OperationRecord>) => boolean;

export function withSourceRecoveryPending<T extends Stored<OperationRecord>>(
  operation: T,
  sourceRecoveryPending: SourceRecoveryPendingReader | undefined,
): T | (T & { sourceRecoveryPending: boolean }) {
  if (sourceRecoveryPending === undefined || operation.kind !== MIGRATE_USER) return operation;
  return { ...operation, sourceRecoveryPending: sourceRecoveryPending(operation) };
}

function once<T>(load: () => Promise<T>): () => Promise<T> {
  let loaded: Promise<T> | undefined;
  return () => {
    loaded ??= load();
    return loaded;
  };
}

export async function readFleetStateSections<User extends { readonly provisioning: object; readonly openclaw: object }>(
  store: PlatformStateStore,
  input: FleetStateSectionsInput<User>,
) {
  const answers = await store.transaction({ label: "admin.fleet.state", readOnly: true }, async (transaction) => {
    const roots = once(() => transaction.gateways.roots.list());
    const runtimes = once(() => transaction.fleetRegistry.list());
    const assignments = once(() => transaction.gateways.assignments.listAll());
    const users = once(() => transaction.users.records.listAll());
    const active = once(() => transaction.journal.operations.listByStatus(["pending", "running"]));
    const allActive = input.operationStatuses.length === 2 && input.operationStatuses.includes("pending") && input.operationStatuses.includes("running");
    const readKubernetes = input.readGatewayKubernetes ?? (() => UNKNOWN_GATEWAY_KUBERNETES);

    const loaders: Record<FleetStateSection, () => Promise<Record<string, unknown> | (() => Promise<Record<string, unknown>>)>> = {
      config: async () => {
        const [config, sharedGatewayAutoscaling] = await Promise.all([
          transaction.config.orchestrator.get(),
          readSharedGatewayAutoscalingOrNull(transaction),
        ]);
        return {
          config: {
            sharedGatewayAutoscaling,
            sizingProfiles: config?.sizingProfiles ?? {},
            disposableGatewayIdleMs: config?.disposableGatewayIdleMs ?? null,
          },
        };
      },
      sharedPoolAutomation: async () => ({ sharedPoolAutomation: await transaction.controllerState.sharedPoolScaler.get() }),
      users: async () => {
        return { users: (await users()).map((user) => placementUser(user, input.projectUser(user))) };
      },
      gateways: async () => {
        const [gateways, observed, prewarms] = await Promise.all([
          roots(), runtimes(), input.target ? active() : transaction.journal.operations.listByKind(PARKED_PREWARM_KIND, ACTIVE_PARKED_PREWARM_STATUSES),
        ]);
        const runtimeById = new Map(observed.map((runtime) => [runtime.gatewayId, runtime]));
        const prewarming = activeParkedPrewarmGatewayIds(prewarms);
        return {
          gateways: gateways.map((root) => ({
            ...root,
            ...readKubernetes(runtimeById.get(root.gatewayId) ?? null, input.now),
            parkedPrewarmActive: prewarming.has(root.gatewayId),
          })),
        };
      },
      releases: async () => {
        const rows = await readGatewayReleaseRows(transaction.gateways, await roots());
        if (!input.target) return () => selectSharedReleases(rows, input.platformArtifact, input.readInstalledSharedRelease);
        const assess = await readReleaseAssessment(transaction, rows, input.target, input.now, {
          runtimes, assignments, active, users: input.sections.includes("users") ? users : undefined,
        });
        return async () => {
          const releases = await selectSharedReleases(rows, input.platformArtifact, input.readInstalledSharedRelease);
          return { ...releases, gatewayReleaseAssessment: assess(releases.gatewayReleases) };
        };
      },
      assignments: async () => ({ assignments: await assignments() }),
      runtimes: async () => ({ runtimes: await runtimes() }),
      operations: async () => ({ operations: await (allActive ? active() : transaction.journal.operations.listByStatus(input.operationStatuses)) }),
      migrations: async () => {
        const migrations = await transaction.journal.operations.listByKind(MIGRATE_USER, ACTIVE_MIGRATION_STATUSES);
        return { migrations: migrations.map((operation) => withSourceRecoveryPending(operation, input.sourceRecoveryPending)) };
      },
      placementAutomation: async () => ({ placementAutomation: placementAutomationState(await readPlacementAutomationOwnership(transaction)) }),
    };

    return Promise.all(input.sections.map((section) => loaders[section]()));
  });
  return Object.assign(
    { generatedAt: input.now, fleetControllerStartedAt: input.controllerStartedAt ?? null, sections: input.sections },
    ...await Promise.all(answers.map(answer => typeof answer === "function" ? answer() : answer)),
  ) as Record<string, unknown>;
}
