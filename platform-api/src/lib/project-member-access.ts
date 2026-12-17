import { randomUUID } from "node:crypto";
import { giteaApi } from "@octogee/core/git-host/gitea-client";
import { giteaUsername, workspaceGiteaOrg } from "@octogee/core/gitea-naming";
import { platformStateStore } from "@octogee/core/identity/platform-state-store";
import { AlreadyExistsError, type PlatformStateRepositories, type PlatformStateStore, type ProjectMembershipGrant, type ProjectMembershipTeam, type WorkspaceProject, type WorkspaceRecord } from "@octogee/core/platform-state";
import { projectGeneralChannelName } from "@octogee/shared/types/identity";
import { mmApi } from "./mattermost.js";
import { retiredChannelName } from "./mattermost-channel-name.js";
import { syncProjectMemberCount } from "./project-platform-state.js";
import {
  managedProjectChannel,
  managedProjectRepo,
  managedWorkspaceOrg,
  managedWorkspaceTeam,
  projectLifecycleUnavailable,
} from "./project-host-bindings.js";
import type { ProjectCtx } from "./withProject.js";

interface Actor {
  uid: string;
  slug: string;
  chatUserId: string;
}

type MembershipResult = "added" | "already-member" | "not-ready" | "not-joinable" | "chat-unavailable" | "changed";
type GrantTarget = Omit<ProjectMembershipGrant, "id" | "repoId" | "manageChat" | "manageGit">;

function hasStatus(error: unknown, status: number): boolean {
  return error instanceof Error &&
    (("status" in error && error.status === status) || error.message === `Gitea API ${status}`);
}

async function ifNotFound<T>(request: Promise<T>, fallback: T): Promise<T> {
  try {
    return await request;
  } catch (error) {
    if (!hasStatus(error, 404)) throw error;
    return fallback;
  }
}

async function mmRequest(path: string, signal: AbortSignal, method = "GET", body?: unknown) {
  return mmApi(path, method, body, undefined, signal);
}

async function gitRequest(target: GrantTarget, path: string, signal: AbortSignal, method = "GET", body?: unknown) {
  const repo = encodeURIComponent(target.repo);
  return giteaApi(workspaceGiteaOrg(target.workspaceSlug), path ? `${repo}/${path}` : repo, method, body, signal);
}

function channelPath(target: GrantTarget): string {
  return `/channels/${encodeURIComponent(target.channelId)}`;
}

function collaboratorPath(target: GrantTarget): string {
  return `collaborators/${encodeURIComponent(target.gitUsername)}`;
}

function chatMemberPath(target: GrantTarget): string {
  return `${channelPath(target)}/members/${encodeURIComponent(target.chatUserId)}`;
}

function asRecord(value: unknown): Record<string, unknown> {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {};
}

async function channelBound(target: GrantTarget, signal: AbortSignal, activeOnly: boolean): Promise<boolean> {
  const channel = asRecord(await ifNotFound(mmRequest(channelPath(target), signal), null));
  return channel.id === target.channelId && channel.team_id === target.teamId &&
    channel.name === projectGeneralChannelName(target.workspaceSlug, target.projectSlug) &&
    channel.type === "P" && (!activeOnly || channel.delete_at === 0);
}

function teamMemberPath(target: Pick<GrantTarget, "teamId" | "chatUserId">): string {
  return `/teams/${encodeURIComponent(target.teamId)}/members/${encodeURIComponent(target.chatUserId)}`;
}

async function readTeamMember(target: Pick<GrantTarget, "teamId" | "chatUserId">, signal: AbortSignal) {
  const response = await ifNotFound(mmRequest(teamMemberPath(target), signal), null);
  if (response === null) return null;
  const member = asRecord(response);
  if (member.team_id !== target.teamId || member.user_id !== target.chatUserId ||
      typeof member.delete_at !== "number" || typeof member.roles !== "string") {
    throw new Error("Mattermost returned an invalid team membership");
  }
  return member.delete_at === 0 ? { roles: member.roles } : null;
}

