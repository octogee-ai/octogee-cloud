import { Router, type NextFunction, type Request, type Response } from "express";
import {
  AlreadyExistsError,
  ContentionExhaustedError,
  FenceMismatchError,
  MalformedRecordError,
  MissingRecordError,
  UnsupportedOperationError,
  type ControlSession,
  type PlatformConfigKey,
  type PlatformStateRepositories,
  type Revision,
  type TimeInput,
  type UserSecretInput,
  type WorkspaceMemberRole,
  type WorkspaceProjectPatch,
} from "@octogee/core/platform-state";

export interface PlatformStateApiDeps {
  readonly store: PlatformStateRepositories;
}

const VALID_PLATFORM_CONFIG_KEYS: ReadonlySet<string> = new Set<PlatformConfigKey>([
  "models",
  "free",
  "connect",
]);

const VALID_WORKSPACE_INCLUDES: ReadonlySet<string> = new Set([
  "channels",
  "members",
  "projects",
  "agentIdentity",
]);

const VALID_MATTERMOST_SECRET_KINDS: ReadonlySet<string> = new Set([
  "builder-mattermost",
  "coach-mattermost",
  "project-agent-mattermost",
]);

const MAX_BATCH_GET_UIDS = 500;

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function param(req: Request, name: string): string {
  const value = req.params[name];
  return Array.isArray(value) ? (value[0] ?? "") : (value ?? "");
}

function queryString(req: Request, name: string): string | undefined {
  const value = req.query[name];
  if (typeof value === "string") {
    const trimmed = value.trim();
    return trimmed.length > 0 ? trimmed : undefined;
  }
  return undefined;
}

function isNonEmptyString(value: unknown): value is string {
  return typeof value === "string" && value.trim().length > 0;
}

function isNullableString(value: unknown): value is string | null {
  return value === null || typeof value === "string";
}

function isNullableBoolean(value: unknown): value is boolean | null {
  return value === null || typeof value === "boolean";
}

function isNullableNumber(value: unknown): value is number | null {
  return value === null || (typeof value === "number" && Number.isFinite(value));
}

function isClearField(value: unknown): value is { readonly clear: true } {
  return isPlainObject(value) && value.clear === true;
}

function requireProductApiActor(req: Request, res: Response, next: NextFunction): void {
  const bound = req.boundTenant;
  if (bound?.kind === "platform" && bound.actor === "product-api") {
    next();
    return;
  }
  res.status(403).json({
    error: "forbidden: route requires product-api platform actor",
    code: "product-api-only",
  });
}

function handleStoreError(error: unknown, res: Response, next: NextFunction): void {
  if (error instanceof MissingRecordError) {
    res.status(404).json({ error: "not_found", message: error.message });
    return;
  }
  if (error instanceof AlreadyExistsError) {
    res.status(409).json({ error: "already_exists", message: error.message });
    return;
  }
  if (error instanceof FenceMismatchError) {
    res.status(409).json({ error: "fence_mismatch", message: error.message });
    return;
  }
  if (error instanceof MalformedRecordError) {
    res.status(400).json({ error: "malformed_record", message: error.message });
    return;
  }
  if (error instanceof UnsupportedOperationError) {
    res.status(501).json({ error: "unsupported_operation", message: error.message });
    return;
  }
  if (error instanceof ContentionExhaustedError) {
    res.status(503).json({ error: "contention_exhausted", message: error.message });
    return;
  }
  next(error);
}

function asyncRoute(
  handler: (req: Request, res: Response) => Promise<void>,
): (req: Request, res: Response, next: NextFunction) => void {
  return (req, res, next) => {
    handler(req, res).catch((error: unknown) => handleStoreError(error, res, next));
  };
}

const PROJECT_PATCH_NULLABLE_STRING_FIELDS = [
  "giteaRepoName",
  "provisioningState",
  "provisioningError",
  "pendingVisibility",
  "visibility",
  "status",
  "commercialLifecycleStatus",
] as const;

