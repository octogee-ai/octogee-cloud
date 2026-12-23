import { isGatewaySizingProfile } from "../types/sizing-profile.js";
// Private service protocol. This module contains no credentials, storage adapters or HTTP client.
import type * as Wire from "./platform-api-types-v1.js";
import { LEASE_STATUSES } from "./platform-api-types-v1.js";
export * from "./platform-api-types-v1.js";

type Check<T> = (value: unknown) => value is T;
type Fields<T> = { [K in keyof T as string extends K ? never : number extends K ? never : K]-?: Check<T[K]> };

const text: Check<string> = (value): value is string => typeof value === "string";
const numeric: Check<number> = (value): value is number => typeof value === "number" && Number.isFinite(value);
const bool: Check<boolean> = (value): value is boolean => typeof value === "boolean";
const object: Check<Record<string, unknown>> = (value): value is Record<string, unknown> =>
  typeof value === "object" && value !== null && !Array.isArray(value);
const empty: Check<void> = (value): value is void => value === undefined;

function optional<T>(check: Check<T>): Check<T | undefined> {
  return (value): value is T | undefined => value === undefined || check(value);
}

function nullable<T>(check: Check<T>): Check<T | null> {
  return (value): value is T | null => value === null || check(value);
}

function list<T>(check: Check<T>): Check<T[]> {
  return (value): value is T[] => Array.isArray(value) && value.every(check);
}

function dictionary<T>(check: Check<T>): Check<Record<string, T>> {
  return (value): value is Record<string, T> => object(value) && Object.values(value).every(check);
}

function literal<const T extends string | boolean>(...allowed: T[]): Check<T> {
  return (value): value is T => allowed.some((item) => item === value);
}

function either<A, B>(left: Check<A>, right: Check<B>): Check<A | B> {
  return (value): value is A | B => left(value) || right(value);
}

// TypeScript requires a check for every declared DTO field. Unknown additions survive unchanged.
function shape<T extends object>(fields: Fields<T>): Check<T> {
  const entries: [string, Check<unknown>][] = Object.entries(fields);
  return (value): value is T => object(value) && entries.every(([key, check]) => check(value[key]));
}

const userActivationLeaseStatus = literal(...LEASE_STATUSES);
const integer: Check<number> = (value): value is number => numeric(value) && Number.isSafeInteger(value);
const positiveGeneration: Check<number> = (value): value is number => numeric(value) && Number.isSafeInteger(value) && value > 0;
const nonempty: Check<string> = (value): value is string => text(value) && value.trim().length > 0;

