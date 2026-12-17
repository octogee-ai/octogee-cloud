import type { Router } from "express";
import type {
  PlatformStateRepositories,
  Revision,
  WorkspaceMemberRole,
  WorkspaceProjectPatch,
} from "@octogee/core/platform-state";
import { workspaceGiteaOrg, projectRepoName } from "@octogee/core/gitea-naming";
import { projectAgentSecretDocId } from "@octogee/core/mattermost/project-agent";
import { isValidProjectId, isValidUsername } from "@octogee/shared/types/identity";
import { isTalkVoiceId } from "@octogee/shared/types/voice";
import { platformStateUserLoader } from "../../../lib/mattermost-user-identity-provider.js";
import { createProjectForActor as defaultCreateProjectForActor } from "../../../lib/project-create-service.js";
import {
  provisionProjectAgent as defaultProvisionProjectAgent,
  retireProjectAgentForDeletion as defaultRetireProjectAgentForDeletion,
} from "../../../lib/project-agent-service.js";
import {
  deliverProjectAgentOnboarding as defaultDeliverProjectAgentOnboarding,
  parseProjectHandoff,
  queueProjectHandoff as defaultQueueProjectHandoff,
} from "../../../lib/project-agent-onboarding.js";
import {
  retireStoredChannel as defaultRetireStoredChannel,
  setStoredChannelArchived as defaultSetStoredChannelArchived,
} from "../../../lib/channel-lifecycle.js";
import { deleteProjectRepo as defaultDeleteProjectRepo } from "../../projects/provisioning.js";
import {
  deleteProjectPlatformState as defaultDeleteProjectPlatformState,
  prepareProjectPlatformRemoval,
  projectRepoProvider,
} from "../../../lib/project-platform-state.js";
import { removeManagedProjectAccess } from "../../../lib/project-member-access.js";
import { gitHost as defaultGitHost } from "../../../lib/git-host.js";
import {
  mmApi as defaultMmApi,
  mmUploadAvatarBuffer as defaultMmUploadAvatar,
} from "../../../lib/mattermost.js";
import {
  projectStarterFilesProblem,
  type ProjectStarterFile,
} from "../../../lib/project-starter-files.js";
import {
  asyncRoute,
  decodeBase64Payload,
  ERR_NOT_FOUND,
  isClearField,
  isNonEmptyString,
  isNotFoundError,
  isNullableBoolean,
  isNullableNumber,
  isNullableString,
  isPlainObject,
  isSafeUid,
  MAX_AVATAR_BYTES,
  param,
  parseMemberJoinedAt,
  queryString,
  type PlatformStateApiDeps,
} from "./shared.js";

