import type { SizingTier } from "../types/sizing.js";

export interface ClearField {
  readonly clear: true;
}

export type Clearable<T> = T | ClearField;

export type TimeInput = number | { readonly serverNow: true };

export type UserRole = "user" | "admin";

export const LEASE_STATUSES = [
  "requested", "provisioning", "activating", "active", "returning", "parked", "failed",
] as const;

export type UserActivationLeaseStatus = (typeof LEASE_STATUSES)[number];

export interface UserActivationLease {
  readonly leaseId: string;
  readonly generation: number;
  readonly status: UserActivationLeaseStatus;
  readonly targetGatewayId?: string | null;
  readonly sourceGatewayId?: string;
  readonly sourceAssignmentEpoch?: number;
  readonly lastActiveAt?: number | null;
  readonly [field: string]: unknown;
}

export interface UserProvisioning {
  readonly status?: string;
  readonly startedAt?: number;
  readonly gitRepoUrl?: string;
  readonly gitCreatedAt?: number;
}

export interface IsolatedGatewayMirror {
  readonly gatewayId: string;
  readonly gatewayAssignedAt?: number;
  readonly gatewayProfile?: string;
  readonly controlUiEnabled?: boolean;
}

export interface UserOpenClawState {
  readonly status?: string;
  readonly version?: string;
  readonly agentId?: string;
  readonly customerDir?: string;
  readonly provisionedAt?: number;
  readonly mounted?: boolean;
  readonly managedBy?: "cowboy" | "operator";
  readonly greeting?: Record<string, unknown>;
  readonly toolchain?: Record<string, unknown>;
}

export interface UserAgentRoster {
  readonly agentIds: readonly string[];
  readonly activatedAgents: readonly string[];
}

export interface PlatformUserRecord {
  readonly uid: string;
  readonly slug: string | null;
  readonly mattermostUserId: string | null;
  readonly admitted: boolean;
  readonly persona: Record<string, unknown> | null;
  readonly workspaceId: string | null;
  readonly role: UserRole | null;
  readonly createdAt: number | null;
  readonly updatedAt: number;
  readonly provisioning: UserProvisioning;
  readonly gateway: IsolatedGatewayMirror | null;
  readonly openclaw: UserOpenClawState;
  readonly agents: UserAgentRoster;
  readonly accountLifecycle: Record<string, unknown> | null;
  readonly activationLease: UserActivationLease | null;
  readonly fences: Record<string, unknown>;
  readonly home: Record<string, unknown>;
  readonly displayName?: string | null;
  readonly avatarObjectPath?: string | null;
  readonly scheduleCheckpoint?: Record<string, unknown>;
  readonly workspaceCheckpoint?: Record<string, unknown>;
  readonly revision?: string;
}

export interface UserAccountUpsertInput {
  readonly name: string;
  readonly email: string;
  readonly slug?: string | null;
  readonly role?: UserRole | null;
  readonly displayName?: Clearable<string | null>;
  readonly avatarObjectPath?: Clearable<string | null>;
  readonly metadata?: Record<string, unknown>;
}

export interface UserAccountRecord {
  readonly uid: string;
  readonly name: string;
  readonly email: string;
  readonly createdAt: number;
  readonly displayName?: string | null;
  readonly avatarObjectPath?: string | null;
}

export interface PatchUserAccountInput {
  readonly displayName?: Clearable<string | null>;
  readonly avatarObjectPath?: Clearable<string | null>;
}

export interface UserAccountAppearanceRecord {
  readonly uid: string;
  readonly name?: string;
  readonly email?: string;
  readonly createdAt?: number;
  readonly displayName: string | null;
  readonly avatarObjectPath: string | null;
}