const userRole = literal("user", "admin");
const userProvisioning = shape<Wire.UserProvisioning>({
  status: optional(text),
  startedAt: optional(numeric),
  gitRepoUrl: optional(text),
  gitCreatedAt: optional(numeric),
});
const isolatedGatewayMirror = shape<Wire.IsolatedGatewayMirror>({
  gatewayId: text,
  gatewayAssignedAt: optional(numeric),
  gatewayProfile: optional(text),
  controlUiEnabled: optional(bool),
});
const userOpenClawState = shape<Wire.UserOpenClawState>({
  status: optional(text),
  version: optional(text),
  agentId: optional(text),
  customerDir: optional(text),
  provisionedAt: optional(numeric),
  mounted: optional(bool),
  managedBy: optional(literal("cowboy", "operator")),
  greeting: optional(object),
  toolchain: optional(object),
});
const userAgentRoster = shape<Wire.UserAgentRoster>({ agentIds: list(text), activatedAgents: list(text) });
const userActivationLease = shape<Wire.UserActivationLease>({
  leaseId: nonempty,
  generation: positiveGeneration,
  status: userActivationLeaseStatus,
  targetGatewayId: optional(nullable(text)),
  sourceGatewayId: optional(text),
  sourceAssignmentEpoch: optional(integer),
  lastActiveAt: optional(nullable(numeric)),
});
const platformUserRecord = shape<Wire.PlatformUserRecord>({
  uid: text,
  slug: nullable(text),
  mattermostUserId: nullable(text),
  admitted: bool,
  persona: nullable(object),
  workspaceId: nullable(text),
  role: nullable(userRole),
  createdAt: nullable(numeric),
  updatedAt: numeric,
  provisioning: userProvisioning,
  gateway: nullable(isolatedGatewayMirror),
  openclaw: userOpenClawState,
  agents: userAgentRoster,
  accountLifecycle: nullable(object),
  activationLease: nullable(userActivationLease),
  fences: object,
  home: object,
  displayName: optional(nullable(text)),
  avatarObjectPath: optional(nullable(text)),
  scheduleCheckpoint: optional(object),
  workspaceCheckpoint: optional(object),
  revision: optional(text),
});
const userAccountRecord = shape<Wire.UserAccountRecord>({
  uid: text,
  name: text,
  email: text,
  createdAt: numeric,
  displayName: optional(nullable(text)),
  avatarObjectPath: optional(nullable(text)),
});
const userAccountAppearanceRecord = shape<Wire.UserAccountAppearanceRecord>({
  uid: text,
  name: optional(text),
  email: optional(text),
  createdAt: optional(numeric),
  displayName: nullable(text),
  avatarObjectPath: nullable(text),
});
const userAgentIdentityRecord = shape<Wire.UserAgentIdentityRecord>({
  uid: text,
  mattermostUserId: nullable(text),
  name: optional(nullable(text)),
  persona: optional(nullable(text)),
  emoji: optional(nullable(text)),
  look: optional(nullable(object)),
  createdAt: optional(nullable(numeric)),
  updatedAt: optional(nullable(numeric)),
});
const putUserAgentIdentityResponse = shape<Wire.PutUserAgentIdentityResponse>({
  uid: text,
  mattermostUserId: nullable(text),
  name: optional(nullable(text)),
  persona: optional(nullable(text)),
  emoji: optional(nullable(text)),
  look: optional(nullable(object)),
  createdAt: optional(nullable(numeric)),
  updatedAt: optional(nullable(numeric)),
  mattermostDisplayNameSynced: bool,
  mattermostAvatarSynced: bool,
});
const activationLeaseResponse = shape<Wire.ActivationLeaseResponse>({ uid: text, lease: userActivationLease });
const recordRuntimeActivityResponse = shape<Wire.RecordRuntimeActivityResponse>({
  uid: text,
  recorded: bool,
  activeAt: numeric,
  leaseId: nullable(text),
  generation: nullable(numeric),
  status: nullable(userActivationLeaseStatus),
});
const userSubscriptionLinkSummary = shape<Wire.UserSubscriptionLinkSummary>({
  provider: text,
  modelCredentialProvider: text,
  status: text,
  gatewayId: nullable(text),
  reason: nullable(text),
  updatedAt: numeric,
});
const userModelCredentialsRecord = shape<Wire.UserModelCredentialsRecord>({
  uid: text,
  provider: nullable(text),
  mode: nullable(text),
  connected: bool,
  status: nullable(text),
  reasonCode: nullable(text),
  fingerprint: nullable(text),
  baseUrl: nullable(text),
  model: nullable(text),
  subscriptionStatus: nullable(text),
  subscriptions: list(userSubscriptionLinkSummary),
  updatedAt: nullable(numeric),
});
const triggerByotSyncResponse = shape<Wire.TriggerByotSyncResponse>({
  triggered: bool,
  synced: optional(bool),
  reason: optional(text),
  uid: text,
  gatewayId: optional(text),
});
const scheduleSelfDeletionResponse = shape<Wire.ScheduleSelfDeletionResponse>({
  status: optional(literal("scheduled")),
  uid: text,
  deletionId: text,
  eraseAfter: optional(numeric),
  scheduledAt: numeric,
  executeAfter: numeric,
  incompleteStep: optional(nullable(shape<{ name: string; message: string }>({ name: text, message: text }))),
});
const connectorIntegrationRecord = shape<Wire.ConnectorIntegrationRecord>({
  uid: text,
  connectorId: text,
  status: text,
  accountLabel: nullable(text),
  scopes: list(text),
  captureMethod: nullable(text),
  error: nullable(text),
  detail: object,
  connectedAt: nullable(numeric),
  verifiedAt: nullable(numeric),
  updatedAt: numeric,
});
const githubRepoList = shape<Wire.GithubRepoList>({
  repos: list(
    shape<Wire.GithubRepoList["repos"][number]>({
      owner: text,
      repo: text,
      fullName: text,
      private: bool,
      description: nullable(text),
      updatedAt: text,
    }),
  ),
  truncated: bool,
});
const freshConnectorTokenResponse = shape<Wire.FreshConnectorTokenResponse>({
  accessToken: text,
  expiresAt: nullable(numeric),
  scopes: list(text),
});
const connectFlowKind = literal("oauth-web", "device", "local-pairing");
const connectFlowOutcome = literal("connected", "cancelled", "failed");
const connectFlowRecord = shape<Wire.ConnectFlowRecord>({
  flowId: text,
  uid: text,
  connectorId: text,
  kind: connectFlowKind,
  requestedScopes: list(text),
  codeVerifier: nullable(text),
  encryptedDeviceCode: nullable(text),
  createdAt: numeric,
  expireAt: numeric,
  consumedAt: nullable(numeric),
  outcome: nullable(connectFlowOutcome),
});
const workspaceRecord = shape<Wire.WorkspaceRecord>({
  slug: text,
  id: text,
  ownerUid: text,
  ownerActive: nullable(bool),
  channelProvider: optional(text),
  channelInstallation: optional(text),
  mattermostTeamId: nullable(text),
  gitHost: optional(text),
  giteaOrgName: nullable(text),
  giteaRepoName: nullable(text),
  createdAt: nullable(numeric),
  updatedAt: nullable(numeric),
});
const workspaceChannelScope = shape<Wire.WorkspaceChannelScope>({ workspaceSlug: text, projectSlug: nullable(text) });
const workspaceChannel = shape<Wire.WorkspaceChannel>({
  scope: workspaceChannelScope,
  channelId: text,
  kind: nullable(text),
  channelProvider: optional(text),
  channelInstallation: optional(text),
  mattermostChannelId: nullable(text),
  purpose: optional(nullable(text)),
  archivedAt: nullable(numeric),
  createdBy: nullable(text),
  createdAt: nullable(numeric),
});
const workspaceMemberRole = literal("owner", "member");
const workspaceMember = shape<Wire.WorkspaceMember>({
  workspaceSlug: text,
  uid: text,
  role: workspaceMemberRole,
  joinedAt: nullable(numeric),
  mattermostUserId: nullable(text),
  mattermostChannelId: nullable(text),
  canonicalSource: nullable(text),
  canonicalState: nullable(text),
});
const projectRecipeValue = either(text, object);
const workspaceProject = shape<Wire.WorkspaceProject>({
  workspaceSlug: text,
  projectSlug: text,
  ownerUid: text,
  ownerActive: nullable(bool),
  gitHost: optional(text),
  giteaRepoName: nullable(text),
  provisioningState: nullable(text),
  provisioningError: nullable(text),
  provisioningCleanup: optional(nullable(object)),
  pendingVisibility: nullable(text),
  visibility: nullable(text),
  checkoutEnabled: nullable(bool),
  status: nullable(text),
  archived: nullable(bool),
  archivedAt: nullable(numeric),
  commercialLifecycleStatus: nullable(text),
  repoSource: nullable(object),
  agent: nullable(object),
  canvasFile: optional(nullable(text)),
  recipe: optional(nullable(projectRecipeValue)),
  previewSettings: optional(nullable(object)),
  memberCount: optional(nullable(numeric)),
  pendingDeletion: optional(bool),
  updatedAt: nullable(numeric),
  revision: optional(text),
});
const workspaceRecordWithIncludes = shape<Wire.WorkspaceRecordWithIncludes>({
  slug: text,
  id: text,
  ownerUid: text,
  ownerActive: nullable(bool),
  channelProvider: optional(text),
  channelInstallation: optional(text),
  mattermostTeamId: nullable(text),
  gitHost: optional(text),
  giteaOrgName: nullable(text),
  giteaRepoName: nullable(text),
  createdAt: nullable(numeric),
  updatedAt: nullable(numeric),
  channels: optional(list(workspaceChannel)),
  members: optional(list(workspaceMember)),
  projects: optional(list(workspaceProject)),
  agentIdentity: optional(nullable(userAgentIdentityRecord)),
});
const projectRepositoryAccess = shape<Wire.ProjectRepositoryAccess>({
  ownerUid: text,
  accountId: numeric,
  accountLogin: text,
  repositoryId: numeric,
  repoOwner: text,
  repoName: text,
  canWrite: bool,
});
const workspaceProjectMember = shape<Wire.WorkspaceProjectMember>({
  workspaceSlug: text,
  projectSlug: text,
  uid: text,
  role: workspaceMemberRole,
  joinedAt: nullable(numeric),
});
const syncProjectAgentResponse = shape<Wire.SyncProjectAgentResponse>({
  ok: literal(true),
  workspaceSlug: text,
  projectSlug: text,
  identityUpdated: bool,
  provisioned: bool,
  delivered: bool,
  provision: optional(object),
});
const handoffProjectAgentResponse = shape<Wire.HandoffProjectAgentResponse>({
  ok: literal(true),
  workspaceSlug: text,
  projectSlug: text,
  delivered: bool,
  handoff: shape<{ name: string; emoji: string; persona: string; message: string }>({
    name: text,
    emoji: text,
    persona: text,
    message: text,
  }),
});
const projectDirectoryEntry = shape<Wire.ProjectDirectoryEntry>({
  name: text,
  path: text,
  type: text,
  size: numeric,
  sha: nullable(text),
});
const projectDirectoryListing = shape<Wire.ProjectDirectoryListing>({
  kind: literal("dir"),
  path: text,
  entries: list(projectDirectoryEntry),
});
const projectFileContent = shape<Wire.ProjectFileContent>({
  kind: literal("file"),
  path: text,
  name: text,
  sha: nullable(text),
  size: numeric,
  encoding: text,
  contentBase64: text,
  content: optional(text),
});
const projectFileResponse = either(projectDirectoryListing, projectFileContent);
const writeProjectFileResponse = shape<Wire.WriteProjectFileResponse>({ ok: literal(true), path: text, sha: nullable(text) });
const projectCommit = shape<Wire.ProjectCommit>({
  sha: text,
  treeSha: optional(nullable(text)),
  message: text,
  committedAt: nullable(text),
  authorName: nullable(text),
  parents: optional(list(text)),
});
const projectIssueState = literal("open", "closed");
const projectIssue = shape<Wire.ProjectIssue>({
  number: numeric,
  title: text,
  body: text,
  state: projectIssueState,
  labels: list(text),
  assignees: list(text),
  author: text,
  createdAt: text,
  closedAt: nullable(text),
  updatedAt: text,
  url: text,
});
const projectLabel = shape<Wire.ProjectLabel>({ name: text, color: text });
const projectIssuesListResponse = shape<Wire.ProjectIssuesListResponse>({
  issues: list(projectIssue),
  labels: list(projectLabel),
});
const projectIssueComment = shape<Wire.ProjectIssueComment>({ id: numeric, body: text, author: text, createdAt: text });
const projectIssueDetail = shape<Wire.ProjectIssueDetail>({ issue: projectIssue, comments: list(projectIssueComment) });
const mattermostChannelMemberResult = shape<Wire.MattermostChannelMemberResult>({
  ok: literal(true),
  channelId: text,
  mmUserId: text,
  member: optional(object),
  alreadyMember: optional(bool),
});
const mattermostTeamMemberResult = shape<Wire.MattermostTeamMemberResult>({
  ok: literal(true),
  teamId: text,
  mmUserId: text,
  member: optional(object),
  alreadyMember: optional(bool),
});
const mattermostChannelPost = shape<Wire.MattermostChannelPost>({
  id: optional(text),
  user_id: text,
  create_at: numeric,
  delete_at: numeric,
  type: text,
});
const mattermostChannelPostsResponse = shape<Wire.MattermostChannelPostsResponse>({
  order: list(text),
  posts: dictionary(mattermostChannelPost),
});
const uploadMattermostAvatarResult = shape<Wire.UploadMattermostAvatarResult>({ ok: literal(true), mmUserId: text });
const lookupFields = shape<Wire.MattermostLookupResult>({
  channel: optional(object),
  user: optional(object),
  users: optional(list(object)),
});
const mattermostLookupResult: Check<Wire.MattermostLookupResult> = (value): value is Wire.MattermostLookupResult =>
  lookupFields(value) && (value.user !== undefined || value.channel !== undefined || value.users !== undefined);
