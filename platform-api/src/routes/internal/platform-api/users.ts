import { randomUUID } from "node:crypto";
import type { Router } from "express";
import {
  AlreadyExistsError,
  type ActivationLeaseFence,
  type PlatformStateRepositories,
  type PlatformUserRecord,
  type UserActivationLease,
  type UserActivationLeaseStatus,
  type UserPatch,
  type UserSecretInput,
} from "@octogee/core/platform-state";
import { pendingReturnDemand, withActivationRequestSnapshot } from "@octogee/core/isolated-gateway-lifecycle";
import { scheduleUserSelfDeletion as defaultScheduleUserSelfDeletion } from "@octogee/core/admin-fleet-router";
import { isSafeGatewayId } from "@octogee/core/model-credentials/byosub";
import { projectAgentSecretDocId } from "@octogee/core/mattermost/project-agent";
import {
  parseAgentId,
  projectAgentMmUsername,
  workspaceDefaultAgentMmUsername,
} from "@octogee/shared/types/identity";
import { isSizingTier } from "@octogee/shared/types/sizing";
import type { UserPolicy } from "@octogee/shared/types/user-entitlements";
import { userDeletionDeps } from "../../../lib/user-deletion-deps.js";
import {
  postGatewayModelCredentialSync as defaultPostByotSync,
  triggerGatewayModelCredentialSync as defaultTriggerByotSync,
  type ModelCredentialSyncUserData,
} from "../../../lib/byot-sync-trigger.js";
import {
  mmApi as defaultMmApi,
  mmUploadAvatarBuffer as defaultMmUploadAvatar,
} from "../../../lib/mattermost.js";
import {
  asyncRoute,
  decodeBase64Payload,
  ERR_NOT_FOUND,
  hasTransactionSupport,
  isClearField,
  isNonEmptyString,
  isNullableNumber,
  isNullableString,
  isPlainObject,
  isSafeUid,
  MAX_AVATAR_BYTES,
  param,
  parseNullableTimeInput,
  type PlatformStateApiDeps,
} from "./shared.js";

const MAX_BATCH_GET_UIDS = 500;
const VALID_MATTERMOST_SECRET_KINDS: ReadonlySet<string> = new Set([
  "builder-mattermost",
  "coach-mattermost",
  "project-agent-mattermost",
]);
const VALID_LEASE_STATUSES: ReadonlySet<string> = new Set<UserActivationLeaseStatus>([
  "requested",
  "provisioning",
  "activating",
  "active",
  "returning",
  "parked",
  "failed",
]);
const ACTIVE_LEASE_STATUSES: ReadonlySet<string> = new Set([
  "requested",
  "provisioning",
  "activating",
  "active",
]);

type MattermostSecretKind = "builder-mattermost" | "coach-mattermost" | "project-agent-mattermost";

function parseConnectorSecretInput(secretId: string, body: Record<string, unknown>): UserSecretInput | null {
  const encryptedAccessToken = body.encryptedAccessToken ?? null;
  const encryptedRefreshToken = body.encryptedRefreshToken ?? null;
  const detail = body.detail ?? {};
  if (!isNullableString(encryptedAccessToken) || !isNullableString(encryptedRefreshToken) || !isPlainObject(detail)) {
    return null;
  }
  return { kind: "connector", secretId, encryptedAccessToken, encryptedRefreshToken, detail };
}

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
  if (createdAt === undefined || rotatedAt === undefined) return null;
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
  if (kind === "connector") return parseConnectorSecretInput(secretId, body);
  if (typeof kind === "string" && VALID_MATTERMOST_SECRET_KINDS.has(kind)) {
    return parseMattermostSecretInput(secretId, kind as MattermostSecretKind, body);
  }
  return null;
}

function stringOrNull(value: unknown): string | null {
  return typeof value === "string" && value.length > 0 ? value : null;
}

async function resolveProjectAgentIdentity(
  store: PlatformStateRepositories,
  agentId: string,
  ownerUid: string,
  workspaceSlug: string,
  projectSlug: string,
): Promise<Record<string, unknown>> {
  const [project, secret] = await Promise.all([
    store.workspaces.projects.get(workspaceSlug, projectSlug),
    store.secrets.get(ownerUid, projectAgentSecretDocId(projectSlug)),
  ]);
  const agentMap = isPlainObject(project?.agent) ? project.agent : null;
  const identityMap = isPlainObject(agentMap?.identity) ? agentMap.identity : null;
  const mmUserId = secret?.kind === "project-agent-mattermost" ? secret.mattermostUserId : null;
  return {
    agentId,
    uid: ownerUid,
    workspaceSlug,
    projectSlug,
    mattermostUserId: mmUserId,
    username: workspaceSlug ? projectAgentMmUsername(workspaceSlug, projectSlug) : null,
    displayName: stringOrNull(identityMap?.name) ?? projectSlug,
  };
}

