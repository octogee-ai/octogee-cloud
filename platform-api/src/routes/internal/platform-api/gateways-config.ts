import type { Router } from "express";
import type {
  ControlSession,
  PlatformConfigKey,
  PlatformStateRepositories,
} from "@octogee/core/platform-state";
import {
  asyncRoute,
  ERR_NOT_FOUND,
  isNonEmptyString,
  isNullableString,
  isPlainObject,
  param,
  queryString,
} from "./shared.js";

const VALID_PLATFORM_CONFIG_KEYS: ReadonlySet<string> = new Set<PlatformConfigKey>([
  "models",
  "free",
  "connect",
]);

const ERR_INVALID_CONTROL_SESSION = "invalid_control_session";

export function mountPlatformGatewayAndConfigRoutes(router: Router, store: PlatformStateRepositories): void {
  router.get("/gateways/:gatewayId", asyncRoute(async (req, res) => {
    const gatewayId = param(req, "gatewayId");
    const uid = queryString(req, "uid");
    const [root, fleetRegistry, assignment] = await Promise.all([
      store.gateways.roots.get(gatewayId),
      store.fleetRegistry.get(gatewayId),
      uid ? store.gateways.assignments.get(gatewayId, uid) : Promise.resolve(undefined),
    ]);
    if (!root && !fleetRegistry) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json({
      ...(root ?? {}),
      gatewayId,
      root,
      fleetRegistry,
      ...(uid ? { assignment: assignment ?? null } : {}),
    });
  }));

  router.post("/control-sessions", asyncRoute(async (req, res) => {
    if (
      !isPlainObject(req.body) ||
      !isNonEmptyString(req.body.sessionHash) ||
      !isNonEmptyString(req.body.gatewayId) ||
      !isNonEmptyString(req.body.uid) ||
      typeof req.body.expiresAt !== "number" ||
      !Number.isFinite(req.body.expiresAt) ||
      !isPlainObject(req.body.grant)
    ) {
      res.status(400).json({ error: ERR_INVALID_CONTROL_SESSION });
      return;
    }
    const attachmentId = req.body.attachmentId ?? null;
    if (!isNullableString(attachmentId)) {
      res.status(400).json({ error: ERR_INVALID_CONTROL_SESSION });
      return;
    }
    const session: ControlSession = {
      sessionHash: req.body.sessionHash,
      gatewayId: req.body.gatewayId,
      uid: req.body.uid,
      createdAt: typeof req.body.createdAt === "number" && Number.isFinite(req.body.createdAt)
        ? req.body.createdAt
        : Date.now(),
      expiresAt: req.body.expiresAt,
      attachmentId,
      grant: req.body.grant,
    };
    await store.access.controlSessions.put(session);
    res.status(201).json(session);
  }));

  router.delete("/control-sessions/by-attachment/:attachmentId", asyncRoute(async (req, res) => {
    const attachmentId = param(req, "attachmentId").trim();
    if (!attachmentId) {
      res.status(400).json({ error: ERR_INVALID_CONTROL_SESSION });
      return;
    }
    await store.access.controlSessions.deleteByAttachmentId(attachmentId);
    res.status(204).end();
  }));

  router.delete("/control-sessions/:sessionHash", asyncRoute(async (req, res) => {
    await store.access.controlSessions.delete(param(req, "sessionHash"));
    res.status(204).end();
  }));

  const handleGetPlatformConfig = asyncRoute(async (req, res) => {
    const key = param(req, "key");
    if (!VALID_PLATFORM_CONFIG_KEYS.has(key)) {
      res.status(400).json({ error: "invalid_config_key" });
      return;
    }
    const entry = await store.config.platform.get(key as PlatformConfigKey);
    if (!entry) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(entry);
  });

  const handlePutPlatformConfig = asyncRoute(async (req, res) => {
    const key = param(req, "key");
    if (!VALID_PLATFORM_CONFIG_KEYS.has(key)) {
      res.status(400).json({ error: "invalid_config_key" });
      return;
    }
    if (!isPlainObject(req.body) || !isPlainObject(req.body.value)) {
      res.status(400).json({ error: "invalid_config_value" });
      return;
    }
    const updatedBy = isNonEmptyString(req.body.updatedBy) ? req.body.updatedBy.trim() : "product-api";
    await store.config.platform.put(
      key as PlatformConfigKey,
      req.body.value as never,
      updatedBy,
      { serverNow: true },
    );
    const entry = await store.config.platform.get(key as PlatformConfigKey);
    res.json(entry);
  });

  const handleGetSizingProfile = asyncRoute(async (req, res) => {
    const profile = await store.config.orchestrator.getSizingProfile(param(req, "key"));
    res.json(profile);
  });

  router.get("/config/platform/:key", handleGetPlatformConfig);
  router.put("/config/platform/:key", handlePutPlatformConfig);
  router.get("/config/sizing-profiles/:key", handleGetSizingProfile);
  router.get("/config/:key", handleGetPlatformConfig);
  router.put("/config/:key", handlePutPlatformConfig);
  router.get("/sizing-profiles/:key", handleGetSizingProfile);
}
