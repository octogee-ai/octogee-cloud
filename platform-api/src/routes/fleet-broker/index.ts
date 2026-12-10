export { collectChannelBindings, CorruptStoredFieldError, projectCheckoutScopeForGatewayRoot, snapshotBaseFields, snapshotGreetingPosted, storedTimeZone } from "@octogee/core/broker-user-snapshot";
import { installWorkspaceBlobBrokerRoute } from "../fleet-broker-workspace-blob.js";
import { Router } from "express";
import { installAgentAnchorRoutes } from "./agent-anchors.js";
import { installAgentRoutes } from "./agent-tools.js";
import { requireAssignedSlug } from "./auth.js";
import { installUserIdentityRoute } from "./builder-identity.js";
import { type FleetBrokerRouteOptions, resolveFleetBrokerRouteDeps } from "./deps.js";
import { installGatewayCheckpointRoutes } from "./gateway-checkpoints.js";
import { installGatewayOpsRoutes } from "./gateway-ops.js";
import { installNpmCacheCapabilityRoutes } from "./npm-cache.js";
import { installOpenClawBootRoutes } from "./openclaw-boot.js";
import { installProvisioningRoutes } from "./provisioning.js";
import { installRuntimeStateRoutes } from "./runtime-state.js";
import { installServiceProvisioningRoutes } from "./service-provisioning.js";
import { installSnapshotRoutes } from "./user-snapshots.js";
import { installVmEgressRoutes } from "./vm-egress.js";
import { installVmHomeRoutes } from "./vm-home.js";
import { installVmRuntimeRoutes } from "./vm-runtime.js";
import { installBlobRoutes } from "./workspace-blobs.js";

export type { ProvisionedUserReport } from "./deps.js";
export { parseSystemConfigObservedStatus, validFleetBrokerUsageData } from "./gateway-ops.js";
export { IsolatedRuntimeStateAllocationSupersededError, isolatedRuntimeStatePruneCandidates } from "./runtime-state.js";
export type { IsolatedRuntimeStateStoredGeneration } from "./runtime-state.js";
export { findAssignedUserByAgentId, findAssignedOrInboundMigratingUserByAgentId, findAssignedOrInboundMigratingOrConfiguredUserByAgentId, configuredUserSlugCredentialBootstrapAllowed, requireAssignedUser, isRequestedRevisionAllowed, resolveAssignedUsersRevisionGate } from "./auth.js";
export { runBrokered } from "./shared.js";
export { userIdentityForRoot } from "./builder-identity.js";
export { storedAgentLook, configuredUserDesk } from "./user-snapshots.js";
export {
  PROVISIONING_LONG_POLL_SECONDS,
  PROVISIONING_ROUTE_DEADLINE_MS,
  createProvisioningServiceReader,
  provisioningServiceFromEnvironment,
  respondProvisioningNotReady,
  respondProvisioningPending,
  routeBudget,
  type NotReadyAnswer,
  type ProvisioningGitRepository,
  type ProvisioningServiceBridgeClient,
  type ProvisioningServiceReader,
  type ProvisioningServiceReaderDeps,
  type ProvisioningWait,
  type ReadyChat,
  type RouteBudget,
} from "./service-provisioning.js";

export function createFleetBrokerRoutes(opts: FleetBrokerRouteOptions): Router {
  const router = Router();
  const deps = resolveFleetBrokerRouteDeps(opts);
  installNpmCacheCapabilityRoutes(router, deps);
  installSnapshotRoutes(router, deps);
  installUserIdentityRoute(router, deps.store, deps.now, opts.assignedPodInitialBoot);
  installProvisioningRoutes(router, deps);
  installServiceProvisioningRoutes(router, deps);
  installGatewayOpsRoutes(router, deps);
  installBlobRoutes(router, deps);
  installRuntimeStateRoutes(router, deps);
  installVmHomeRoutes(router, deps);
  installAgentAnchorRoutes(router, deps);
  installOpenClawBootRoutes(router, deps);
  installGatewayCheckpointRoutes(router, deps);
  installVmRuntimeRoutes(router, deps);
  installVmEgressRoutes(router, deps);
  installAgentRoutes(router, deps);
  installWorkspaceBlobBrokerRoute(router, { store: deps.store, blobStore: opts.workspaceBlobStore, authorize: async (req, res, slug) => {
    req.body = { slug };
    const assigned = await requireAssignedSlug(deps.store, req, res);
    return assigned ? { uid: assigned.uid, slug: assigned.slug, gatewayId: assigned.bound.gatewayId } : null;
  } });
  return router;
}