async function resolveDefaultAgentIdentity(
  store: PlatformStateRepositories,
  agentId: string,
  ownerUid: string,
  workspaceSlug: string,
): Promise<Record<string, unknown>> {
  const [identity, coachSecret] = await Promise.all([
    store.workspaces.agentIdentities.get(ownerUid),
    store.secrets.get(ownerUid, "coachMattermost"),
  ]);
  const identityRecord = identity as Record<string, unknown> | null;
  const fallbackMmUserId = coachSecret?.kind === "coach-mattermost" ? coachSecret.mattermostUserId : null;
  return {
    agentId,
    uid: ownerUid,
    workspaceSlug,
    projectSlug: null,
    mattermostUserId: identity?.mattermostUserId ?? fallbackMmUserId,
    username: workspaceSlug ? workspaceDefaultAgentMmUsername(workspaceSlug) : null,
    displayName: stringOrNull(identityRecord?.name),
    createdAt: identity?.createdAt ?? null,
    updatedAt: identity?.updatedAt ?? null,
  };
}

async function resolveAgentIdentityResponse(
  store: PlatformStateRepositories,
  agentId: string,
): Promise<Record<string, unknown> | null> {
  const candidates = await store.users.records.listByAgentId(agentId, 2);
  const owner = candidates[0] ?? null;
  if (!owner) return null;

  const parsed = parseAgentId(agentId);
  const workspaceSlug = parsed.kind === "unknown" ? (owner.slug ?? "") : parsed.username;
  if (parsed.kind === "project") {
    return resolveProjectAgentIdentity(store, agentId, owner.uid, workspaceSlug, parsed.project);
  }
  return resolveDefaultAgentIdentity(store, agentId, owner.uid, workspaceSlug);
}

interface ParsedAgentIdentityUpdate {
  readonly name?: string | null;
  readonly persona?: string | null;
  readonly emoji?: string | null;
  readonly look?: Record<string, unknown> | null;
  readonly mattermostUserId?: string | null;
  readonly avatarPng: Buffer | null;
  readonly syncMattermost: boolean;
}

function validateOptionalTextLimit(value: unknown, maxLen: number): string | null | undefined | "invalid" {
  if (value === undefined) return undefined;
  if (value === null) return null;
  if (typeof value !== "string") return "invalid";
  const trimmed = value.trim();
  if (trimmed.length > maxLen) return "invalid";
  return trimmed;
}

function parseOptionalLook(value: unknown): Record<string, unknown> | null | undefined | "invalid" {
  if (value === undefined || value === null) return value;
  return isPlainObject(value) ? value : "invalid";
}

function parseOptionalAvatarPng(value: unknown): Buffer | null | "invalid" {
  if (value === undefined || value === null) return null;
  return decodeBase64Payload(value, MAX_AVATAR_BYTES) ?? "invalid";
}

function parseAgentIdentityUpdate(body: unknown): ParsedAgentIdentityUpdate | null {
  if (!isPlainObject(body)) return null;
  const name = validateOptionalTextLimit(body.name, 80);
  const persona = validateOptionalTextLimit(body.persona, 2000);
  const emoji = validateOptionalTextLimit(body.emoji, 32);
  const look = parseOptionalLook(body.look);
  const avatarPng = parseOptionalAvatarPng(body.avatarBase64);
  const hasInvalid = [name, persona, emoji, look, avatarPng].includes("invalid");
  if (hasInvalid) return null;
  if (body.mattermostUserId !== undefined && !isNullableString(body.mattermostUserId)) return null;
  if (body.syncMattermost !== undefined && typeof body.syncMattermost !== "boolean") return null;

  return {
    ...(name !== undefined ? { name: name as string | null } : {}),
    ...(persona !== undefined ? { persona: persona as string | null } : {}),
    ...(emoji !== undefined ? { emoji: emoji as string | null } : {}),
    ...(look !== undefined ? { look: look as Record<string, unknown> | null } : {}),
    ...(body.mattermostUserId !== undefined ? { mattermostUserId: body.mattermostUserId } : {}),
    avatarPng: avatarPng as Buffer | null,
    syncMattermost: body.syncMattermost !== false,
  };
}