const PROJECT_PATCH_NULLABLE_BOOL_FIELDS = [
  "ownerActive",
  "checkoutEnabled",
  "archived",
] as const;

const PROJECT_PATCH_MAP_FIELDS = [
  "provisioningCleanup",
  "repoSource",
  "agent",
] as const;

function copyAllowedPatchFields(
  body: Record<string, unknown>,
  patch: Record<string, unknown>,
  fields: readonly string[],
  isValid: (value: unknown) => boolean,
): void {
  for (const field of fields) {
    if (!(field in body)) continue;
    const value = body[field];
    if (isValid(value) || isClearField(value)) {
      patch[field] = value;
    }
  }
}

function isNullableMap(value: unknown): boolean {
  return value === null || isPlainObject(value);
}

function parseProjectPatch(body: Record<string, unknown>): WorkspaceProjectPatch {
  const patch: Record<string, unknown> = {
    updatedAt: { serverNow: true },
  };
  copyAllowedPatchFields(body, patch, PROJECT_PATCH_NULLABLE_STRING_FIELDS, isNullableString);
  copyAllowedPatchFields(body, patch, PROJECT_PATCH_NULLABLE_BOOL_FIELDS, isNullableBoolean);
  copyAllowedPatchFields(body, patch, ["archivedAt"], isNullableNumber);
  if ("ownerUid" in body && isNonEmptyString(body.ownerUid)) {
    patch.ownerUid = body.ownerUid;
  }
  copyAllowedPatchFields(body, patch, PROJECT_PATCH_MAP_FIELDS, isNullableMap);
  return patch as WorkspaceProjectPatch;
}

function parseNullableTimeInput(value: unknown, defaultValue: TimeInput | null): TimeInput | null | undefined {
  if (value === undefined) return defaultValue;
  if (value === null) return null;
  if (typeof value === "number" && Number.isFinite(value)) return value;
  if (isPlainObject(value) && value.serverNow === true) return { serverNow: true };
  return undefined;
}

function parseConnectorSecretInput(secretId: string, body: Record<string, unknown>): UserSecretInput | null {
  const encryptedAccessToken = body.encryptedAccessToken ?? null;
  const encryptedRefreshToken = body.encryptedRefreshToken ?? null;
  const detail = body.detail ?? {};
  if (!isNullableString(encryptedAccessToken) || !isNullableString(encryptedRefreshToken) || !isPlainObject(detail)) {
    return null;
  }
  return {
    kind: "connector",
    secretId,
    encryptedAccessToken,
    encryptedRefreshToken,
    detail,
  };
}

type MattermostSecretKind = "builder-mattermost" | "coach-mattermost" | "project-agent-mattermost";

function parseMattermostSecretInput(
  secretId: string,
  kind: MattermostSecretKind,
  body: Record<string, unknown>,
): UserSecretInput | null {
  if (!isNonEmptyString(body.personalToken)) return null;
  const projectId = body.projectId ?? null;
  const mattermostUserId = body.mattermostUserId ?? null;
  if (!isNullableString(projectId) || !isNullableString(mattermostUserId)) return null;
  const createdAt = parseNullableTimeInput(body.createdAt, { serverNow: true });
  const rotatedAt = parseNullableTimeInput(body.rotatedAt, null);
  if (createdAt === undefined || rotatedAt === undefined) {
    return null;
  }
  return {
    kind,
    secretId,
    projectId,
    personalToken: body.personalToken,
    mattermostUserId,
    createdAt,
    rotatedAt,
  };
}

function parseUserSecretInput(secretId: string, body: Record<string, unknown>): UserSecretInput | null {
  const kind = body.kind;
  if (kind === "connector") {
    return parseConnectorSecretInput(secretId, body);
  }
  if (typeof kind === "string" && VALID_MATTERMOST_SECRET_KINDS.has(kind)) {
    return parseMattermostSecretInput(secretId, kind as MattermostSecretKind, body);
  }
  return null;
}