const PROJECT_PATCH_NULLABLE_STRING_FIELDS = [
  "giteaRepoName",
  "provisioningState",
  "provisioningError",
  "pendingVisibility",
  "visibility",
  "status",
  "commercialLifecycleStatus",
  "canvasFile",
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
  "previewSettings",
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

function isNullableRecipe(value: unknown): boolean {
  return value === null || typeof value === "string" || isPlainObject(value);
}

function isNullableInteger(value: unknown): boolean {
  return value === null || (typeof value === "number" && Number.isSafeInteger(value));
}

function parseProjectPatch(body: Record<string, unknown>): WorkspaceProjectPatch {
  const patch: Record<string, unknown> = { updatedAt: { serverNow: true } };
  copyAllowedPatchFields(body, patch, PROJECT_PATCH_NULLABLE_STRING_FIELDS, isNullableString);
  copyAllowedPatchFields(body, patch, PROJECT_PATCH_NULLABLE_BOOL_FIELDS, isNullableBoolean);
  copyAllowedPatchFields(body, patch, ["archivedAt"], isNullableNumber);
  copyAllowedPatchFields(body, patch, ["memberCount"], isNullableInteger);
  if ("ownerUid" in body && isNonEmptyString(body.ownerUid)) {
    patch.ownerUid = body.ownerUid;
  }
  copyAllowedPatchFields(body, patch, PROJECT_PATCH_MAP_FIELDS, isNullableMap);
  copyAllowedPatchFields(body, patch, ["recipe"], isNullableRecipe);
  if ("pendingDeletion" in body) {
    if (typeof body.pendingDeletion === "boolean") {
      patch.pendingDeletion = body.pendingDeletion;
    } else if (body.pendingDeletion === null || isClearField(body.pendingDeletion)) {
      patch.pendingDeletion = { clear: true };
    }
  }
  return patch as WorkspaceProjectPatch;
}

function buildWorkspaceProjectBaseFields(body: Record<string, unknown>) {
  return {
    ownerActive: isNullableBoolean(body.ownerActive) ? body.ownerActive : true,
    giteaRepoName: isNullableString(body.giteaRepoName) ? body.giteaRepoName : null,
    provisioningState: isNullableString(body.provisioningState) ? body.provisioningState : null,
    provisioningError: isNullableString(body.provisioningError) ? body.provisioningError : null,
    pendingVisibility: isNullableString(body.pendingVisibility) ? body.pendingVisibility : null,
    visibility: isNullableString(body.visibility) ? body.visibility : null,
    checkoutEnabled: isNullableBoolean(body.checkoutEnabled) ? body.checkoutEnabled : null,
    status: isNullableString(body.status) ? body.status : null,
    archived: isNullableBoolean(body.archived) ? body.archived : null,
    archivedAt: isNullableNumber(body.archivedAt) ? body.archivedAt : null,
    commercialLifecycleStatus: isNullableString(body.commercialLifecycleStatus)
      ? body.commercialLifecycleStatus
      : null,
  };
}

function buildWorkspaceProjectOptionalFields(body: Record<string, unknown>) {
  return {
    repoSource: isPlainObject(body.repoSource) ? body.repoSource : null,
    agent: isPlainObject(body.agent) ? body.agent : null,
    ...(isNullableString(body.canvasFile) ? { canvasFile: body.canvasFile } : {}),
    ...(isNullableRecipe(body.recipe) ? { recipe: body.recipe as string | Record<string, unknown> | null } : {}),
    ...(isNullableMap(body.previewSettings) ? { previewSettings: body.previewSettings as Record<string, unknown> | null } : {}),
    ...(isNullableInteger(body.memberCount) ? { memberCount: body.memberCount as number | null } : {}),
    ...(typeof body.pendingDeletion === "boolean" ? { pendingDeletion: body.pendingDeletion } : {}),
  };
}

function buildWorkspaceProjectInput(
  workspaceSlug: string,
  body: Record<string, unknown>,
  projectSlug: string,
  ownerUid: string,
) {
  return {
    workspaceSlug,
    projectSlug,
    ownerUid,
    ...buildWorkspaceProjectBaseFields(body),
    ...buildWorkspaceProjectOptionalFields(body),
    updatedAt: { serverNow: true as const },
  };
}

interface ParsedAgentSyncInput {
  readonly actorUid?: string;
  readonly name?: string;
  readonly emoji?: string;
  readonly persona?: string;
  readonly voice?: string;
  readonly avatarPng: Buffer | null;
  readonly provision: boolean;
  readonly deliver: boolean;
  readonly hasIdentityFields: boolean;
}

function parseOptionalSafeUid(raw: unknown): string | undefined | null {
  if (raw === undefined) return undefined;
  return isSafeUid(raw) ? raw : null;
}

function parseOptionalBoundedNonEmpty(raw: unknown, maxLen: number): string | undefined | null {
  if (raw === undefined) return undefined;
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  return trimmed.length > 0 && trimmed.length <= maxLen ? trimmed : null;
}

function parseOptionalPersona(raw: unknown): string | undefined | null {
  if (raw === undefined) return undefined;
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  return trimmed.length <= 2000 ? trimmed : null;
}

function parseOptionalVoice(raw: unknown): string | undefined | null {
  if (raw === undefined) return undefined;
  return isTalkVoiceId(raw) ? raw : null;
}

function parseOptionalAvatar(raw: unknown): Buffer | null | "invalid" {
  if (raw === undefined || raw === null) return null;
  return decodeBase64Payload(raw, MAX_AVATAR_BYTES) ?? "invalid";
}

function parseAgentSyncInput(body: unknown): ParsedAgentSyncInput | null {
  const input = isPlainObject(body) ? body : {};
  const actorUid = parseOptionalSafeUid(input.actorUid);
  const name = parseOptionalBoundedNonEmpty(input.name, 80);
  const emoji = parseOptionalBoundedNonEmpty(input.emoji, 32);
  const persona = parseOptionalPersona(input.persona);
  const voice = parseOptionalVoice(input.voice);
  const avatar = parseOptionalAvatar(input.avatarBase64);
  const hasInvalid = [actorUid, name, emoji, persona, voice].includes(null) || avatar === "invalid";
  if (hasInvalid) return null;

  const hasIdentityFields = [name, emoji, voice, avatar].some(Boolean) || persona !== undefined;
  const deliver = input.deliver === true;
  const provision = input.provision === true || (!hasIdentityFields && !deliver);
  return {
    ...(actorUid ? { actorUid } : {}),
    ...(name ? { name } : {}),
    ...(emoji ? { emoji } : {}),
    ...(persona !== undefined && persona !== null ? { persona } : {}),
    ...(voice ? { voice } : {}),
    avatarPng: avatar as Buffer | null,
    provision,
    deliver,
    hasIdentityFields,
  };
}

async function setProjectArchivedState(
  deps: PlatformStateApiDeps,
  workspaceSlug: string,
  projectSlug: string,
  archived: boolean,
) {
  const { store } = deps;
  const project = await store.workspaces.projects.get(workspaceSlug, projectSlug);
  if (!project) return null;

  const repo = project.giteaRepoName ?? projectRepoName(projectSlug);
  const host = (deps.gitHost ?? defaultGitHost)();
  const repoRef = { owner: workspaceGiteaOrg(workspaceSlug), repo };
  try {
    if (archived) await host.archiveRepo(repoRef);
    else await host.restoreRepo(repoRef);
  } catch (error) {
    if (!isNotFoundError(error)) throw error;
  }

  const setChannelArchived = deps.setStoredChannelArchived ?? defaultSetStoredChannelArchived;
  const channels = await store.workspaces.channels.list({ workspaceSlug, projectSlug });
  for (const channel of channels) {
    if (channel.mattermostChannelId) {
      const channelPath = `workspaces/${workspaceSlug}/projects/${projectSlug}/channels/${channel.channelId}`;
      await setChannelArchived(channelPath, archived);
    }
    await store.workspaces.channels.patch(
      { workspaceSlug, projectSlug },
      channel.channelId,
      { archivedAt: archived ? { serverNow: true } : null },
    );
  }

  await store.workspaces.projects.patch(workspaceSlug, projectSlug, {
    archived,
    archivedAt: archived ? { serverNow: true } : null,
    commercialLifecycleStatus: archived ? "archived" : "active",
    updatedAt: { serverNow: true },
  });
  return store.workspaces.projects.get(workspaceSlug, projectSlug);
}

function mountProjectCrudAndMemberRoutes(router: Router, store: PlatformStateRepositories): void {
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
      res.status(404).json({ error: ERR_NOT_FOUND });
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
      res.status(404).json({ error: ERR_NOT_FOUND });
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

  router.get("/workspaces/:slug/projects/:pid/members", asyncRoute(async (req, res) => {
    const items = await store.workspaces.projectMembers.list(param(req, "slug"), param(req, "pid"));
    res.json({ items });
  }));

  router.get("/workspaces/:slug/projects/:pid/members/:uid", asyncRoute(async (req, res) => {
    const member = await store.workspaces.projectMembers.get(
      param(req, "slug"),
      param(req, "pid"),
      param(req, "uid"),
    );
    if (!member) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(member);
  }));

  router.put("/workspaces/:slug/projects/:pid/members/:uid", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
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
    await store.workspaces.projectMembers.put({ workspaceSlug, projectSlug, uid, role, joinedAt });
    const member = await store.workspaces.projectMembers.get(workspaceSlug, projectSlug, uid);
    res.json(member);
  }));

  router.delete("/workspaces/:slug/projects/:pid/members/:uid", asyncRoute(async (req, res) => {
    const wid = param(req, "slug");
    const pid = param(req, "pid");
    const uid = param(req, "uid");
    const project = await store.workspaces.projects.get(wid, pid);
    if (!project || await removeManagedProjectAccess({ wid, pid, uid: project.ownerUid, project }, uid, store) === "untracked") {
      await store.workspaces.projectMembers.delete(wid, pid, uid);
    }
    res.status(204).end();
  }));

  router.patch("/workspaces/:slug/channels/:channelId", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const channelId = param(req, "channelId");
    if (!isPlainObject(req.body) || !("purpose" in req.body)) {
      res.status(400).json({ error: "invalid_channel_patch" });
      return;
    }
    const purpose = req.body.purpose;
    const bodyProjectSlug = req.body.projectSlug;
    if (
      (!isNullableString(purpose) && !isClearField(purpose)) ||
      (bodyProjectSlug !== undefined && !isNullableString(bodyProjectSlug))
    ) {
      res.status(400).json({ error: "invalid_channel_patch" });
      return;
    }
    const projectSlug = queryString(req, "projectSlug")
      ?? (isNonEmptyString(bodyProjectSlug) ? bodyProjectSlug.trim() : null);
    const scope = { workspaceSlug, projectSlug };
    await store.workspaces.channels.patch(scope, channelId, { purpose });
    const updated = await store.workspaces.channels.get(scope, channelId);
    if (!updated) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(updated);
  }));
}