function isLeaseStatus(value: unknown): value is UserActivationLeaseStatus {
  return typeof value === "string" && VALID_LEASE_STATUSES.has(value);
}

// The store indexes this field as a positive PostgreSQL integer.
function isLeaseGeneration(value: unknown): value is number {
  return typeof value === "number" && Number.isInteger(value) && value > 0 && value <= 2_147_483_647;
}

function parseLeaseExpectations(body: Record<string, unknown>) {
  const { expectedLeaseId, expectedGeneration, expectedStatuses } = body;
  if (expectedLeaseId !== undefined && expectedLeaseId !== null && !isNonEmptyString(expectedLeaseId)) return null;
  if (expectedGeneration !== undefined && expectedGeneration !== null && !isLeaseGeneration(expectedGeneration)) return null;
  if (expectedStatuses !== undefined && (
    !Array.isArray(expectedStatuses) || !expectedStatuses.length || !expectedStatuses.every(isLeaseStatus)
  )) return null;
  return { expectedLeaseId, expectedGeneration, expectedStatuses };
}

function parseLeaseSizing(body: Record<string, unknown>) {
  const { sizingKey, sizingTier } = body;
  if (sizingKey !== undefined && !isNonEmptyString(sizingKey)) return null;
  if (sizingTier === undefined) return sizingKey ? { sizingKey: sizingKey.trim() } : {};
  if (!isSizingTier(sizingTier) || !sizingKey) return null;
  return { entitlementTier: sizingKey.trim(), sizingTier };
}

function parseLeaseExtras(body: Record<string, unknown>): Record<string, unknown> | null {
  const { reason, targetGatewayId, sourceGatewayId, sourceAssignmentEpoch, metadata } = body;
  const extras: Record<string, unknown> | null = parseLeaseSizing(body);
  if (!extras) return null;
  if (reason !== undefined) {
    if (!isNonEmptyString(reason)) return null;
    extras.reason = reason.trim();
  }
  if (targetGatewayId !== undefined) {
    if (!isNullableString(targetGatewayId)) return null;
    extras.targetGatewayId = targetGatewayId;
  }
  if (sourceGatewayId !== undefined) {
    if (!isNonEmptyString(sourceGatewayId)) return null;
    extras.sourceGatewayId = sourceGatewayId.trim();
  }
  if (sourceAssignmentEpoch !== undefined) {
    if (!Number.isSafeInteger(sourceAssignmentEpoch)) return null;
    extras.sourceAssignmentEpoch = sourceAssignmentEpoch;
  }
  if (metadata !== undefined) {
    if (!isPlainObject(metadata)) return null;
    extras.metadata = metadata;
  }
  return extras;
}

function parseActivationLeaseRequest(body: unknown) {
  if (!isPlainObject(body)) return null;
  const { leaseId, generation, status, lastActiveAt } = body;
  if (leaseId !== undefined && !isNonEmptyString(leaseId)) return null;
  if (generation !== undefined && !isLeaseGeneration(generation)) return null;
  if (status !== undefined && !isLeaseStatus(status)) return null;
  if (lastActiveAt !== undefined && !isNullableNumber(lastActiveAt)) return null;
  const expectations = parseLeaseExpectations(body);
  const extras = parseLeaseExtras(body);
  if (!expectations || !extras) return null;
  return { leaseId, generation, status, lastActiveAt, ...expectations, extras };
}

type ActivationLeaseRequest = NonNullable<ReturnType<typeof parseActivationLeaseRequest>>;

function buildLeaseFence(body: ActivationLeaseRequest, existing: UserActivationLease | null): ActivationLeaseFence {
  // Only omission defaults to the observed lease. Explicit null requires an absent lease.
  return {
    leaseId: body.expectedLeaseId === undefined ? existing?.leaseId ?? null : body.expectedLeaseId,
    generation: body.expectedGeneration === undefined ? existing?.generation ?? null : body.expectedGeneration,
    ...(body.expectedStatuses ? { status: body.expectedStatuses } : {}),
  };
}