async function activeChatAccount(actor: Actor, signal: AbortSignal): Promise<boolean> {
  const user = asRecord(await ifNotFound(mmRequest(`/users/${encodeURIComponent(actor.chatUserId)}`, signal), null));
  return user.id === actor.chatUserId && user.delete_at === 0 && user.is_bot !== true;
}

function membershipOwnerMatches(ctx: ProjectCtx, selfJoin: boolean, project: WorkspaceProject, workspace: WorkspaceRecord | null): boolean {
  return workspace?.ownerUid === project.ownerUid && project.ownerUid === ctx.project.ownerUid &&
    (selfJoin || project.ownerUid === ctx.uid);
}

async function membershipTarget(state: PlatformStateRepositories, ctx: ProjectCtx, actor: Actor, selfJoin: boolean) {
  const { records, projects, channels } = state.workspaces;
  const [workspace, project, channel] = await Promise.all([
    records.get(ctx.wid),
    projects.get(ctx.wid, ctx.pid),
    channels.get({ workspaceSlug: ctx.wid, projectSlug: ctx.pid }, "general"),
  ]);
  if (selfJoin && (!project?.visibility || project.visibility === "private")) return "not-joinable";
  if (!project || !membershipOwnerMatches(ctx, selfJoin, project, workspace)) return "not-ready";
  if (project.provisioningState !== "active" || projectLifecycleUnavailable(project)) return "not-ready";

  const teamId = managedWorkspaceTeam(workspace);
  const channelId = managedProjectChannel(channel);
  const repo = managedProjectRepo(project);
  if (!teamId || !channelId || !repo || managedWorkspaceOrg(workspace) !== workspaceGiteaOrg(ctx.wid)) {
    return "not-ready";
  }
  return {
    workspaceSlug: ctx.wid,
    projectSlug: ctx.pid,
    uid: actor.uid,
    chatUserId: actor.chatUserId,
    teamId,
    channelId,
    repo,
    gitUsername: giteaUsername(actor.slug),
  } satisfies GrantTarget;
}

function sameTarget(stored: GrantTarget, target: GrantTarget): boolean {
  return stored.chatUserId === target.chatUserId && stored.teamId === target.teamId &&
    stored.channelId === target.channelId && stored.repo === target.repo && stored.gitUsername === target.gitUsername;
}

async function boundRepoId(target: GrantTarget, signal: AbortSignal): Promise<string | null> {
  const repo = asRecord(await ifNotFound(gitRequest(target, "", signal), null));
  const org = workspaceGiteaOrg(target.workspaceSlug);
  return repo.full_name === `${org}/${target.repo}` && Number.isSafeInteger(repo.id) ? String(repo.id) : null;
}

async function collaboratorExists(target: GrantTarget, signal: AbortSignal): Promise<boolean> {
  try {
    await gitRequest(target, collaboratorPath(target), signal);
    return true;
  } catch (error) {
    if (!hasStatus(error, 404)) throw error;
    return false;
  }
}