function parseMemberJoinedAt(value: unknown): TimeInput | null | undefined {
  if (value === undefined) return { serverNow: true };
  if (isNullableNumber(value)) return value;
  return undefined;
}

function nullableStringOrNull(value: unknown): string | null {
  return isNullableString(value) ? value : null;
}

function nullableBooleanOr(value: unknown, fallback: boolean | null): boolean | null {
  return isNullableBoolean(value) ? value : fallback;
}

function nullableNumberOrNull(value: unknown): number | null {
  return isNullableNumber(value) ? value : null;
}

function plainObjectOrNull(value: unknown): Record<string, unknown> | null {
  return isPlainObject(value) ? value : null;
}

function buildWorkspaceProjectInput(workspaceSlug: string, body: Record<string, unknown>, projectSlug: string, ownerUid: string) {
  return {
    workspaceSlug,
    projectSlug,
    ownerUid,
    ownerActive: nullableBooleanOr(body.ownerActive, true),
    giteaRepoName: nullableStringOrNull(body.giteaRepoName),
    provisioningState: nullableStringOrNull(body.provisioningState),
    provisioningError: nullableStringOrNull(body.provisioningError),
    pendingVisibility: nullableStringOrNull(body.pendingVisibility),
    visibility: nullableStringOrNull(body.visibility),
    checkoutEnabled: nullableBooleanOr(body.checkoutEnabled, null),
    status: nullableStringOrNull(body.status),
    archived: nullableBooleanOr(body.archived, null),
    archivedAt: nullableNumberOrNull(body.archivedAt),
    commercialLifecycleStatus: nullableStringOrNull(body.commercialLifecycleStatus),
    repoSource: plainObjectOrNull(body.repoSource),
    agent: plainObjectOrNull(body.agent),
    updatedAt: { serverNow: true as const },
  };
}

