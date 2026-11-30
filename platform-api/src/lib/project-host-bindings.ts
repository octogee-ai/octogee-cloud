import type { WorkspaceChannel, WorkspaceProject, WorkspaceRecord } from "@octogee/core/platform-state";

type ChatBinding = Pick<WorkspaceRecord, "channelProvider" | "channelInstallation">;
type GitBinding = Pick<WorkspaceRecord, "gitHost">;

function usesManagedChat(binding: ChatBinding): boolean {
  return (binding.channelProvider ?? "managed") === "managed" &&
    (binding.channelInstallation ?? "default") === "default";
}

export function managedWorkspaceTeam(workspace: WorkspaceRecord | null): string | null {
  return workspace && usesManagedChat(workspace) ? workspace.mattermostTeamId : null;
}

export function managedProjectChannel(channel: WorkspaceChannel | null): string | null {
  return channel?.archivedAt === null && usesManagedChat(channel) ? channel.mattermostChannelId : null;
}

function usesManagedGit(binding: GitBinding): boolean {
  return (binding.gitHost ?? "managed") === "managed";
}

export function managedWorkspaceOrg(workspace: WorkspaceRecord | null): string | null {
  return workspace && usesManagedGit(workspace) ? workspace.giteaOrgName : null;
}

export function managedProjectRepo(project: WorkspaceProject): string | null {
  return usesManagedGit(project) ? project.giteaRepoName : null;
}

export function projectLifecycleUnavailable(project: WorkspaceProject): boolean {
  return project.ownerActive === false || !!project.pendingDeletion || !!project.archived ||
    project.archivedAt !== null || project.commercialLifecycleStatus === "archived";
}
