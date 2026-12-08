import { isDeepStrictEqual } from "node:util";
import { readDurableRebuildCandidateHome, readDurableRebuildHomeDisk, readDurableRebuildRetiredHome } from "@octogee/core/durable-user-rebuild";
import type { FleetRegistryRecord, PlatformStateStore, PlatformStateTransaction, PlatformUserRecord, UserDeletionJob } from "@octogee/core/platform-state";
import { isUserParkedVm } from "@octogee/shared/types/glm";
import { ownerVmLabels, PARKED_STATUSES, REBUILD_VM_PURPOSE, rebuildVmName } from "../../vm-lifecycle.js";
import type { GatewayVmClient, GatewayVmDescription } from "../compute-vm.js";
import { deletionWriterFencesSettled } from "../native-scheduler-retirement.js";
import { isRetainedRebuildRetirement } from "../rebuild-source-retirement.js";
import { isUserGatewayRetirementProof, type UserGatewayRetirementProof } from "./user-gateway-retirement.js";

export interface RetiredNativeVmScope {
  uid: string;
  deletionId: string;
  retirement: UserGatewayRetirementProof;
}

export type RetiredNativeVmEvidence = "parked" | "absent" | "unverified";

interface NativeVmEvidenceScope extends RetiredNativeVmScope {
  suspensionGatewayId?: string;
}

interface RetiredNativeVmDeps {
  store: PlatformStateStore;
  environment: string;
  vm: Pick<GatewayVmClient, "list" | "describe" | "readAttachedGuestDisks">;
}

interface VmCustody {
  name: string;
  zone: string;
  instanceId: string;
  home: { name: string; id?: string } | null;
  purpose: string;
}

function asCustody(vm: Pick<VmCustody, "name" | "zone"> & { instanceId: string | null }, home: VmCustody["home"], purpose: string): VmCustody | null {
  if (!vm.name || !vm.zone || !vm.instanceId || !/^[1-9]\d{0,19}$/u.test(vm.instanceId)) return null;
  return { name: vm.name, zone: vm.zone, instanceId: vm.instanceId, home, purpose };
}

function parkedOwnerCustody(owner: PlatformUserRecord, gatewayId: string): VmCustody | null {
  const parked = owner.home.computer;
  const home = readDurableRebuildHomeDisk(owner.home.homeDisk);
  if (!isUserParkedVm(parked) || parked.gatewayId !== gatewayId) return null;
  return asCustody({ name: parked.instanceName, zone: parked.zone, instanceId: parked.instanceId }, home, "octogee-computer");
}

type RecordedVm = { name: string; zone: string; instanceId: string };

function rebuildCandidateCustody(runtime: FleetRegistryRecord, scope: RetiredNativeVmScope,
  environment: string, expected: RecordedVm): VmCustody | null {
  const candidate = readDurableRebuildCandidateHome(runtime);
  if (candidate?.uid !== scope.uid || expected.name !== rebuildVmName(environment, scope.uid, scope.retirement.gatewayId)) return null;
  const unfinished = candidate.phase === "preparing" && candidate.instanceId === undefined;
  if (!unfinished && candidate.instanceId !== expected.instanceId) return null;
  const home = candidate.home ?? (candidate.phase === "preparing" ? { name: `${expected.name}-home` } : null);
  return asCustody(expected, home, REBUILD_VM_PURPOSE);
}

function retainedRebuildCustody(runtime: FleetRegistryRecord, scope: RetiredNativeVmScope, environment: string): VmCustody | null {
  const { uid, retirement } = scope;
  const vm = runtime.vm;
  if (!isRetainedRebuildRetirement(runtime, uid) || typeof runtime.retiredAt !== "number" ||
      runtime.retiredAt > retirement.completedAt || !vm?.instanceName || !vm.zone || !vm.instanceId) return null;
  const expected = { name: vm.instanceName, zone: vm.zone, instanceId: vm.instanceId };
  const candidate = rebuildCandidateCustody(runtime, scope, environment, expected);
  if (candidate) return candidate;
  const sourceHome = readDurableRebuildRetiredHome(runtime);
  const source = runtime.vmHome?.durableRebuildRetiredHome as { uid?: unknown; instanceId?: unknown } | undefined;
  if (source?.uid !== uid || source.instanceId !== vm.instanceId || !sourceHome) return null;
  return asCustody(expected, sourceHome, "octogee-computer");
}

async function ownerCanEraseRetiredVm(tx: PlatformStateTransaction, owner: PlatformUserRecord, deletionId: string): Promise<boolean> {
  return owner.accountLifecycle?.deletionId === deletionId &&
    ["deletion_scheduled", "erasing"].includes(owner.accountLifecycle.status) &&
    owner.gateway === null && await deletionWriterFencesSettled(tx, owner);
}

async function suspensionGatewayUnassigned(
  tx: PlatformStateTransaction, gatewayId: string, job: UserDeletionJob, suspensionGatewayId: string,
): Promise<boolean> {
  if (job.currentGatewayId !== suspensionGatewayId || job.version !== 1 || !job.requestedBy?.trim()) return false;
  const [gatewayEmpty, gatewayUsers] = await Promise.all([
    tx.gateways.assignments.isEmpty(gatewayId),
    tx.users.records.listByGateway(gatewayId, { limit: 1 }),
  ]);
  return gatewayEmpty && gatewayUsers.length === 0;
}