function buildNextActivationLease(
  body: ActivationLeaseRequest,
  existing: UserActivationLease | null,
  nowMs: number,
): UserActivationLease | null {
  const leaseId = body.leaseId?.trim() ?? existing?.leaseId ?? randomUUID();
  const generation = body.generation ?? (existing?.generation ?? 0) + 1;
  if (!isLeaseGeneration(generation)) return null;
  const sameGeneration = existing?.leaseId === leaseId && existing.generation === generation;
  return {
    ...(sameGeneration ? existing : {}),
    ...body.extras,
    leaseId,
    generation,
    status: body.status ?? "requested",
    lastActiveAt: body.lastActiveAt === undefined ? nowMs : body.lastActiveAt,
  };
}

async function resolveWakeRequest(
  store: PlatformStateRepositories,
  user: PlatformUserRecord,
  body: ActivationLeaseRequest,
): Promise<ActivationLeaseRequest | null> {
  if (user.activationLease?.status !== "parked" || !user.activationLease.targetGatewayId) return body;
  // The reporting Builder may have finished returning since the event was sent.
  const sourceGatewayId = user.gateway?.gatewayId;
  if (!sourceGatewayId || sourceGatewayId === user.activationLease.targetGatewayId) return null;
  const assignment = await store.gateways.assignments.get(sourceGatewayId, user.uid);
  if (assignment?.state !== "serving" || !Number.isSafeInteger(assignment.epoch)) return null;
  return {
    ...body,
    leaseId: randomUUID(),
    extras: { ...body.extras, sourceGatewayId, sourceAssignmentEpoch: assignment.epoch },
  };
}

async function requestActivationLease(
  store: PlatformStateRepositories,
  uid: string,
  body: ActivationLeaseRequest,
  nowMs: number,
): Promise<{ lease: UserActivationLease } | { error: string; status: number }> {
  const user = await store.users.records.get(uid);
  if (!user) return { error: ERR_NOT_FOUND, status: 404 };
  const existing = user.activationLease;
  const fence = buildLeaseFence(body, existing);
  const implicit = [body.status, body.leaseId, body.generation].every(value => value === undefined);
  if (implicit && existing?.status === "returning") {
    const pendingDemand = pendingReturnDemand(existing, body.extras, body.lastActiveAt ?? nowMs);
    if (!pendingDemand) return { error: "invalid_activation_lease", status: 400 };
    await store.users.records.patchActivationLease(uid, { pendingDemand }, fence);
    return { lease: { ...existing, pendingDemand } };
  }
  if (implicit && existing && ACTIVE_LEASE_STATUSES.has(existing.status)) {
    const lastActiveAt = body.lastActiveAt === undefined ? nowMs : body.lastActiveAt;
    await store.users.records.patchActivationLease(uid, { lastActiveAt }, fence);
    return { lease: { ...existing, lastActiveAt } };
  }
  const request = implicit ? await resolveWakeRequest(store, user, body) : body;
  if (!request) return { error: "fence_mismatch", status: 409 };
  const next = buildNextActivationLease(request, existing, nowMs);
  if (!next) return { error: "invalid_activation_lease", status: 400 };
  const snapshot = withActivationRequestSnapshot(next, user.slug, next.status === "requested" ? nowMs : undefined);
  await store.users.records.setActivationLease(uid, snapshot, fence);
  return { lease: snapshot };
}

function deriveSystemConfigFromStore(
  cred: Awaited<ReturnType<PlatformStateRepositories["users"]["modelCredentials"]["get"]>>,
  agentModels: Record<string, { primary: string; fallbacks: string[] }>,
): NonNullable<ModelCredentialSyncUserData["systemConfig"]> {
  const systemConfig: NonNullable<ModelCredentialSyncUserData["systemConfig"]> = {};
  if (cred) {
    systemConfig.modelCredential = {
      active: cred.active,
      provider: cred.provider,
      mode: cred.mode,
      ...(cred.baseUrl ? { baseUrl: cred.baseUrl } : {}),
      ...(cred.model ? { model: cred.model } : {}),
    };
    if (cred.active && cred.mode === "api_key") {
      systemConfig.byot = {
        provider: cred.provider,
        ...(cred.baseUrl ? { baseUrl: cred.baseUrl } : {}),
        ...(cred.model ? { model: cred.model } : {}),
      };
    }
  }
  if (Object.keys(agentModels).length > 0) {
    systemConfig.agentModels = agentModels;
  }
  return systemConfig;
}

