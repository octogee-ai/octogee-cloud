import { createHash } from "node:crypto";
import { isDeepStrictEqual } from "node:util";
import { parseAgentId } from "@octogee/shared/types/identity";
import { GATEWAY_UNREACHABLE_AFTER_MS, type NativeScheduleCheckpoint } from "@octogee/shared/types/fleet-controller";
import { gatewayVmPodName } from "@octogee/shared/types/glm";
import { sameEphemeralWriter } from "./isolated-gateway-lifecycle/ephemeral-recovery-state.js";
import type {
  EphemeralGatewayWriter, FleetRegistryRecord, GatewayAssignment, GatewayRoot, OperationRecord, PlatformStateStore,
  PlatformStateTransaction, PlatformUserRecord, Stored, UserFenceName, UserFences,
} from "./platform-state/index.js";

const MAX_CHECKPOINT_AGE_MS = 60_000;

export type GatewayCheckpointRefusal =
  | "report_stale" | "gateway_missing" | "user_missing" | "assignment_missing" | "gateway_not_serving"
  | "ephemeral_writer_mismatch" | "vm_writer_mismatch" | "kubernetes_writer_unobserved"
  | "kubernetes_observation_stale" | "kubernetes_writer_mismatch" | "assignment_not_owned"
  | "assignment_not_serving" | "user_fenced" | "foreign_schedules" | "schedule_checkpoint_missing_jobs";

export type GatewayCheckpointResult = "accepted" | GatewayCheckpointRefusal;

function isRecord(value: unknown): value is Record<string, unknown> {
  return !!value && typeof value === "object" && !Array.isArray(value);
}

function isJob(value: unknown): value is NativeScheduleCheckpoint["jobs"][number] {
  return isRecord(value) && typeof value.id === "string" && typeof value.agentId === "string";
}

function isScratch(value: unknown): value is NativeScheduleCheckpoint["scratch"][number] {
  return isRecord(value) && typeof value.jobId === "string" &&
    (value.content === null || typeof value.content === "string") &&
    Number.isSafeInteger(value.revision) && Number.isSafeInteger(value.updatedAtMs) &&
    (value.sourceSha256 === null || typeof value.sourceSha256 === "string");
}

function isIdList(value: unknown): value is string[] {
  return Array.isArray(value) && value.every(id => typeof id === "string" && id.length > 0);
}

export function parseScheduleCheckpoint(value: unknown): NativeScheduleCheckpoint | null {
  if (!isRecord(value) || value.version !== 1 || typeof value.operationId !== "string") return null;
  const { operationId, agentIds, jobs, scratch, retainedJobIds } = value;
  if (!isIdList(agentIds) || !agentIds.length) return null;
  if (!Array.isArray(jobs) || !jobs.every(isJob) || !Array.isArray(scratch) || !scratch.every(isScratch)) return null;
  if (retainedJobIds !== undefined && !isIdList(retainedJobIds)) return null;
  const ids = new Set(jobs.map(job => job.id));
  if (ids.size !== jobs.length || scratch.some(entry => !ids.has(entry.jobId))) return null;
  return { version: 1, operationId, agentIds, jobs, scratch, ...(retainedJobIds ? { retainedJobIds } : {}) };
}

function allowsUserCheckpoint(root: GatewayRoot): boolean {
  const canServe = root.desiredStatus === "running" || (root.gatewayClass === "shared" && root.desiredStatus === "draining");
  return canServe && !root.retirementClaim && !root.runtimeRestartFence;
}

function scheduleWriterRefusal(
  root: GatewayRoot, runtime: FleetRegistryRecord | null, pod: EphemeralGatewayWriter, now: number,
): GatewayCheckpointRefusal | null {
  if (!allowsUserCheckpoint(root)) return "gateway_not_serving";
  if (root.allocation?.ephemeralHomeGiB !== undefined) {
    return !root.ephemeralWriter?.exclusion && sameEphemeralWriter(root.ephemeralWriter, pod) ? null : "ephemeral_writer_mismatch";
  }
  if (runtime?.runtime === "gce-vm") {
    return runtime.vm?.status === "RUNNING" && runtime.vm.instanceId === pod.podUid &&
      gatewayVmPodName(root.gatewayId, pod.podUid) === pod.podName ? null : "vm_writer_mismatch";
  }
  return soleObservedClusterWriterRefusal(runtime?.kubernetes, pod, now);
}

