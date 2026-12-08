import { readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import { heldCandidateCanBoot } from "./builder-identity.js";
import { builderActivateOperationId } from "@octogee/shared/types/isolated-operation-ids";
import { CHECKPOINT_CURSOR_HEADER, createVmCheckpointWaiter, vmCheckpointCursor, vmRuntimeCheckpointSignal } from "../../lib/vm-checkpoint-watch.js";
import type { PlatformUserRecord, FleetRegistryRecord, GatewayRoot, PlatformStateRepositories } from "@octogee/core/platform-state";
import { readVmRuntimeObservation, recordVmDiskObservation, recordVmBootRecovery, recordVmImageObservation, persistVmPreemptionNotice } from "../../lib/vm-runtime-observation.js";
import { isGatewayVmDiskSample, isGatewayVmBootRecoverySample, isGatewayVmImageSample, homeCheckpointOutstanding, type GatewayVmRuntimeRequest, type GatewayVmRuntimeResponse } from "@octogee/shared/types/glm";
import { Router, type Request, type Response } from "express";
import { logger } from "@octogee/core/http/logging";
import { FORBIDDEN, type GatewayBinding, boundGateway } from "./auth.js";
import type { ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { objectBody } from "./shared.js";
import { validatedHomeRestore } from "./vm-home.js";

async function recordVmDiskReport(
  deps: ResolvedFleetBrokerRouteDeps,
  req: Request,
  res: Response,
  bound: GatewayBinding,
  observation: FleetRegistryRecord | undefined,
): Promise<boolean> {
  const disk = (req.body as Partial<GatewayVmRuntimeRequest> | undefined)?.disk;
  if (disk === undefined) return true;
  if (!isGatewayVmDiskSample(disk)) {
    res.status(400).json({ error: "invalid_disk_sample" });
    return false;
  }
  if (!bound.podUid || observation?.vm?.instanceId !== bound.podUid) return true;
  try {
    await recordVmDiskObservation(deps.store, bound.gatewayId, observation?.vmDisk, { ...disk, instanceId: bound.podUid, observedAt: deps.now() });
  } catch (error) {
    logger.error("[fleet-broker] VM disk observation failed", { gatewayId: bound.gatewayId, error });
  }
  return true;
}

async function recordVmPreemptionNotice(
  deps: ResolvedFleetBrokerRouteDeps,
  req: Request,
  res: Response,
  bound: GatewayBinding,
  observation: FleetRegistryRecord | undefined,
): Promise<boolean> {
  const preempted = (req.body as Partial<GatewayVmRuntimeRequest> | undefined)?.preempted;
  if (preempted === undefined) return true;
  if (preempted !== true) {
    res.status(400).json({ error: "invalid_preemption_notice" });
    return false;
  }
  if (!bound.podUid || observation?.vm?.instanceId !== bound.podUid) return true;
  logger.warn("[fleet-broker] VM announced its Spot preemption", { gatewayId: bound.gatewayId, instanceId: bound.podUid });
  try {
    await persistVmPreemptionNotice(deps.store, bound.gatewayId, { instanceId: bound.podUid, announcedAt: deps.now() });
  } catch (error) {
    logger.error("[fleet-broker] VM preemption notice not recorded", { gatewayId: bound.gatewayId, error });
    res.status(503).json({ error: "preemption_notice_unrecorded" });
    return false;
  }
  return true;
}

async function recordVmImageReport(
  deps: ResolvedFleetBrokerRouteDeps,
  req: Request,
  res: Response,
  bound: GatewayBinding,
): Promise<boolean> {
  const images = (req.body as Partial<GatewayVmRuntimeRequest> | undefined)?.images;
  if (images === undefined) return true;
  if (!isGatewayVmImageSample(images)) {
    res.status(400).json({ error: "invalid_image_sample" });
    return false;
  }
  if (!bound.podUid) return true;
  const containers = images.containers.map(({ name, imageReference, digests, running }) => ({ name, imageReference, digests, running }));
  try {
    await recordVmImageObservation(deps.store, bound.gatewayId, { containers, instanceId: bound.podUid, observedAt: deps.now() });
  } catch (error) {
    logger.error("[fleet-broker] VM image observation failed", { gatewayId: bound.gatewayId, error });
    res.status(503).json({ error: "image_observation_unrecorded" });
    return false;
  }
  return true;
}

async function recordVmBootRecoveryReport(deps: ResolvedFleetBrokerRouteDeps, req: Request, res: Response, bound: GatewayBinding, bundleVersion: string): Promise<boolean> {
  const sample = (req.body as Partial<GatewayVmRuntimeRequest> | undefined)?.bootRecovery;
  if (sample === undefined) return true;
  if (!isGatewayVmBootRecoverySample(sample)) { res.status(400).json({ error: "invalid_boot_recovery_sample" }); return false; }
  if (!bound.podUid || sample.ready && sample.bundleVersion !== bundleVersion) return true;
  const { currentPointId, retainedPoints, ready, freeBytes } = sample;
  try {
    await recordVmBootRecovery(deps.store, bound.gatewayId, { currentPointId, retainedPoints, ready, freeBytes, bundleVersion: sample.bundleVersion, instanceId: bound.podUid, observedAt: deps.now() });
  } catch (error) {
    logger.error("[fleet-broker] VM boot recovery observation failed", { gatewayId: bound.gatewayId, error });
    res.status(503).json({ error: "boot_recovery_unrecorded" }); return false;
  }
  return true;
}

function ownerIsActivatingOnVm(
  owner: PlatformUserRecord | null,
  gateway: GatewayRoot,
  allocation: NonNullable<GatewayRoot["allocation"]>,
): boolean {
  const lease = owner?.activationLease;
  if (!owner?.slug || owner.uid !== gateway.ownerUid || !lease || !lease.sourceGatewayId) return false;
  if (![
    lease.leaseId === allocation.leaseId,
    lease.generation === allocation.generation,
    lease.targetGatewayId === gateway.gatewayId,
    lease.builderSlug === gateway.builderSlug || lease.builderSlug === undefined,
    owner.slug === gateway.builderSlug,
    lease.sourceGatewayId !== gateway.gatewayId,
    owner.gateway?.gatewayId === lease.sourceGatewayId,
    lease.activeAt === undefined,
  ].every(Boolean)) return false;

  const activatesHere = lease.activationOperationId === builderActivateOperationId(gateway.gatewayId, allocation.generation);
  return lease.status === "provisioning" && (lease.activationOperationId === undefined || activatesHere)
    || lease.status === "activating" && activatesHere;
}

async function sourceAssignmentStillServes(
  store: PlatformStateRepositories,
  owner: PlatformUserRecord,
): Promise<boolean> {
  const lease = owner.activationLease;
  if (!lease?.sourceGatewayId || !Number.isSafeInteger(lease.sourceAssignmentEpoch)) return false;
  const source = await store.gateways.assignments.get(lease.sourceGatewayId, owner.uid);
  return source?.uid === owner.uid && source.slug === owner.slug && source.gatewayId === lease.sourceGatewayId &&
    source.state === "serving" && source.epoch === lease.sourceAssignmentEpoch;
}

async function ownerActivationDefersCheckpoint(
  store: PlatformStateRepositories,
  gateway: GatewayRoot,
  allocation: NonNullable<GatewayRoot["allocation"]>,
): Promise<boolean> {
  const owner = await store.users.records.get(allocation.claimedByUid);
  if (!owner || !ownerIsActivatingOnVm(owner, gateway, allocation)) return false;
  return owner.activationLease?.builderSlug !== undefined || sourceAssignmentStillServes(store, owner);
}

async function shouldDeferScheduledVmCheckpoint(
  store: PlatformStateRepositories,
  bound: GatewayBinding,
  runtime: FleetRegistryRecord | undefined,
): Promise<boolean> {
  if (!bound.podUid || runtime?.runtime !== "gce-vm" || runtime.vm?.instanceId !== bound.podUid) return false;
  if (runtime.lifecycle === "provisioning") return true;
  const gateway = await store.gateways.roots.get(bound.gatewayId);
  const allocation = gateway?.allocation;
  if (gateway?.gatewayClass !== "isolated" || gateway.desiredStatus !== "running" ||
      allocation?.kind !== "disposable-builder" || !gateway.ownerUid || gateway.ownerUid !== allocation.claimedByUid) return false;
  return ownerActivationDefersCheckpoint(store, gateway, allocation);
}

async function respondVmCheckpointWait(
  waitForChange: ReturnType<typeof createVmCheckpointWaiter>, res: Response, bound: GatewayBinding, cursor: string,
): Promise<void> {
  if (!bound.podUid) { res.status(403).json(FORBIDDEN); return; }
  if (!/^[a-f0-9]{64}$/.test(cursor)) { res.status(400).json({ error: "invalid_checkpoint_cursor" }); return; }
  const disconnected = new AbortController();
  const close = () => disconnected.abort();
  res.once("close", close);
  try {
    const result = await waitForChange({
      gatewayId: bound.gatewayId, instanceId: bound.podUid, cursor, signal: disconnected.signal,
    });
    if (disconnected.signal.aborted) return;
    if (result === "unbound") { res.status(403).json(FORBIDDEN); return; }
    res.set("cache-control", "no-store").set(CHECKPOINT_CURSOR_HEADER, cursor).status(result === "changed" ? 200 : 204).end();
  } finally {
    res.off("close", close);
  }
}

async function heldRuntimeCheckpointSignal(
  store: PlatformStateRepositories, bound: GatewayBinding, observation: FleetRegistryRecord | undefined, res: Response,
): Promise<GatewayVmRuntimeResponse["homeCheckpoint"] | false | undefined> {
  const candidate = readDurableRebuildCandidateHome(observation);
  if (candidate?.phase !== "preparing") return undefined;
  const root = await store.gateways.roots.get(bound.gatewayId);
  if (!root || root.ownerUid === null || root.gatewayClass !== "isolated" || root.retirementClaim != null ||
      !heldCandidateCanBoot(bound, observation ?? null, candidate, {
        ownerUid: root.ownerUid, status: root.desiredStatus, restartFence: root.runtimeRestartFence, release: root.desiredRelease,
      })) {
    res.status(403).json(FORBIDDEN);
    return false;
  }
  if (observation?.vmHome?.restoreCheckpoint !== undefined) {
    res.status(409).json({ error: "unexpected_rebuild_home_restore_checkpoint" });
    return false;
  }
  return { requestedAt: null, completedAt: null, deferScheduled: true };
}

async function readRuntimeBundleCheckpoint(
  store: PlatformStateRepositories, bound: GatewayBinding,
  { observation, bundle }: { observation: FleetRegistryRecord | undefined; bundle: GatewayVmRuntimeResponse["bundle"] },
  req: Request, res: Response,
): Promise<GatewayVmRuntimeResponse | null> {
  const held = await heldRuntimeCheckpointSignal(store, bound, observation, res);
  if (held === false) return null;
  if (held) {
    if (bundle.homeRestoreCheckpoint !== undefined) {
      res.status(409).json({ error: "unexpected_rebuild_home_restore_checkpoint" });
      return null;
    }
    return { bundle, homeCheckpoint: held };
  }
  const home = observation?.vmHome;
  const restoreCheckpoint = validatedHomeRestore(home, res);
  if (restoreCheckpoint === null) return null;
  const deferScheduled = objectBody(req).checkScheduledHomeCheckpoint === true && !homeCheckpointOutstanding(home) &&
    await shouldDeferScheduledVmCheckpoint(store, bound, observation);
  return {
    bundle: { ...bundle, ...(restoreCheckpoint ? { homeRestoreCheckpoint: restoreCheckpoint } : {}) },
    homeCheckpoint: { ...vmRuntimeCheckpointSignal(home), ...(deferScheduled ? { deferScheduled: true } : {}) },
  };
}

export function installVmRuntimeRoutes(router: Router, deps: ResolvedFleetBrokerRouteDeps): void {
  const { store } = deps;
  const waitForChange = createVmCheckpointWaiter(store);
  router.post("/vm-runtime", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const cursor = req.get(CHECKPOINT_CURSOR_HEADER);
    if (cursor !== undefined) {
      await respondVmCheckpointWait(waitForChange, res, bound, cursor);
      return;
    }
    const [stored, observation] = await Promise.all([
      store.gateways.vmRuntime.get(bound.gatewayId),
      readVmRuntimeObservation(store, bound.gatewayId),
    ]);
    if (!stored) {
      res.status(404).json({ error: "vm_runtime_not_rendered" });
      return;
    }
    const { revision: _revision, ...bundle } = stored;
    if (!(await recordVmBootRecoveryReport(deps, req, res, bound, bundle.version))) return;
    if (!(await recordVmImageReport(deps, req, res, bound))) return;
    if (!(await recordVmPreemptionNotice(deps, req, res, bound, observation))) return;
    if (!(await recordVmDiskReport(deps, req, res, bound, observation))) return;
    const response = await readRuntimeBundleCheckpoint(store, bound, { observation, bundle }, req, res);
    if (!response) return;
    const checkpointCursor = vmCheckpointCursor(observation, bound.podUid);
    if (checkpointCursor !== null) res.set(CHECKPOINT_CURSOR_HEADER, checkpointCursor);
    res.set("cache-control", "no-store");
    res.json(response);
  });
}