async function prepareGrant(ctx: ProjectCtx, actor: Actor, selfJoin: boolean) {
  const args = [ctx.wid, ctx.pid, actor.uid] as const;
  try {
    return await platformStateStore.transaction({ label: "project.membership.prepare" }, async (tx) => {
      const target = await membershipTarget(tx, ctx, actor, selfJoin);
      if (typeof target === "string") return target;
      const { projectMembershipGrants: grants, projectMembershipTeams: teams, projectMembers } = tx.workspaces;
      const member = await projectMembers.get(...args);
      const existing = await grants.get(...args);
      if (existing) return sameTarget(existing, target) ? { id: existing.id } : "changed";
      if (member) return "already-member";
      const signal = AbortSignal.timeout(15_000);
      if (!await activeChatAccount(actor, signal)) return "chat-unavailable";
      if (!await channelBound(target, signal, true)) return "not-ready";
      const teamKey = [target.teamId, target.chatUserId] as const;
      const team = await teams.get(...teamKey);
      const [repoId, chat, git, teamMember] = await Promise.all([
        boundRepoId(target, signal),
        ifNotFound(mmRequest(chatMemberPath(target), signal), null),
        collaboratorExists(target, signal),
        team ? null : readTeamMember(target, signal),
      ]);
      if (!repoId) return "not-ready";
      if (team) {
        if (!await teams.get(...teamKey, "update")) return "changed";
      } else {
        await teams.create({ teamId: target.teamId, chatUserId: target.chatUserId, manageTeam: teamMember === null });
      }
      const grant = {
        ...target,
        repoId,
        id: randomUUID(),
        manageChat: chat === null,
        manageGit: !git,
      };
      await grants.create(grant);
      await tx.workspaces.projects.patch(ctx.wid, ctx.pid, { updatedAt: { serverNow: true } });
      return { id: grant.id };
    });
  } catch (error) {
    if (!(error instanceof AlreadyExistsError) ||
        !["project-membership-grant", "project-membership-team"].includes(error.record.aggregate)) throw error;
    return "changed";
  }
}

async function acceptAlreadyMember(request: Promise<unknown>): Promise<void> {
  try {
    await request;
  } catch (error) {
    if (!hasStatus(error, 409) && !(error instanceof Error && error.message.includes("user_already_in_channel"))) throw error;
  }
}

async function ensureChatAccess(grant: ProjectMembershipGrant, team: ProjectMembershipTeam, signal: AbortSignal): Promise<void> {
  if (!await readTeamMember(grant, signal)) {
    if (!team.manageTeam) throw new Error("Independent Mattermost team membership changed");
    await acceptAlreadyMember(mmRequest(`/teams/${encodeURIComponent(grant.teamId)}/members`, signal, "POST", {
      team_id: grant.teamId,
      user_id: grant.chatUserId,
    }));
  }
  const chat = await ifNotFound(mmRequest(chatMemberPath(grant), signal), null);
  if (chat === null) {
    if (!grant.manageChat) throw new Error("Independent Mattermost grant changed");
    await acceptAlreadyMember(mmRequest(`${channelPath(grant)}/members`, signal, "POST", { user_id: grant.chatUserId }));
  }
}

export async function addProjectAccess(ctx: ProjectCtx, actor: Actor, selfJoin = false): Promise<MembershipResult> {
  const prepared = await prepareGrant(ctx, actor, selfJoin);
  if (typeof prepared === "string") {
    if (prepared === "already-member") await syncProjectMemberCount(ctx.wid, ctx.pid);
    return prepared;
  }
  const result = await platformStateStore.transaction({ label: "project.membership.apply", maxAttempts: 1 }, async (tx) => {
    const { projectMembershipGrants, projectMembershipTeams, projects, projectMembers } = tx.workspaces;
    const args = [ctx.wid, ctx.pid, actor.uid] as const;
    const target = await membershipTarget(tx, ctx, actor, selfJoin);
    if (typeof target === "string") return target;
    const member = await projectMembers.get(...args);
    const team = await projectMembershipTeams.get(target.teamId, target.chatUserId, "update");
    const grant = await projectMembershipGrants.get(...args, "update");
    if (!team || grant?.id !== prepared.id || !sameTarget(grant, target)) return "changed";
    const signal = AbortSignal.timeout(15_000);
    if (!await activeChatAccount(actor, signal)) return "chat-unavailable";
    if (!await channelBound(grant, signal, true) || await boundRepoId(grant, signal) !== grant.repoId) return "not-ready";
    await projects.patch(ctx.wid, ctx.pid, { updatedAt: { serverNow: true } });
    await ensureChatAccess(grant, team, signal);
    if (!await collaboratorExists(grant, signal)) {
      if (!grant.manageGit) throw new Error("Independent Gitea grant changed");
      await gitRequest(grant, collaboratorPath(grant), signal, "PUT", { permission: "write" });
    }
    if (member) return "already-member";
    await projectMembers.put({
      workspaceSlug: ctx.wid, projectSlug: ctx.pid, uid: actor.uid, role: "member", joinedAt: { serverNow: true },
    });
    return "added";
  });
  if (result === "added" || result === "already-member") await syncProjectMemberCount(ctx.wid, ctx.pid);
  return result;
}