const giteaCollaboratorPermission = literal("read", "write", "admin");
const giteaCollaboratorResult = shape<Wire.GiteaCollaboratorResult>({
  ok: literal(true),
  org: text,
  repo: text,
  username: text,
  permission: giteaCollaboratorPermission,
});
const repositoryWebhookResult = shape<Wire.RepositoryWebhookResult>({
  ok: literal(true),
  org: text,
  repo: text,
  repositoryId: numeric,
});
const conversationAuthorization = shape<Wire.ConversationAuthorization>({
  authorized: literal(true),
  ownerUid: text,
  workspaceSlug: text,
  projectId: nullable(text),
  agentId: text,
  agentMmUserId: text,
  callerMmUserId: text,
  channelId: text,
  channelType: text,
  peerKind: literal("group", "direct", "channel"),
});
const agentIdentityRecord = shape<Wire.AgentIdentityRecord>({
  agentId: text,
  uid: text,
  workspaceSlug: text,
  projectSlug: nullable(text),
  mattermostUserId: nullable(text),
  username: nullable(text),
  displayName: nullable(text),
  createdAt: optional(nullable(numeric)),
  updatedAt: optional(nullable(numeric)),
});
const gatewayRecord = shape<Wire.GatewayRecord>({
  gatewayId: text,
  gatewayClass: optional(text),
  desiredStatus: optional(text),
  ownerUid: optional(nullable(text)),
  sizingKey: optional(nullable(text)),
  serviceAccountName: optional(nullable(text)),
  latestRelease: optional(numeric),
  updatedAt: optional(numeric),
  root: optional(nullable(object)),
  fleetRegistry: optional(nullable(object)),
  assignment: optional(nullable(object)),
});
const userSecretRecord = either(
  shape<Exclude<Wire.UserSecretRecord, { kind: "connector" }>>({
    kind: literal("builder-mattermost", "coach-mattermost", "project-agent-mattermost"),
    secretId: text,
    projectId: nullable(text),
    personalToken: text,
    mattermostUserId: nullable(text),
    createdAt: nullable(numeric),
    rotatedAt: nullable(numeric),
  }),
  shape<Extract<Wire.UserSecretRecord, { kind: "connector" }>>({
    kind: literal("connector"),
    secretId: text,
    encryptedAccessToken: nullable(text),
    encryptedRefreshToken: nullable(text),
    detail: object,
  }),
);
const controlSession = shape<Wire.ControlSession>({
  sessionHash: text,
  gatewayId: text,
  uid: text,
  createdAt: nullable(numeric),
  expiresAt: numeric,
  attachmentId: nullable(text),
  grant: object,
});
const platformConfigKey = literal("models", "free", "connect");
const platformConfigEntry = shape<Wire.PlatformConfigEntry>({
  key: platformConfigKey,
  value: object,
  updatedAt: nullable(numeric),
  updatedBy: nullable(text),
});
const modelBrokerTokenLimits = shape<Wire.ModelBrokerTokenLimits>({
  spendWindowUsd: nullable(numeric),
  spendWeekUsd: nullable(numeric),
  requestsPerMinute: nullable(numeric),
});
const modelBrokerTokenPolicy = shape<Wire.ModelBrokerTokenPolicy>({ freeTier: bool, houseFallback: bool });
const fundedBudgetUnlockStep = shape<Wire.FundedBudgetUnlockStep>({ atMs: numeric, capUsd: numeric });
const fundedBudgetInput = shape<Wire.FundedBudgetInput>({
  ownerUid: optional(text),
  ledgerCollection: optional(text),
  ledgerKey: text,
  ledgerBinding: dictionary(either(text, numeric)),
  ledgerRetentionMs: optional(numeric),
  expiresAtMs: numeric,
  capUsd: numeric,
  hardCapUsd: numeric,
  nextCapIncreaseAtMs: optional(nullable(numeric)),
  unlockSchedule: optional(list(fundedBudgetUnlockStep)),
  logFields: optional(dictionary(either(text, numeric))),
});
const ownerModelBrokerGrant = shape<Wire.OwnerModelBrokerGrant>({
  limits: modelBrokerTokenLimits,
  policy: modelBrokerTokenPolicy,
  rail: text,
  fundedBudget: optional(nullable(fundedBudgetInput)),
  priceMultiplier: optional(numeric),
  webPriceMultiplier: optional(nullable(numeric)),
});
const storedOwnerGrant = shape<Wire.StoredOwnerGrant>({ ownerUid: text, grant: ownerModelBrokerGrant, updatedAt: numeric });
const adjustOwnerBalanceResult = shape<Wire.AdjustOwnerBalanceResult>({ ownerUid: text, balanceUsd: numeric, applied: bool });
const ownerBalanceRecord = shape<Wire.OwnerBalanceRecord>({ ownerUid: text, balanceUsd: numeric });
const storedFundedBudgetLedger = shape<Wire.StoredFundedBudgetLedger>({
  ledgerKey: text,
  ownerUid: text,
  binding: dictionary(either(text, numeric)),
  chargeUsd: numeric,
  requestCount: numeric,
  totalTokens: numeric,
  updatedAt: numeric,
  expiresAtMs: numeric,
});
const modelBrokerSpendTotals = shape<Wire.ModelBrokerSpendTotals>({
  requestCount: numeric,
  totalTokens: numeric,
  costUsd: numeric,
  chargeUsd: numeric,
});
const spendWindow: Check<Wire.OwnerUsageSummary["window"]> = (value): value is Wire.OwnerUsageSummary["window"] =>
  modelBrokerSpendTotals(value) && "startMs" in value && numeric(value.startMs);