function mountPlatformUserRoutes(router: Router, store: PlatformStateRepositories): void {

  const handleBatchGetUsers = asyncRoute(async (req, res) => {
    const rawUids = isPlainObject(req.body) ? req.body.uids : undefined;
    if (!Array.isArray(rawUids) || !rawUids.every(isNonEmptyString)) {
      res.status(400).json({ error: "invalid_uids" });
      return;
    }
    if (rawUids.length > MAX_BATCH_GET_UIDS) {
      res.status(400).json({ error: "too_many_uids", max: MAX_BATCH_GET_UIDS });
      return;
    }
    if (rawUids.length === 0) {
      res.json({ users: {} });
      return;
    }
    const found = await store.users.records.getMany(rawUids);
    res.json({ users: Object.fromEntries(found.entries()) });
  });

  router.post("/users/batch-get", handleBatchGetUsers);
  router.post("/users\\:batchGet", handleBatchGetUsers);

  router.get("/users/by-mattermost/:mmUserId", asyncRoute(async (req, res) => {
    const user = await store.users.records.findByMattermostUserId(param(req, "mmUserId"));
    if (!user) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json(user);
  }));

  router.get("/users/by-agent/:gatewayId/:agentId", asyncRoute(async (req, res) => {
    const gatewayId = param(req, "gatewayId");
    const agentId = param(req, "agentId");
    const candidates = await store.users.records.listByAgentId(agentId, 20);
    const match = candidates.find((candidate) => candidate.gateway?.gatewayId === gatewayId) ?? null;
    if (!match) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json(match);
  }));

  router.get("/users/by-agent/:agentId", asyncRoute(async (req, res) => {
    const candidates = await store.users.records.listByAgentId(param(req, "agentId"), 2);
    const match = candidates[0] ?? null;
    if (!match) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json(match);
  }));

  router.get("/users/:uid", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    const record = await store.users.records.get(uid);
    if (!record) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    const role = record.role ?? await store.users.records.getRole(uid);
    res.json({ ...record, role, revision: record.revision });
  }));

  router.put("/users/:uid/account", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    if (!isPlainObject(req.body) || !isNonEmptyString(req.body.name) || !isNonEmptyString(req.body.email)) {
      res.status(400).json({ error: "invalid_account_input" });
      return;
    }
    const existing = await store.users.accounts.get(uid);
    if (existing) {
      res.json(existing);
      return;
    }
    try {
      await store.users.accounts.create({
        uid,
        name: req.body.name.trim(),
        email: req.body.email.trim(),
        createdAt: { serverNow: true },
      });
    } catch (error) {
      if (!(error instanceof AlreadyExistsError)) throw error;
    }
    const created = await store.users.accounts.get(uid);
    if (!created) {
      res.status(500).json({ error: "account_create_failed" });
      return;
    }
    res.status(201).json(created);
  }));

  router.get("/users/:uid/connectors", asyncRoute(async (req, res) => {
    const items = await store.users.connectorIntegrations.list(param(req, "uid"));
    res.json({ items });
  }));

  router.get("/users/:uid/connectors/:connectorId", asyncRoute(async (req, res) => {
    const record = await store.users.connectorIntegrations.get(param(req, "uid"), param(req, "connectorId"));
    if (!record) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json(record);
  }));

  router.get("/users/:uid/agent-identity", asyncRoute(async (req, res) => {
    const identity = await store.workspaces.agentIdentities.get(param(req, "uid"));
    if (!identity) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json(identity);
  }));

  router.get("/users/:uid/secrets/:secretId", asyncRoute(async (req, res) => {
    const secret = await store.secrets.get(param(req, "uid"), param(req, "secretId"));
    if (!secret) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json(secret);
  }));

  router.put("/users/:uid/secrets/:secretId", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    const secretId = param(req, "secretId");
    if (!isPlainObject(req.body)) {
      res.status(400).json({ error: "invalid_secret_payload" });
      return;
    }
    const secret = parseUserSecretInput(secretId, req.body);
    if (!secret) {
      res.status(400).json({ error: "invalid_secret_payload" });
      return;
    }
    await store.secrets.put(uid, secret);
    res.json({ ok: true });
  }));

  router.delete("/users/:uid/secrets/:secretId", asyncRoute(async (req, res) => {
    await store.secrets.delete(param(req, "uid"), param(req, "secretId"));
    res.status(204).end();
  }));
}

