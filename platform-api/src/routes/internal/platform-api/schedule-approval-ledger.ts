import type { Router } from "express";
import { userAllowsInteractiveAccess, userAssignedToGateway } from "@octogee/core/assigned-user";
import { readGatewayAuthorizationInStore } from "@octogee/core/gateway-live-release";
import type { PlatformStateRepositories, PlatformUserRecord, WorkspaceChannel, WorkspaceRecord } from "@octogee/core/platform-state";
import { isValidGatewayId } from "@octogee/shared/types/glm";
import {
  mattermostAccountIdForAgentId,
  parseAgentId,
  workspaceDefaultAgentMmUsername,
} from "@octogee/shared/types/identity";
import { asyncRoute, isNonEmptyString, isPlainObject, MM_ID_RE } from "./shared.js";

const SCHEDULE_JOB_ID_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/u;
const POD_UID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/u;
const COMPUTER_INSTANCE_ID_RE =
  /^(?:gce-vm:\d+|cluster:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$/u;

interface ScheduleVerifyInput {
  gatewayId: string;
  agentId: string;
  ownerUid: string;
  accountId: string;
  routeKind: "user" | "channel";
  routeId: string;
  jobId?: string;
  requesterSenderId?: string;
}

interface ReviewerChannel {
  channel?: string;
  accountId?: string;
  senderId?: string;
}

interface VmReviewerVerifyInput {
  gatewayId: string;
  agentId: string;
  expectedOwnerUid: string;
  expectedComputerInstanceId: string;
  expectedAgentAccountId: string;
  expectedOwnerMattermostUserId: string | null;
  podUid?: string;
  reviewer: {
    userId?: string;
    channel?: ReviewerChannel;
  };
}

function matchOptionalPattern(value: unknown, pattern: RegExp): string | undefined | null {
  if (value === undefined) return undefined;
  return typeof value === "string" && pattern.test(value) ? value : null;
}

function parseScheduleCore(body: Record<string, unknown>): Omit<ScheduleVerifyInput, "jobId" | "requesterSenderId"> | null {
  const { gatewayId, agentId, ownerUid, accountId, routeKind, routeId } = body;
  if (typeof gatewayId !== "string" || !isValidGatewayId(gatewayId)) return null;
  if (!isNonEmptyString(agentId) || !isNonEmptyString(ownerUid) || !isNonEmptyString(accountId)) return null;
  if (routeKind !== "user" && routeKind !== "channel") return null;
  if (typeof routeId !== "string" || !MM_ID_RE.test(routeId)) return null;
  return { gatewayId, agentId, ownerUid, accountId, routeKind, routeId };
}

function parseScheduleVerifyInput(body: unknown): ScheduleVerifyInput | null {
  if (!isPlainObject(body)) return null;
  const core = parseScheduleCore(body);
  if (!core) return null;
  const jobId = matchOptionalPattern(body.jobId, SCHEDULE_JOB_ID_RE);
  const requesterSenderId = matchOptionalPattern(body.requesterSenderId, MM_ID_RE);
  if (jobId === null || requesterSenderId === null) return null;
  if (jobId === undefined && requesterSenderId === undefined) return null;
  return {
    ...core,
    ...(jobId !== undefined ? { jobId } : {}),
    ...(requesterSenderId !== undefined ? { requesterSenderId } : {}),
  };
}

function parseReviewerChannel(raw: unknown): ReviewerChannel | null {
  if (!isPlainObject(raw)) return null;
  const { channel, accountId, senderId } = raw;
  const allValid = [channel, accountId, senderId].every((v) => v === undefined || typeof v === "string");
  if (!allValid) return null;
  return {
    ...(typeof channel === "string" ? { channel } : {}),
    ...(typeof accountId === "string" ? { accountId } : {}),
    ...(typeof senderId === "string" ? { senderId } : {}),
  };
}

function parseReviewerObject(raw: unknown): VmReviewerVerifyInput["reviewer"] | null {
  if (!isPlainObject(raw)) return null;
  if (raw.userId !== undefined && !isNonEmptyString(raw.userId)) return null;
  const channel = raw.channel === undefined ? undefined : parseReviewerChannel(raw.channel);
  if (raw.channel !== undefined && !channel) return null;
  return {
    ...(typeof raw.userId === "string" ? { userId: raw.userId } : {}),
    ...(channel ? { channel } : {}),
  };
}

function parseOptionalMmIdOrNull(value: unknown): string | null | undefined {
  if (value === null) return null;
  return typeof value === "string" && MM_ID_RE.test(value) ? value : undefined;
}

function parseVmReviewerInput(body: unknown): VmReviewerVerifyInput | null {
  if (!isPlainObject(body)) return null;
  const { gatewayId, agentId, expectedOwnerUid, expectedComputerInstanceId, expectedAgentAccountId } = body;
  const validCore =
    typeof gatewayId === "string" && isValidGatewayId(gatewayId) &&
    isNonEmptyString(agentId) && isNonEmptyString(expectedOwnerUid) &&
    typeof expectedComputerInstanceId === "string" && COMPUTER_INSTANCE_ID_RE.test(expectedComputerInstanceId) &&
    isNonEmptyString(expectedAgentAccountId);
  if (!validCore) return null;
  const expectedOwnerMattermostUserId = parseOptionalMmIdOrNull(body.expectedOwnerMattermostUserId);
  if (expectedOwnerMattermostUserId === undefined) return null;
  const podUid = matchOptionalPattern(body.podUid, POD_UID_RE);
  if (podUid === null) return null;
  const reviewer = parseReviewerObject(body.reviewer);
  if (!reviewer) return null;
  return {
    gatewayId,
    agentId,
    expectedOwnerUid,
    expectedComputerInstanceId,
    expectedAgentAccountId,
    expectedOwnerMattermostUserId,
    ...(podUid !== undefined ? { podUid } : {}),
    reviewer,
  };
}

function runningClusterInstanceId(live: Record<string, unknown>, podUid?: string): string | null {
  if (!podUid || !POD_UID_RE.test(podUid)) return null;
  const kube = isPlainObject(live.kubernetes) ? live.kubernetes : null;
  const pods = Array.isArray(kube?.pods) ? kube.pods : [];
  const first = isPlainObject(pods[0]) ? pods[0] : null;
  const ready = kube?.status === "ready" && kube.totalPods === 1 && kube.readyPods === 1 && pods.length === 1;
  return ready && first?.uid === podUid ? `cluster:${podUid}` : null;
}

function runningGceInstanceId(live: Record<string, unknown>): string | null {
  const vm = isPlainObject(live.vm) ? live.vm : null;
  if (live.runtime !== "gce-vm" || vm?.status !== "RUNNING") return null;
  return typeof vm.instanceId === "string" && /^\d+$/u.test(vm.instanceId) ? `gce-vm:${vm.instanceId}` : null;
}

function runningRuntimeInstanceId(live: Record<string, unknown> | null, podUid?: string): string | null {
  if (!live) return null;
  return live.runtime === "cluster" ? runningClusterInstanceId(live, podUid) : runningGceInstanceId(live);
}

function validMmId(value: unknown): string | null {
  return typeof value === "string" && MM_ID_RE.test(value) ? value : null;
}

function activeCoachChannelId(channel: WorkspaceChannel | null): string | null {
  return channel?.archivedAt === null ? validMmId(channel.mattermostChannelId) : null;
}

function workspaceOwnedAndActive(workspace: WorkspaceRecord | null, ownerUid: string): boolean {
  return workspace !== null && workspace.ownerUid === ownerUid && workspace.ownerActive === true;
}

function ownerAssignedAndActive(owner: PlatformUserRecord | null, gatewayId: string, slug: string): boolean {
  return owner !== null && userAllowsInteractiveAccess(owner) && userAssignedToGateway(owner, gatewayId, slug);
}

async function verifyScheduledRun(store: PlatformStateRepositories, input: ScheduleVerifyInput) {
  const parsed = parseAgentId(input.agentId);
  if (parsed.kind !== "coach") return { authorized: false as const, reason: "non_coach_agent" };
  const slug = parsed.username;
  if (input.accountId !== workspaceDefaultAgentMmUsername(slug)) {
    return { authorized: false as const, reason: "account_mismatch" };
  }
  const [workspace, owner, coachDm] = await Promise.all([
    store.workspaces.records.get(slug),
    store.users.records.get(input.ownerUid),
    store.workspaces.channels.get({ workspaceSlug: slug, projectSlug: null }, "coach-dm"),
  ]);
  if (!workspaceOwnedAndActive(workspace, input.ownerUid)) {
    return { authorized: false as const, reason: "workspace_not_owned" };
  }
  if (!ownerAssignedAndActive(owner, input.gatewayId, slug)) {
    return { authorized: false as const, reason: "owner_not_assigned" };
  }
  const ownerMmId = validMmId(owner!.mattermostUserId);
  if (!ownerMmId) return { authorized: false as const, reason: "owner_mattermost_missing" };
  if (input.requesterSenderId !== undefined && input.requesterSenderId !== ownerMmId) {
    return { authorized: false as const, reason: "requester_not_owner" };
  }
  const coachChannelId = activeCoachChannelId(coachDm);
  const routeAllowed = input.routeKind === "user"
    ? input.routeId === ownerMmId
    : coachChannelId !== null && input.routeId === coachChannelId;
  if (!routeAllowed) return { authorized: false as const, reason: "route_not_owner_scoped" };
  return {
    authorized: true as const,
    gatewayId: input.gatewayId,
    agentId: input.agentId,
    slug,
    ownerUid: input.ownerUid,
    ownerMattermostUserId: ownerMmId,
    coachChannelId,
  };
}

function reviewerMatchesOwner(
  reviewer: VmReviewerVerifyInput["reviewer"],
  expectedOwnerUid: string,
  expectedAgentAccountId: string,
  ownerMmId: string | null,
): { ok: true } | { ok: false; reason: string } {
  if (reviewer.userId !== undefined) {
    return reviewer.userId === expectedOwnerUid
      ? { ok: true }
      : { ok: false, reason: "reviewer_not_owner" };
  }
  if (reviewer.channel !== undefined) {
    const matched = reviewer.channel.channel === "mattermost" &&
      reviewer.channel.accountId === expectedAgentAccountId &&
      ownerMmId !== null &&
      reviewer.channel.senderId === ownerMmId;
    return matched ? { ok: true } : { ok: false, reason: "reviewer_not_owner" };
  }
  return { ok: false, reason: "reviewer_missing" };
}

async function verifyVmReviewer(store: PlatformStateRepositories, input: VmReviewerVerifyInput) {
  const parsed = parseAgentId(input.agentId);
  if (parsed.kind !== "coach") return { authorized: false as const, reason: "non_coach_agent" };
  const expectedAccount = mattermostAccountIdForAgentId(input.agentId);
  if (!expectedAccount || input.expectedAgentAccountId !== expectedAccount) {
    return { authorized: false as const, reason: "account_mismatch" };
  }
  const [authorization, fleet, owner, workspace] = await Promise.all([
    readGatewayAuthorizationInStore(store, input.gatewayId),
    store.fleetRegistry.get(input.gatewayId),
    store.users.records.get(input.expectedOwnerUid),
    store.workspaces.records.get(parsed.username),
  ]);
  const gatewayOwnerActive =
    authorization?.gateway.desiredStatus === "running" &&
    authorization.config.ownerUid === input.expectedOwnerUid &&
    workspaceOwnedAndActive(workspace, input.expectedOwnerUid) &&
    ownerAssignedAndActive(owner, input.gatewayId, parsed.username);
  if (!gatewayOwnerActive) return { authorized: false as const, reason: "vm_owner_mismatch" };
  const liveInstanceId = runningRuntimeInstanceId(isPlainObject(fleet) ? fleet : null, input.podUid);
  if (!liveInstanceId || liveInstanceId !== input.expectedComputerInstanceId) {
    return { authorized: false as const, reason: "vm_instance_changed" };
  }
  const liveOwnerMmId = validMmId(owner!.mattermostUserId);
  if (liveOwnerMmId !== input.expectedOwnerMattermostUserId) {
    return { authorized: false as const, reason: "vm_owner_mismatch" };
  }
  const decision = reviewerMatchesOwner(input.reviewer, input.expectedOwnerUid, expectedAccount, liveOwnerMmId);
  if (!decision.ok) return { authorized: false as const, reason: decision.reason };
  return {
    authorized: true as const,
    gatewayId: input.gatewayId,
    ownerUid: input.expectedOwnerUid,
    computerInstanceId: liveInstanceId,
    agentAccountId: expectedAccount,
    ownerMattermostUserId: liveOwnerMmId,
  };
}

export function mountPlatformScheduleAndApprovalLedgerRoutes(
  router: Router,
  store: PlatformStateRepositories,
): void {
  router.post("/schedules/verify", asyncRoute(async (req, res) => {
    const input = parseScheduleVerifyInput(req.body);
    if (!input) {
      res.status(400).json({ error: "invalid_schedule_verification_input" });
      return;
    }
    res.json(await verifyScheduledRun(store, input));
  }));

  router.post("/approvals/verify-vm-reviewer", asyncRoute(async (req, res) => {
    const input = parseVmReviewerInput(req.body);
    if (!input) {
      res.status(400).json({ error: "invalid_vm_reviewer_verification_input" });
      return;
    }
    res.json(await verifyVmReviewer(store, input));
  }));
}