const ownerUsageSummary = shape<Wire.OwnerUsageSummary>({
  ownerUid: text,
  nowMs: numeric,
  window: spendWindow,
  week: spendWindow,
  lifetime: modelBrokerSpendTotals,
  balanceUsd: numeric,
  activeFundedBudgets: list(storedFundedBudgetLedger),
});
const usageEventCursorItem = shape<Wire.UsageEventCursorItem>({
  seq: numeric,
  eventId: text,
  ownerKey: text,
  createdAt: numeric,
  expiresAt: numeric,
  event: object,
});
const usageEventsPage = shape<Wire.UsageEventsPage>({ events: list(usageEventCursorItem), nextSeq: numeric });
const registerScheduledJobResult = either(
  shape<Extract<Wire.RegisterScheduledJobResult, { registered: true }>>({
    registered: literal(true),
    gatewayId: text,
    agentId: text,
    jobId: text,
    ownerUid: text,
  }),
  shape<Extract<Wire.RegisterScheduledJobResult, { registered: false }>>({ registered: literal(false), reason: text }),
);
const verifyScheduledRunResult = either(
  shape<Extract<Wire.VerifyScheduledRunResult, { authorized: true }>>({
    authorized: literal(true),
    gatewayId: text,
    agentId: text,
    slug: text,
    ownerUid: text,
    ownerMattermostUserId: text,
    coachChannelId: nullable(text),
  }),
  shape<Extract<Wire.VerifyScheduledRunResult, { authorized: false }>>({ authorized: literal(false), reason: text }),
);

