import { isReleasePayload, releasePayloadHash, } from "@octogee/shared/types/gateway-releases";
import { isSharedPoolMemberRoot } from "@octogee/shared/types/shared-gateway-pool";
import { ACTIVE_PARKED_PREWARM_STATUSES, activeParkedPrewarmGatewayIds, PARKED_PREWARM_KIND } from "./isolated-gateway-lifecycle/prewarm.js";
import { readPlacementAutomationOwnership } from "./placement-automation-owner.js";
import { placementAutomationState } from "./placement-automation-handoff.js";
import { InvalidSharedGatewayAutoscalingConfigError, readSharedGatewayAutoscalingConfigInStore } from "./shared-gateway-pool-read.js";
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
];
export const FLEET_STATE_SECTIONS_ERROR = `sections must be a comma-separated list of ${FLEET_STATE_SECTIONS.join(", ")}`;
const MIGRATE_USER = "migrate-user";
const ACTIVE_MIGRATION_STATUSES = ["pending", "running"];
export const UNKNOWN_GATEWAY_KUBERNETES = {
    kubernetes: { status: "unknown", totalPods: null, readyPods: null, ageMs: null },
    kubernetesObservedAt: null,
};
export function parseFleetStateSections(raw) {
    if (typeof raw !== "string")
        return null;
    const requested = raw.split(",").map((section) => section.trim());
    if (!requested.every((section) => FLEET_STATE_SECTIONS.includes(section))) {
        return null;
    }
    return FLEET_STATE_SECTIONS.filter((section) => requested.includes(section));
}
export function platformArtifactHash(artifact) {
    return artifact ? releasePayloadHash({ ...artifact }) : null;
}
export async function latestReleasePayloadHash(transaction, root) {
    if (typeof root.latestRelease !== "number" || !Number.isSafeInteger(root.latestRelease) || root.latestRelease < 0)
        return null;
    const release = await transaction.gateways.releases.get(root.gatewayId, root.latestRelease);
    return release !== null && isReleasePayload(release.payload) ? releasePayloadHash(release.payload) : null;
}
async function readReleasePayload(gateways, gatewayId, releaseNumber) {
    if (typeof releaseNumber !== "number" || !Number.isSafeInteger(releaseNumber) || releaseNumber < 0) {
        return { payload: null, hash: null, verified: false };
    }
    const release = await gateways.releases.get(gatewayId, releaseNumber);
    const payload = release && isReleasePayload(release.payload) ? release.payload : null;
    const hash = payload && releasePayloadHash(payload);
    const verified = release?.gatewayId === gatewayId && release.release === releaseNumber && release.payloadHash === hash;
    return { payload, hash, verified };
}
export async function readGatewayReleaseRows(gateways, roots) {
    return Promise.all(roots.filter((root) => root.desiredStatus !== "retired").map(async (root) => {
        const latest = await readReleasePayload(gateways, root.gatewayId, root.latestRelease);
        const live = root.liveRelease === root.latestRelease
            ? latest
            : await readReleasePayload(gateways, root.gatewayId, root.liveRelease);
        const profileImages = latest.payload?.profileImages;
        let builderImageTag = null;
        if (profileImages) {
            builderImageTag = "isolated" in profileImages ? profileImages.isolated.imageTag : profileImages.builder.imageTag;
        }
        const summary = {
            latestRelease: root.latestRelease,
            liveRelease: root.liveRelease,
            latestPayloadHash: latest.verified ? latest.hash : null,
            livePayloadHash: live.verified ? live.hash : null,
            imageTag: latest.payload?.imageTag ?? null,
            builderImageTag,
            gatewayEdgeImageTag: latest.payload?.gatewayEdgeImage?.imageTag ?? null,
            openclawSourceSha: latest.payload?.openclawSourceSha ?? null,
        };
        return { root, payload: latest.payload, hash: latest.hash, verified: latest.verified, summary };
    }));
}
export async function readSharedReleaseRows(gateways, roots) {
    return (await readGatewayReleaseRows(gateways, roots.filter(isSharedPoolMemberRoot)));
}
export async function selectSharedReleases(rows, artifact, readInstalled) {
    const sharedRows = rows.filter(({ root }) => isSharedPoolMemberRoot(root));
    const platformHash = platformArtifactHash(artifact);
    const current = await Promise.all(sharedRows.map(async ({ root, payload, hash, verified }) => {
        if (!artifact || !payload || !verified)
            return false;
        return hash === platformHash || (await readInstalled?.(root, payload, artifact)) === true;
    }));
    const summaries = await Promise.all(rows.map(async ({ root, payload, verified, summary }) => {
        const installedPayloadHash = verified && payload && isSharedPoolMemberRoot(root)
            ? await readInstalled?.installedPayloadHash?.(root, payload)
            : undefined;
        return [root.gatewayId, installedPayloadHash === undefined ? summary : { ...summary, installedPayloadHash }];
    }));
    return {
        platformArtifactHash: platformHash,
        latestReleasePayloadHashes: Object.fromEntries(sharedRows.map(({ root, hash }) => [root.gatewayId, hash])),
        platformCurrentSharedGatewayIds: sharedRows.filter((_row, i) => current[i]).map(({ root }) => root.gatewayId),
        gatewayReleases: Object.fromEntries(summaries),
    };
}
export function readSharedGatewayAutoscalingOrNull(transaction) {
    return readSharedGatewayAutoscalingConfigInStore(transaction).catch((error) => {
        if (error instanceof InvalidSharedGatewayAutoscalingConfigError)
            return null;
        throw error;
    });
}
function placementUser(user, base) {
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
export function withSourceRecoveryPending(operation, sourceRecoveryPending) {
    if (sourceRecoveryPending === undefined || operation.kind !== MIGRATE_USER)
        return operation;
    return { ...operation, sourceRecoveryPending: sourceRecoveryPending(operation) };
}
function once(load) {
    let loaded;
    return () => {
        loaded ??= load();
        return loaded;
    };
}
export async function readFleetStateSections(store, input) {
    const answers = await store.transaction({ label: "admin.fleet.state", readOnly: true }, async (transaction) => {
        const roots = once(() => transaction.gateways.roots.list());
        const runtimes = once(() => transaction.fleetRegistry.list());
        const readKubernetes = input.readGatewayKubernetes ?? (() => UNKNOWN_GATEWAY_KUBERNETES);
        const loaders = {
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
                const users = await transaction.users.records.listAll();
                return { users: users.map((user) => placementUser(user, input.projectUser(user))) };
            },
            gateways: async () => {
                const [gateways, observed, prewarms] = await Promise.all([
                    roots(), runtimes(), transaction.journal.operations.listByKind(PARKED_PREWARM_KIND, ACTIVE_PARKED_PREWARM_STATUSES),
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
                return () => selectSharedReleases(rows, input.platformArtifact, input.readInstalledSharedRelease);
            },
            assignments: async () => ({ assignments: await transaction.gateways.assignments.listAll() }),
            runtimes: async () => ({ runtimes: await runtimes() }),
            operations: async () => ({ operations: await transaction.journal.operations.listByStatus(input.operationStatuses) }),
            migrations: async () => {
                const migrations = await transaction.journal.operations.listByKind(MIGRATE_USER, ACTIVE_MIGRATION_STATUSES);
                return { migrations: migrations.map((operation) => withSourceRecoveryPending(operation, input.sourceRecoveryPending)) };
            },
            placementAutomation: async () => ({ placementAutomation: placementAutomationState(await readPlacementAutomationOwnership(transaction)) }),
        };
        return Promise.all(input.sections.map((section) => loaders[section]()));
    });
    return Object.assign({ generatedAt: input.now, fleetControllerStartedAt: input.controllerStartedAt ?? null, sections: input.sections }, ...await Promise.all(answers.map(answer => typeof answer === "function" ? answer() : answer)));
}
