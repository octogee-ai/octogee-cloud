import { log as provisionerLog } from "@octogee/core/config";
import { withLogContext } from "@octogee/shared/server/service-logger";
import type { RequestHandler } from "express";
import {
  type VerifyMigrationRequestBody,
  type VerifyMigrationResponse,
  MIGRATION_VERIFY_DEFAULT_AGENT_ATTACH_IN_PROGRESS,
} from "@octogee/shared/types/fleet-controller";
import {
  USER_SYSTEM_CONFIG_TRANSFER,
  ACTIVATION_MANIFEST_TRANSFER,
  type MigrationHandlerDeps,
  parseAndVerifyJsonBody,
  isMigrationConfigTransferMode,
  requireConfiguredUserSystemConfigTransfer,
} from "./shared.js";

function configuredUserVerifyChecks(
  deps: MigrationHandlerDeps,
  slug: string,
): Extract<VerifyMigrationResponse, { configTransferMode: "configured-builder-system-config" }>["checks"] {
  return {
    customerDir: deps.adapter.hasUserDir(slug),
    configuredBuilderOverlay:
      deps.adapter.isIsolatedGateway?.() === true &&
      deps.adapter.isConfiguredUser?.(slug) === true &&
      deps.adapter.configuredUserOverlayPresent?.(slug) === true,
    mountMarked: deps.adapter.userMountMarked?.(slug) ?? false,
    workspaceGit: deps.adapter.hasWorkspaceGitDir(slug),
    gitRemote: deps.adapter.hasGitRemote(slug),
  };
}

function activationDefaultAgentWired(deps: MigrationHandlerDeps, slug: string): boolean {
  return deps.adapter.userDefaultAgentWiredInOpenclawConfig?.(slug)
    ?? deps.getMountedUsers?.().includes(slug)
    ?? false;
}

export async function verifyMigrationResponse(
  deps: MigrationHandlerDeps,
  body: VerifyMigrationRequestBody,
): Promise<VerifyMigrationResponse> {
  if (body.configTransferMode === USER_SYSTEM_CONFIG_TRANSFER ||
      (deps.adapter.isIsolatedGateway?.() === true &&
       deps.adapter.isConfiguredUser?.(body.slug) === true)) {
    const checks = configuredUserVerifyChecks(deps, body.slug);
    return {
      migrationId: body.migrationId,
      slug: body.slug,
      ready: Object.values(checks).every(Boolean),
      configTransferMode: USER_SYSTEM_CONFIG_TRANSFER,
      checks,
    };
  }
  const coachWired = activationDefaultAgentWired(deps, body.slug);
  const checks = {
    customerDir: deps.adapter.hasUserDir(body.slug),
    coachWired,
    mountMarked: deps.adapter.userMountMarked?.(body.slug) ?? coachWired,
  };
  if ((!checks.coachWired || !checks.mountMarked) && await deps.userAttachPending?.(body.slug) === true) {
    return { migrationId: body.migrationId, slug: body.slug, ready: false, code: MIGRATION_VERIFY_DEFAULT_AGENT_ATTACH_IN_PROGRESS, checks };
  }
  return { migrationId: body.migrationId, slug: body.slug, ready: Object.values(checks).every(Boolean), checks };
}

export function createVerifyHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<VerifyMigrationRequestBody>(
      req,
      res,
      deps,
      log,
    );
    if (!body) return;
    if (
      body.configTransferMode !== undefined &&
      !isMigrationConfigTransferMode(body.configTransferMode)
    ) {
      res.status(400).json({ error: "invalid configTransferMode" });
      return;
    }
    if (
      body.configTransferMode === USER_SYSTEM_CONFIG_TRANSFER &&
      !requireConfiguredUserSystemConfigTransfer(body.slug, body.configTransferMode, res)
    ) {
      return;
    }
    try {
      const response = await verifyMigrationResponse(deps, body);
      log(
        `${response.ready ? "🟢" : "🔴"} [migration-http] verify migrationId=${body.migrationId} slug=${body.slug} ` +
        `mode=${response.configTransferMode ?? ACTIVATION_MANIFEST_TRANSFER} ` +
        `ready=${response.ready} checks=${JSON.stringify(response.checks)}`, { status: response.ready ? "done" : "failed" },
      );
      res.status(response.ready ? 200 : 409).json(response);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      log(`[migration-http] 🔴 verify migrationId=${body.migrationId} slug=${body.slug}: ${message}`, { status: "failed" });
      res.status(500).json({ error: "verify failed", message });
    }
  });
}
