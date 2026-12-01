import type { ChannelInstallation } from "./channel-identities.js";
import type { ClearField, OpaqueMap, RecordPatch, Revision, Stored, TimeInput } from "./store.js";
export interface WorkspaceRecord {
    readonly slug: string;
    readonly id: string;
    readonly ownerUid: string;
    readonly ownerActive: boolean | null;
    readonly channelProvider?: string;
    readonly channelInstallation?: string;
    readonly mattermostTeamId: string | null;
    readonly gitHost?: string;
    readonly giteaOrgName: string | null;
    readonly giteaRepoName: string | null;
    readonly createdAt: number | null;
    readonly updatedAt: number | null;
}
export type WorkspaceInput = Omit<WorkspaceRecord, "createdAt" | "updatedAt"> & {
    readonly createdAt: TimeInput | null;
    readonly updatedAt: TimeInput | null;
};
export type WorkspacePatch = RecordPatch<Omit<WorkspaceRecord, "updatedAt" | "channelProvider" | "channelInstallation" | "gitHost">, "slug" | "id"> & {
    readonly updatedAt?: TimeInput;
};
export interface WorkspaceRecordsRepository {
    get(slug: string): Promise<Stored<WorkspaceRecord> | null>;
    listByOwner(ownerUid: string): Promise<readonly Stored<WorkspaceRecord>[]>;
    findByMattermostTeamId(mattermostTeamId: string): Promise<Stored<WorkspaceRecord> | null>;
    findByChannelTeamId(installation: ChannelInstallation, teamId: string): Promise<Stored<WorkspaceRecord> | null>;
    put(record: WorkspaceInput): Promise<void>;
    patch(slug: string, patch: WorkspacePatch, fence?: {
        readonly revision?: Revision;
    }): Promise<void>;
    delete(slug: string): Promise<void>;
}
export type WorkspaceMemberRole = "owner" | "member";
export interface WorkspaceMember {
    readonly workspaceSlug: string;
    readonly uid: string;
    readonly role: WorkspaceMemberRole;
    readonly joinedAt: number | null;
    readonly mattermostUserId: string | null;
    readonly mattermostChannelId: string | null;
    readonly canonicalSource: string | null;
    readonly canonicalState: string | null;
}
type WorkspaceMemberCanonicalFields = "mattermostChannelId" | "canonicalSource" | "canonicalState";
export type WorkspaceMemberInput = Omit<WorkspaceMember, "joinedAt" | WorkspaceMemberCanonicalFields> & Partial<Pick<WorkspaceMember, WorkspaceMemberCanonicalFields>> & {
    readonly joinedAt: TimeInput | null;
};
export interface WorkspaceMembersRepository {
    get(workspaceSlug: string, uid: string): Promise<Stored<WorkspaceMember> | null>;
    list(workspaceSlug: string): Promise<readonly Stored<WorkspaceMember>[]>;
    listForUid(uid: string): Promise<readonly Stored<WorkspaceMember>[]>;
    put(member: WorkspaceMemberInput): Promise<void>;
    delete(workspaceSlug: string, uid: string): Promise<void>;
}
export interface WorkspaceProjectMember {
    readonly workspaceSlug: string;
    readonly projectSlug: string;
    readonly uid: string;
    readonly role: WorkspaceMemberRole;
    readonly joinedAt: number | null;
}
export type WorkspaceProjectMemberInput = Omit<WorkspaceProjectMember, "joinedAt"> & {
    readonly joinedAt: TimeInput | null;
};
export interface WorkspaceProjectMembersRepository {
    get(workspaceSlug: string, projectSlug: string, uid: string): Promise<Stored<WorkspaceProjectMember> | null>;
    list(workspaceSlug: string, projectSlug: string): Promise<readonly Stored<WorkspaceProjectMember>[]>;
    listForUid(uid: string): Promise<readonly Stored<WorkspaceProjectMember>[]>;
    put(member: WorkspaceProjectMemberInput): Promise<void>;
    delete(workspaceSlug: string, projectSlug: string, uid: string): Promise<void>;
}
export interface ProjectMembershipGrant {
    readonly workspaceSlug: string;
    readonly projectSlug: string;
    readonly uid: string;
    readonly id: string;
    readonly chatUserId: string;
    readonly teamId: string;
    readonly channelId: string;
    readonly repo: string;
    readonly repoId: string;
    readonly gitUsername: string;
    readonly manageChat: boolean;
    readonly manageGit: boolean;
}
export interface ProjectMembershipGrantsRepository {
    get(workspaceSlug: string, projectSlug: string, uid: string, lock?: "update"): Promise<Stored<ProjectMembershipGrant> | null>;
    listForTeam(teamId: string, chatUserId: string): Promise<readonly Stored<ProjectMembershipGrant>[]>;
    listForProject(workspaceSlug: string, projectSlug: string): Promise<readonly Stored<ProjectMembershipGrant>[]>;
    create(grant: ProjectMembershipGrant): Promise<void>;
    delete(workspaceSlug: string, projectSlug: string, uid: string): Promise<void>;
}
export interface ProjectMembershipTeam {
    readonly teamId: string;
    readonly chatUserId: string;
    readonly manageTeam: boolean;
}
export interface ProjectMembershipTeamsRepository {
    get(teamId: string, chatUserId: string, lock?: "update"): Promise<Stored<ProjectMembershipTeam> | null>;
    create(team: ProjectMembershipTeam): Promise<void>;
    delete(teamId: string, chatUserId: string): Promise<void>;
}
export interface WorkspaceProject {
    readonly workspaceSlug: string;
    readonly projectSlug: string;
    readonly name?: string | null;
    readonly tagline?: string | null;
    readonly ownerUid: string;
    readonly ownerActive: boolean | null;
    readonly gitHost?: string;
    readonly giteaRepoName: string | null;
    readonly giteaRepoId?: number;
    readonly provisioningState: string | null;
    readonly provisioningError: string | null;
    readonly provisioningCleanup?: OpaqueMap | null;
    readonly pendingVisibility: string | null;
    readonly visibility: string | null;
    readonly checkoutEnabled: boolean | null;
    readonly status: string | null;
    readonly archived: boolean | null;
    readonly archivedAt: number | null;
    readonly commercialLifecycleStatus: string | null;
    readonly repoSource: OpaqueMap | null;
    readonly agent: OpaqueMap | null;
    readonly canvasFile?: string | null;
    readonly recipe?: string | Record<string, unknown> | null;
    readonly previewSettings?: OpaqueMap | null;
    readonly memberCount?: number | null;
    readonly pendingDeletion?: boolean;
    readonly updatedAt: number | null;
}
export type WorkspaceProjectInput = Omit<WorkspaceProject, "archivedAt" | "updatedAt"> & {
    readonly archivedAt: TimeInput | null;
    readonly updatedAt: TimeInput | null;
};
export type WorkspaceProjectPatch = RecordPatch<Omit<WorkspaceProject, "archivedAt" | "updatedAt" | "gitHost">, "workspaceSlug" | "projectSlug"> & {
    readonly archivedAt?: TimeInput | ClearField | null;
    readonly updatedAt?: TimeInput;
};
export interface WorkspaceProjectsRepository {
    get(workspaceSlug: string, projectSlug: string): Promise<Stored<WorkspaceProject> | null>;
    list(workspaceSlug: string): Promise<readonly Stored<WorkspaceProject>[]>;
    listByOwner(ownerUid: string, workspaceSlug?: string): Promise<readonly Stored<WorkspaceProject>[]>;
    listAll(): Promise<readonly Stored<WorkspaceProject>[]>;
    put(project: WorkspaceProjectInput): Promise<void>;
    patch(workspaceSlug: string, projectSlug: string, patch: WorkspaceProjectPatch, fence?: {
        readonly revision?: Revision;
    }): Promise<void>;
    delete(workspaceSlug: string, projectSlug: string): Promise<void>;
}
export interface WorkspaceChannelScope {
    readonly workspaceSlug: string;
    readonly projectSlug: string | null;
}
export interface WorkspaceChannel {
    readonly scope: WorkspaceChannelScope;
    readonly channelId: string;
    readonly kind: string | null;
    readonly channelProvider?: string;
    readonly channelInstallation?: string;
    readonly mattermostChannelId: string | null;
    readonly purpose?: string | null;
    readonly archivedAt: number | null;
    readonly createdBy: string | null;
    readonly createdAt: number | null;
}
export type WorkspaceChannelPatch = RecordPatch<Omit<WorkspaceChannel, "archivedAt" | "channelProvider" | "channelInstallation">, "scope" | "channelId" | "createdAt"> & {
    readonly archivedAt?: TimeInput | ClearField | null;
};
export interface WorkspaceChannelsRepository {
    get(scope: WorkspaceChannelScope, channelId: string): Promise<Stored<WorkspaceChannel> | null>;
    list(scope: WorkspaceChannelScope): Promise<readonly Stored<WorkspaceChannel>[]>;
    findByMattermostChannelId(mattermostChannelId: string): Promise<Stored<WorkspaceChannel> | null>;
    findByHostChannelId(installation: ChannelInstallation, channelId: string): Promise<Stored<WorkspaceChannel> | null>;
    put(channel: Omit<WorkspaceChannel, "createdAt"> & {
        readonly createdAt: TimeInput | null;
    }): Promise<void>;
    patch(scope: WorkspaceChannelScope, channelId: string, patch: WorkspaceChannelPatch): Promise<void>;
    delete(scope: WorkspaceChannelScope, channelId: string): Promise<void>;
}
export interface UserAgentIdentity {
    readonly uid: string;
    readonly mattermostUserId: string | null;
    readonly createdAt: number | null;
    readonly updatedAt: number | null;
}
export interface UserAgentIdentitiesRepository {
    get(uid: string): Promise<Stored<UserAgentIdentity> | null>;
    listAll(): Promise<readonly Stored<UserAgentIdentity>[]>;
    put(identity: Omit<UserAgentIdentity, "createdAt" | "updatedAt"> & {
        readonly at: TimeInput;
    }): Promise<void>;
    delete(uid: string): Promise<void>;
}
export interface ActivityReceiptKey {
    readonly scope: WorkspaceChannelScope;
    readonly channelId: string;
    readonly receiptId: string;
}
export interface ActivityReceipt extends ActivityReceiptKey {
    readonly receipt: OpaqueMap;
}
export interface ActivityReceiptsRepository {
    get(key: ActivityReceiptKey): Promise<Stored<ActivityReceipt> | null>;
    put(receipt: ActivityReceipt): Promise<void>;
}
export interface WorkspaceRepositories {
    readonly records: WorkspaceRecordsRepository;
    readonly members: WorkspaceMembersRepository;
    readonly projects: WorkspaceProjectsRepository;
    readonly projectMembers: WorkspaceProjectMembersRepository;
    readonly projectMembershipGrants: ProjectMembershipGrantsRepository;
    readonly projectMembershipTeams: ProjectMembershipTeamsRepository;
    readonly channels: WorkspaceChannelsRepository;
    readonly agentIdentities: UserAgentIdentitiesRepository;
    readonly activityReceipts: ActivityReceiptsRepository;
}
export {};