function soleObservedClusterWriterRefusal(
  observation: FleetRegistryRecord["kubernetes"],
  pod: EphemeralGatewayWriter,
  now: number,
): GatewayCheckpointRefusal | null {
  if (observation?.status !== "ready" || observation.totalPods !== 1 || observation.readyPods !== 1) return "kubernetes_writer_unobserved";
  if (observation.observedAt > now || now - observation.observedAt > GATEWAY_UNREACHABLE_AFTER_MS) return "kubernetes_observation_stale";
  const [observed, ...otherPods] = observation.pods ?? [];
  return otherPods.length === 0 && observed?.uid === pod.podUid && observed.name === pod.podName ? null : "kubernetes_writer_mismatch";
}

function schedulesBelongTo(slug: string, snapshot: NativeScheduleCheckpoint): boolean {
  const owns = (id: string) => {
    const agent = parseAgentId(id);
    return agent.kind !== "unknown" && agent.username === slug;
  };
  const agentIds = new Set(snapshot.agentIds);
  return snapshot.agentIds.every(owns) && snapshot.jobs.every(job => agentIds.has(job.agentId));
}

const CARRIED_DECLARATION_PREFIXES = ["octogee:transfer:", "octogee:coach-monitor:", "octogee:owner-automation:"];

function carriedDeclaration(key: unknown): key is string {
  return typeof key === "string" && CARRIED_DECLARATION_PREFIXES.some(prefix => key.startsWith(prefix));
}

function transferDeclaration(agentId: string, jobId: string): string {
  return "octogee:transfer:" + createHash("sha256").update(JSON.stringify([agentId, jobId])).digest("hex");
}

function keepsEveryJob(stored: NativeScheduleCheckpoint, next: NativeScheduleCheckpoint): boolean {
  return stored.jobs.every(job => {
    const transferred = transferDeclaration(job.agentId, job.id);
    return next.jobs.some(candidate => candidate.agentId === job.agentId && (candidate.id === job.id ||
      candidate.declarationKey === transferred ||
      (carriedDeclaration(job.declarationKey) && candidate.declarationKey === job.declarationKey)));
  });
}

function unchangedReport(stored: PlatformUserRecord["scheduleCheckpoint"], input: CheckpointRequest): boolean {
  return !!stored && stored.gatewayId === input.gatewayId && stored.assignmentEpoch === input.assignmentEpoch &&
    stored.podUid === input.pod.podUid && isDeepStrictEqual(stored.snapshot, input.snapshot);
}

function dropsRecordedJobs(stored: PlatformUserRecord["scheduleCheckpoint"], input: CheckpointRequest): boolean {
  if (!stored || stored.gatewayId !== input.gatewayId || stored.assignmentEpoch !== input.assignmentEpoch) return false;
  if (stored.podUid === input.pod.podUid) return false;
  const recorded = parseScheduleCheckpoint(stored.snapshot);
  return !!recorded && !keepsEveryJob(recorded, input.snapshot);
}

interface GatewayCheckpointScope {
  store: PlatformStateStore;
  gatewayId: string;
  uid: string;
  assignmentEpoch: number;
  pod: EphemeralGatewayWriter;
  now: number;
  observedAt: number;
}

interface CheckpointRequest extends GatewayCheckpointScope {
  snapshot: NativeScheduleCheckpoint;
}

type GatewayWriterScope = Omit<GatewayCheckpointScope, "observedAt">;

function ownsAssignment(user: PlatformUserRecord, assignment: GatewayAssignment, input: GatewayWriterScope): boolean {
  return !!user.slug && user.gateway?.gatewayId === input.gatewayId &&
    assignment.slug === user.slug && assignment.epoch === input.assignmentEpoch;
}

