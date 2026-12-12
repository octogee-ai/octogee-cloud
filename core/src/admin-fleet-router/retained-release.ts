import type { Router } from "express";
import type { AdminFleetMutationRunner, FleetRouterDeps } from "../admin-fleet-router.js";
import { resolveImmutableGatewayRelease } from "../artifact-registry.js";
import { builderHasDurableReleaseSelection } from "../environment-builder-rollout.js";
import { verifiedLiveGuest } from "../gateway-release-assessment.js";
import { readGatewayReleaseRows } from "../fleet-state-sections.js";
import { parkedHomeUnderSnapshotCustody } from "../parked-home-archive.js";
import type { GatewayRoot } from "../platform-state/gateways.js";
import type { PlatformStateTransaction } from "../platform-state/store.js";
import { ADMIN_FLEET_REQUEST_REASON, type ActorRequest, isPlainRecord } from "./shared.js";

async function lastEnvironmentPrewarm(tx: PlatformStateTransaction, uid: string, gatewayId?: string) {
  if (!gatewayId) return null;
  const operations = await tx.journal.operations.listForUid(uid, { kind: "prewarm-gateway" });
  const [op] = operations.filter(op => op.gatewayId === gatewayId && op.input.environmentRollout === true &&
    op.input.mode === "guest-release").sort((a, b) => b.createdAt - a.createdAt);
  if (!op || op.status !== "succeeded" || op.output?.prewarmState !== "parked") return null;
  const { release, instanceId, bootDiskId, homeDiskId, guestVerifiedAt } = op.output;
  return {
    operationId: op.id, gatewayId, generation: op.input.generation, sourceSha: op.input.sourceSha,
    release, instanceId, bootDiskId, homeDiskId, guestVerifiedAt,
  };
}

async function retainedRelease(tx: PlatformStateTransaction, uid: string) {
  const user = await tx.users.records.get(uid);
  if (!user) return null;
  const [owned, assignments, serving, durableSelection, prewarm] = await Promise.all([
    tx.gateways.roots.list({ gatewayClass: "isolated", ownerUid: uid }),
    tx.gateways.assignments.listForUid(uid),
    user.gateway && tx.gateways.roots.get(user.gateway.gatewayId),
    builderHasDurableReleaseSelection(tx, uid),
    lastEnvironmentPrewarm(tx, uid, user.activationLease?.targetGatewayId ?? undefined),
  ]);
  const roots = owned.filter(root => root.desiredStatus !== "retired");
  if (serving?.gatewayClass === "shared") roots.push(serving);
  const [rows, gateways, registry] = await Promise.all([
    readGatewayReleaseRows(tx.gateways, roots),
    Promise.all(roots.map(async root => ({
      gatewayId: root.gatewayId, gatewayClass: root.gatewayClass, desiredStatus: root.desiredStatus,
      ownerUid: root.ownerUid, allocation: root.allocation, latestRelease: root.latestRelease,
      liveRelease: root.liveRelease, desiredRelease: root.desiredRelease,
      ...(root.gatewayClass === "isolated" ? { assignmentCount: (await tx.gateways.assignments.list(root.gatewayId)).length } : {}),
    }))),
    Promise.all(roots.map(({ gatewayId }) => tx.fleetRegistry.get(gatewayId))),
  ]);
  const runtimes = rows.map((row, index) => {
    const runtime = registry[index];
    const vm = runtime?.vm;
    return {
      gatewayId: row.root.gatewayId, installed: verifiedLiveGuest(row, runtime, Date.now()),
      vmImages: runtime?.vmImages, openclawHealthyBuild: runtime?.openclawHealthyBuild,
      vm: vm && { instanceName: vm.instanceName, instanceId: vm.instanceId, status: vm.status, startedAt: vm.startedAt },
    };
  });
  const lease = user.activationLease;
  return {
    user: {
      uid, durableSelection, homeArchived: parkedHomeUnderSnapshotCustody(user), slug: user.slug, managedBy: user.openclaw.managedBy,
      gateway: user.gateway && { gatewayId: user.gateway.gatewayId },
      activationLease: lease && {
        leaseId: lease.leaseId, generation: lease.generation, targetGatewayId: lease.targetGatewayId,
        status: lease.status, returnRequestedBy: lease.returnRequestedBy, returnRequestedAt: lease.returnRequestedAt,
      },
    },
    prewarm, gateways, runtimes, assignments: assignments.map(({ uid, gatewayId, state }) => ({ uid, gatewayId, state })),
    gatewayReleases: Object.fromEntries(rows.map(({ root, summary }) => [root.gatewayId, summary])),
  };
}