type Method = "GET" | "POST" | "PUT" | "PATCH" | "DELETE";
function endpoint<const Path extends string, Result>(method: Method, path: Path, check: Check<Result>) {
  return { method, path, check } as const;
}

/** JSON operations for the product actor. Binary archives are a separate transport. */
export const platformApiV1 = {
  getUser: endpoint("GET", "/internal/platform/users/:uid", platformUserRecord),
  batchGetUsers: endpoint(
    "POST",
    "/internal/platform/users:batchGet",
    shape<{ users: Record<string, Wire.PlatformUserRecord> }>({ users: dictionary(platformUserRecord) }),
  ),
  getUserByMattermost: endpoint("GET", "/internal/platform/users/by-mattermost/:mattermostUserId", platformUserRecord),
  getUserByAgent: endpoint("GET", "/internal/platform/users/by-agent/:agentId", platformUserRecord),
  getUserByAgentOnGateway: endpoint("GET", "/internal/platform/users/by-agent/:gatewayId/:agentId", platformUserRecord),
  upsertUserAccount: endpoint("PUT", "/internal/platform/users/:uid/account", userAccountRecord),
  patchUserAccount: endpoint("PATCH", "/internal/platform/users/:uid/account", userAccountAppearanceRecord),
  getUserAgentIdentity: endpoint("GET", "/internal/platform/users/:uid/agent-identity", userAgentIdentityRecord),
  putUserAgentIdentity: endpoint("PUT", "/internal/platform/users/:uid/agent-identity", putUserAgentIdentityResponse),
  requestActivationLease: endpoint("POST", "/internal/platform/users/:uid/activation-lease", activationLeaseResponse),
  recordRuntimeActivity: endpoint("POST", "/internal/platform/users/:uid/runtime-activity", recordRuntimeActivityResponse),
  getModelCredentials: endpoint("GET", "/internal/platform/users/:uid/model-credentials", userModelCredentialsRecord),
  triggerByotSync: endpoint("POST", "/internal/platform/users/:uid/byot-sync", triggerByotSyncResponse),
  scheduleSelfDeletion: endpoint("POST", "/internal/platform/users/:uid/self-deletion", scheduleSelfDeletionResponse),
  listConnectors: endpoint(
    "GET",
    "/internal/platform/users/:uid/connectors",
    shape<{ items: Wire.ConnectorIntegrationRecord[] }>({ items: list(connectorIntegrationRecord) }),
  ),
  getConnector: endpoint("GET", "/internal/platform/users/:uid/connectors/:connectorId", connectorIntegrationRecord),
  putConnector: endpoint("PUT", "/internal/platform/users/:uid/connectors/:connectorId", connectorIntegrationRecord),
  deleteConnector: endpoint("DELETE", "/internal/platform/users/:uid/connectors/:connectorId", empty),
  listOwnerGithubRepos: endpoint("GET", "/internal/platform/users/:uid/github-repos", githubRepoList),
  getFreshConnectorToken: endpoint(
    "POST",
    "/internal/platform/users/:uid/connectors/:connectorId/fresh-token",
    freshConnectorTokenResponse,
  ),
  createConnectFlow: endpoint("POST", "/internal/platform/users/:uid/connect-flows", connectFlowRecord),
  getConnectFlow: endpoint("GET", "/internal/platform/connect-flows/:flowId", connectFlowRecord),
  patchConnectFlow: endpoint("PATCH", "/internal/platform/connect-flows/:flowId", connectFlowRecord),
  reserveWorkspace: endpoint("POST", "/internal/platform/workspaces", workspaceRecord),
  deleteWorkspace: endpoint("DELETE", "/internal/platform/workspaces/:slug", empty),
  getWorkspace: endpoint("GET", "/internal/platform/workspaces/:slug", workspaceRecordWithIncludes),
  listWorkspaceMembers: endpoint(
    "GET",
    "/internal/platform/workspaces/:slug/members",
    shape<{ items: Wire.WorkspaceMember[] }>({ items: list(workspaceMember) }),
  ),
  getWorkspaceMember: endpoint("GET", "/internal/platform/workspaces/:slug/members/:uid", workspaceMember),
  putWorkspaceMember: endpoint("PUT", "/internal/platform/workspaces/:slug/members/:uid", workspaceMember),
  deleteWorkspaceMember: endpoint("DELETE", "/internal/platform/workspaces/:slug/members/:uid", empty),
  listWorkspaceProjects: endpoint(
    "GET",
    "/internal/platform/workspaces/:slug/projects",
    shape<{ items: Wire.WorkspaceProject[] }>({ items: list(workspaceProject) }),
  ),
  getProject: endpoint("GET", "/internal/platform/workspaces/:slug/projects/:projectSlug", workspaceProject),
  getProjectRepositoryAccess: endpoint(
    "GET",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/repository-access",
    projectRepositoryAccess,
  ),
  issueProjectGitCredential: endpoint(
    "POST",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/git-credential",
    shape<{ remoteUrl: string; authorizationHeader: string; expiresAt: number }>({
      remoteUrl: text,
      authorizationHeader: text,
      expiresAt: numeric,
    }),
  ),
  exportGithubProject: endpoint(
    "POST",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/github-export",
    shape<{ url: string; state: string }>({ url: text, state: text }),
  ),
  syncGithubProject: endpoint(
    "POST",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/github-sync",
    shape<{
      state: string;
      upstream: string;
      head?: string;
      merged?: boolean;
      files?: string[];
      fileCount?: number;
      resolvable?: boolean;
    }>({
      state: text,
      upstream: text,
      head: optional(text),
      merged: optional(bool),
      files: optional(list(text)),
      fileCount: optional(numeric),
      resolvable: optional(bool),
    }),
  ),
  createProject: endpoint("POST", "/internal/platform/workspaces/:slug/projects", workspaceProject),
  patchProject: endpoint("PATCH", "/internal/platform/workspaces/:slug/projects/:projectSlug", workspaceProject),
  provisionProject: endpoint("POST", "/internal/platform/workspaces/:slug/projects/provision", object),
  retryProjectProvisioning: endpoint(
    "POST",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/retry-provisioning",
    object,
  ),
  deleteProject: endpoint("DELETE", "/internal/platform/workspaces/:slug/projects/:projectSlug", empty),
  archiveProject: endpoint("POST", "/internal/platform/workspaces/:slug/projects/:projectSlug/archive", workspaceProject),
  restoreProject: endpoint("POST", "/internal/platform/workspaces/:slug/projects/:projectSlug/restore", workspaceProject),
  listProjectsByOwner: endpoint(
    "GET",
    "/internal/platform/projects",
    shape<{ items: Wire.WorkspaceProject[] }>({ items: list(workspaceProject) }),
  ),
  listProjectMembers: endpoint(
    "GET",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/members",
    shape<{ items: Wire.WorkspaceProjectMember[] }>({ items: list(workspaceProjectMember) }),
  ),
  getProjectMember: endpoint(
    "GET",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/members/:uid",
    workspaceProjectMember,
  ),
  putProjectMember: endpoint(
    "PUT",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/members/:uid",
    workspaceProjectMember,
  ),
  deleteProjectMember: endpoint("DELETE", "/internal/platform/workspaces/:slug/projects/:projectSlug/members/:uid", empty),
  syncProjectAgent: endpoint(
    "POST",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/agent/sync",
    syncProjectAgentResponse,
  ),
  handoffProjectAgent: endpoint(
    "POST",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/agent/handoff",
    handoffProjectAgentResponse,
  ),
  getProjectFile: endpoint("GET", "/internal/platform/workspaces/:slug/projects/:projectSlug/files", projectFileResponse),
  writeProjectFile: endpoint("PUT", "/internal/platform/workspaces/:slug/projects/:projectSlug/files", writeProjectFileResponse),
  listProjectCommits: endpoint(
    "GET",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/commits",
    shape<{ commits: Wire.ProjectCommit[] }>({ commits: list(projectCommit) }),
  ),
  listProjectIssues: endpoint(
    "GET",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/issues",
    projectIssuesListResponse,
  ),
  getProjectIssue: endpoint(
    "GET",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/issues/:issueNumber",
    projectIssueDetail,
  ),
  createProjectIssue: endpoint(
    "POST",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/issues",
    shape<{ issue: Wire.ProjectIssue }>({ issue: projectIssue }),
  ),
  updateProjectIssue: endpoint(
    "PATCH",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/issues/:issueNumber",
    shape<{ issue: Wire.ProjectIssue }>({ issue: projectIssue }),
  ),
  addProjectIssueComment: endpoint(
    "POST",
    "/internal/platform/workspaces/:slug/projects/:projectSlug/issues/:issueNumber/comments",
    shape<{ comment: Wire.ProjectIssueComment }>({ comment: projectIssueComment }),
  ),
  listWorkspaceChannels: endpoint(
    "GET",
    "/internal/platform/workspaces/:slug/channels",
    shape<{ items: Wire.WorkspaceChannel[] }>({ items: list(workspaceChannel) }),
  ),
  getChannel: endpoint("GET", "/internal/platform/workspaces/:slug/channels/:channelId", workspaceChannel),
  patchWorkspaceChannel: endpoint("PATCH", "/internal/platform/workspaces/:slug/channels/:channelId", workspaceChannel),
  getChannelByMattermost: endpoint("GET", "/internal/platform/channels/by-mattermost/:mattermostChannelId", workspaceChannel),
  ensureMattermostTeam: endpoint("POST", "/internal/platform/mattermost/teams/ensure", shape<{ id: string }>({ id: text })),
  ensureMattermostChannel: endpoint("POST", "/internal/platform/mattermost/channels/ensure", shape<{ id: string }>({ id: text })),
  listMattermostChannelMembers: endpoint(
    "GET",
    "/internal/platform/mattermost/channels/:channelId/members",
    shape<{ items: Record<string, unknown>[] }>({ items: list(object) }),
  ),
  addMattermostChannelMember: endpoint(
    "POST",
    "/internal/platform/mattermost/channels/:channelId/members",
    mattermostChannelMemberResult,
  ),
  removeMattermostChannelMember: endpoint("DELETE", "/internal/platform/mattermost/channels/:channelId/members/:mmUserId", empty),
  addMattermostTeamMember: endpoint("POST", "/internal/platform/mattermost/teams/:teamId/members", mattermostTeamMemberResult),
  getMattermostChannelPosts: endpoint(
    "GET",
    "/internal/platform/mattermost/channels/:channelId/posts",
    mattermostChannelPostsResponse,
  ),
  patchMattermostTeamDisplayName: endpoint(
    "PATCH",
    "/internal/platform/mattermost/teams/:teamId",
    shape<{ ok: true; teamId: string; displayName: string }>({ ok: literal(true), teamId: text, displayName: text }),
  ),
  createMattermostPost: endpoint("POST", "/internal/platform/mattermost/posts", object),
  uploadMattermostUserAvatar: endpoint(
    "POST",
    "/internal/platform/mattermost/users/:mmUserId/avatar",
    uploadMattermostAvatarResult,
  ),
  lookupMattermost: endpoint("POST", "/internal/platform/mattermost/lookup", mattermostLookupResult),
  putGiteaCollaborator: endpoint("PUT", "/internal/platform/gitea/:org/:repo/collaborators/:username", giteaCollaboratorResult),
  deleteGiteaCollaborator: endpoint("DELETE", "/internal/platform/gitea/:org/:repo/collaborators/:username", empty),
  putRepositoryWebhook: endpoint("PUT", "/internal/platform/gitea/:org/:repo/webhook", repositoryWebhookResult),
  deleteRepositoryWebhook: endpoint("DELETE", "/internal/platform/gitea/:org/:repo/webhook", empty),
  authorizeConversation: endpoint("POST", "/internal/platform/conversations/authorize", conversationAuthorization),
  getAgentIdentity: endpoint("GET", "/internal/platform/agents/:agentId", agentIdentityRecord),
  getGateway: endpoint("GET", "/internal/platform/gateways/:gatewayId", gatewayRecord),
  getSecret: endpoint("GET", "/internal/platform/users/:uid/secrets/:secretId", userSecretRecord),
  putSecret: endpoint("PUT", "/internal/platform/users/:uid/secrets/:secretId", shape<{ ok: true }>({ ok: literal(true) })),
  deleteSecret: endpoint("DELETE", "/internal/platform/users/:uid/secrets/:secretId", empty),
  createControlSession: endpoint("POST", "/internal/platform/control-sessions", controlSession),
  deleteControlSession: endpoint("DELETE", "/internal/platform/control-sessions/:sessionHash", empty),
  deleteControlSessionsByAttachment: endpoint("DELETE", "/internal/platform/control-sessions/by-attachment/:attachmentId", empty),
  getPlatformConfig: endpoint("GET", "/internal/platform/config/:key", platformConfigEntry),
  putPlatformConfig: endpoint("PUT", "/internal/platform/config/:key", platformConfigEntry),
  getSizingProfile: endpoint("GET", "/internal/platform/sizing-profiles/:sizingKey", isGatewaySizingProfile),
  putOwnerGrant: endpoint("PUT", "/v1/owners/:ownerUid/grant", storedOwnerGrant),
  getOwnerGrant: endpoint("GET", "/v1/owners/:ownerUid/grant", storedOwnerGrant),
  deleteOwnerGrant: endpoint("DELETE", "/v1/owners/:ownerUid/grant", empty),
  adjustOwnerBalance: endpoint("POST", "/v1/owners/:ownerUid/balance/adjust", adjustOwnerBalanceResult),
  getOwnerBalance: endpoint("GET", "/v1/owners/:ownerUid/balance", ownerBalanceRecord),
  putFundedBudget: endpoint("PUT", "/v1/owners/:ownerUid/funded-budgets/:ledgerKey", storedFundedBudgetLedger),
  getFundedBudget: endpoint("GET", "/v1/owners/:ownerUid/funded-budgets/:ledgerKey", storedFundedBudgetLedger),
  getOwnerUsageSummary: endpoint("GET", "/v1/owners/:ownerUid/usage/summary", ownerUsageSummary),
  listUsageEvents: endpoint("GET", "/v1/usage/events", usageEventsPage),
  registerScheduledJob: endpoint("POST", "/internal/platform/schedules/register", registerScheduledJobResult),
  revokeScheduledJob: endpoint("DELETE", "/internal/platform/schedules/:gatewayId/:agentId/:jobId", empty),
  verifyScheduledRun: endpoint("POST", "/internal/platform/schedules/verify", verifyScheduledRunResult),
} as const;