function completedOwnRetirement(
  user: PlatformUserRecord, retirement: Record<string, unknown>,
): retirement is Record<string, unknown> & { returnOperationId: string } {
  const { uid, slug, completedAt, cutoverCommittedAt, returnOperationId } = retirement;
  return uid === user.uid && slug === user.slug && typeof returnOperationId === "string" && returnOperationId.length > 0 &&
    typeof cutoverCommittedAt === "number" && Number.isFinite(cutoverCommittedAt) && cutoverCommittedAt > 0 &&
    typeof completedAt === "number" && Number.isFinite(completedAt) && completedAt >= cutoverCommittedAt;
}

function returnOperationCompletes(operation: OperationRecord | null, retirement: Record<string, unknown>): boolean {
  if (operation === null) return true;
  return operation.kind === "migrate-user" && operation.status === "succeeded" &&
    operation.cutoverCommittedAt === retirement.cutoverCommittedAt && operation.input?.uid === retirement.uid &&
    operation.input.fromGatewayId === retirement.sourceGatewayId && operation.input.toGatewayId === retirement.sharedGatewayId;
}

export function unsettledUserFences(fences: UserFences): UserFenceName[] {
  const { runtimeReset, ...others } = fences;
  const names = Object.keys(others) as UserFenceName[];
  return runtimeReset === undefined || runtimeReset.status === "acknowledged" ? names : [...names, "runtimeReset"];
}

async function activeFences(tx: PlatformStateTransaction, user: PlatformUserRecord): Promise<UserFenceName[]> {
  const { pendingNativeSchedulerRetirement: retirement, ...fences } = user.fences;
  const dormant = retirement === undefined || (completedOwnRetirement(user, retirement) &&
    returnOperationCompletes(await tx.journal.operations.get(retirement.returnOperationId), retirement));
  return [...unsettledUserFences(fences), ...(dormant ? [] : ["pendingNativeSchedulerRetirement" as const])];
}

type CheckpointOwner = { user: Stored<PlatformUserRecord>; assignment: GatewayAssignment };

async function checkpointOwner(
  tx: PlatformStateTransaction, input: GatewayWriterScope,
): Promise<CheckpointOwner | GatewayCheckpointRefusal> {
  const { gatewayId, uid } = input;
  const [root, runtime, user, assignment] = await Promise.all([
    tx.gateways.roots.get(gatewayId), tx.fleetRegistry.get(gatewayId),
    tx.users.records.get(uid), tx.gateways.assignments.get(gatewayId, uid),
  ]);
  if (!root) return "gateway_missing";
  if (!user) return "user_missing";
  if (!assignment) return "assignment_missing";
  const refusal = scheduleWriterRefusal(root, runtime, input.pod, input.now) ??
    (ownsAssignment(user, assignment, input) ? null : "assignment_not_owned");
  return refusal ?? { user, assignment };
}

function staleReport({ observedAt, now }: GatewayCheckpointScope): boolean {
  return !Number.isSafeInteger(observedAt) || observedAt > now + 5_000 || now - observedAt > MAX_CHECKPOINT_AGE_MS;
}

function alreadyCaptured(
  last: { gatewayId: string; assignmentEpoch: number; observedAt: number } | undefined,
  input: GatewayCheckpointScope,
): boolean {
  return last?.gatewayId === input.gatewayId && last.assignmentEpoch === input.assignmentEpoch &&
    last.observedAt >= input.observedAt;
}

export async function recordGatewayScheduleCheckpoint(input: CheckpointRequest): Promise<GatewayCheckpointResult> {
  const { store, gatewayId, uid, assignmentEpoch, observedAt, snapshot } = input;
  if (staleReport(input)) return "report_stale";
  return store.transaction({ label: "gateway-schedule-checkpoint.record" }, async (tx): Promise<GatewayCheckpointResult> => {
    const owner = await checkpointOwner(tx, input);
    if (typeof owner === "string") return owner;
    const { user, assignment } = owner;
    if (assignment.state !== "serving") return "assignment_not_serving";
    if ((await activeFences(tx, user)).length) return "user_fenced";
    if (!schedulesBelongTo(assignment.slug, snapshot)) return "foreign_schedules";
    if (alreadyCaptured(user.scheduleCheckpoint, input) || unchangedReport(user.scheduleCheckpoint, input)) return "accepted";
    if (dropsRecordedJobs(user.scheduleCheckpoint, input)) return "schedule_checkpoint_missing_jobs";
    await tx.users.records.patch(uid, {
      scheduleCheckpoint: { gatewayId, assignmentEpoch, observedAt, snapshot, podUid: input.pod.podUid },
    }, { revision: user.revision, gatewayId });
    return "accepted";
  });
}


