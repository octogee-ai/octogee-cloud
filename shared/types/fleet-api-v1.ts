/** Fleet HTTP v1 projections. Storage-specific fields may be present and are deliberately omitted here. */
import type { AccountLifecycle } from "./account-lifecycle.js";
import type { AssignmentDoc, GatewayDoc, GatewayKubernetesReading, GatewayRuntimeDoc } from "./gateway-releases.js";
import type { GatewayMutableConfig } from "./gateway-mutable-config.js";
import type { GatewayRuntime, GatewayVmState, Operation } from "./glm.js";
import type { ConditionStatus } from "./provisioning-service.js";
import type { SharedGatewayAutoscalingConfig, SharedPoolReplacement } from "./shared-gateway-pool.js";
import type { GatewaySizingProfile } from "./sizing-profile.js";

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

export interface FleetStateUser {
  readonly uid: string;
  readonly slug: string | null;
  readonly admitted: boolean;
  readonly agentStoreShardId?: string;
  readonly accountLifecycle: AccountLifecycle | null;
  readonly provisioning: { readonly status?: string };
  readonly gateway: { readonly gatewayId: string } | null;
  readonly openclaw: { readonly managedBy?: "cowboy" | "operator" };
  readonly fences: { readonly restoreFence?: object; readonly sourceTransferFence?: object };
  readonly homeArchiveUnderSnapshotCustody?: true;
  readonly provisioningReady?: { readonly status: ConditionStatus; readonly reason: string } | null;
}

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

export interface RetiredIsolatedGateway {
  gatewayId: string;
  ownerUid: string;
  allocationGeneration: number;
  retirementOperation: {
    id: string;
    kind: string;
    status: string;
    placementRetirement: boolean;
    failedRetryably: boolean;
  } | null;
  unreleasedHandoffOperationId: string | null;
  ownerGatewayId: string | null;
  activationLeases: Array<{ uid: string; status: string }>;
}

interface VersionedRow {
  readonly revision: string;
}

export type FleetGateway = GatewayDoc & GatewayMutableConfig & VersionedRow & {
  readonly runtimeRestartFence?: object;
  readonly lastPreStopFlush?: Readonly<Record<string, unknown>>;
  readonly ephemeralWriter?: {
    readonly podName: string;
    readonly podUid: string;
    readonly exclusion?: { readonly at: number; readonly method: "terminal-pod" | "compute-instance-gone" };
  };
};

export type FleetAssignment = AssignmentDoc & VersionedRow;

export type FleetRuntime = Omit<GatewayRuntimeDoc, "docKind"> & VersionedRow & {
  readonly runtime?: GatewayRuntime;
  readonly vm?: GatewayVmState | null;
  readonly vmHome?: Readonly<Record<string, unknown>>;
};

export type FleetOperation = Operation & VersionedRow & {
  readonly gatewayId?: string;
  readonly inputUid?: string;
  readonly sourceRecoveryPending?: boolean;
  readonly retryRequestedAt?: number;
  readonly retryTransferTargetGatewayId?: string;
};

export interface FleetAutomation extends VersionedRow {
  readonly schemaVersion: 1;
  readonly actionSequence: number;
  readonly lastActionAt: number | null;
  readonly replacements: readonly SharedPoolReplacement[];
  readonly lastAction?: Readonly<Record<string, unknown>> | null;
  readonly updatedAt?: number;
}

export interface FleetSnapshot {
  readonly generatedAt: number;
  readonly fleetControllerStartedAt: number | null;
  readonly platformArtifactHash: string | null;
  readonly config: {
    readonly sharedGatewayAutoscaling: SharedGatewayAutoscalingConfig | null;
    readonly sizingProfiles?: Readonly<Record<string, GatewaySizingProfile>>;
    readonly disposableGatewayIdleMs: number | null;
  };
  readonly sharedPoolAutomation: FleetAutomation | null;
  readonly users: readonly FleetStateUser[];
  readonly gateways: readonly FleetGateway[];
  readonly gatewayReleases?: Readonly<Record<string, GatewayReleaseSummary>>;
  readonly latestReleasePayloadHashes: Readonly<Record<string, string | null>>;
  readonly platformCurrentSharedGatewayIds: readonly string[];
  readonly assignments: readonly FleetAssignment[];
  readonly runtimes: readonly FleetRuntime[];
  readonly operations: readonly FleetOperation[];
}

// The filtered users and gateways sections carry additional placement observations.
export interface PlacementFleetStateUser extends FleetStateUser {
  readonly provisioning: { status?: string; startedAt?: unknown };
  readonly openclaw: { managedBy?: "cowboy" | "operator"; status?: string };
  readonly activationLease: object | null;
  readonly fences: FleetStateUser["fences"] & { runtimeReset?: object };
  readonly home: object;
}

export type PlacementFleetStateGateway = FleetGateway & GatewayKubernetesReading & {
  parkedPrewarmActive?: boolean;
  retainedRebuildSource?: boolean;
  warmStandby?: boolean;
};