async function revokeManagedGit(grant: ProjectMembershipGrant, signal: AbortSignal): Promise<void> {
  if (!grant.manageGit || await boundRepoId(grant, signal) !== grant.repoId || !await collaboratorExists(grant, signal)) return;
  const path = collaboratorPath(grant);
  const data = asRecord(await ifNotFound(gitRequest(grant, `${path}/permission`, signal), null));
  switch (data.permission) {
    case "read":
    case "write":
      await ifNotFound(gitRequest(grant, path, signal, "DELETE"), null);
      return;
    case "admin":
    case "owner":
      return;
    default:
      throw new Error("Gitea did not confirm collaborator permission before removal");
  }
}

function isRetiredProjectChannel(channel: Record<string, unknown>, grant: ProjectMembershipGrant): boolean {
  if (channel.id !== grant.channelId || channel.team_id !== grant.teamId || channel.type !== "P" ||
      typeof channel.delete_at !== "number" || channel.delete_at <= 0 || typeof channel.name !== "string") return false;
  const suffix = /-x([0-9a-z]+)$/u.exec(channel.name);
  const retiredAt = suffix ? Number.parseInt(suffix[1], 36) * 1000 : NaN;
  return Number.isSafeInteger(retiredAt) &&
    channel.name === retiredChannelName(projectGeneralChannelName(grant.workspaceSlug, grant.projectSlug), retiredAt);
}

async function revokeManagedChat(grant: ProjectMembershipGrant, signal: AbortSignal, projectDeleting: boolean): Promise<void> {
  if (!grant.manageChat) return;
  if (!await channelBound(grant, signal, false)) {
    const channel = await ifNotFound(mmRequest(channelPath(grant), signal), null);
    if (channel === null) return;
    if (!projectDeleting || !isRetiredProjectChannel(asRecord(channel), grant)) {
      throw new Error("Project Mattermost binding changed before removal");
    }
  }
  await ifNotFound(mmRequest(chatMemberPath(grant), signal, "DELETE"), null);
}

async function hasIndependentPlatformTeamAccess(state: PlatformStateRepositories, grant: ProjectMembershipGrant): Promise<boolean> {
  const { members, projectMembers, records } = state.workspaces;
  const workspaceMembers = await members.listForUid(grant.uid);
  const projects = await projectMembers.listForUid(grant.uid);
  const workspaces = new Set([
    ...workspaceMembers.filter((member) => member.canonicalState === null || member.canonicalState === "active")
      .map((member) => member.workspaceSlug),
    ...projects.filter((member) =>
      member.workspaceSlug !== grant.workspaceSlug || member.projectSlug !== grant.projectSlug,
    ).map((member) => member.workspaceSlug),
  ]);
  for (const slug of workspaces) {
    if (managedWorkspaceTeam(await records.get(slug)) === grant.teamId) return true;
  }
  return false;
}

function isIndependentTeamChannel(value: unknown, grant: ProjectMembershipGrant): boolean {
  const channel = asRecord(value);
  if (typeof channel.id !== "string" || typeof channel.team_id !== "string" ||
      typeof channel.delete_at !== "number" || typeof channel.type !== "string") {
    throw new Error("Mattermost returned an invalid team channel");
  }
  if (channel.team_id !== grant.teamId || channel.type !== "P") return false;
  if (grant.manageChat && channel.id === grant.channelId) {
    throw new Error("Mattermost still reports the revoked project channel membership");
  }
  if (typeof channel.creator_id !== "string" || !channel.creator_id) {
    throw new Error("Mattermost did not identify the private channel's creator");
  }
  return channel.creator_id !== grant.chatUserId;
}