export type GatewayScheduleRestoreRefusal =
  GatewayCheckpointRefusal | "gateway_not_shared" | "schedule_transfer_unresolved" | "nothing_to_restore";

export type GatewayScheduleRestore = { snapshot: NativeScheduleCheckpoint } | GatewayScheduleRestoreRefusal;

export function scheduleRestoreOperationId(gatewayId: string, uid: string, assignmentEpoch: number, podUid: string): string {
  return `restore-${createHash("sha256").update(JSON.stringify([gatewayId, uid, assignmentEpoch, podUid])).digest("hex").slice(0, 32)}`;
}

export async function readGatewayScheduleRestore(input: GatewayWriterScope): Promise<GatewayScheduleRestore> {
  const { store, gatewayId, uid, assignmentEpoch, pod } = input;
  return store.transaction({ label: "gateway-schedule-checkpoint.restore" }, async (tx): Promise<GatewayScheduleRestore> => {
    const owner = await checkpointOwner(tx, input);
    if (typeof owner === "string") return owner;
    const { user, assignment } = owner;
    if ((await tx.gateways.roots.get(gatewayId))?.gatewayClass !== "shared") return "gateway_not_shared";
    if (assignment.state !== "serving") return "assignment_not_serving";
    if ((await activeFences(tx, user)).length) return "user_fenced";
    if ((await tx.users.scheduleTransfers.listUnrestored()).some(row => row.uid === uid)) return "schedule_transfer_unresolved";
    const stored = user.scheduleCheckpoint;
    const recorded = stored && parseScheduleCheckpoint(stored.snapshot);
    if (!stored || !recorded || stored.gatewayId !== gatewayId || stored.assignmentEpoch !== assignmentEpoch ||
        stored.podUid === pod.podUid || !recorded.jobs.length || !schedulesBelongTo(assignment.slug, recorded)) {
      return "nothing_to_restore";
    }
    const { retainedJobIds: _retained, ...portable } = recorded;
    return { snapshot: { ...portable, operationId: scheduleRestoreOperationId(gatewayId, uid, assignmentEpoch, pod.podUid) } };
  });
}

export function parseWorkspaceCheckpoint(value: unknown): Readonly<Record<string, string>> | null {
  if (!isRecord(value) || typeof value.workspace !== "string") return null;
  const entries = Object.entries(value);
  if (!entries.length || !entries.every(([repo, commit]) =>
    /^[a-z0-9][a-z0-9._-]{0,127}$/u.test(repo) && typeof commit === "string" && /^[0-9a-f]{40}$/u.test(commit)
  )) return null;
  return Object.fromEntries(entries) as Record<string, string>;
}

export async function recordGatewayWorkspaceCheckpoint(
  input: GatewayCheckpointScope & { commits: Readonly<Record<string, string>> },
): Promise<GatewayCheckpointResult> {
  const { store, gatewayId, uid, assignmentEpoch, observedAt, commits } = input;
  if (staleReport(input)) return "report_stale";
  return store.transaction({ label: "gateway-workspace-checkpoint.record" }, async (tx): Promise<GatewayCheckpointResult> => {
    const owner = await checkpointOwner(tx, input);
    if (typeof owner === "string") return owner;
    const { user, assignment } = owner;
    if (assignment.state !== "serving" && assignment.state !== "quiescing") return "assignment_not_serving";
    if ((await activeFences(tx, user)).some(fence => fence !== "migration")) return "user_fenced";
    if (alreadyCaptured(user.workspaceCheckpoint, input)) return "accepted";
    await tx.users.records.patch(uid, {
      workspaceCheckpoint: { gatewayId, assignmentEpoch, observedAt, commits },
    }, { revision: user.revision, gatewayId });
    return "accepted";
  });
}