function resolveProvisionProjectSlug(body: Record<string, unknown>): string {
  if (isNonEmptyString(body.slug)) return body.slug.trim();
  if (isNonEmptyString(body.projectSlug)) return body.projectSlug.trim();
  return "";
}

function resolveProvisionTagline(body: Record<string, unknown>): string | undefined {
  if (isNonEmptyString(body.tagline)) return body.tagline;
  if (typeof body.description === "string") return body.description;
  return undefined;
}

function buildProvisionPayload(body: Record<string, unknown>) {
  const tagline = resolveProvisionTagline(body);
  return {
    slug: resolveProvisionProjectSlug(body),
    name: typeof body.name === "string" ? body.name : "",
    ...(tagline !== undefined ? { tagline } : {}),
    ...(typeof body.agentName === "string" ? { agentName: body.agentName } : {}),
    ...(typeof body.category === "string" ? { category: body.category } : {}),
    ...(typeof body.projectType === "string" ? { projectType: body.projectType } : {}),
    ...(typeof body.status === "string" ? { status: body.status } : {}),
    ...(typeof body.visibility === "string" ? { visibility: body.visibility } : {}),
    ...(body.recipe !== undefined ? { recipe: body.recipe as never } : {}),
    ...(body.repoSource !== undefined ? { repoSource: body.repoSource as never } : {}),
    ...(typeof body.starter === "string" ? { starter: body.starter } : {}),
  };
}

