import { readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import type { FleetRegistryRecord, GatewayRoot, PlatformStateRepositories } from "@octogee/core/platform-state";
import { readVmRuntimeObservation, recordVmHomeCheckpoint } from "../../lib/vm-runtime-observation.js";
import { VM_HOME_CHECKPOINT_CONTENT_TYPE, VM_HOME_CHECKPOINT_KEEP, VM_HOME_CHECKPOINT_MAX_BYTES, vmHomeCheckpointName, isDisposableHomeCheckpoint, sameHomeCheckpoint, resolveGatewayRuntime, type GatewayVmHomeCheckpoint, type GatewayVmHomeState } from "@octogee/shared/types/glm";
import { VmHomeCheckpointError, vmHomeCheckpointPath, vmHomeCheckpointsPrefix, vmHomeCurrentPath, validVmHomeCheckpointName, validSha256 } from "../../lib/vm-home-checkpoint.js";
import { Router, type Request, type Response } from "express";
import { isValidUsername } from "@octogee/shared/types/identity";
import type { FleetBrokerVmHomeCheckpointCommit, FleetBrokerVmHomeCheckpointUrl, FleetBrokerVmHomeDownload, FleetBrokerVmHomePruneResult } from "@octogee/shared/types/fleet-broker";
import { projectGatewayDesiredRootForGateway } from "@octogee/shared/types/gateway-releases";
import { FORBIDDEN, type GatewayBinding, boundGateway } from "./auth.js";
import type { ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { heldCandidateCanBoot } from "./builder-identity.js";
import { finiteNonNegative, objectBody, runBrokered } from "./shared.js";

export function validatedHomeRestore(home: Partial<GatewayVmHomeState> | undefined, res: Response): GatewayVmHomeCheckpoint | undefined | null {
  const expected = home?.restoreCheckpoint;
  if (expected !== undefined && !isDisposableHomeCheckpoint(expected)) {
    res.status(409).json({ error: "home_restore_checkpoint_invalid" });
    return null;
  }
  return expected;
}

function homeCheckpointProtocolValid(coverage: unknown, writerProtocol: unknown): boolean {
  return (coverage === undefined || coverage === "builder-home-v2") && (writerProtocol === undefined || writerProtocol === 2);
}

function vmHomeBindingValid(glm: FleetRegistryRecord | undefined, bound: GatewayBinding, gateway: ReturnType<typeof projectGatewayDesiredRootForGateway>, slug: string): boolean {
  return resolveGatewayRuntime(glm?.runtime) === "gce-vm" && glm?.vm?.instanceId === bound.podUid
    && vmHomeGatewayEligible(gateway, slug, bound.finalHomeCheckpoint === true);
}

type VmHomeScope = { bound: GatewayBinding; slug: string; instanceId: string; ownerUid: string;
  restoreCheckpoint?: GatewayVmHomeCheckpoint; preparing?: true; promotedInstanceId?: string };

function scopedCandidateHome(glm: FleetRegistryRecord | undefined, gateway: GatewayRoot,
  bound: GatewayBinding, restoreCheckpoint: GatewayVmHomeCheckpoint | undefined, res: Response): Partial<VmHomeScope> | null {
  const candidate = readDurableRebuildCandidateHome(glm);
  if (!candidate) return {};
  if (candidate.uid !== gateway.ownerUid || candidate.sourceGatewayId === bound.gatewayId) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  if (candidate.phase === "promoted") return { promotedInstanceId: candidate.instanceId! };
  if (!heldCandidateCanBoot(bound, glm ?? null, candidate, {
    ownerUid: candidate.uid, status: gateway.desiredStatus, restartFence: gateway.runtimeRestartFence, release: gateway.desiredRelease,
  })) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  if (restoreCheckpoint) {
    res.status(409).json({ error: "unexpected_rebuild_home_restore_checkpoint" });
    return null;
  }
  return { preparing: true };
}

async function readVmHomeScope(store: PlatformStateRepositories, slug: string, bound: GatewayBinding & { podUid: string },
  res: Response): Promise<VmHomeScope | null> {
  const [glm, root] = await Promise.all([
    readVmRuntimeObservation(store, bound.gatewayId),
    store.gateways.roots.get(bound.gatewayId),
  ]);
  const gateway = projectGatewayDesiredRootForGateway(root, bound.gatewayId);
  if (!root || !gateway || !vmHomeBindingValid(glm, bound, gateway, slug)) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  const restoreCheckpoint = validatedHomeRestore(glm?.vmHome, res);
  if (restoreCheckpoint === null) return null;
  const candidate = scopedCandidateHome(glm, root, bound, restoreCheckpoint, res);
  if (candidate === null) return null;
  return { bound, slug, instanceId: bound.podUid, ownerUid: gateway.ownerUid as string,
    ...(restoreCheckpoint ? { restoreCheckpoint } : {}), ...candidate };
}

async function requireVmHomeScope(store: PlatformStateRepositories, req: Request, res: Response): Promise<VmHomeScope | null> {
  const bound = boundGateway(req, res);
  if (!bound) return null;
  const slug = typeof req.body?.slug === "string" ? req.body.slug : "";
  if (!isValidUsername(slug)) {
    res.status(400).json({ error: "invalid_slug" });
    return null;
  }
  if (!bound.podUid) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  return readVmHomeScope(store, slug, { ...bound, podUid: bound.podUid }, res);
}

async function requireVmHomeWriter(store: PlatformStateRepositories, req: Request, res: Response): Promise<VmHomeScope | null> {
  const scope = await requireVmHomeScope(store, req, res);
  if (!scope?.preparing) return scope;
  res.status(403).json(FORBIDDEN);
  return null;
}

function vmHomeGatewayEligible(
  gateway: (ReturnType<typeof projectGatewayDesiredRootForGateway> & { retirementClaim?: unknown }) | null,
  slug: string,
  finalHomeCheckpoint: boolean,
): boolean {
  if (gateway === null) return false;
  const lifecycleAdmits = finalHomeCheckpoint
    ? gateway.desiredStatus === "retired"
    : gateway.desiredStatus === "running" && gateway.retireAfter == null && gateway.retirementClaim == null;
  return lifecycleAdmits &&
    gateway.gatewayClass === "isolated" &&
    gateway.builderSlug === slug &&
    typeof gateway.ownerUid === "string";
}

function respondVmHomeError(res: Response, error: unknown): boolean {
  if (!(error instanceof VmHomeCheckpointError)) return false;
  res.status(409).json({ error: error.code });
  return true;
}

export function installVmHomeRoutes(router: Router, deps: ResolvedFleetBrokerRouteDeps): void {
  const { store, createVmHomeSignedUrl, vmHomeStore, now } = deps;

  router.post("/computer-home/checkpoint-url", async (req, res) => {
    const scope = await requireVmHomeWriter(store, req, res);
    if (!scope) return;
    const size = finiteNonNegative(objectBody(req).size);
    if (size === null || size === 0 || size > VM_HOME_CHECKPOINT_MAX_BYTES) {
      res.status(400).json({ error: "invalid_size" });
      return;
    }
    await runBrokered(res, async () => {
      const name = vmHomeCheckpointName(now());
      const upload = await createVmHomeSignedUrl({
        gcsPath: vmHomeCheckpointPath(scope.slug, name),
        action: "write",
        contentType: VM_HOME_CHECKPOINT_CONTENT_TYPE,
        ifGenerationMatch: 0,
      });
      const response: FleetBrokerVmHomeCheckpointUrl = { name, upload };
      res.json(response);
    });
  });

  router.post("/computer-home/commit", async (req, res) => {
    const scope = await requireVmHomeWriter(store, req, res);
    if (!scope) return;
    const body = objectBody(req);
    const name = validVmHomeCheckpointName(body.name);
    const sha256 = validSha256(body.sha256);
    const size = finiteNonNegative(body.size);
    const coverage = body.coverage;
    const writerProtocol = body.writerProtocol;
    const requestedAt = body.requestedAt === null ? null : finiteNonNegative(body.requestedAt);
    if (!homeCheckpointProtocolValid(coverage, writerProtocol)
      || (body.requestedAt !== null && requestedAt === null) || (requestedAt !== null && requestedAt > now())
      || !name || !sha256 || size === null || size === 0 || size > VM_HOME_CHECKPOINT_MAX_BYTES) {
      res.status(400).json({ error: "invalid_checkpoint" });
      return;
    }
    await runBrokered(res, async () => {
      let checkpoint: GatewayVmHomeCheckpoint = { name, size, sha256, instanceId: scope.instanceId, completedAt: now(), ...(coverage === "builder-home-v2" ? { coverage } : {}), ...(writerProtocol === 2 ? { writerProtocol } : {}) };
      try {
        checkpoint = await vmHomeStore.commit({
          checkpointPath: vmHomeCheckpointPath(scope.slug, name),
          currentPath: vmHomeCurrentPath(scope.slug),
          checkpoint,
        });
      } catch (error) {
        if (respondVmHomeError(res, error)) return;
        throw error;
      }
      const home: Pick<GatewayVmHomeState, "lastCheckpoint" | "checkpointAcknowledgedAt"> = { lastCheckpoint: checkpoint, checkpointAcknowledgedAt: requestedAt };
      await recordVmHomeCheckpoint(store, scope.bound.gatewayId, home, { uid: scope.ownerUid, instanceId: scope.instanceId });
      const response: FleetBrokerVmHomeCheckpointCommit = { name, size, sha256, completedAt: checkpoint.completedAt };
      res.json(response);
    });
  });

  router.post("/computer-home/download-url", async (req, res) => {
    const scope = await requireVmHomeScope(store, req, res);
    if (!scope) return;
    if (scope.preparing) {
      res.status(404).json({ error: "no_checkpoint" });
      return;
    }
    await runBrokered(res, async () => {
      const current = await vmHomeStore.readCurrent(vmHomeCurrentPath(scope.slug));
      if (!current) {
        res.status(scope.restoreCheckpoint ? 409 : 404).json({ error: scope.restoreCheckpoint ? "home_restore_checkpoint_unavailable" : "no_checkpoint" });
        return;
      }
      if (!scope.restoreCheckpoint && scope.promotedInstanceId &&
          (scope.promotedInstanceId !== scope.instanceId || current.instanceId !== scope.instanceId)) {
        res.status(404).json({ error: "no_checkpoint" });
        return;
      }
      if (scope.restoreCheckpoint && !sameHomeCheckpoint(scope.restoreCheckpoint, current)) {
        res.status(409).json({ error: "home_restore_checkpoint_mismatch" });
        return;
      }
      const download = await createVmHomeSignedUrl({
        gcsPath: vmHomeCheckpointPath(scope.slug, current.name),
        action: "read",
        ...(current.generation ? { generation: current.generation } : {}),
      });
      const response: FleetBrokerVmHomeDownload = {
        name: current.name,
        size: current.size,
        sha256: current.sha256,
        completedAt: current.completedAt,
        instanceId: current.instanceId,
        ...(current.coverage ? { coverage: current.coverage } : {}),
        ...(current.writerProtocol ? { writerProtocol: current.writerProtocol } : {}),
        ...(current.generation ? { generation: current.generation } : {}),
        download,
      };
      res.json(response);
    });
  });

  router.post("/computer-home/prune", async (req, res) => {
    const scope = await requireVmHomeWriter(store, req, res);
    if (!scope) return;
    await runBrokered(res, async () => {
      const current = await vmHomeStore.readCurrent(vmHomeCurrentPath(scope.slug));
      const deleted = await vmHomeStore.prune({
        checkpointsPrefix: vmHomeCheckpointsPrefix(scope.slug),
        currentName: current?.name ?? null,
        keep: VM_HOME_CHECKPOINT_KEEP,
      });
      const response: FleetBrokerVmHomePruneResult = { deleted };
      res.json(response);
    });
  });
}