export type PlatformOperation = keyof typeof platformApiV1;
type Protocol = typeof platformApiV1;
type ParametersIn<P> = P extends `${string}/:${infer K}/${infer Rest}`
  ? K | ParametersIn<`/${Rest}`>
  : P extends `${string}/:${infer K}`
    ? K
    : never;
export type PlatformParameters<K extends PlatformOperation> = Record<ParametersIn<Protocol[K]["path"]>, string | number>;
export type PlatformResponse<K extends PlatformOperation> = Protocol[K]["check"] extends Check<infer R> ? R : never;

export function platformRequest<K extends PlatformOperation>(operation: K, params: PlatformParameters<K>) {
  const { method, path } = platformApiV1[operation];
  return {
    method,
    target: path.startsWith("/v1/") ? ("llmBroker" as const) : ("platform" as const),
    path: path
      .split("/")
      .map((part) => (part.startsWith(":") ? encodeURIComponent(params[part.slice(1) as keyof typeof params]) : part))
      .join("/"),
  };
}

export function isPlatformResponse<K extends PlatformOperation>(operation: K, value: unknown): value is PlatformResponse<K> {
  return platformApiV1[operation].check(value);
}

export function projectArchivePath(slug: string, projectSlug: string): string {
  return (
    "/internal/platform/workspaces/" + encodeURIComponent(slug) + "/projects/" + encodeURIComponent(projectSlug) + "/archive"
  );
}