function mountProjectLifecycleRoutes(router: Router, deps: PlatformStateApiDeps): void {
  const { store } = deps;

  router.post("/workspaces/:slug/projects/provision", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    if (!isValidUsername(workspaceSlug)) {
      res.status(400).json({ error: "invalid_workspace_slug" });
      return;
    }
    if (!isPlainObject(req.body) || !isSafeUid(req.body.actorUid)) {
      res.status(400).json({ error: "invalid_provision_input" });
      return;
    }
    let starterFiles: ProjectStarterFile[] | undefined;
    if (req.body.starterFiles !== undefined) {
      const problem = projectStarterFilesProblem(req.body.starterFiles);
      if (problem) {
        res.status(400).json({ error: problem });
        return;
      }
      starterFiles = req.body.starterFiles as ProjectStarterFile[];
    }

    const userData = await platformStateUserLoader(store)(req.body.actorUid);
    if (!userData) {
      res.status(404).json({ error: "actor_not_found" });
      return;
    }

    const createProject = deps.createProjectForActor ?? defaultCreateProjectForActor;
    const result = await createProject(
      {
        uid: req.body.actorUid,
        userData,
        workspaceId: workspaceSlug,
        repoSourceAccess: req.body.repoSourceAccess === "enabled" ? "enabled" : "disabled",
        source: req.body.source === "agent" ? "agent" : "ui",
        ...(starterFiles ? { starterFiles } : {}),
      },
      buildProvisionPayload(req.body),
    );
    res.status(result.status).json(result.body);
  }));

  router.delete("/workspaces/:slug/projects/:pid", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: "invalid_project_ref" });
      return;
    }
    const project = await store.workspaces.projects.get(workspaceSlug, projectSlug);
    if (!project) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }

    const retireAgent = deps.retireProjectAgentForDeletion ?? defaultRetireProjectAgentForDeletion;
    const retireChannel = deps.retireStoredChannel ?? defaultRetireStoredChannel;
    const deleteRepo = deps.deleteProjectRepo ?? defaultDeleteProjectRepo;
    const deletePlatformState = deps.deleteProjectPlatformState ?? defaultDeleteProjectPlatformState;

    await prepareProjectPlatformRemoval(workspaceSlug, projectSlug, store);
    await retireAgent(project.ownerUid, workspaceSlug, projectSlug);

    const channels = await store.workspaces.channels.list({ workspaceSlug, projectSlug });
    for (const channel of channels) {
      if (!channel.mattermostChannelId) continue;
      const channelPath = `workspaces/${workspaceSlug}/projects/${projectSlug}/channels/${channel.channelId}`;
      try {
        await retireChannel(channelPath);
      } catch (error) {
        if (!isNotFoundError(error)) throw error;
      }
    }

    try {
      await deleteRepo({ workspaceId: workspaceSlug, slug: projectSlug });
    } catch (error) {
      if (!isNotFoundError(error)) throw error;
    }

    await deletePlatformState(workspaceSlug, projectSlug, {
      ownerUid: project.ownerUid,
      repoProvider: projectRepoProvider(project),
    });
    res.status(204).end();
  }));

  router.post("/workspaces/:slug/projects/:pid/archive", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: "invalid_project_ref" });
      return;
    }
    const updated = await setProjectArchivedState(deps, workspaceSlug, projectSlug, true);
    if (!updated) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(updated);
  }));

  router.post("/workspaces/:slug/projects/:pid/restore", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: "invalid_project_ref" });
      return;
    }
    const updated = await setProjectArchivedState(deps, workspaceSlug, projectSlug, false);
    if (!updated) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(updated);
  }));
}

