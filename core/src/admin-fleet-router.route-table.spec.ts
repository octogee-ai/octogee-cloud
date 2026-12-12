import { Router } from "express";
import { describe, expect, it, vi } from "vitest";

import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { addAdminFleetRoutes, type FleetRouterDeps } from "./admin-fleet-router.js";
import { noUserAccounts } from "./user-account.js";

type Layer = Router["stack"][number];

function chain(layer: Layer): string {
  const route = layer.route as { stack: Layer[] } | undefined;
  const handles = route ? route.stack : [layer];
  return handles.map((handle) => handle.name).join(" > ");
}

function routeTable(router: Router): string[] {
  return router.stack.map((layer) => {
    const route = layer.route as { path: string; methods: Record<string, boolean> } | undefined;
    if (!route) return `USE ${chain(layer)}`;
    const methods = Object.keys(route.methods).map((method) => method.toUpperCase()).join(",");
    return `${methods} ${route.path} ${chain(layer)}`;
  });
}

function fullyCapableRouter(): Router {
  const router = Router();
  addAdminFleetRoutes(router, {
    accounts: noUserAccounts,
    store: createDocumentFixtureStore(new Map()),
    logger: { info: vi.fn(), warn: vi.fn() },
    computerReplacementEnabled: true,
    provisionGatewayAuthSecret: vi.fn(),
    listGatewayBuilds: vi.fn(),
    suspendAuthUser: vi.fn(),
    revokeConnectorGrantsForUser: vi.fn(),
    releaseEnvironment: "test",
    placement: {} as NonNullable<FleetRouterDeps["placement"]>,
    placementShared: {} as NonNullable<FleetRouterDeps["placementShared"]>,
    isolated: {} as NonNullable<FleetRouterDeps["isolated"]>,
    strandedSource: {} as NonNullable<FleetRouterDeps["strandedSource"]>,
  });
  return router;
}

describe("the fleet Admin route table", () => {
  it("registers every route with its method, path and handler chain, in order", () => {
    expect(routeTable(fullyCapableRouter())).toMatchInlineSnapshot(`
      [
        "USE admitAdminDryRunMarker",
        "GET /users/:uid/retained-release <anonymous>",
        "POST /users/:uid/activation-lease/return <anonymous>",
        "POST /users/:uid/activation-lease/return/retry <anonymous>",
        "POST /users/:uid/vm/archive <anonymous>",
        "POST /gateways/:id/vm/replace <anonymous>",
        "POST /users/:uid/vm/replace <anonymous>",
        "POST /users <anonymous>",
        "POST /users/:uid/one-time-passwords <anonymous>",
        "GET /fleet/state <anonymous>",
        "POST /shared-gateways <anonymous>",
        "POST /shared-gateways/:id/desired-status <anonymous>",
        "POST /shared-gateways/:id/retire <anonymous>",
        "POST /shared-gateways/replacements/:sourceGatewayId/finish <anonymous>",
        "POST /shared-gateways/:id/add-operations/:operationId/complete <anonymous>",
        "GET /placement-automation <anonymous>",
        "POST /placement-automation/owner <anonymous>",
        "GET /isolated-gateways/retired <anonymous>",
        "POST /isolated-gateways/:id/retirement/rearm <anonymous>",
        "POST /isolated-gateways/:id/delete-retired <anonymous>",
        "POST /shared-gateways/:id/users/:uid/recover <anonymous>",
        "POST /users/:uid/runtime-reset <anonymous>",
        "POST /shared-gateways/:id/roll-recovery <anonymous>",
        "POST /users/:uid/placement-migrations <anonymous>",
        "POST /placement-migrations/:operationId/supersede <anonymous>",
        "POST /users/:uid/activation-lease/advance <anonymous>",
        "POST /users/:uid/activation-lease/complete <anonymous>",
        "POST /users/:uid/activation-lease/fail <anonymous>",
        "POST /users/:uid/activation-lease/fail-and-park <anonymous>",
        "POST /users/:uid/activation-lease/sizing-transition <anonymous>",
        "POST /users/:uid/isolated-gateway/repark <anonymous>",
        "POST /isolated-gateways/:id/retire-owned <anonymous>",
        "POST /users/:uid/isolated-gateway/allocate <anonymous>",
        "POST /isolated-gateways/:id/recover-unreachable <anonymous>",
        "POST /isolated-gateways/:id/prewarm-guest-release <anonymous>",
        "POST /users/:uid/restore-serving <anonymous>",
        "GET /users/:uid/schedule-restore <anonymous>",
        "POST /users/:uid/schedule-restore/retry <anonymous>",
        "POST /users/:uid/schedule-restore/release <anonymous>",
        "GET /gateway-releases/:sourceSha <anonymous>",
        "POST /users/:uid/delete <anonymous>",
        "GET /gateways <anonymous>",
        "GET /placement <anonymous>",
        "GET /user-distribution <anonymous>",
        "GET /gateways/:id/details <anonymous>",
        "POST /users/:uid/first-placement <anonymous>",
        "POST /users/:uid/assign <anonymous>",
        "POST /gateways <anonymous>",
        "PATCH /gateways/:id <anonymous>",
        "DELETE /gateways/:id <anonymous>",
        "POST /gateways/:id/recover-source <anonymous>",
        "POST /operations/:id/maintain-held-shared/:action <anonymous>",
        "POST /operations/:id/held-native-offline/:phase <anonymous>",
        "POST /operations/:id/reconcile-held-native-source <anonymous>",
        "POST /operations/:id/hold-native-return-for-shared-drain <anonymous>",
        "GET /operations/:id/rollback-durable-rebuild <anonymous>",
        "POST /operations/:id/rollback-durable-rebuild <anonymous>",
        "POST /operations/:id/retarget-shared-rebuild <anonymous>",
        "GET /operations/parked <anonymous>",
        "POST /operations/:id/retry-shared-rebuild <anonymous>",
        "POST /operations/:id/resume-parked <anonymous>",
        "POST /gateways/:id/recover-restore <anonymous>",
        "POST /gateways/:id/restart <anonymous>",
        "POST /gateways/:id/deploy <anonymous>",
        "GET /gateways/:id/releases <anonymous>",
        "POST /gateways/:id/releases/:n/rollback <anonymous>",
        "GET /user-by-slug/:slug <anonymous>",
        "PATCH /users/:uid/placement <anonymous>",
        "POST /users/:uid/isolated-gateway <anonymous>",
        "POST /users/:uid/migrate <anonymous>",
        "POST /users/:uid/unassign <anonymous>",
        "POST /rollouts <anonymous>",
        "GET /builds <anonymous>",
        "GET /release-status <anonymous>",
        "GET /operations <anonymous>",
        "GET /operations/lookup <anonymous>",
        "GET /operations/:id <anonymous>",
        "USE refuseUnansweredAdminDryRun",
        "USE respondToAdminFleetMutationError",
      ]
    `);
  });
});