export interface ActivationLeaseRequestInput {
  readonly status?: UserActivationLeaseStatus;
  readonly leaseId?: string;
  readonly generation?: number;
  readonly lastActiveAt?: number | null;
  readonly expectedLeaseId?: string | null;
  readonly expectedGeneration?: number | null;
  readonly expectedStatuses?: readonly UserActivationLeaseStatus[];
  readonly reason?: string;
  readonly sizingKey?: string;
  readonly sizingTier?: SizingTier;
  readonly targetGatewayId?: string | null;
  readonly sourceGatewayId?: string;
  readonly sourceAssignmentEpoch?: number;
  readonly metadata?: Record<string, unknown>;
}

export interface ActivationLeaseResponse {
  readonly uid: string;
  readonly lease: UserActivationLease;
}

export interface RecordRuntimeActivityInput {
  readonly activeAt?: number;
  readonly source?: string;
}

export interface RecordRuntimeActivityResponse {
  readonly uid: string;
  readonly recorded: boolean;
  readonly activeAt: number;
  readonly leaseId: string | null;
  readonly generation: number | null;
  readonly status: UserActivationLeaseStatus | null;
}

export interface UserSubscriptionLinkSummary {
  readonly provider: string;
  readonly modelCredentialProvider: string;
  readonly status: string;
  readonly gatewayId: string | null;
  readonly reason: string | null;
  readonly updatedAt: number;
}

export interface UserModelCredentialsRecord {
  readonly uid: string;
  readonly provider: string | null;
  readonly mode: string | null;
  readonly connected: boolean;
  readonly status: string | null;
  readonly reasonCode: string | null;
  readonly fingerprint: string | null;
  readonly baseUrl: string | null;
  readonly model: string | null;
  readonly subscriptionStatus: string | null;
  readonly subscriptions: readonly UserSubscriptionLinkSummary[];
  readonly updatedAt: number | null;
}

export interface TriggerByotSyncInput {
  readonly gatewayId?: string;
  readonly wait?: boolean;
  readonly byotActive?: boolean;
  readonly planInputs?: Record<string, unknown>;
  readonly resolvedPolicy?: Record<string, unknown>;
  readonly systemConfig?: Record<string, unknown>;
}

export interface TriggerByotSyncResponse {
  readonly triggered: boolean;
  readonly synced?: boolean;
  readonly reason?: string;
  readonly uid: string;
  readonly gatewayId?: string;
}

export interface ScheduleSelfDeletionInput {
  readonly productContext?: Record<string, unknown>;
  readonly reason?: string;
  readonly gracePeriodSeconds?: number;
  readonly requestedAt?: number;
}

export interface ScheduleSelfDeletionResponse {
  readonly status?: "scheduled";
  readonly uid: string;
  readonly deletionId: string;
  readonly eraseAfter?: number;
  readonly scheduledAt: number;
  readonly executeAfter: number;
  readonly incompleteStep?: {
    readonly name: string;
    readonly message: string;
  } | null;
}

export type IntegrationStatus = "connected" | "disconnected" | "error" | "pending";

export type ConnectorCaptureMethod = "oauth-web" | "device" | "pat" | "fields" | "local-pairing";

export interface ConnectorIntegrationRecord {
  readonly uid: string;
  readonly connectorId: string;
  readonly status: string;
  readonly accountLabel: string | null;
  readonly scopes: readonly string[];
  readonly captureMethod: string | null;
  readonly error: string | null;
  readonly detail: Record<string, unknown>;
  readonly connectedAt: number | null;
  readonly verifiedAt: number | null;
  readonly updatedAt: number;
}

export interface PutConnectorInput {
  readonly status: IntegrationStatus;
  readonly accountLabel?: string | null;
  readonly scopes?: readonly string[];
  readonly captureMethod?: ConnectorCaptureMethod | null;
  readonly error?: string | null;
  readonly detail?: Record<string, unknown>;
  readonly connectedAt?: TimeInput | null;
  readonly verifiedAt?: TimeInput | null;
}

export interface FreshConnectorTokenResponse {
  readonly accessToken: string;
  readonly expiresAt: number | null;
  readonly scopes: readonly string[];
}