function mergeProjectAgentIdentity(
  currentAgent: Record<string, unknown>,
  parsed: ParsedAgentSyncInput,
): Record<string, unknown> | undefined {
  const existing = isPlainObject(currentAgent.identity) ? currentAgent.identity : null;
  const hasIdentityText = Boolean(parsed.name || parsed.emoji || parsed.persona !== undefined);
  if (!existing && !hasIdentityText) return undefined;
  const next: Record<string, unknown> = existing ? { ...existing } : {};
  if (parsed.name) next.name = parsed.name;
  if (parsed.emoji) next.emoji = parsed.emoji;
  if (parsed.persona !== undefined) next.persona = parsed.persona;
  if (typeof next.emoji !== "string") next.emoji = "";
  if (typeof next.persona !== "string") next.persona = "";
  return next;
}

async function syncProjectAgentIdentity(input: {
  store: PlatformStateRepositories;
  workspaceSlug: string;
  projectSlug: string;
  ownerUid: string;
  currentAgent: Record<string, unknown>;
  parsed: ParsedAgentSyncInput;
  callMmApi: typeof defaultMmApi;
  uploadAvatar: typeof defaultMmUploadAvatar;
}): Promise<void> {
  const { store, workspaceSlug, projectSlug, ownerUid, currentAgent, parsed, callMmApi, uploadAvatar } = input;
  const nextIdentity = mergeProjectAgentIdentity(currentAgent, parsed);
  await store.workspaces.projects.patch(workspaceSlug, projectSlug, {
    agent: {
      ...currentAgent,
      ...(nextIdentity ? { identity: nextIdentity } : {}),
      ...(parsed.voice ? { voice: parsed.voice } : {}),
      updatedAt: { serverNow: true },
    },
    updatedAt: { serverNow: true },
  });

  const secret = await store.secrets.get(ownerUid, projectAgentSecretDocId(projectSlug));
  const mmUserId = secret?.kind === "project-agent-mattermost" ? secret.mattermostUserId : null;
  if (!mmUserId) return;
  if (parsed.name) {
    await callMmApi(`/bots/${encodeURIComponent(mmUserId)}`, "PUT", { display_name: parsed.name });
  }
  if (parsed.avatarPng) {
    await uploadAvatar(mmUserId, parsed.avatarPng);
  }
}