async function buildByotSyncUserData(
  store: PlatformStateRepositories,
  uid: string,
  user: PlatformUserRecord,
  body: Record<string, unknown>,
): Promise<ModelCredentialSyncUserData> {
  const [cred, agentModelRows] = await Promise.all([
    store.users.modelCredentials.get(uid),
    store.users.agentModels.list(uid),
  ]);
  const byotActive = typeof body.byotActive === "boolean"
    ? body.byotActive
    : Boolean(cred?.active && cred.status === "active");
  const agentModels = Object.fromEntries(
    agentModelRows.map((row) => [row.agentId, { primary: row.primary, fallbacks: [...row.fallbacks] }]),
  );
  const systemConfig = isPlainObject(body.systemConfig)
    ? (body.systemConfig as ModelCredentialSyncUserData["systemConfig"])
    : deriveSystemConfigFromStore(cred, agentModels);

  return {
    byotActive,
    ...(user.slug ? { username: user.slug } : {}),
    planInputs: isPlainObject(body.planInputs) ? body.planInputs : {},
    ...(isPlainObject(body.resolvedPolicy) ? { resolvedPolicy: body.resolvedPolicy as unknown as UserPolicy } : {}),
    provisioning: { openclaw: { status: user.openclaw.status ?? "complete" } },
    systemConfig,
  };
}

type AccountAppearancePatch = Pick<UserPatch, "displayName" | "avatarObjectPath">;

function parseAvatarObjectPath(raw: unknown): AccountAppearancePatch["avatarObjectPath"] | "invalid" {
  if (raw === null || isClearField(raw)) return raw;
  if (typeof raw !== "string") return "invalid";
  const trimmed = raw.trim();
  if (!trimmed || trimmed.startsWith("/") || trimmed.split("/").includes("..")) return "invalid";
  return trimmed;
}

function parseAccountAppearancePatch(body: Record<string, unknown>): { hasFields: boolean; patch: AccountAppearancePatch } | null {
  let hasFields = false;
  let displayName: AccountAppearancePatch["displayName"];
  let avatarObjectPath: AccountAppearancePatch["avatarObjectPath"];
  if ("displayName" in body) {
    const raw = body.displayName;
    if (raw !== null && !isClearField(raw) && typeof raw !== "string") return null;
    displayName = typeof raw === "string" ? raw.trim() : raw;
    hasFields = true;
  }
  if ("avatarObjectPath" in body) {
    const parsed = parseAvatarObjectPath(body.avatarObjectPath);
    if (parsed === "invalid") return null;
    avatarObjectPath = parsed;
    hasFields = true;
  }
  return {
    hasFields,
    patch: {
      ...(displayName !== undefined ? { displayName } : {}),
      ...(avatarObjectPath !== undefined ? { avatarObjectPath } : {}),
    },
  };
}

async function ensureAccountUserRecord(store: PlatformStateRepositories, uid: string): Promise<void> {
  if (await store.users.records.get(uid)) return;
  try {
    await store.users.records.create({ uid, createdAt: { serverNow: true } });
  } catch (error) {
    if (!(error instanceof AlreadyExistsError)) throw error;
  }
}

async function applyAccountAppearancePatch(
  store: PlatformStateRepositories,
  uid: string,
  patch: AccountAppearancePatch,
): Promise<PlatformUserRecord | null> {
  await store.users.records.patch(uid, patch);
  return store.users.records.get(uid);
}

function mountAccountRoutes(router: Router, store: PlatformStateRepositories): void {
  router.put("/users/:uid/account", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    if (!isSafeUid(uid)) {
      res.status(400).json({ error: "invalid_uid" });
      return;
    }
    if (!isPlainObject(req.body) || !isNonEmptyString(req.body.name) || !isNonEmptyString(req.body.email)) {
      res.status(400).json({ error: "invalid_account_input" });
      return;
    }
    const appearance = parseAccountAppearancePatch(req.body);
    if (!appearance) {
      res.status(400).json({ error: "invalid_account_input" });
      return;
    }
    const existing = await store.users.accounts.get(uid);
    let account = existing;
    let status = 200;
    if (!account) {
      await ensureAccountUserRecord(store, uid);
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
      account = await store.users.accounts.get(uid);
      if (!account) {
        res.status(500).json({ error: "account_create_failed" });
        return;
      }
      status = 201;
    }
    if (!appearance.hasFields) {
      res.status(status).json(account);
      return;
    }
    const updatedRecord = await applyAccountAppearancePatch(store, uid, appearance.patch);
    res.status(status).json({
      ...account,
      displayName: updatedRecord?.displayName ?? null,
      avatarObjectPath: updatedRecord?.avatarObjectPath ?? null,
    });
  }));

  router.patch("/users/:uid/account", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    if (!isSafeUid(uid)) {
      res.status(400).json({ error: "invalid_uid" });
      return;
    }
    if (!isPlainObject(req.body)) {
      res.status(400).json({ error: "invalid_account_patch" });
      return;
    }
    const appearance = parseAccountAppearancePatch(req.body);
    if (!appearance || !appearance.hasFields) {
      res.status(400).json({ error: "invalid_account_patch" });
      return;
    }
    const updatedRecord = await applyAccountAppearancePatch(store, uid, appearance.patch);
    if (!updatedRecord) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    const account = await store.users.accounts.get(uid);
    res.json({
      ...(account ?? {}),
      uid,
      displayName: updatedRecord.displayName ?? null,
      avatarObjectPath: updatedRecord.avatarObjectPath ?? null,
    });
  }));
}