export type ConnectFlowKind = "oauth-web" | "device" | "local-pairing";

export type ConnectFlowOutcome = "connected" | "cancelled" | "failed";

export interface ConnectFlowRecord {
  readonly flowId: string;
  readonly uid: string;
  readonly connectorId: string;
  readonly kind: ConnectFlowKind;
  readonly requestedScopes: readonly string[];
  readonly codeVerifier: string | null;
  readonly encryptedDeviceCode: string | null;
  readonly createdAt: number;
  readonly expireAt: number;
  readonly consumedAt: number | null;
  readonly outcome: ConnectFlowOutcome | null;
}

export interface CreateConnectFlowInput {
  readonly flowId?: string;
  readonly connectorId: string;
  readonly kind: ConnectFlowKind;
  readonly requestedScopes?: readonly string[];
  readonly codeVerifier?: string | null;
  readonly encryptedDeviceCode?: string | null;
  readonly createdAt?: number;
  readonly expireAt: number;
}

export interface PatchConnectFlowInput {
  readonly consumedAt?: number | null;
  readonly outcome?: ConnectFlowOutcome | null;
}

export type WorkspaceInclude = "channels" | "members" | "projects" | "agentIdentity";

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

export interface WorkspaceRecordWithIncludes extends WorkspaceRecord {
  readonly channels?: readonly WorkspaceChannel[];
  readonly members?: readonly WorkspaceMember[];
  readonly projects?: readonly WorkspaceProject[];
  readonly agentIdentity?: UserAgentIdentityRecord | null;
}