function mountPlatformWorkspaceRoutes(router: Router, store: PlatformStateRepositories): void {
  router.post("/workspaces", asyncRoute(async (req, res) => {
    if (!isPlainObject(req.body) || !isNonEmptyString(req.body.slug) || !isNonEmptyString(req.body.ownerUid)) {
      res.status(400).json({ error: "invalid_workspace_input" });
      return;
    }
    const slug = req.body.slug.trim();
    const ownerUid = req.body.ownerUid.trim();
    await store.workspaces.records.put({
      slug,
      id: typeof req.body.id === "string" && req.body.id.trim().length > 0 ? req.body.id.trim() : slug,
      ownerUid,
      ownerActive: isNullableBoolean(req.body.ownerActive) ? req.body.ownerActive : true,
      mattermostTeamId: isNullableString(req.body.mattermostTeamId) ? req.body.mattermostTeamId : null,
      giteaOrgName: isNullableString(req.body.giteaOrgName) ? req.body.giteaOrgName : null,
      giteaRepoName: isNullableString(req.body.giteaRepoName) ? req.body.giteaRepoName : null,
      createdAt: { serverNow: true },
      updatedAt: { serverNow: true },
    });
    const workspace = await store.workspaces.records.get(slug);
    res.status(201).json(workspace);
  }));

  router.delete("/workspaces/:slug", asyncRoute(async (req, res) => {
    await store.workspaces.records.delete(param(req, "slug"));
    res.status(204).end();
  }));

  router.get("/workspaces/:slug", asyncRoute(async (req, res) => {
    const slug = param(req, "slug");
    const includeRaw = queryString(req, "include");
    const includes = new Set<string>();
    if (includeRaw) {
      for (const token of includeRaw.split(",")) {
        const name = token.trim();
        if (!name) continue;
        if (!VALID_WORKSPACE_INCLUDES.has(name)) {
          res.status(400).json({ error: "invalid_include", include: name });
          return;
        }
        includes.add(name);
      }
    }
    const workspace = await store.workspaces.records.get(slug);
    if (!workspace) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    if (includes.size === 0) {
      res.json(workspace);
      return;
    }
    const [channels, members, projects, agentIdentity] = await Promise.all([
      includes.has("channels")
        ? store.workspaces.channels.list({ workspaceSlug: slug, projectSlug: null })
        : undefined,
      includes.has("members") ? store.workspaces.members.list(slug) : undefined,
      includes.has("projects") ? store.workspaces.projects.list(slug) : undefined,
      includes.has("agentIdentity") ? store.workspaces.agentIdentities.get(workspace.ownerUid) : undefined,
    ]);
    res.json({
      ...workspace,
      ...(includes.has("channels") ? { channels } : {}),
      ...(includes.has("members") ? { members } : {}),
      ...(includes.has("projects") ? { projects } : {}),
      ...(includes.has("agentIdentity") ? { agentIdentity } : {}),
    });
  }));

  router.get("/workspaces/:slug/members", asyncRoute(async (req, res) => {
    const items = await store.workspaces.members.list(param(req, "slug"));
    res.json({ items });
  }));

  router.get("/workspaces/:slug/members/:uid", asyncRoute(async (req, res) => {
    const member = await store.workspaces.members.get(param(req, "slug"), param(req, "uid"));
    if (!member) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json(member);
  }));

  router.put("/workspaces/:slug/members/:uid", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const uid = param(req, "uid");
    if (!isPlainObject(req.body) || (req.body.role !== "owner" && req.body.role !== "member")) {
      res.status(400).json({ error: "invalid_member_input" });
      return;
    }
    const role: WorkspaceMemberRole = req.body.role;
    const joinedAt = parseMemberJoinedAt(req.body.joinedAt);
    if (joinedAt === undefined) {
      res.status(400).json({ error: "invalid_joined_at" });
      return;
    }
    const mattermostUserId = req.body.mattermostUserId ?? null;
    if (!isNullableString(mattermostUserId)) {
      res.status(400).json({ error: "invalid_mattermost_user_id" });
      return;
    }
    await store.workspaces.members.put({
      workspaceSlug,
      uid,
      role,
      joinedAt,
      mattermostUserId,
      ...(isNullableString(req.body.mattermostChannelId) ? { mattermostChannelId: req.body.mattermostChannelId } : {}),
      ...(isNullableString(req.body.canonicalSource) ? { canonicalSource: req.body.canonicalSource } : {}),
      ...(isNullableString(req.body.canonicalState) ? { canonicalState: req.body.canonicalState } : {}),
    });
    const member = await store.workspaces.members.get(workspaceSlug, uid);
    res.json(member);
  }));

  router.delete("/workspaces/:slug/members/:uid", asyncRoute(async (req, res) => {
    await store.workspaces.members.delete(param(req, "slug"), param(req, "uid"));
    res.status(204).end();
  }));
}