function ownsLease(root: GatewayRoot | null, uid: string, leaseId: string, generation: number) {
  const allocation = root?.allocation;
  return root?.gatewayClass === "isolated" && root.ownerUid === uid && !root.retirementClaim &&
    allocation?.kind === "disposable-builder" && allocation.claimedByUid === uid &&
    allocation.generation === generation && allocation.leaseId === leaseId;
}

async function requestReturn(tx: PlatformStateTransaction, uid: string, leaseId: string, generation: number, actor?: string) {
  const user = await tx.users.records.get(uid);
  if (!user) return "missing";
  const lease = user.activationLease;
  if (!lease || lease.leaseId !== leaseId || lease.generation !== generation || lease.status !== "active" ||
      !lease.targetGatewayId || user.gateway?.gatewayId !== lease.targetGatewayId) return "conflict";
  const [root, assignment] = await Promise.all([
    tx.gateways.roots.get(lease.targetGatewayId), tx.gateways.assignments.get(lease.targetGatewayId, uid),
  ]);
  if (!ownsLease(root, uid, leaseId, generation) || assignment?.state !== "serving") return "conflict";
  if (!actor) return null;
  if (lease.returnRequestedAt != null) return "adopted";
  await tx.users.records.patchActivationLease(uid, {
    returnRequestedAt: Date.now(), returnRequestedBy: actor,
  }, { leaseId, generation });
  return "requested";
}

export function addRetainedReleaseRoutes(router: Router, deps: FleetRouterDeps, journal: AdminFleetMutationRunner): void {
  router.get("/users/:uid/retained-release", async (req, res, next) => {
    try {
      const { uid } = req.params;
      const sha = req.query.targetSourceSha;
      const resolved = sha === undefined ? undefined : await resolveImmutableGatewayRelease(deps, sha);
      if (resolved && "error" in resolved) {
        res.status(resolved.error.status).json(resolved.error.body);
        return;
      }
      const snapshot = await deps.store.transaction({ label: "admin.retained-release", readOnly: true }, tx => retainedRelease(tx, uid));
      if (!snapshot) {
        res.status(404).json({ error: "Unknown user" });
        return;
      }
      const release = resolved?.ok;
      res.set("Cache-Control", "no-store").json({ ...snapshot, target: release && {
        sourceSha: release.sourceSha, manifestDigest: release.manifestDigest, payloadHash: release.payloadHash, payload: release.payload,
      } });
    } catch (error) {
      next(error);
    }
  });

  router.post("/users/:uid/activation-lease/return", async (req, res, next) => {
    try {
      const actor = (req as ActorRequest).uid;
      if (!actor) { res.status(403).json({ error: "Authenticated operator required" }); return; }
      const { uid } = req.params;
      const body = isPlainRecord(req.body) ? req.body : {};
      const { leaseId, generation } = body;
      if (Object.keys(body).length !== 2 || typeof leaseId !== "string" || !leaseId ||
          typeof generation !== "number" || !Number.isSafeInteger(generation) || generation < 1) {
        res.status(400).json({ error: "Expected leaseId and generation" });
        return;
      }
      const target = { uid, leaseId, generation };
      const outcome = await journal({
        req, what: "return user activation lease", why: ADMIN_FLEET_REQUEST_REASON, target,
        preActionStatus: {}, mutation: { kind: "return-activation-lease", ...target },
        dryRunRefusal: () => deps.store.transaction({ label: "admin.check-lease-return", readOnly: true }, tx =>
          requestReturn(tx, uid, leaseId, generation)),
        action: () => deps.store.transaction({ label: "admin.request-lease-return" }, tx =>
          requestReturn(tx, uid, leaseId, generation, actor)),
        classifyResult: result => result === "missing" || result === "conflict"
          ? { outcome: "failed", error: result } : { outcome: "completed" },
      });
      if (outcome === "missing" || outcome === "conflict") {
        res.status(outcome === "missing" ? 404 : 409).json({ error: "User has no matching active Builder lease" });
        return;
      }
      res.status(outcome === "adopted" ? 200 : 202).json({ status: "return-requested", leaseId, generation });
    } catch (error) {
      next(error);
    }
  });
}
