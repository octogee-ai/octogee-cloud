import { randomUUID } from "node:crypto";
import { giteaApi } from "@octogee/core/git-host/gitea-client";
import { giteaUsername, workspaceGiteaOrg } from "@octogee/core/gitea-naming";
import { platformStateStore } from "@octogee/core/identity/platform-state-store";
import { AlreadyExistsError, type PlatformStateRepositories, type ProjectMembershipGrant, type WorkspaceProject, type WorkspaceRecord } from "@octogee/core/platform-state";
import { projectGeneralChannelName } from "@octogee/shared/types/identity";
import { mmApi } from "./mattermost.js";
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
      const { projectMembershipGrants: grants, projectMembers } = tx.workspaces;
      const member = await projectMembers.get(...args);
      const existing = await grants.get(...args, "update");
      if (existing) return sameTarget(existing, target) ? { id: existing.id } : "changed";
      if (member) return "already-member";
      const signal = AbortSignal.timeout(15_000);
      if (!await activeChatAccount(actor, signal)) return "chat-unavailable";
      if (!await channelBound(target, signal, true)) return "not-ready";
      const [repoId, chat, git] = await Promise.all([
        boundRepoId(target, signal),
        ifNotFound(mmRequest(chatMemberPath(target), signal), null),
        collaboratorExists(target, signal),
      ]);
      if (!repoId) return "not-ready";
      const grant = {
        ...target,
        repoId,
        id: randomUUID(),
        manageChat: chat === null,
        manageGit: !git,
      };
      await grants.create(grant);
      return { id: grant.id };
    });
  } catch (error) {
    if (!(error instanceof AlreadyExistsError) || error.record.aggregate !== "project-membership-grant") throw error;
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

async function ensureChatAccess(grant: ProjectMembershipGrant, signal: AbortSignal): Promise<void> {
  const teamId = encodeURIComponent(grant.teamId);
  const userId = encodeURIComponent(grant.chatUserId);
  const member = await ifNotFound(mmRequest(`/teams/${teamId}/members/${userId}`, signal), null);
  if (member === null) {
    await acceptAlreadyMember(mmRequest(`/teams/${teamId}/members`, signal, "POST", {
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
    const { projectMembershipGrants, projects, projectMembers } = tx.workspaces;
    const args = [ctx.wid, ctx.pid, actor.uid] as const;
    const target = await membershipTarget(tx, ctx, actor, selfJoin);
    if (typeof target === "string") return target;
    const member = await projectMembers.get(...args);
    const grant = await projectMembershipGrants.get(...args, "update");
    if (grant?.id !== prepared.id) return "changed";
    if (!sameTarget(grant, target)) return "changed";
    const signal = AbortSignal.timeout(15_000);
    if (!await activeChatAccount(actor, signal)) return "chat-unavailable";
    if (!await channelBound(grant, signal, true) || await boundRepoId(grant, signal) !== grant.repoId) return "not-ready";
    await ensureChatAccess(grant, signal);
    if (!await collaboratorExists(grant, signal)) {
      if (!grant.manageGit) throw new Error("Independent Gitea grant changed");
      await gitRequest(grant, collaboratorPath(grant), signal, "PUT", { permission: "read" });
    }
    if (member) return "already-member";
    await projectMembers.put({
      workspaceSlug: ctx.wid, projectSlug: ctx.pid, uid: actor.uid, role: "member", joinedAt: { serverNow: true },
    });
    await projects.patch(ctx.wid, ctx.pid, { updatedAt: { serverNow: true } });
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
      await ifNotFound(gitRequest(grant, path, signal, "DELETE"), null);
      return;
    case "write":
    case "admin":
    case "owner":
      return;
    default:
      throw new Error("Gitea did not confirm collaborator permission before removal");
  }
}

async function revokeManagedChat(grant: ProjectMembershipGrant, signal: AbortSignal): Promise<void> {
  if (!grant.manageChat) return;
  if (await channelBound(grant, signal, false)) {
    await ifNotFound(mmRequest(chatMemberPath(grant), signal, "DELETE"), null);
    return;
  }
  const channel = await ifNotFound(mmRequest(channelPath(grant), signal), null);
  if (channel !== null) throw new Error("Project Mattermost binding changed before removal");
}

export async function removeManagedProjectAccess(ctx: ProjectCtx, uid: string): Promise<"removed" | "not-member" | "untracked"> {
  const args = [ctx.wid, ctx.pid, uid] as const;
  const result = await platformStateStore.transaction({ label: "project.membership.revoke", maxAttempts: 1 }, async (tx) => {
    const { projectMembershipGrants, projects, projectMembers } = tx.workspaces;
    const project = await projects.get(ctx.wid, ctx.pid);
    const member = await projectMembers.get(...args);
    const grant = await projectMembershipGrants.get(...args, "update");
    if (!grant) return member ? "untracked" : "not-member";
    if (project?.ownerUid !== ctx.project.ownerUid || (ctx.uid !== uid && ctx.uid !== project.ownerUid)) {
      throw new Error("Project owner changed before membership removal");
    }
    const signal = AbortSignal.timeout(15_000);
    await revokeManagedGit(grant, signal);
    await revokeManagedChat(grant, signal);
    await projectMembers.delete(...args);
    await projectMembershipGrants.delete(...args);
    await projects.patch(ctx.wid, ctx.pid, { updatedAt: { serverNow: true } });
    return "removed";
  });
  if (result !== "untracked") await syncProjectMemberCount(ctx.wid, ctx.pid);
  return result;
}