function mountPlatformProjectAndChannelRoutes(router: Router, store: PlatformStateRepositories): void {
  router.get("/workspaces/:slug/projects", asyncRoute(async (req, res) => {
    const items = await store.workspaces.projects.list(param(req, "slug"));
    res.json({ items });
  }));

  router.post("/workspaces/:slug/projects", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    if (!isPlainObject(req.body) || !isNonEmptyString(req.body.projectSlug) || !isNonEmptyString(req.body.ownerUid)) {
      res.status(400).json({ error: "invalid_project_input" });
      return;
    }
    const projectSlug = req.body.projectSlug.trim();
    const ownerUid = req.body.ownerUid.trim();
    await store.workspaces.projects.put(buildWorkspaceProjectInput(workspaceSlug, req.body, projectSlug, ownerUid));
    const project = await store.workspaces.projects.get(workspaceSlug, projectSlug);
    res.status(201).json(project);
  }));

  router.get("/workspaces/:slug/projects/:pid", asyncRoute(async (req, res) => {
    const project = await store.workspaces.projects.get(param(req, "slug"), param(req, "pid"));
    if (!project) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json(project);
  }));

  router.patch("/workspaces/:slug/projects/:pid", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isPlainObject(req.body)) {
      res.status(400).json({ error: "invalid_project_patch" });
      return;
    }
    const patch = parseProjectPatch(req.body);
    const fenceRevision = isNonEmptyString(req.body.expectedRevision)
      ? (req.body.expectedRevision as Revision)
      : undefined;
    await store.workspaces.projects.patch(
      workspaceSlug,
      projectSlug,
      patch,
      fenceRevision ? { revision: fenceRevision } : undefined,
    );
    const updated = await store.workspaces.projects.get(workspaceSlug, projectSlug);
    if (!updated) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json(updated);
  }));

  router.get("/projects", asyncRoute(async (req, res) => {
    const ownerUid = queryString(req, "ownerUid");
    if (!ownerUid) {
      res.status(400).json({ error: "missing_owner_uid" });
      return;
    }
    const workspaceSlug = queryString(req, "workspaceSlug");
    const items = await store.workspaces.projects.listByOwner(ownerUid, workspaceSlug);
    res.json({ items });
  }));

  router.get("/workspaces/:slug/projects/:pid/members/:uid", asyncRoute(async (req, res) => {
    const member = await store.workspaces.projectMembers.get(
      param(req, "slug"),
      param(req, "pid"),
      param(req, "uid"),
    );
    if (!member) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json(member);
  }));

  router.get("/workspaces/:slug/channels", asyncRoute(async (req, res) => {
    const projectSlug = queryString(req, "projectSlug") ?? null;
    const items = await store.workspaces.channels.list({
      workspaceSlug: param(req, "slug"),
      projectSlug,
    });
    res.json({ items });
  }));

  router.get("/workspaces/:slug/channels/:channelId", asyncRoute(async (req, res) => {
    const projectSlug = queryString(req, "projectSlug") ?? null;
    const channel = await store.workspaces.channels.get(
      { workspaceSlug: param(req, "slug"), projectSlug },
      param(req, "channelId"),
    );
    if (!channel) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json(channel);
  }));

  router.get("/channels/by-mattermost/:mmChannelId", asyncRoute(async (req, res) => {
    const channel = await store.workspaces.channels.findByMattermostChannelId(param(req, "mmChannelId"));
    if (!channel) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json(channel);
  }));
}

function mountPlatformGatewayAndConfigRoutes(router: Router, store: PlatformStateRepositories): void {
  router.get("/gateways/:gatewayId", asyncRoute(async (req, res) => {
    const gatewayId = param(req, "gatewayId");
    const uid = queryString(req, "uid");
    const [root, fleetRegistry, assignment] = await Promise.all([
      store.gateways.roots.get(gatewayId),
      store.fleetRegistry.get(gatewayId),
      uid ? store.gateways.assignments.get(gatewayId, uid) : Promise.resolve(undefined),
    ]);
    if (!root && !fleetRegistry) {
      res.status(404).json({ error: "not_found" });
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
      res.status(400).json({ error: "invalid_control_session" });
      return;
    }
    const attachmentId = req.body.attachmentId ?? null;
    if (!isNullableString(attachmentId)) {
      res.status(400).json({ error: "invalid_control_session" });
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
      res.status(404).json({ error: "not_found" });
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

export function createPlatformStateApiRoutes(deps: PlatformStateApiDeps): Router {
  const { store } = deps;
  const router = Router();
  router.use(requireProductApiActor);
  mountPlatformUserRoutes(router, store);
  mountPlatformWorkspaceRoutes(router, store);
  mountPlatformProjectAndChannelRoutes(router, store);
  mountPlatformGatewayAndConfigRoutes(router, store);
  return router;
}