async function readCustody(deps: RetiredNativeVmDeps, scope: NativeVmEvidenceScope): Promise<{ custody: VmCustody | null } | null> {
  const { uid, deletionId, retirement } = scope;
  const { gatewayId } = retirement;
  return deps.store.transaction({ label: "customer-deletion.retired-native-vm-custody", readOnly: true }, async tx => {
    const [owner, root, runtime, assignments, job] = await Promise.all([
      tx.users.records.get(uid), tx.gateways.roots.get(gatewayId), tx.fleetRegistry.get(gatewayId),
      tx.gateways.assignments.listForUid(uid), tx.jobs.deletions.get(deletionId),
    ]);
    const jobStatus = scope.suspensionGatewayId ? "suspending" : "hibernating";
    if (root !== null || assignments.length > 0 || job?.uid !== uid || job.status !== jobStatus ||
        !isDeepStrictEqual(job.retiredGatewayProofs?.[gatewayId], retirement)) return null;
    if (scope.suspensionGatewayId && !await suspensionGatewayUnassigned(tx, gatewayId, job, scope.suspensionGatewayId)) return null;
    if (!owner) return runtime === null ? { custody: null } : null;
    if (!await ownerCanEraseRetiredVm(tx, owner, deletionId)) return null;
    return { custody: runtime ? retainedRebuildCustody(runtime, scope, deps.environment) : parkedOwnerCustody(owner, gatewayId) };
  });
}

function stoppedVmMatches(observed: GatewayVmDescription | null, expected: VmCustody, scope: RetiredNativeVmScope, environment: string): boolean {
  if (!observed || !PARKED_STATUSES.has(observed.status)) return false;
  const labels = { ...ownerVmLabels(environment, scope.uid), purpose: expected.purpose,
    "octogee-gateway-id": scope.retirement.gatewayId.toLowerCase() };
  return [observed.instanceId === expected.instanceId, observed.name === expected.name, observed.zone === expected.zone,
    observed.gatewayId === scope.retirement.gatewayId, observed.metadata["octogee-owner-uid"] === scope.uid,
    Object.entries(labels).every(([name, value]) => observed.labels[name] === value)].every(Boolean);
}

async function otherParkedOwnerVmsMatchRetirements(deps: RetiredNativeVmDeps, scope: NativeVmEvidenceScope): Promise<boolean> {
  const remaining = await deps.vm.list({ labels: {
    "octogee-owner-uid": scope.uid.toLowerCase(), "octogee-environment": deps.environment,
  } });
  if (!remaining.length) return true;
  const job = await deps.store.jobs.deletions.get(scope.deletionId);
  if (!job) return false;
  for (const vm of remaining) {
    if (!vm.gatewayId || vm.gatewayId === scope.retirement.gatewayId) return false;
    const proof = job.retiredGatewayProofs?.[vm.gatewayId];
    if (!isUserGatewayRetirementProof(proof) || proof.gatewayId !== vm.gatewayId) return false;
    const otherScope = { ...scope, retirement: proof };
    const other = await readCustody(deps, otherScope);
    if (!other?.custody || !stoppedVmMatches(vm, other.custody, otherScope, deps.environment)) return false;
  }
  return true;
}

async function missingVmEvidence(deps: RetiredNativeVmDeps, scope: NativeVmEvidenceScope,
  custody: VmCustody | null,
): Promise<RetiredNativeVmEvidence> {
  if (!await otherParkedOwnerVmsMatchRetirements(deps, scope)) return "unverified";
  return isDeepStrictEqual(await readCustody(deps, scope), { custody }) ? "absent" : "unverified";
}

export async function readRetiredNativeVmEvidence(deps: RetiredNativeVmDeps, scope: RetiredNativeVmScope): Promise<RetiredNativeVmEvidence> {
  return readNativeVmEvidence(deps, scope);
}

export async function isInactiveRetiredNativeVmForSuspension(
  deps: RetiredNativeVmDeps, uid: string, deletionId: string, gatewayId: string,
): Promise<boolean> {
  const job = await deps.store.jobs.deletions.get(deletionId);
  const proof = job?.retiredGatewayProofs?.[gatewayId];
  if (!isUserGatewayRetirementProof(proof) || proof.gatewayId !== gatewayId || proof.runtime !== "gce-vm") return false;
  const evidence = await readNativeVmEvidence(deps, { uid, deletionId, retirement: proof, suspensionGatewayId: gatewayId });
  return evidence === "parked" || evidence === "absent";
}

async function readNativeVmEvidence(deps: RetiredNativeVmDeps, scope: NativeVmEvidenceScope): Promise<RetiredNativeVmEvidence> {
  const snapshot = await readCustody(deps, scope);
  if (!snapshot) return "unverified";
  const { custody } = snapshot;
  const [listed, direct] = await Promise.all([
    deps.vm.list({ labels: { "octogee-gateway-id": scope.retirement.gatewayId.toLowerCase(), "octogee-environment": deps.environment } }),
    custody ? deps.vm.describe(custody.name, custody.zone) : null,
  ]);
  if (!listed.length && direct === null) return missingVmEvidence(deps, scope, custody);
  if (!custody?.home || listed.length !== 1 || !stoppedVmMatches(listed[0]!, custody, scope, deps.environment) ||
      !stoppedVmMatches(direct, custody, scope, deps.environment)) return "unverified";
  const { name, zone, instanceId, home } = custody;
  const attached = await deps.vm.readAttachedGuestDisks(name, zone, scope.uid, instanceId, home.name);
  if (home.id && attached.homeDiskId !== home.id) return "unverified";
  const current = await deps.vm.describe(name, zone);
  return stoppedVmMatches(current, custody, scope, deps.environment) &&
    isDeepStrictEqual(await readCustody(deps, scope), snapshot) ? "parked" : "unverified";
}
