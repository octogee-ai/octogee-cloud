import type { Request, Response } from "express";
import { isDeepStrictEqual } from "node:util";
import { createHash } from "node:crypto";
import type {
  AgentStoreRecord, FleetRegistryRecord, GatewayRoot, PlatformStateStore, Stored,
} from "@octogee/core/platform-state";
import { collectStoredProjectAgentStates } from "@octogee/core/user-snapshot-mapping";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import type { FleetBrokerAgentAnchor, FleetBrokerAuxiliaryAnchor, FleetBrokerGatewayStateAnchor } from "@octogee/shared/types/fleet-broker";
import { gatewayVmPodName } from "@octogee/shared/types/glm";
import { isValidUsername, projectAgentId, workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { boundGateway, FORBIDDEN, type GatewayBinding } from "./auth.js";
import { runBrokered } from "./shared.js";

type Data = Record<string, unknown>;
type StoreRestoreReport = {
  configuredAgentIds: ReadonlySet<string>;
  anchors: FleetBrokerAgentAnchor[];
  state: FleetBrokerGatewayStateAnchor | null;
  auxiliary: FleetBrokerAuxiliaryAnchor[];
};

function record(value: unknown): Data {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Data : {};
}

function targetWriterIsCurrent(
  root: GatewayRoot, runtime: FleetRegistryRecord, bound: GatewayBinding, now: number,
): boolean {
  return runtime.runtime === "gce-vm"
    ? runtime.vm?.status === "RUNNING" && runtime.vm.instanceId === bound.podUid &&
      bound.podName === gatewayVmPodName(bound.gatewayId, bound.podUid!)
    : runtime.kubernetes?.status === "ready" && runtime.kubernetes.totalPods === 1 &&
      runtime.kubernetes.readyPods === 1 && runtime.kubernetes.pods?.length === 1 &&
      runtime.kubernetes.observedAt <= now && runtime.kubernetes.observedAt >= now - GATEWAY_UNREACHABLE_AFTER_MS &&
      runtime.kubernetes.pods[0]?.uid === bound.podUid && runtime.kubernetes.pods[0]?.name === bound.podName &&
      (!root.ephemeralWriter || (!root.ephemeralWriter.exclusion && root.ephemeralWriter.podUid === bound.podUid &&
        root.ephemeralWriter.podName === bound.podName));
}

function currentTargetProfile(root: GatewayRoot, uid: string, slug: string, bound: GatewayBinding): boolean {
  if (root.retirementClaim || root.runtimeRestartFence || root.desiredStatus !== "running") return false;
  if (root.gatewayClass === "shared") return !root.ownerUid && !root.builderSlug && bound.ownerUid === undefined;
  return root.gatewayClass === "isolated" && root.ownerUid === uid && root.builderSlug === slug &&
    (bound.ownerUid === undefined || bound.ownerUid === uid);
}

function sortedAnchors(anchors: readonly FleetBrokerAgentAnchor[]): FleetBrokerAgentAnchor[] {
  return [...anchors].sort((left, right) => left.agentId.localeCompare(right.agentId));
}

function sourceInventory(records: readonly Stored<AgentStoreRecord>[]): AgentStoreRecord[] {
  return records.map(({ revision: _revision, ...record }) => record);
}

function storeKey(record: AgentStoreRecord): string {
  if (record.kind === "agent") return record.agentId;
  return record.kind === "gateway-state" ? "_gateway-state" : `_gateway-${record.family}`;
}

function sourceIdentityRepeated(
  current: readonly { storeId: string; schema: string }[], previous: readonly AgentStoreRecord[],
): boolean {
  return current.some(anchor => previous.some(source => source.storeId === anchor.storeId || source.schema === anchor.schema)) ||
    new Set(current.map(anchor => anchor.storeId)).size !== current.length ||
    new Set(current.map(anchor => anchor.schema)).size !== current.length;
}

function exactReport(
  report: StoreRestoreReport, roster: readonly string[], isolated: boolean,
): boolean {
  return isDeepStrictEqual(sortedAnchors(report.anchors).map(anchor => anchor.agentId), roster) &&
    isDeepStrictEqual([...report.configuredAgentIds].sort(), roster) &&
    (isolated ? report.state !== null : report.state === null && !report.auxiliary.length);
}

type FreshRuntimeStoreResult = { status: 403 | 409 } | {
  status: 200; anchors: FleetBrokerAgentAnchor[]; sourceAnchorFingerprints: string[]; freshRuntimeStoreState: "new" | "staging" | "bound";
} | { status: 204 };

export function freshRuntimeStoreRequest(req: Request): boolean {
  return req.body?.freshRuntimeStoreRestore !== undefined;
}

export async function handleFreshRuntimeStoreRequest(
  store: PlatformStateStore, req: Request, res: Response, now: number,
  parseReport?: (slug: string, body: unknown) => StoreRestoreReport | null,
): Promise<void> {
  const bound = boundGateway(req, res);
  if (!bound) return;
  const { uid, slug, configuredAgentIds } = req.body;
  const { migrationId, attemptId, assignmentEpoch } = record(req.body.freshRuntimeStoreRestore);
  if (!bound.podUid || !bound.podName || typeof uid !== "string" || !uid || uid.length > 128 || uid.includes("/") ||
      typeof slug !== "string" || !isValidUsername(slug) || typeof migrationId !== "string" ||
      !/^mig-[A-Za-z0-9_-]+$/.test(migrationId) || migrationId.length > 200 ||
      typeof attemptId !== "string" || !attemptId || attemptId.length > 256 ||
      !Number.isSafeInteger(assignmentEpoch) || typeof assignmentEpoch !== "number" || assignmentEpoch < 0) {
    res.status(403).json(FORBIDDEN);
    return;
  }
  const report = parseReport?.(slug, req.body);
  if (parseReport && !report) { res.status(400).json({ error: "invalid_agent_anchors" }); return; }

  await runBrokered(res, async () => {
    const operationId = migrationId.slice(4);
    const result = await store.transaction<FreshRuntimeStoreResult>(
      { label: "fleet-broker.fresh-runtime-stores" }, async tx => {
        const [operation, user, assignment, root, runtime, stores, projects] = await Promise.all([
          tx.journal.operations.get(operationId), tx.users.records.get(uid), tx.gateways.assignments.get(bound.gatewayId, uid),
          tx.gateways.roots.get(bound.gatewayId), tx.fleetRegistry.get(bound.gatewayId), tx.users.agentStores.list(uid),
          collectStoredProjectAgentStates(tx, uid, slug),
        ]);
        const intent = record(operation?.restoreAttempt);
        const pinned = record(intent.targetRelease);
        const fence = record(user?.fences.restoreFence);
        const fromGatewayId = operation?.input.fromGatewayId;
        const scope = { uid, slug, operationId, attemptId, assignmentEpoch, fromGatewayId, gatewayId: bound.gatewayId, phase: "dispatched",
          claimStartedAt: operation?.startedAt, freshRuntimeStores: true };
        if (!operation || operation.kind !== "migrate-user" || operation.status !== "running" || typeof operation.startedAt !== "number" ||
            typeof operation.cutoverCommittedAt !== "number" || (operation.input.durableRebuild !== true && operation.input.durableRecovery !== true) ||
            operation.input.uid !== uid || operation.input.userSlug !== slug || operation.input.toGatewayId !== bound.gatewayId ||
            typeof fromGatewayId !== "string" || fromGatewayId === bound.gatewayId ||
            Object.entries(scope).some(([key, value]) => intent[key] !== value || fence[key] !== value) ||
            (operation.input.durableRecovery === true && record(intent.freshPreflight).targetPodUid !== bound.podUid) ||
            user?.slug !== slug || user.gateway?.gatewayId !== bound.gatewayId ||
            assignment?.slug !== slug || assignment.state !== "serving" || assignment.updatedByOperationId !== operationId ||
            assignment.epoch !== assignmentEpoch || !root || !runtime ||
            !currentTargetProfile(root, uid, slug, bound) || !targetWriterIsCurrent(root, runtime, bound, now) ||
            typeof pinned.release !== "number" || typeof pinned.openclawSourceSha !== "string" ||
            root.liveRelease !== pinned.release || root.desiredRelease !== pinned.release ||
            runtime.release !== pinned.release || runtime.openclawHealthyBuild !== pinned.openclawSourceSha ||
            await tx.gateways.assignments.get(fromGatewayId, uid)) return { status: 403 };

        const roster = [workspaceDefaultAgentId(slug), ...projects.map(project => projectAgentId(slug, project.projectId))].sort();
        if (!isDeepStrictEqual(Array.isArray(configuredAgentIds) ? [...configuredAgentIds].sort() : null, roster)) return { status: 409 };
        const fresh = record(intent.freshRuntimeStoreReceipt);
        const reserved = intent.freshRuntimeStoreReceipt !== undefined;
        if (reserved && (fresh.podUid !== bound.podUid || !isDeepStrictEqual(fresh.roster, roster) ||
            !Array.isArray(fresh.sourceAnchors))) return { status: 403 };
        const source = reserved ? fresh.sourceAnchors as AgentStoreRecord[] : sourceInventory(stores);
        const patchReceipt = (receipt: Data) => tx.journal.operations.patch(operationId,
          { restoreAttempt: { ...intent, freshRuntimeStoreReceipt: receipt } },
          { revision: operation.revision, status: ["running"], startedAt: operation.startedAt });

        if (report) {
          if (!reserved || !exactReport(report, roster, root.gatewayClass === "isolated")) return { status: 409 };
          const anchors = sortedAnchors(report.anchors);
          const all = [...anchors, ...report.auxiliary, ...(report.state ? [report.state] : [])];
          if (sourceIdentityRepeated(all, source)) return { status: 409 };
          const auxiliary = [...report.auxiliary].sort((left, right) => left.family.localeCompare(right.family));
          if (fresh.anchors !== undefined) {
            return isDeepStrictEqual(fresh.anchors, anchors) && isDeepStrictEqual(fresh.state, report.state) &&
              isDeepStrictEqual(fresh.auxiliary, auxiliary) ? { status: 204 } : { status: 409 };
          }
          if (!isDeepStrictEqual(sourceInventory(stores), source)) return { status: 409 };
          const custody = { gatewayId: bound.gatewayId, generation: root.allocation?.generation ?? null, assignmentEpoch, recordedAt: now };
          for (const anchor of source) await tx.users.agentStores.delete(uid, storeKey(anchor));
          for (const anchor of anchors) await tx.users.agentStores.put(uid, { kind: "agent", ...anchor, ...custody });
          for (const anchor of auxiliary) await tx.users.agentStores.put(uid, { kind: "auxiliary", ...anchor, ...custody });
          if (report.state) await tx.users.agentStores.put(uid, { kind: "gateway-state", ...report.state, ...custody });
          await patchReceipt({ ...fresh, anchors, auxiliary, state: report.state, boundAt: now });
          return { status: 204 };
        }
        const sourceAnchorFingerprints = source.flatMap(anchor =>
          ["id:" + anchor.storeId, "schema:" + anchor.schema].map(value => createHash("sha256").update(value).digest("hex")));
        if (!reserved) {
          await patchReceipt({ podUid: bound.podUid, roster, sourceAnchors: source, reservedAt: now });
          return { status: 200, anchors: [], sourceAnchorFingerprints, freshRuntimeStoreState: "new" };
        }
        const anchors = Array.isArray(fresh.anchors) ? fresh.anchors as FleetBrokerAgentAnchor[] : undefined;
        return { status: 200, anchors: anchors ?? [], sourceAnchorFingerprints, freshRuntimeStoreState: anchors ? "bound" : "staging" };
      });
    if (result.status === 200) {
      res.json({ anchors: result.anchors, freshRuntimeStoreState: result.freshRuntimeStoreState,
        sourceAnchorFingerprints: result.sourceAnchorFingerprints });
    } else if (result.status === 204) {
      res.status(204).end();
    } else {
      res.status(result.status).json(result.status === 403 ? FORBIDDEN : { error: "fresh_runtime_store_conflict" });
    }
  });
}