function mountCoreUserRoutes(router: Router, store: PlatformStateRepositories): void {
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
      res.status(404).json({ error: ERR_NOT_FOUND });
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
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(match);
  }));

  router.get("/users/by-agent/:agentId", asyncRoute(async (req, res) => {
    const candidates = await store.users.records.listByAgentId(param(req, "agentId"), 2);
    const match = candidates[0] ?? null;
    if (!match) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(match);
  }));

  router.get("/agents/:agentId", asyncRoute(async (req, res) => {
    const identity = await resolveAgentIdentityResponse(store, param(req, "agentId"));
    if (!identity) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(identity);
  }));

  router.get("/users/:uid", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    const record = await store.users.records.get(uid);
    if (!record) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    const role = record.role ?? await store.users.records.getRole(uid);
    res.json({ ...record, role, revision: record.revision });
  }));

  mountAccountRoutes(router, store);

  router.get("/users/:uid/secrets/:secretId", asyncRoute(async (req, res) => {
    const secret = await store.secrets.get(param(req, "uid"), param(req, "secretId"));
    if (!secret) {
      res.status(404).json({ error: ERR_NOT_FOUND });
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

function pickMergedIdentityFields(
  existingRecord: Record<string, unknown>,
  parsed: ParsedAgentIdentityUpdate,
): Record<string, unknown> {
  const fields: Record<string, unknown> = {};
  for (const key of ["name", "persona", "emoji", "look"] as const) {
    if (parsed[key] !== undefined) {
      fields[key] = parsed[key];
    } else if (key in existingRecord) {
      fields[key] = existingRecord[key];
    }
  }
  return fields;
}

async function syncAgentIdentityToMattermost(input: {
  parsed: ParsedAgentIdentityUpdate;
  mattermostUserId: string | null;
  callMmApi: typeof defaultMmApi;
  uploadAvatar: typeof defaultMmUploadAvatar;
}): Promise<{ displayNameSynced: boolean; avatarSynced: boolean }> {
  const { parsed, mattermostUserId, callMmApi, uploadAvatar } = input;
  if (!parsed.syncMattermost || !mattermostUserId) {
    return { displayNameSynced: false, avatarSynced: false };
  }
  let displayNameSynced = false;
  let avatarSynced = false;
  if (parsed.name) {
    await callMmApi(`/bots/${encodeURIComponent(mattermostUserId)}`, "PUT", { display_name: parsed.name });
    displayNameSynced = true;
  }
  if (parsed.avatarPng) {
    avatarSynced = await uploadAvatar(mattermostUserId, parsed.avatarPng);
  }
  return { displayNameSynced, avatarSynced };
}

function mountAgentIdentityRoutes(router: Router, deps: PlatformStateApiDeps): void {
  const { store } = deps;

  router.get("/users/:uid/agent-identity", asyncRoute(async (req, res) => {
    const identity = await store.workspaces.agentIdentities.get(param(req, "uid"));
    if (!identity) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(identity);
  }));

  router.put("/users/:uid/agent-identity", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    const parsed = parseAgentIdentityUpdate(req.body);
    if (!parsed) {
      res.status(400).json({ error: "invalid_agent_identity" });
      return;
    }
    const existing = await store.workspaces.agentIdentities.get(uid);
    const existingRecord = (existing ?? {}) as Record<string, unknown>;
    const mattermostUserId = parsed.mattermostUserId !== undefined
      ? parsed.mattermostUserId
      : (existing?.mattermostUserId ?? null);

    const mergedFields = pickMergedIdentityFields(existingRecord, parsed);
    await store.workspaces.agentIdentities.put({
      uid,
      mattermostUserId,
      at: { serverNow: true as const },
      ...mergedFields,
    } as Parameters<PlatformStateRepositories["workspaces"]["agentIdentities"]["put"]>[0]);

    const synced = await syncAgentIdentityToMattermost({
      parsed,
      mattermostUserId,
      callMmApi: deps.mmApi ?? defaultMmApi,
      uploadAvatar: deps.mmUploadAvatarBuffer ?? defaultMmUploadAvatar,
    });
    const updated = await store.workspaces.agentIdentities.get(uid);
    res.json({
      ...(updated ?? { uid, mattermostUserId }),
      ...mergedFields,
      mattermostDisplayNameSynced: synced.displayNameSynced,
      mattermostAvatarSynced: synced.avatarSynced,
    });
  }));
}

function latestModelCredentialTimestamp(
  cred: Awaited<ReturnType<PlatformStateRepositories["users"]["modelCredentials"]["get"]>>,
  links: Awaited<ReturnType<PlatformStateRepositories["users"]["subscriptionLinks"]["list"]>>,
): number | null {
  const timestamps: number[] = links.map((link) => link.updatedAt);
  if (cred?.addedAt) timestamps.push(cred.addedAt);
  if (cred?.lastUsedAt) timestamps.push(cred.lastUsedAt);
  return timestamps.length > 0 ? Math.max(...timestamps) : null;
}

function summarizeModelCredential(
  cred: Awaited<ReturnType<PlatformStateRepositories["users"]["modelCredentials"]["get"]>>,
) {
  if (!cred) {
    return {
      provider: null,
      mode: null,
      activeConnected: false,
      status: null,
      reasonCode: null,
      fingerprint: null,
      baseUrl: null,
      model: null,
    };
  }
  return {
    provider: cred.provider,
    mode: cred.mode,
    activeConnected: cred.active && cred.status === "active",
    status: cred.status,
    reasonCode: cred.reasonCode,
    fingerprint: cred.fingerprint,
    baseUrl: cred.baseUrl,
    model: cred.model,
  };
}

function formatModelCredentialsResponse(
  uid: string,
  cred: Awaited<ReturnType<PlatformStateRepositories["users"]["modelCredentials"]["get"]>>,
  links: Awaited<ReturnType<PlatformStateRepositories["users"]["subscriptionLinks"]["list"]>>,
) {
  const connectedLink = links.find((link) => link.status === "connected") ?? null;
  const primaryLink = connectedLink ?? links[0] ?? null;
  const summary = summarizeModelCredential(cred);
  return {
    uid,
    provider: summary.provider ?? primaryLink?.provider ?? null,
    mode: summary.mode ?? (primaryLink ? "oauth" : null),
    connected: summary.activeConnected || connectedLink !== null,
    status: summary.status,
    reasonCode: summary.reasonCode,
    fingerprint: summary.fingerprint,
    baseUrl: summary.baseUrl,
    model: summary.model,
    subscriptionStatus: primaryLink?.status ?? null,
    subscriptions: links.map((link) => ({
      provider: link.provider,
      modelCredentialProvider: link.modelCredentialProvider,
      status: link.status,
      gatewayId: link.gatewayId,
      reason: link.reason,
      updatedAt: link.updatedAt,
    })),
    updatedAt: latestModelCredentialTimestamp(cred, links),
  };
}

function mountUserLifecycleAndModelRoutes(router: Router, deps: PlatformStateApiDeps): void {
  const { store } = deps;
  const now = deps.now ?? Date.now;

  router.post("/users/:uid/self-deletion", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    if (!hasTransactionSupport(store)) {
      res.status(501).json({ error: "transactions_unsupported" });
      return;
    }
    const productContext = isPlainObject(req.body) && isPlainObject(req.body.productContext)
      ? req.body.productContext
      : {};
    const scheduleDeletion = deps.scheduleUserSelfDeletion ?? defaultScheduleUserSelfDeletion;
    const outcome = await scheduleDeletion({
      store,
      discoverProductContext: async () => productContext,
      deps: {
        suspendAuthUser: deps.suspendAuthUser ?? userDeletionDeps.suspendAuthUser,
        revokeConnectorGrantsForUser:
          deps.revokeConnectorGrantsForUser ?? userDeletionDeps.revokeConnectorGrantsForUser,
      },
      uid,
    });
    if (outcome.kind === "not-found") {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    if (outcome.kind === "conflict") {
      res.status(409).json({ error: "conflict" });
      return;
    }
    if (outcome.kind === "workspace-busy") {
      res.status(409).json({ error: "workspace_busy" });
      return;
    }
    const scheduledAt = now();
    res.json({
      status: "scheduled",
      uid,
      deletionId: outcome.deletionId,
      eraseAfter: outcome.eraseAfter,
      scheduledAt,
      executeAfter: outcome.eraseAfter,
      incompleteStep: outcome.incompleteStep
        ? { name: outcome.incompleteStep.name, message: outcome.incompleteStep.error.message }
        : null,
    });
  }));

  router.post("/users/:uid/activation-lease", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    const body = parseActivationLeaseRequest(req.body);
    if (!body) {
      res.status(400).json({ error: "invalid_activation_lease" });
      return;
    }
    if (!hasTransactionSupport(store)) {
      res.status(501).json({ error: "transactions_unsupported" });
      return;
    }
    // Serialize demand with return completion so neither can overwrite the other's lease.
    const nowMs = now();
    const result = await store.transaction({ label: "users.requestActivationLease" }, tx =>
      requestActivationLease(tx, uid, body, nowMs));
    if ("error" in result) {
      res.status(result.status).json({ error: result.error });
      return;
    }
    res.json({ uid, lease: result.lease });
  }));

  router.post("/users/:uid/runtime-activity", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    const body = isPlainObject(req.body) ? req.body : {};
    if (body.activeAt !== undefined && (typeof body.activeAt !== "number" || !Number.isFinite(body.activeAt))) {
      res.status(400).json({ error: "invalid_active_at" });
      return;
    }
    const activeAt = typeof body.activeAt === "number" ? Math.floor(body.activeAt) : now();
    const user = await store.users.records.get(uid);
    if (!user) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    const lease = user.activationLease;
    if (!lease) {
      res.json({ uid, recorded: false, activeAt, leaseId: null, generation: null, status: null });
      return;
    }
    const currentLast = typeof lease.lastActiveAt === "number" ? lease.lastActiveAt : 0;
    if (activeAt > currentLast) {
      await store.users.records.patchActivationLease(
        uid,
        {
          lastActiveAt: activeAt,
          ...(isNonEmptyString(body.source) ? { lastActivitySource: body.source.trim() } : {}),
        },
        { leaseId: lease.leaseId, generation: lease.generation },
      );
    }
    res.json({
      uid,
      recorded: true,
      activeAt: Math.max(activeAt, currentLast),
      leaseId: lease.leaseId,
      generation: lease.generation,
      status: lease.status,
    });
  }));

  router.get("/users/:uid/model-credentials", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    const [cred, links] = await Promise.all([
      store.users.modelCredentials.get(uid),
      store.users.subscriptionLinks.list(uid),
    ]);
    res.json(formatModelCredentialsResponse(uid, cred, links));
  }));

  router.post("/users/:uid/byot-sync", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    const body = isPlainObject(req.body) ? req.body : {};
    const user = await store.users.records.get(uid);
    if (!user) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    const assignedGatewayId = user.gateway?.gatewayId ?? null;
    if (!assignedGatewayId) {
      res.json({ triggered: false, reason: "no_gateway", uid });
      return;
    }
    if (isNonEmptyString(body.gatewayId) && body.gatewayId.trim() !== assignedGatewayId) {
      res.status(409).json({ error: "gateway_mismatch", gatewayId: assignedGatewayId });
      return;
    }
    if (!isSafeGatewayId(assignedGatewayId)) {
      res.status(400).json({ error: "invalid_gateway_id" });
      return;
    }
    const userData = await buildByotSyncUserData(store, uid, user, body);
    if (body.wait === true) {
      const postSync = deps.postByotSync ?? defaultPostByotSync;
      await postSync({ ownerUid: uid, gatewayId: assignedGatewayId, userData });
      res.json({ triggered: true, synced: true, uid, gatewayId: assignedGatewayId });
      return;
    }
    const triggerSync = deps.triggerByotSync ?? defaultTriggerByotSync;
    triggerSync({ ownerUid: uid, gatewayId: assignedGatewayId, userData });
    res.status(202).json({ triggered: true, uid, gatewayId: assignedGatewayId });
  }));
}

export function mountPlatformUserRoutes(router: Router, deps: PlatformStateApiDeps): void {
  mountCoreUserRoutes(router, deps.store);
  mountAgentIdentityRoutes(router, deps);
  mountUserLifecycleAndModelRoutes(router, deps);
}