async function revokeManagedTeam(grant: ProjectMembershipGrant, signal: AbortSignal): Promise<void> {
  const membership = await readTeamMember(grant, signal);
  if (!membership) return;
  if (!membership.roles.trim()) throw new Error("Mattermost did not confirm the user's team role");
  if (membership.roles.trim().split(/\s+/u).some((role) => role !== "team_user" && role !== "team_guest")) return;
  const path = `/users/${encodeURIComponent(grant.chatUserId)}/teams/${encodeURIComponent(grant.teamId)}/channels?include_deleted=true`;
  const channels = await mmRequest(path, signal);
  if (!Array.isArray(channels)) throw new Error("Mattermost could not confirm the user's team channels");
  if (channels.some((channel) => isIndependentTeamChannel(channel, grant))) return;
  await ifNotFound(mmRequest(teamMemberPath(grant), signal, "DELETE"), null);
  if (await readTeamMember(grant, signal)) throw new Error("Mattermost still reports the revoked team membership");
}

type RemovalActor = Pick<ProjectCtx, "wid" | "pid" | "uid"> & { project: Pick<WorkspaceProject, "ownerUid"> };
type MembershipStore = PlatformStateRepositories & Partial<Pick<PlatformStateStore, "transaction">>;

export async function removeManagedProjectAccess(
  ctx: RemovalActor,
  uid: string,
  explicitState?: MembershipStore,
): Promise<"removed" | "not-member" | "untracked"> {
  const state = explicitState ?? platformStateStore;
  const args = [ctx.wid, ctx.pid, uid] as const;
  if (!state.transaction) {
    if (await state.workspaces.projectMembershipGrants.get(...args)) {
      throw new Error("Tracked project access removal requires a platform state transaction");
    }
    return "untracked";
  }
  const result = await state.transaction({ label: "project.membership.revoke", maxAttempts: 1 }, async (tx) => {
    const { projectMembershipGrants, projectMembershipTeams, projects, projectMembers } = tx.workspaces;
    const project = await projects.get(ctx.wid, ctx.pid);
    const member = await projectMembers.get(...args);
    const grant = await projectMembershipGrants.get(...args);
    if (!grant) return member ? "untracked" : "not-member";
    if (project?.ownerUid !== ctx.project.ownerUid || (ctx.uid !== uid && ctx.uid !== project.ownerUid)) {
      throw new Error("Project owner changed before membership removal");
    }
    const teamKey = [grant.teamId, grant.chatUserId] as const;
    const grantRefs = await projectMembershipGrants.listForTeam(...teamKey);
    const lastGrant = !grantRefs.some((ref) => ref.id !== grant.id);
    const independent = lastGrant && await hasIndependentPlatformTeamAccess(tx, grant);
    const team = await projectMembershipTeams.get(...teamKey, "update");
    const claimed = await projectMembershipGrants.get(...args, "update");
    if (!team || claimed?.id !== grant.id) throw new Error("Project membership changed before removal");

    const signal = AbortSignal.timeout(15_000);
    await revokeManagedGit(grant, signal);
    await revokeManagedChat(grant, signal, project.pendingDeletion === true);
    if (lastGrant) {
      if (team.manageTeam && !independent) await revokeManagedTeam(grant, signal);
      await projectMembershipTeams.delete(...teamKey);
    }
    await projectMembers.delete(...args);
    await projectMembershipGrants.delete(...args);
    await projects.patch(ctx.wid, ctx.pid, { updatedAt: { serverNow: true } });
    return "removed";
  });
  if (result === "removed" || (result === "not-member" && explicitState === undefined)) {
    await syncProjectMemberCount(ctx.wid, ctx.pid, state);
  }
  return result;
}
