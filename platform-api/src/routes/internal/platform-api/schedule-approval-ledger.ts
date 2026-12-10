import { createHash, randomBytes } from "node:crypto";
import type { Router } from "express";
import { userAllowsInteractiveAccess, userAssignedToGateway } from "@octogee/core/assigned-user";
import { readGatewayAuthorizationInStore } from "@octogee/core/gateway-live-release";
import {
  AlreadyExistsError,
  DuplicateRecordError,
  FenceMismatchError,
  MissingRecordError,
  type PlatformStateRepositories,
  type PlatformUserRecord,
  type WorkspaceChannel,
  type WorkspaceRecord,
} from "@octogee/core/platform-state";
import { isValidGatewayId } from "@octogee/shared/types/glm";
import {
  mattermostAccountIdForAgentId,
  parseAgentId,
  workspaceDefaultAgentMmUsername,
} from "@octogee/shared/types/identity";
import { asyncRoute, isNonEmptyString, isPlainObject, MM_ID_RE, param } from "./shared.js";

const SCHEDULE_JOB_ID_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/u;
const POD_UID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/u;
const COMPUTER_INSTANCE_ID_RE =
  /^(?:gce-vm:\d+|cluster:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$/u;
const VM_APPROVAL_ID_RE = /^[A-Za-z0-9._-]{16,128}$/u;
const VM_APPROVAL_REQUESTER_ID_RE = /^[A-Za-z0-9:._-]{1,128}$/u;
const VM_APPROVAL_PARAMS_HASH_RE = /^[a-f0-9]{64}$/u;
const SCHEDULE_LEDGER_PURPOSE = "owner-automation-schedule";
const VM_APPROVAL_PURPOSE = "vm-computer-approval";
const SCHEDULE_LEDGER_TTL_MS = 3650 * 86_400_000;
const DEFAULT_VM_APPROVAL_TTL_MS = 5 * 60_000;
const MAX_VM_APPROVAL_TTL_MS = 15 * 60_000;

export const VM_APPROVAL_TOOL_NAMES = ["computer", "browser", "nodes"] as const;
export type VmApprovalToolName = (typeof VM_APPROVAL_TOOL_NAMES)[number];

interface ScheduleCoreInput {
  gatewayId: string;
  agentId: string;
  ownerUid: string;
  accountId: string;
  routeKind: "user" | "channel";
  routeId: string;
}

interface ScheduleRegisterInput extends ScheduleCoreInput {
  jobId: string;
}

interface ScheduleVerifyInput extends ScheduleCoreInput {
  jobId?: string;
  requesterSenderId?: string;
}

interface ReviewerChannel {
  channel?: string;
  accountId?: string;
  senderId?: string;
}

interface VmExpectedFacts {
  gatewayId: string;
  agentId: string;
  expectedOwnerUid: string;
  expectedComputerInstanceId: string;
  expectedAgentAccountId: string;
  expectedOwnerMattermostUserId: string | null;
  podUid?: string;
}

interface VmReviewerVerifyInput extends VmExpectedFacts {
  reviewer: {
    userId?: string;
    channel?: ReviewerChannel;
  };
}

interface VmApprovalRecordInput extends VmReviewerVerifyInput {
  approvalId: string;
  toolName: VmApprovalToolName;
  ttlMs: number;
  requesterSenderId?: string;
  paramsHash?: string;
}

export interface VmApprovalGrantConsumeInput extends VmExpectedFacts {
  approvalId: string;
  toolName: VmApprovalToolName;
  requesterSenderId?: string;
  paramsHash?: string;
}

export type VmApprovalVerificationResult =
  | {
      authorized: true;
      gatewayId: string;
      ownerUid: string;
      computerInstanceId: string;
      agentAccountId: string;
      ownerMattermostUserId: string | null;
    }
  | {
      authorized: false;
      reason: string;
    };

export function isVmApprovalToolName(value: unknown): value is VmApprovalToolName {
  return typeof value === "string" && (VM_APPROVAL_TOOL_NAMES as readonly string[]).includes(value);
}

export function isValidVmApprovalId(value: unknown): value is string {
  return typeof value === "string" && VM_APPROVAL_ID_RE.test(value);
}

export function isValidVmApprovalRequesterId(value: unknown): value is string {
  return typeof value === "string" && VM_APPROVAL_REQUESTER_ID_RE.test(value);
}

export function isValidVmApprovalParamsHash(value: unknown): value is string {
  return typeof value === "string" && VM_APPROVAL_PARAMS_HASH_RE.test(value);
}

function canonicalizeValue(value: unknown): unknown {
  if (Array.isArray(value)) {
    return value.map((item) => (item === undefined ? null : canonicalizeValue(item)));
  }
  if (value !== null && typeof value === "object") {
    const sorted: Record<string, unknown> = {};
    for (const key of Object.keys(value as Record<string, unknown>).sort()) {
      const entry = (value as Record<string, unknown>)[key];
      if (entry !== undefined) sorted[key] = canonicalizeValue(entry);
    }
    return sorted;
  }
  return value;
}

export function computeVmApprovalParamsHash(params: Record<string, unknown> | undefined): string {
  const sanitized: Record<string, unknown> = {};
  if (params) {
    for (const [key, entry] of Object.entries(params)) {
      if (key !== "approvalId" && entry !== undefined) sanitized[key] = entry;
    }
  }
  return createHash("sha256").update(JSON.stringify(canonicalizeValue(sanitized))).digest("hex");
}

export function isValidComputerInstanceId(value: unknown): value is string {
  return typeof value === "string" && COMPUTER_INSTANCE_ID_RE.test(value);
}

export function scheduleLedgerTicketId(gatewayId: string, agentId: string, jobId: string): string {
  const digest = createHash("sha256").update(`${gatewayId}\0${agentId}\0${jobId}`).digest("hex");
  return `owner-schedule:${digest}`;
}

export function vmApprovalTicketHash(approvalId: string): string {
  const digest = createHash("sha256").update(approvalId).digest("hex");
  return `vm-approval:${digest}`;
}

function matchOptionalPattern(value: unknown, pattern: RegExp): string | undefined | null {
  if (value === undefined) return undefined;
  return typeof value === "string" && pattern.test(value) ? value : null;
}

function parseScheduleCore(body: Record<string, unknown>): ScheduleCoreInput | null {
  const { gatewayId, agentId, ownerUid, accountId, routeKind, routeId } = body;
  if (typeof gatewayId !== "string" || !isValidGatewayId(gatewayId)) return null;
  if (!isNonEmptyString(agentId) || !isNonEmptyString(ownerUid) || !isNonEmptyString(accountId)) return null;
  if (routeKind !== "user" && routeKind !== "channel") return null;
  if (typeof routeId !== "string" || !MM_ID_RE.test(routeId)) return null;
  return { gatewayId, agentId, ownerUid, accountId, routeKind, routeId };
}

function parseScheduleRegisterInput(body: unknown): ScheduleRegisterInput | null {
  if (!isPlainObject(body)) return null;
  const core = parseScheduleCore(body);
  if (!core) return null;
  const jobId = matchOptionalPattern(body.jobId, SCHEDULE_JOB_ID_RE);
  return typeof jobId === "string" ? { ...core, jobId } : null;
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

function parseVmExpectedFacts(body: Record<string, unknown>): VmExpectedFacts | null {
  const { gatewayId, agentId, expectedOwnerUid, expectedComputerInstanceId, expectedAgentAccountId } = body;
  const validCore =
    typeof gatewayId === "string" && isValidGatewayId(gatewayId) &&
    isNonEmptyString(agentId) && isNonEmptyString(expectedOwnerUid) &&
    isValidComputerInstanceId(expectedComputerInstanceId) &&
    isNonEmptyString(expectedAgentAccountId);
  if (!validCore) return null;
  const expectedOwnerMattermostUserId = parseOptionalMmIdOrNull(body.expectedOwnerMattermostUserId);
  if (expectedOwnerMattermostUserId === undefined) return null;
  const podUid = matchOptionalPattern(body.podUid, POD_UID_RE);
  if (podUid === null) return null;
  return {
    gatewayId,
    agentId,
    expectedOwnerUid,
    expectedComputerInstanceId,
    expectedAgentAccountId,
    expectedOwnerMattermostUserId,
    ...(podUid !== undefined ? { podUid } : {}),
  };
}

function parseVmReviewerInput(body: unknown): VmReviewerVerifyInput | null {
  if (!isPlainObject(body)) return null;
  const facts = parseVmExpectedFacts(body);
  if (!facts) return null;
  const reviewer = parseReviewerObject(body.reviewer);
  return reviewer ? { ...facts, reviewer } : null;
}

function parseVmApprovalTtlMs(raw: unknown): number | null {
  if (raw === undefined) return DEFAULT_VM_APPROVAL_TTL_MS;
  if (typeof raw !== "number" || !Number.isFinite(raw)) return null;
  return raw >= 1_000 && raw <= MAX_VM_APPROVAL_TTL_MS ? Math.floor(raw) : null;
}

function resolveVmApprovalId(raw: unknown): string | null {
  if (raw === undefined) return randomBytes(32).toString("base64url");
  return isValidVmApprovalId(raw) ? raw : null;
}

function parseVmApprovalRecordInput(body: unknown): VmApprovalRecordInput | null {
  if (!isPlainObject(body)) return null;
  const base = parseVmReviewerInput(body);
  const ttlMs = parseVmApprovalTtlMs(body.ttlMs);
  if (!base || ttlMs === null) return null;
  const approvalId = resolveVmApprovalId(body.approvalId);
  if (!approvalId || !isVmApprovalToolName(body.toolName)) return null;
  const requesterSenderId = matchOptionalPattern(body.requesterSenderId, VM_APPROVAL_REQUESTER_ID_RE);
  const paramsHash = matchOptionalPattern(body.paramsHash, VM_APPROVAL_PARAMS_HASH_RE);
  if (requesterSenderId === null || paramsHash === null) return null;
  return {
    ...base,
    approvalId,
    toolName: body.toolName,
    ttlMs,
    ...(requesterSenderId !== undefined ? { requesterSenderId } : {}),
    ...(paramsHash !== undefined ? { paramsHash } : {}),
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

async function resolveOwnerScheduleContext(store: PlatformStateRepositories, input: ScheduleCoreInput) {
  const parsed = parseAgentId(input.agentId);
  if (parsed.kind !== "coach") return { ok: false as const, reason: "non_coach_agent" };
  const slug = parsed.username;
  if (input.accountId !== workspaceDefaultAgentMmUsername(slug)) {
    return { ok: false as const, reason: "account_mismatch" };
  }
  const [workspace, owner, coachDm] = await Promise.all([
    store.workspaces.records.get(slug),
    store.users.records.get(input.ownerUid),
    store.workspaces.channels.get({ workspaceSlug: slug, projectSlug: null }, "coach-dm"),
  ]);
  if (!workspaceOwnedAndActive(workspace, input.ownerUid)) {
    return { ok: false as const, reason: "workspace_not_owned" };
  }
  if (!ownerAssignedAndActive(owner, input.gatewayId, slug)) {
    return { ok: false as const, reason: "owner_not_assigned" };
  }
  const ownerMmId = validMmId(owner!.mattermostUserId);
  if (!ownerMmId) return { ok: false as const, reason: "owner_mattermost_missing" };
  const coachChannelId = activeCoachChannelId(coachDm);
  const routeAllowed = input.routeKind === "user"
    ? input.routeId === ownerMmId
    : coachChannelId !== null && input.routeId === coachChannelId;
  if (!routeAllowed) return { ok: false as const, reason: "route_not_owner_scoped" };
  return { ok: true as const, slug, ownerMmId, coachChannelId };
}

function ledgerMatchesSchedule(
  grant: Readonly<Record<string, unknown>>,
  input: ScheduleVerifyInput,
  ownerMmId: string,
): boolean {
  return grant.purpose === SCHEDULE_LEDGER_PURPOSE &&
    grant.agentId === input.agentId &&
    grant.jobId === input.jobId &&
    grant.accountId === input.accountId &&
    grant.routeKind === input.routeKind &&
    grant.routeId === input.routeId &&
    grant.creatorMattermostUserId === ownerMmId;
}

async function registerScheduledJob(
  store: PlatformStateRepositories,
  input: ScheduleRegisterInput,
  now: number,
) {
  const resolved = await resolveOwnerScheduleContext(store, input);
  if (!resolved.ok) return { registered: false as const, reason: resolved.reason };
  const ticketId = scheduleLedgerTicketId(input.gatewayId, input.agentId, input.jobId);
  try {
    await store.access.gatewayTickets.delete(ticketId);
  } catch (error) {
    if (!(error instanceof MissingRecordError)) throw error;
  }
  await store.access.gatewayTickets.create({
    ticketId,
    uid: input.ownerUid,
    gatewayId: input.gatewayId,
    expiresAt: now + SCHEDULE_LEDGER_TTL_MS,
    grant: {
      purpose: SCHEDULE_LEDGER_PURPOSE,
      version: 1,
      agentId: input.agentId,
      jobId: input.jobId,
      accountId: input.accountId,
      routeKind: input.routeKind,
      routeId: input.routeId,
      creatorMattermostUserId: resolved.ownerMmId,
      registeredAt: now,
    },
  });
  return {
    registered: true as const,
    gatewayId: input.gatewayId,
    agentId: input.agentId,
    jobId: input.jobId,
    ownerUid: input.ownerUid,
  };
}

async function verifyPersistedScheduleEntry(
  store: PlatformStateRepositories,
  input: ScheduleVerifyInput,
  ownerMmId: string,
  now: number,
): Promise<{ ok: true } | { ok: false; reason: string }> {
  const ticketId = scheduleLedgerTicketId(input.gatewayId, input.agentId, input.jobId!);
  const record = await store.access.gatewayTickets.get(ticketId);
  if (!record || record.expiresAt <= now) {
    return { ok: false, reason: "schedule_not_registered" };
  }
  const matches =
    record.uid === input.ownerUid &&
    record.gatewayId === input.gatewayId &&
    ledgerMatchesSchedule(record.grant, input, ownerMmId);
  return matches ? { ok: true } : { ok: false, reason: "schedule_ledger_mismatch" };
}

async function verifyScheduledRun(
  store: PlatformStateRepositories,
  input: ScheduleVerifyInput,
  now: number,
) {
  const resolved = await resolveOwnerScheduleContext(store, input);
  if (!resolved.ok) return { authorized: false as const, reason: resolved.reason };
  if (input.requesterSenderId !== undefined && input.requesterSenderId !== resolved.ownerMmId) {
    return { authorized: false as const, reason: "requester_not_owner" };
  }
  if (input.jobId !== undefined) {
    const ledger = await verifyPersistedScheduleEntry(store, input, resolved.ownerMmId, now);
    if (!ledger.ok) return { authorized: false as const, reason: ledger.reason };
  }
  return {
    authorized: true as const,
    gatewayId: input.gatewayId,
    agentId: input.agentId,
    slug: resolved.slug,
    ownerUid: input.ownerUid,
    ownerMattermostUserId: resolved.ownerMmId,
    coachChannelId: resolved.coachChannelId,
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

async function resolveLiveVmFacts(store: PlatformStateRepositories, input: VmExpectedFacts) {
  const parsed = parseAgentId(input.agentId);
  if (parsed.kind !== "coach") return { ok: false as const, reason: "non_coach_agent" };
  const expectedAccount = mattermostAccountIdForAgentId(input.agentId);
  if (!expectedAccount || input.expectedAgentAccountId !== expectedAccount) {
    return { ok: false as const, reason: "account_mismatch" };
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
  if (!gatewayOwnerActive) return { ok: false as const, reason: "vm_owner_mismatch" };
  const liveInstanceId = runningRuntimeInstanceId(isPlainObject(fleet) ? fleet : null, input.podUid);
  if (!liveInstanceId || liveInstanceId !== input.expectedComputerInstanceId) {
    return { ok: false as const, reason: "vm_instance_changed" };
  }
  const liveOwnerMmId = validMmId(owner!.mattermostUserId);
  if (liveOwnerMmId !== input.expectedOwnerMattermostUserId) {
    return { ok: false as const, reason: "vm_owner_mismatch" };
  }
  return { ok: true as const, liveInstanceId, expectedAccount, liveOwnerMmId };
}

async function verifyVmReviewer(
  store: PlatformStateRepositories,
  input: VmReviewerVerifyInput,
): Promise<VmApprovalVerificationResult> {
  const live = await resolveLiveVmFacts(store, input);
  if (!live.ok) return { authorized: false, reason: live.reason };
  const decision = reviewerMatchesOwner(input.reviewer, input.expectedOwnerUid, live.expectedAccount, live.liveOwnerMmId);
  if (!decision.ok) return { authorized: false, reason: decision.reason };
  return {
    authorized: true,
    gatewayId: input.gatewayId,
    ownerUid: input.expectedOwnerUid,
    computerInstanceId: live.liveInstanceId,
    agentAccountId: live.expectedAccount,
    ownerMattermostUserId: live.liveOwnerMmId,
  };
}

function approvalGrantMatches(
  grant: Readonly<Record<string, unknown>>,
  input: VmApprovalGrantConsumeInput,
  liveInstanceId: string,
  expectedAccount: string,
): boolean {
  const coreMatches = grant.purpose === VM_APPROVAL_PURPOSE &&
    grant.agentId === input.agentId &&
    grant.toolName === input.toolName &&
    grant.computerInstanceId === liveInstanceId &&
    grant.agentAccountId === expectedAccount &&
    grant.approvedByOwnerUid === input.expectedOwnerUid;
  if (!coreMatches) return false;
  if (typeof grant.requesterSenderId === "string" && grant.requesterSenderId !== input.requesterSenderId) {
    return false;
  }
  if (typeof grant.paramsHash === "string" && grant.paramsHash !== input.paramsHash) {
    return false;
  }
  return true;
}

export async function verifyAndConsumeVmApprovalGrant(
  store: PlatformStateRepositories,
  input: VmApprovalGrantConsumeInput,
  now = Date.now(),
): Promise<VmApprovalVerificationResult> {
  const live = await resolveLiveVmFacts(store, input);
  if (!live.ok) return { authorized: false, reason: live.reason };
  const ticketHash = vmApprovalTicketHash(input.approvalId);
  const ticket = await store.access.controlTickets.get(ticketHash);
  if (!ticket) return { authorized: false, reason: "approval_not_found" };
  if (ticket.redeemedAt !== null) return { authorized: false, reason: "approval_already_used" };
  if (ticket.expiresAt <= now) return { authorized: false, reason: "approval_expired" };
  const scopeMatches =
    ticket.gatewayId === input.gatewayId &&
    ticket.uid === input.expectedOwnerUid &&
    approvalGrantMatches(ticket.grant, input, live.liveInstanceId, live.expectedAccount);
  if (!scopeMatches) return { authorized: false, reason: "approval_scope_mismatch" };
  try {
    await store.access.controlTickets.markRedeemed(ticketHash, now, { redeemedAt: null });
  } catch (error) {
    if (error instanceof FenceMismatchError) return { authorized: false, reason: "approval_already_used" };
    throw error;
  }
  return {
    authorized: true,
    gatewayId: input.gatewayId,
    ownerUid: input.expectedOwnerUid,
    computerInstanceId: live.liveInstanceId,
    agentAccountId: live.expectedAccount,
    ownerMattermostUserId: live.liveOwnerMmId,
  };
}

async function recordVmApprovalGrant(
  store: PlatformStateRepositories,
  input: VmApprovalRecordInput,
  now: number,
) {
  const verified = await verifyVmReviewer(store, input);
  if (!verified.authorized) return { status: 200 as const, body: { recorded: false as const, reason: verified.reason } };
  const expiresAt = now + input.ttlMs;
  try {
    await store.access.controlTickets.create({
      ticketHash: vmApprovalTicketHash(input.approvalId),
      gatewayId: input.gatewayId,
      uid: input.expectedOwnerUid,
      createdAt: now,
      expiresAt,
      redeemedAt: null,
      grant: {
        purpose: VM_APPROVAL_PURPOSE,
        version: 1,
        agentId: input.agentId,
        toolName: input.toolName,
        computerInstanceId: verified.computerInstanceId,
        agentAccountId: verified.agentAccountId,
        approvedByOwnerUid: input.expectedOwnerUid,
        ...(input.requesterSenderId !== undefined ? { requesterSenderId: input.requesterSenderId } : {}),
        ...(input.paramsHash !== undefined ? { paramsHash: input.paramsHash } : {}),
      },
    });
  } catch (error) {
    if (error instanceof AlreadyExistsError || error instanceof DuplicateRecordError) {
      return { status: 409 as const, body: { recorded: false as const, reason: "approval_already_exists" } };
    }
    throw error;
  }
  return {
    status: 201 as const,
    body: {
      recorded: true as const,
      approvalId: input.approvalId,
      gatewayId: input.gatewayId,
      ownerUid: input.expectedOwnerUid,
      computerInstanceId: verified.computerInstanceId,
      expiresAt,
    },
  };
}

export function mountPlatformScheduleAndApprovalLedgerRoutes(
  router: Router,
  store: PlatformStateRepositories,
  now: () => number = Date.now,
): void {
  router.post("/schedules/register", asyncRoute(async (req, res) => {
    const input = parseScheduleRegisterInput(req.body);
    if (!input) {
      res.status(400).json({ error: "invalid_schedule_registration_input" });
      return;
    }
    res.json(await registerScheduledJob(store, input, now()));
  }));

  router.delete("/schedules/:gatewayId/:agentId/:jobId", asyncRoute(async (req, res) => {
    const gatewayId = param(req, "gatewayId");
    const agentId = param(req, "agentId");
    const jobId = param(req, "jobId");
    if (!isValidGatewayId(gatewayId) || !isNonEmptyString(agentId) || !SCHEDULE_JOB_ID_RE.test(jobId)) {
      res.status(400).json({ error: "invalid_schedule_revocation_input" });
      return;
    }
    try {
      await store.access.gatewayTickets.delete(scheduleLedgerTicketId(gatewayId, agentId, jobId));
    } catch (error) {
      if (!(error instanceof MissingRecordError)) throw error;
    }
    res.status(204).end();
  }));

  router.post("/schedules/verify", asyncRoute(async (req, res) => {
    const input = parseScheduleVerifyInput(req.body);
    if (!input) {
      res.status(400).json({ error: "invalid_schedule_verification_input" });
      return;
    }
    res.json(await verifyScheduledRun(store, input, now()));
  }));

  router.post("/approvals/vm", asyncRoute(async (req, res) => {
    const input = parseVmApprovalRecordInput(req.body);
    if (!input) {
      res.status(400).json({ error: "invalid_vm_approval_record_input" });
      return;
    }
    const result = await recordVmApprovalGrant(store, input, now());
    res.status(result.status).json(result.body);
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