async function runProjectAgentSync(
  deps: PlatformStateApiDeps,
  workspaceSlug: string,
  projectSlug: string,
  project: { ownerUid: string; agent: Record<string, unknown> | null },
  parsed: ParsedAgentSyncInput,
) {
  const ownerUid = parsed.actorUid ?? project.ownerUid;
  if (parsed.hasIdentityFields) {
    await syncProjectAgentIdentity({
      store: deps.store,
      workspaceSlug,
      projectSlug,
      ownerUid,
      currentAgent: isPlainObject(project.agent) ? project.agent : {},
      parsed,
      callMmApi: deps.mmApi ?? defaultMmApi,
      uploadAvatar: deps.mmUploadAvatarBuffer ?? defaultMmUploadAvatar,
    });
  }

  let provisionResult: { status: number; body: Record<string, unknown> } | undefined;
  if (parsed.provision) {
    const provisionAgent = deps.provisionProjectAgent ?? defaultProvisionProjectAgent;
    provisionResult = await provisionAgent({ uid: ownerUid, workspaceId: workspaceSlug }, projectSlug);
    if (provisionResult.status >= 400) {
      return { status: provisionResult.status, body: provisionResult.body };
    }
  }
  if (parsed.deliver) {
    const deliverOnboarding = deps.deliverProjectAgentOnboarding ?? defaultDeliverProjectAgentOnboarding;
    await deliverOnboarding(ownerUid, workspaceSlug, projectSlug);
  }

  return {
    status: 200,
    body: {
      ok: true,
      workspaceSlug,
      projectSlug,
      identityUpdated: parsed.hasIdentityFields,
      provisioned: Boolean(provisionResult),
      delivered: parsed.deliver,
      ...(provisionResult ? { provision: provisionResult.body } : {}),
    },
  };
}

function mountProjectAgentRoutes(router: Router, deps: PlatformStateApiDeps): void {
  const { store } = deps;

  router.post("/workspaces/:slug/projects/:pid/agent/sync", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: "invalid_project_ref" });
      return;
    }
    const parsed = parseAgentSyncInput(req.body);
    if (!parsed) {
      res.status(400).json({ error: "invalid_agent_sync_input" });
      return;
    }
    const project = await store.workspaces.projects.get(workspaceSlug, projectSlug);
    if (!project) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }

    const result = await runProjectAgentSync(deps, workspaceSlug, projectSlug, project, parsed);
    res.status(result.status).json(result.body);
  }));

  router.post("/workspaces/:slug/projects/:pid/agent/handoff", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: "invalid_project_ref" });
      return;
    }
    const handoff = parseProjectHandoff(req.body);
    if (!handoff) {
      res.status(400).json({ error: "invalid_handoff_input" });
      return;
    }
    const project = await store.workspaces.projects.get(workspaceSlug, projectSlug);
    if (!project) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    const actorUid = isPlainObject(req.body) && isSafeUid(req.body.actorUid)
      ? req.body.actorUid
      : project.ownerUid;

    const queueHandoff = deps.queueProjectHandoff ?? defaultQueueProjectHandoff;
    await queueHandoff(actorUid, workspaceSlug, projectSlug, handoff);
    const deliver = isPlainObject(req.body) && req.body.deliver === true;
    if (deliver) {
      const deliverOnboarding = deps.deliverProjectAgentOnboarding ?? defaultDeliverProjectAgentOnboarding;
      await deliverOnboarding(actorUid, workspaceSlug, projectSlug);
    }
    res.json({
      ok: true,
      workspaceSlug,
      projectSlug,
      delivered: deliver,
      handoff,
    });
  }));
}

export function mountPlatformProjectRoutes(router: Router, deps: PlatformStateApiDeps): void {
  mountProjectLifecycleRoutes(router, deps);
  mountProjectAgentRoutes(router, deps);
  mountProjectCrudAndMemberRoutes(router, deps.store);
}
