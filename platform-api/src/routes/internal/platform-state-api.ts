import { Router } from "express";
import { mountPlatformConnectorRoutes } from "./platform-api/connectors.js";
import { mountPlatformConversationRoutes } from "./platform-api/conversations.js";
import { mountPlatformGatewayAndConfigRoutes } from "./platform-api/gateways-config.js";
import { mountPlatformGiteaAdminRoutes } from "./platform-api/gitea-admin.js";
import { mountPlatformMattermostAdminRoutes } from "./platform-api/mattermost-admin.js";
import { mountPlatformProjectRepoRoutes } from "./platform-api/project-repo.js";
import { mountPlatformProjectRoutes } from "./platform-api/projects.js";
import { mountPlatformScheduleAndApprovalLedgerRoutes } from "./platform-api/schedule-approval-ledger.js";
import { requireProductApiActor, type PlatformStateApiDeps } from "./platform-api/shared.js";
import { mountPlatformUserRoutes } from "./platform-api/users.js";
import { mountPlatformWorkspaceRoutes } from "./platform-api/workspaces.js";

export type { PlatformStateApiDeps };

export function createPlatformStateApiRoutes(deps: PlatformStateApiDeps): Router {
  const router = Router();
  router.use(requireProductApiActor);
  mountPlatformConversationRoutes(router, deps);
  mountPlatformUserRoutes(router, deps);
  mountPlatformConnectorRoutes(router, deps);
  mountPlatformWorkspaceRoutes(router, deps.store);
  mountPlatformProjectRoutes(router, deps);
  mountPlatformProjectRepoRoutes(router, deps);
  mountPlatformMattermostAdminRoutes(router, deps);
  mountPlatformGiteaAdminRoutes(router, deps);
  mountPlatformGatewayAndConfigRoutes(router, deps.store);
  mountPlatformScheduleAndApprovalLedgerRoutes(router, deps.store, deps.now);
  return router;
}
