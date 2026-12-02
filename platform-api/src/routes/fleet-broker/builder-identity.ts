import { readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import { isolatedBootMode } from "@octogee/core/isolated-prelaunch";
import { assignedPodInitialBootAllowed, type AssignedPodInitialBootAuthority } from "../../lib/assigned-isolated-initial-boot.js";
import type { PlatformStateRepositories, PlatformStateStore } from "@octogee/core/platform-state";
import { gatewayVmPodName } from "@octogee/shared/types/glm";
import { Router } from "express";
import { logger } from "@octogee/core/http/logging";
import type { UserIdentity } from "@octogee/shared/types/builder-identity";
import { projectGatewayDesiredRootForGateway, type GatewayDoc } from "@octogee/shared/types/gateway-releases";
import { podBelongsToGateway, type GatewayMutableConfig } from "@octogee/core/gateway-live-release";
import { FORBIDDEN, type GatewayBinding, boundGateway } from "./auth.js";

export function userIdentityForRoot(value: unknown, gatewayId: string): UserIdentity | null {
  const root = projectGatewayDesiredRootForGateway(value, gatewayId) as
    (GatewayDoc & GatewayMutableConfig & { retirementClaim?: unknown }) | null;
  if (!root) return null;
  if (root.gatewayClass !== "isolated") return { gatewayId, state: "unavailable", reason: "not-builder" };
  if (root.desiredStatus === "retired") return { gatewayId, state: "unavailable", reason: "retired" };
  if (root.retireAfter != null || root.retirementClaim != null) {
    return { gatewayId, state: "unavailable", reason: "retiring" };
  }
  if (!root.ownerUid || !root.builderSlug) return null;
  return {
    gatewayId,
    state: "claimed",
    ownerUid: root.ownerUid,
    builderSlug: root.builderSlug,
    leaseId: root.allocation?.leaseId ?? null,
    generation: root.allocation?.generation ?? null,
  };
}

function computerCaller(bound: GatewayBinding): boolean {
  return !!bound.podUid && /^\d+$/.test(bound.podUid) && bound.podName === gatewayVmPodName(bound.gatewayId, bound.podUid);
}

async function podHostedIsolatedCaller(reader: Pick<PlatformStateRepositories, "fleetRegistry">, bound: GatewayBinding): Promise<boolean> {
  return !!bound.podUid && (await reader.fleetRegistry.get(bound.gatewayId))?.runtime === "cluster";
}

const BOOT_MODE_REFUSED = Symbol("boot mode refused");

export function installUserIdentityRoute(
  router: Router,
  store: PlatformStateStore,
  now: () => number,
  assignedPodInitialBoot?: AssignedPodInitialBootAuthority,
): void {
  router.post("/builder-identity", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    if (!podBelongsToGateway(bound.gatewayId, bound.podName)) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const nativeBoot = req.body?.nativeBoot === true;
    const identity = await store.transaction({ label: "fleet-broker.builder-identity", readOnly: true }, async (transaction) => {
      if (nativeBoot && !computerCaller(bound) && !(await podHostedIsolatedCaller(transaction, bound))) return BOOT_MODE_REFUSED;
      const gateway = await transaction.gateways.roots.get(bound.gatewayId);
      const identity = userIdentityForRoot(gateway, bound.gatewayId);
      if (!gateway || !identity || identity.state !== "claimed") return identity;
      const runtime = await transaction.fleetRegistry.get(bound.gatewayId);
      const candidate = readDurableRebuildCandidateHome(runtime);
      if (candidate?.phase === "preparing") {
        if (req.body?.durableRebuildHeld !== true || !computerCaller(bound) || !candidate.home || candidate.instanceId !== bound.podUid ||
            runtime?.runtime !== "gce-vm" || runtime.vm?.instanceId !== bound.podUid || candidate.uid !== identity.ownerUid ||
            gateway.desiredStatus !== "running" || gateway.runtimeRestartFence || gateway.desiredRelease !== candidate.targetRelease.release) return BOOT_MODE_REFUSED;
        return { ...identity, bootMode: "durable-rebuild-held" as const };
      }
      if (!nativeBoot) return identity;
      if (assignedPodInitialBoot && await assignedPodInitialBootAllowed(transaction, gateway, bound, now(), assignedPodInitialBoot)) {
        return { ...identity, bootMode: "prelaunch" as const };
      }
      const boot = await isolatedBootMode({ reader: transaction, gateway });
      return { ...identity, bootMode: boot.mode, ...(boot.migrationId ? { activationMigrationId: boot.migrationId } : {}) };
    });
    if (identity === BOOT_MODE_REFUSED) {
      logger.warn("[fleet-broker] user boot mode refused: the caller is neither the gateway's computer nor a pod of a pod-hosted gateway", {
        gatewayId: bound.gatewayId,
        podName: bound.podName,
      });
      res.status(403).json(FORBIDDEN);
      return;
    }
    if (!identity) {
      logger.error("[fleet-broker] user identity refused: gateway root is missing or illegal", {
        gatewayId: bound.gatewayId,
      });
      res.status(403).json(FORBIDDEN);
      return;
    }
    res.set("Cache-Control", "no-store");
    res.json({ identity });
  });
}