export interface ReserveWorkspaceInput {
  readonly slug: string;
  readonly id?: string;
  readonly ownerUid: string;
  readonly ownerActive?: boolean | null;
  readonly mattermostTeamId?: string | null;
  readonly giteaOrgName?: string | null;
  readonly giteaRepoName?: string | null;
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

export interface PutWorkspaceMemberInput {
  readonly role: WorkspaceMemberRole;
  readonly joinedAt?: number | null;
  readonly mattermostUserId?: string | null;
  readonly mattermostChannelId?: string | null;
  readonly canonicalSource?: string | null;
  readonly canonicalState?: string | null;
}

export type ProjectRecipeValue = string | Record<string, unknown>;

export interface WorkspaceProject {
  readonly workspaceSlug: string;
  readonly projectSlug: string;
  readonly ownerUid: string;
  readonly ownerActive: boolean | null;
  readonly gitHost?: string;
  readonly giteaRepoName: string | null;
  readonly provisioningState: string | null;
  readonly provisioningError: string | null;
  readonly provisioningCleanup?: Record<string, unknown> | null;
  readonly pendingVisibility: string | null;
  readonly visibility: string | null;
  readonly checkoutEnabled: boolean | null;
  readonly status: string | null;
  readonly archived: boolean | null;
  readonly archivedAt: number | null;
  readonly commercialLifecycleStatus: string | null;
  readonly repoSource: Record<string, unknown> | null;
  readonly agent: Record<string, unknown> | null;
  readonly canvasFile?: string | null;
  readonly recipe?: ProjectRecipeValue | null;
  readonly previewSettings?: Record<string, unknown> | null;
  readonly memberCount?: number | null;
  readonly pendingDeletion?: boolean;
  readonly updatedAt: number | null;
  readonly revision?: string;
}

export interface CreateProjectInput {
  readonly projectSlug: string;
  readonly ownerUid: string;
  readonly ownerActive?: boolean | null;
  readonly giteaRepoName?: string | null;
  readonly provisioningState?: string | null;
  readonly provisioningError?: string | null;
  readonly pendingVisibility?: string | null;
  readonly visibility?: string | null;
  readonly checkoutEnabled?: boolean | null;
  readonly status?: string | null;
  readonly archived?: boolean | null;
  readonly archivedAt?: number | null;
  readonly commercialLifecycleStatus?: string | null;
  readonly repoSource?: Record<string, unknown> | null;
  readonly agent?: Record<string, unknown> | null;
  readonly canvasFile?: string | null;
  readonly recipe?: ProjectRecipeValue | null;
  readonly previewSettings?: Record<string, unknown> | null;
  readonly memberCount?: number | null;
  readonly pendingDeletion?: boolean;
}

export interface PatchProjectInput {
  readonly ownerUid?: string;
  readonly ownerActive?: Clearable<boolean | null>;
  readonly giteaRepoName?: Clearable<string | null>;
  readonly provisioningState?: Clearable<string | null>;
  readonly provisioningError?: Clearable<string | null>;
  readonly provisioningCleanup?: Clearable<Record<string, unknown> | null>;
  readonly pendingVisibility?: Clearable<string | null>;
  readonly visibility?: Clearable<string | null>;
  readonly checkoutEnabled?: Clearable<boolean | null>;
  readonly status?: Clearable<string | null>;
  readonly archived?: Clearable<boolean | null>;
  readonly archivedAt?: Clearable<number | null>;
  readonly commercialLifecycleStatus?: Clearable<string | null>;
  readonly repoSource?: Clearable<Record<string, unknown> | null>;
  readonly agent?: Clearable<Record<string, unknown> | null>;
  readonly canvasFile?: Clearable<string | null>;
  readonly recipe?: Clearable<ProjectRecipeValue | null>;
  readonly previewSettings?: Clearable<Record<string, unknown> | null>;
  readonly memberCount?: Clearable<number | null>;
  readonly pendingDeletion?: Clearable<boolean | null>;
  readonly expectedRevision?: string;
}

export interface WorkspaceProjectMember {
  readonly workspaceSlug: string;
  readonly projectSlug: string;
  readonly uid: string;
  readonly role: WorkspaceMemberRole;
  readonly joinedAt: number | null;
}

export interface PutProjectMemberInput {
  readonly role: WorkspaceMemberRole;
  readonly joinedAt?: number | null;
}

export interface ProjectStarterFile {
  readonly path: string;
  readonly content: string;
  readonly encoding?: "base64";
}

export interface ProvisionProjectInput {
  readonly actorUid: string;
  readonly slug?: string;
  readonly projectSlug?: string;
  readonly name: string;
  readonly tagline?: string;
  readonly description?: string;
  readonly agentName?: string;
  readonly category?: string;
  readonly projectType?: string;
  readonly status?: string;
  readonly visibility?: string;
  readonly recipe?: ProjectRecipeValue;
  readonly repoSource?: Record<string, unknown>;
  readonly repoSourceAccess?: "enabled" | "disabled";
  readonly source?: "ui" | "agent";
  readonly starter?: string;
  readonly starterFiles?: readonly ProjectStarterFile[];
}

export interface ProvisionProjectResponse {
  readonly [field: string]: unknown;
}

export interface SyncProjectAgentInput {
  readonly actorUid?: string;
  readonly name?: string;
  readonly emoji?: string;
  readonly persona?: string;
  readonly voice?: string;
  readonly avatarBase64?: string | null;
  readonly provision?: boolean;
  readonly deliver?: boolean;
}

export interface SyncProjectAgentResponse {
  readonly ok: true;
  readonly workspaceSlug: string;
  readonly projectSlug: string;
  readonly identityUpdated: boolean;
  readonly provisioned: boolean;
  readonly delivered: boolean;
  readonly provision?: Record<string, unknown>;
}

export interface HandoffProjectAgentInput {
  readonly actorUid?: string;
  readonly name: string;
  readonly emoji: string;
  readonly persona: string;
  readonly message: string;
  readonly deliver?: boolean;
}

export interface HandoffProjectAgentResponse {
  readonly ok: true;
  readonly workspaceSlug: string;
  readonly projectSlug: string;
  readonly delivered: boolean;
  readonly handoff: {
    readonly name: string;
    readonly emoji: string;
    readonly persona: string;
    readonly message: string;
  };
}

export interface ProjectDirectoryEntry {
  readonly name: string;
  readonly path: string;
  readonly type: string;
  readonly size: number;
  readonly sha: string | null;
}

export interface ProjectDirectoryListing {
  readonly kind: "dir";
  readonly path: string;
  readonly entries: readonly ProjectDirectoryEntry[];
}

export interface ProjectFileContent {
  readonly kind: "file";
  readonly path: string;
  readonly name: string;
  readonly sha: string | null;
  readonly size: number;
  readonly encoding: string;
  readonly contentBase64: string;
  readonly content?: string;
}

export type ProjectFileResponse = ProjectDirectoryListing | ProjectFileContent;

export interface WriteProjectFileInput {
  readonly path: string;
  readonly content: string;
  readonly message: string;
  readonly sha?: string;
  readonly branch?: string;
  readonly actorUid?: string;
}

export interface WriteProjectFileResponse {
  readonly ok: true;
  readonly path: string;
  readonly sha: string | null;
}

export interface ListProjectCommitsOptions {
  readonly sha?: string;
  readonly limit?: number;
}

export interface ProjectCommit {
  readonly sha: string;
  readonly treeSha?: string | null;
  readonly message: string;
  readonly committedAt: string | null;
  readonly authorName: string | null;
  readonly parents?: readonly string[];
}

export type ProjectIssueColumn = "backlog" | "todo" | "doing" | "review" | "done";

export type ProjectIssueState = "open" | "closed";

export interface ProjectIssue {
  readonly number: number;
  readonly title: string;
  readonly body: string;
  readonly state: ProjectIssueState;
  readonly labels: readonly string[];
  readonly assignees: readonly string[];
  readonly author: string;
  readonly createdAt: string;
  readonly closedAt: string | null;
  readonly updatedAt: string;
  readonly url: string;
}

export interface ProjectLabel {
  readonly name: string;
  readonly color: string;
}

export interface ProjectIssueComment {
  readonly id: number;
  readonly body: string;
  readonly author: string;
  readonly createdAt: string;
}

export interface ProjectIssuesListResponse {
  readonly issues: readonly ProjectIssue[];
  readonly labels: readonly ProjectLabel[];
}

export interface ProjectIssueDetail {
  readonly issue: ProjectIssue;
  readonly comments: readonly ProjectIssueComment[];
}

export interface CreateProjectIssueInput {
  readonly title: string;
  readonly body?: string;
  readonly status?: ProjectIssueColumn;
  readonly labels?: readonly string[];
  readonly actorUid?: string;
}

export interface UpdateProjectIssueInput {
  readonly title?: string;
  readonly body?: string;
  readonly labels?: readonly string[];
  readonly status?: ProjectIssueColumn;
  readonly actorUid?: string;
}

export interface AddProjectIssueCommentInput {
  readonly body: string;
  readonly actorUid?: string;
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

export interface PatchWorkspaceChannelInput {
  readonly purpose: Clearable<string | null>;
  readonly projectSlug?: string | null;
}

export interface AuthorizeConversationInput {
  readonly uid: string;
  readonly channelId: string;
  readonly workspaceSlug?: string;
  readonly includeDefaultAgentConversation?: boolean;
  readonly requireActiveLedger?: boolean;
}

export interface ConversationAuthorization {
  readonly authorized: true;
  readonly ownerUid: string;
  readonly workspaceSlug: string;
  readonly projectId: string | null;
  readonly agentId: string;
  readonly agentMmUserId: string;
  readonly callerMmUserId: string;
  readonly channelId: string;
  readonly channelType: string;
  readonly peerKind: "group" | "direct" | "channel";
}

export interface AgentIdentityRecord {
  readonly agentId: string;
  readonly uid: string;
  readonly workspaceSlug: string;
  readonly projectSlug: string | null;
  readonly mattermostUserId: string | null;
  readonly username: string | null;
  readonly displayName: string | null;
  readonly createdAt?: number | null;
  readonly updatedAt?: number | null;
}

export interface UserAgentIdentityRecord {
  readonly uid: string;
  readonly mattermostUserId: string | null;
  readonly name?: string | null;
  readonly persona?: string | null;
  readonly emoji?: string | null;
  readonly look?: Record<string, unknown> | null;
  readonly createdAt?: number | null;
  readonly updatedAt?: number | null;
  readonly [field: string]: unknown;
}

export interface PutUserAgentIdentityInput {
  readonly name?: string | null;
  readonly persona?: string | null;
  readonly emoji?: string | null;
  readonly look?: Record<string, unknown> | null;
  readonly mattermostUserId?: string | null;
  readonly avatarBase64?: string | null;
  readonly syncMattermost?: boolean;
}

export interface PutUserAgentIdentityResponse extends UserAgentIdentityRecord {
  readonly mattermostDisplayNameSynced: boolean;
  readonly mattermostAvatarSynced: boolean;
}

export interface MattermostChannelMemberResult {
  readonly ok: true;
  readonly channelId: string;
  readonly mmUserId: string;
  readonly member?: Record<string, unknown>;
  readonly alreadyMember?: boolean;
}

export interface MattermostTeamMemberResult {
  readonly ok: true;
  readonly teamId: string;
  readonly mmUserId: string;
  readonly member?: Record<string, unknown>;
  readonly alreadyMember?: boolean;
}

export interface MattermostChannelPost {
  readonly id?: string;
  readonly user_id: string;
  readonly create_at: number;
  readonly delete_at: number;
  readonly type: string;
}

export interface MattermostChannelPostsResponse {
  readonly order: readonly string[];
  readonly posts: Readonly<Record<string, MattermostChannelPost>>;
}

export type MattermostPostSender =
  | { readonly as?: "admin" }
  | { readonly as: "coach"; readonly uid: string }
  | { readonly as: "project-agent"; readonly uid: string; readonly projectSlug: string };

export type CreateMattermostPostInput = MattermostPostSender & {
  readonly channelId: string;
  readonly message: string;
  readonly rootId?: string;
  readonly pendingPostId?: string;
  readonly props?: Record<string, unknown>;
};

export interface UploadMattermostAvatarResult {
  readonly ok: true;
  readonly mmUserId: string;
}

export type MattermostLookupInput =
  | { readonly kind: "channel"; readonly channelId: string }
  | { readonly kind: "channel-by-name"; readonly teamId: string; readonly channelName: string }
  | { readonly kind: "user"; readonly userId: string }
  | { readonly kind: "user-by-username"; readonly username: string }
  | { readonly kind: "users-by-ids"; readonly userIds: readonly string[] }
  | { readonly kind: "users-by-usernames"; readonly usernames: readonly string[] };

export interface MattermostLookupResult {
  readonly channel?: Record<string, unknown>;
  readonly user?: Record<string, unknown>;
  readonly users?: readonly Record<string, unknown>[];
}

export type GiteaCollaboratorPermission = "read" | "write" | "admin";

export interface ProjectRepositoryAccess {
  ownerUid: string;
  accountId: number;
  accountLogin: string;
  repositoryId: number;
  repoOwner: string;
  repoName: string;
  canWrite: boolean;
}

export interface GiteaCollaboratorResult {
  readonly ok: true;
  readonly org: string;
  readonly repo: string;
  readonly username: string;
  readonly permission: GiteaCollaboratorPermission;
}

export interface RepositoryWebhookResult {
  readonly ok: true;
  readonly org: string;
  readonly repo: string;
  readonly repositoryId: number;
}

export interface GatewayRecord {
  readonly gatewayId: string;
  readonly gatewayClass?: string;
  readonly desiredStatus?: string;
  readonly ownerUid?: string | null;
  readonly sizingKey?: string | null;
  readonly serviceAccountName?: string | null;
  readonly latestRelease?: number;
  readonly updatedAt?: number;
  readonly root?: Record<string, unknown> | null;
  readonly fleetRegistry?: Record<string, unknown> | null;
  readonly assignment?: Record<string, unknown> | null;
  readonly [field: string]: unknown;
}

export type UserSecretRecord =
  | {
      readonly kind: "builder-mattermost" | "coach-mattermost" | "project-agent-mattermost";
      readonly secretId: string;
      readonly projectId: string | null;
      readonly personalToken: string;
      readonly mattermostUserId: string | null;
      readonly createdAt: number | null;
      readonly rotatedAt: number | null;
    }
  | {
      readonly kind: "connector";
      readonly secretId: string;
      readonly encryptedAccessToken: string | null;
      readonly encryptedRefreshToken: string | null;
      readonly detail: Record<string, unknown>;
    };

export type UserSecretInput =
  | {
      readonly kind: "builder-mattermost" | "coach-mattermost" | "project-agent-mattermost";
      readonly secretId?: string;
      readonly projectId?: string | null;
      readonly personalToken: string;
      readonly mattermostUserId?: string | null;
      readonly createdAt?: TimeInput | null;
      readonly rotatedAt?: TimeInput | null;
    }
  | {
      readonly kind: "connector";
      readonly secretId?: string;
      readonly encryptedAccessToken?: string | null;
      readonly encryptedRefreshToken?: string | null;
      readonly detail?: Record<string, unknown>;
    };

export interface ControlSession {
  readonly sessionHash: string;
  readonly gatewayId: string;
  readonly uid: string;
  readonly createdAt: number | null;
  readonly expiresAt: number;
  readonly attachmentId: string | null;
  readonly grant: Record<string, unknown>;
}

export interface CreateControlSessionInput {
  readonly sessionHash: string;
  readonly gatewayId: string;
  readonly uid: string;
  readonly expiresAt: number;
  readonly attachmentId?: string | null;
  readonly grant: Record<string, unknown>;
}

export type PlatformConfigKey = "models" | "free" | "connect";

export interface PlatformConfigEntry {
  readonly key: PlatformConfigKey;
  readonly value: Record<string, unknown>;
  readonly updatedAt: number | null;
  readonly updatedBy: string | null;
}

export type { GatewaySizingProfile } from "../types/sizing-profile.js";

export interface ModelBrokerTokenLimits {
  readonly spendWindowUsd: number | null;
  readonly spendWeekUsd: number | null;
  readonly requestsPerMinute: number | null;
}

export interface ModelBrokerTokenPolicy {
  readonly freeTier: boolean;
  readonly houseFallback: boolean;
}

export interface FundedBudgetUnlockStep {
  readonly atMs: number;
  readonly capUsd: number;
}

export interface FundedBudgetInput {
  readonly ownerUid?: string;
  readonly ledgerCollection?: string;
  readonly ledgerKey: string;
  readonly ledgerBinding: Readonly<Record<string, string | number>>;
  readonly ledgerRetentionMs?: number;
  readonly expiresAtMs: number;
  readonly capUsd: number;
  readonly hardCapUsd: number;
  readonly nextCapIncreaseAtMs?: number | null;
  readonly unlockSchedule?: readonly FundedBudgetUnlockStep[];
  readonly logFields?: Readonly<Record<string, string | number>>;
}

export interface StoredFundedBudgetLedger {
  readonly ledgerKey: string;
  readonly ownerUid: string;
  readonly binding: Readonly<Record<string, string | number>>;
  readonly chargeUsd: number;
  readonly requestCount: number;
  readonly totalTokens: number;
  readonly updatedAt: number;
  readonly expiresAtMs: number;
}

export interface OwnerModelBrokerGrant {
  readonly limits: ModelBrokerTokenLimits;
  readonly policy: ModelBrokerTokenPolicy;
  readonly rail: string;
  readonly fundedBudget?: FundedBudgetInput | null;
  readonly priceMultiplier?: number;
  readonly webPriceMultiplier?: number | null;
}

export interface StoredOwnerGrant {
  readonly ownerUid: string;
  readonly grant: OwnerModelBrokerGrant;
  readonly updatedAt: number;
}

export interface PutOwnerGrantInput {
  readonly rail: string;
  readonly limits?: Partial<ModelBrokerTokenLimits>;
  readonly policy?: Partial<ModelBrokerTokenPolicy> & { readonly houseOnly?: boolean };
  readonly fundedBudget?: FundedBudgetInput | null;
  readonly priceMultiplier?: number;
  readonly webPriceMultiplier?: number | null;
}

export interface OwnerBalanceRecord {
  readonly ownerUid: string;
  readonly balanceUsd: number;
}

export interface AdjustOwnerBalanceInput {
  readonly idempotencyKey: string;
  readonly deltaUsd: number;
}

export interface AdjustOwnerBalanceResult extends OwnerBalanceRecord {
  readonly applied: boolean;
}

export interface PutFundedBudgetInput {
  readonly binding: Readonly<Record<string, string | number>>;
  readonly expiresAtMs: number;
}

export interface ModelBrokerSpendTotals {
  readonly requestCount: number;
  readonly totalTokens: number;
  readonly costUsd: number;
  readonly chargeUsd: number;
}

export interface OwnerUsageSummary {
  readonly ownerUid: string;
  readonly nowMs: number;
  readonly window: ModelBrokerSpendTotals & { readonly startMs: number };
  readonly week: ModelBrokerSpendTotals & { readonly startMs: number };
  readonly lifetime: ModelBrokerSpendTotals;
  readonly balanceUsd: number;
  readonly activeFundedBudgets: readonly StoredFundedBudgetLedger[];
}

export interface UsageEventCursorItem {
  readonly seq: number;
  readonly eventId: string;
  readonly ownerKey: string;
  readonly createdAt: number;
  readonly expiresAt: number;
  readonly event: Readonly<Record<string, unknown>>;
}

export interface ListUsageEventsOptions {
  readonly afterSeq?: number;
  readonly limit?: number;
}

export interface UsageEventsPage {
  readonly events: readonly UsageEventCursorItem[];
  readonly nextSeq: number;
}

export interface RegisterScheduledJobInput {
  readonly gatewayId: string;
  readonly agentId: string;
  readonly ownerUid: string;
  readonly accountId: string;
  readonly routeKind: "user" | "channel";
  readonly routeId: string;
  readonly jobId: string;
}

export type RegisterScheduledJobResult =
  | {
      readonly registered: true;
      readonly gatewayId: string;
      readonly agentId: string;
      readonly jobId: string;
      readonly ownerUid: string;
    }
  | {
      readonly registered: false;
      readonly reason: string;
    };

export interface VerifyScheduledRunInput {
  readonly gatewayId: string;
  readonly agentId: string;
  readonly ownerUid: string;
  readonly accountId: string;
  readonly routeKind: "user" | "channel";
  readonly routeId: string;
  readonly jobId?: string;
  readonly requesterSenderId?: string;
}

export type VerifyScheduledRunResult =
  | {
      readonly authorized: true;
      readonly gatewayId: string;
      readonly agentId: string;
      readonly slug: string;
      readonly ownerUid: string;
      readonly ownerMattermostUserId: string;
      readonly coachChannelId: string | null;
    }
  | {
      readonly authorized: false;
      readonly reason: string;
    };

export interface GithubRepoList {
  repos: Array<{ owner: string; repo: string; fullName: string; private: boolean; description: string | null; updatedAt: string }>;
  truncated: boolean;
}
