import { sameEphemeralWriter } from "@octogee/core/isolated-gateway-lifecycle";
import { Router } from "express";
import type { FleetBrokerPreStopFlushEvent, FleetBrokerPreStopFlushStep, FleetBrokerUsageData } from "@octogee/shared/types/fleet-broker";
import { OPENCLAW_DASHBOARD_BRIDGE_PROTOCOL, OPENCLAW_DASHBOARD_BRIDGE_PROTOCOL_VERSION } from "@octogee/shared/types/fleet-controller";
import { recordRevisionSystemConfigStatus } from "../../lib/revision-system-config-status.js";
import { revisionIdFromGatewayPodName } from "../../lib/gateway-pod-revision.js";
import { FORBIDDEN, boundGateway, findAssignedUserByAgentId, respondInvalidRevision } from "./auth.js";
import type { ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { finiteNonNegative, isDurableGatewayRoot, objectBody, recordBodyValue, runBrokered, validAgentId } from "./shared.js";

const SYSTEM_CONFIG_STATES = new Set(["clean", "dirty", "syncing", "error", "unavailable"]);
const SYSTEM_CONFIG_ENUMS: Record<string, ReadonlySet<string>> = {
  doctorResult: new Set(["ok", "error"]),
  bootRecovery: new Set(["none", "recovered", "unavailable"]),
  watcherState: new Set(["running", "stopped"]),
};
const DASHBOARD_CONTROL_STATES = new Set(["ready", "missing", "stale", "invalid"]);

function isDashboardControlProtocol(value: unknown): boolean {
  if (!value || typeof value !== "object" || Array.isArray(value)) return false;
  const protocol = value as Record<string, unknown>;
  return protocol.protocol === OPENCLAW_DASHBOARD_BRIDGE_PROTOCOL &&
    protocol.version === OPENCLAW_DASHBOARD_BRIDGE_PROTOCOL_VERSION;
}

function isBoundedTimestamp(value: unknown): value is string {
  return typeof value === "string" && value.length <= 40 && !Number.isNaN(Date.parse(value));
}

function copyOptionalFields(
  input: Record<string, unknown>,
  out: Record<string, unknown>,
  keys: string[],
  isValid: (value: unknown) => boolean,
  nullable = false,
): boolean {
  for (const key of keys) {
    const field = input[key];
    if (field === undefined) continue;
    if (field === null && nullable) {
      out[key] = null;
      continue;
    }
    if (!isValid(field)) return false;
    out[key] = field;
  }
  return true;
}

function copyEnumFields(
  input: Record<string, unknown>,
  out: Record<string, unknown>,
): boolean {
  for (const [key, allowed] of Object.entries(SYSTEM_CONFIG_ENUMS)) {
    const field = input[key];
    if (field === undefined) continue;
    if (typeof field !== "string" || !allowed.has(field)) return false;
    out[key] = field;
  }
  return true;
}

function copySystemConfigStatusFields(
  input: Record<string, unknown>,
  out: Record<string, unknown>,
): boolean {
  return copyOptionalFields(input, out, ["acceptedCommit", "restoredCommit"],
    (field) => typeof field === "string" && /^[0-9a-f]{7,64}$/.test(field)) &&
    copyOptionalFields(input, out, ["configHash"],
      (field) => typeof field === "string" && /^(?:sha256:)?[0-9a-f]{64}$/.test(field)) &&
    copyOptionalFields(input, out,
      ["dirtySince", "lastSyncedAt", "lastErrorAt", "runtimeHealthCheckedAt", "updatedAt"],
      isBoundedTimestamp, true) &&
    copyOptionalFields(input, out, ["lastErrorCode"],
      (field) => typeof field === "string" && /^[a-z0-9][a-z0-9-]{0,79}$/.test(field), true) &&
    copyEnumFields(input, out) &&
    copyOptionalFields(input, out, ["runtimeReady"], (field) => typeof field === "boolean") &&
    copyOptionalFields(input, out, ["runtimeHealth"],
      (field) => field === "repair" || field === "healthy" || field === "unhealthy") &&
    copyOptionalFields(input, out, ["schemaVersion", "rejectedCount", "recoveryCount"],
      (field) => typeof field === "number" && Number.isSafeInteger(field) && field >= 0) &&
    copyOptionalFields(input, out, ["openclawVersion"],
      (field) => typeof field === "string" && /^[A-Za-z0-9._+-]{1,80}$/.test(field)) &&
    copyOptionalFields(input, out, ["openclawForkSha"],
      (field) => typeof field === "string" &&
        (field === "unknown" || /^[0-9a-f]{7,64}$/.test(field)));
}

function parseDashboardControlStatus(
  input: Record<string, unknown>,
): Record<string, unknown> | null {
  const state = input.dashboardControlState;
  const protocolValue = input.dashboardControlProtocol;
  const observedAt = input.dashboardControlObservedAt;
  if (state === undefined) {
    if (protocolValue === undefined && observedAt === undefined) return {};
    return null;
  }
  if (typeof state !== "string" || !DASHBOARD_CONTROL_STATES.has(state)) return null;
  if (state !== "ready") {
    if (protocolValue === undefined && observedAt === undefined) {
      return { dashboardControlState: state };
    }
    return null;
  }
  if (
    !isDashboardControlProtocol(protocolValue) ||
    !isBoundedTimestamp(observedAt)
  ) return null;
  return {
    dashboardControlState: state,
    dashboardControlProtocol: {
      protocol: OPENCLAW_DASHBOARD_BRIDGE_PROTOCOL,
      version: OPENCLAW_DASHBOARD_BRIDGE_PROTOCOL_VERSION,
    },
    dashboardControlObservedAt: observedAt,
  };
}

export function parseSystemConfigObservedStatus(value: unknown): Record<string, unknown> | null {
  if (!value || typeof value !== "object" || Array.isArray(value)) return null;
  const input = value as Record<string, unknown>;
  if (typeof input.state !== "string" || !SYSTEM_CONFIG_STATES.has(input.state)) return null;
  const out: Record<string, unknown> = { state: input.state };
  if (!copySystemConfigStatusFields(input, out)) return null;
  const dashboardControl = parseDashboardControlStatus(input);
  if (!dashboardControl) return null;
  Object.assign(out, dashboardControl);
  return out;
}

function validPreStopFlushEvent(
  value: Record<string, unknown>,
): FleetBrokerPreStopFlushEvent | null {
  const phase = value.phase;
  if (phase !== "started" && phase !== "completed") return null;
  if (value.reason !== "prestop") return null;
  const gatewayClass = typeof value.gatewayClass === "string" ? value.gatewayClass : "";
  if (!gatewayClass) return null;
  const resultValue = recordBodyValue(value.result);
  if (phase === "started") {
    return { gatewayClass, phase, reason: "prestop" };
  }
  if (!resultValue) return null;
  const ok = resultValue.ok;
  const durationMs = resultValue.durationMs;
  const steps = resultValue.steps;
  if (typeof ok !== "boolean" || typeof durationMs !== "number" || !Array.isArray(steps)) {
    return null;
  }
  const validSteps = steps
    .filter((step): step is Record<string, unknown> => recordBodyValue(step) !== null)
    .map((step): FleetBrokerPreStopFlushStep => {
      const status: FleetBrokerPreStopFlushStep["status"] =
        step.status === "done" || step.status === "failed" || step.status === "skipped"
          ? step.status
          : "failed";
      return {
        name: typeof step.name === "string" ? step.name : "unknown",
        status,
        ...(typeof step.error === "string" ? { error: step.error.slice(0, 1000) } : {}),
        durationMs: typeof step.durationMs === "number" ? step.durationMs : 0,
      };
    });
  return {
    gatewayClass,
    phase,
    reason: "prestop",
    result: {
      ok,
      durationMs,
      steps: validSteps,
    },
  };
}

const USAGE_NUMBER_FIELDS = [
  "input",
  "output",
  "cacheRead",
  "cacheWrite",
  "totalTokens",
  "costUsd",
] as const;
const USAGE_COST_FIELDS = ["input", "output", "cacheRead", "cacheWrite"] as const;

function finiteNonNegativeFields<T extends string>(
  data: Record<string, unknown>,
  fields: readonly T[],
): Record<T, number> | null {
  const out = {} as Record<T, number>;
  for (const field of fields) {
    const value = finiteNonNegative(data[field]);
    if (value === null) return null;
    out[field] = value;
  }
  return out;
}

function validUsageModel(value: unknown): string {
  const model = typeof value === "string" ? value.trim() : "";
  return model.length > 0 && model.length <= 200 ? model : "";
}

export function validFleetBrokerUsageData(value: unknown): FleetBrokerUsageData | null {
  const data = recordBodyValue(value);
  if (!data) return null;
  const usageNumbers = finiteNonNegativeFields(data, USAGE_NUMBER_FIELDS);
  const costBreakdown = finiteNonNegativeFields(
    recordBodyValue(data.costBreakdown) ?? {},
    USAGE_COST_FIELDS,
  );
  const model = validUsageModel(data.model);
  if (!usageNumbers || !costBreakdown || !model) return null;
  return {
    ...usageNumbers,
    model,
    costBreakdown,
  };
}

export function installGatewayOpsRoutes(
  router: Router,
  deps: ResolvedFleetBrokerRouteDeps,
): void {
  const { records, store } = deps;

  router.post("/system-config-status", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const revisionId = typeof req.body?.revisionId === "string" ? req.body.revisionId : "";
    const authenticatedRevisionId = revisionIdFromGatewayPodName(bound.gatewayId, bound.podName);
    if (!authenticatedRevisionId || authenticatedRevisionId !== revisionId) {
      respondInvalidRevision(res, bound.gatewayId, revisionId);
      return;
    }
    const status = parseSystemConfigObservedStatus(req.body?.status);
    if (!status) {
      res.status(400).json({ error: "invalid_system_config_status" });
      return;
    }
    await runBrokered(res, async () => {
      const accepted = await recordRevisionSystemConfigStatus(store, {
        gatewayId: bound.gatewayId,
        revisionId,
        ...(bound.podName && bound.podUid && bound.ownerUid ? {
          writer: { uid: bound.ownerUid, podUid: bound.podUid, podName: bound.podName },
        } : {}),
        status,
      });
      if (!accepted) {
        res.status(409).json({ error: "revision_not_serving_gateway" });
        return;
      }
      res.status(204).end();
    });
  });

  router.post("/prestop-flush", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const event = validPreStopFlushEvent(objectBody(req));
    if (!event) {
      res.status(400).json({ error: "invalid_prestop_flush_event" });
      return;
    }
    await runBrokered(res, async () => {
      const accepted = await deps.store.transaction({ label: "fleet-broker.prestop-flush" }, async (tx) => {
        const gateway = await tx.gateways.roots.get(bound.gatewayId);
        if (!gateway || !isDurableGatewayRoot(gateway, bound.gatewayId)) return false;
        const { podUid, podName } = bound;
        const ephemeral = gateway.allocation?.ephemeralHomeGiB !== undefined;
        if (ephemeral && (!podUid || !podName || !sameEphemeralWriter(gateway.ephemeralWriter, { podUid, podName }))) return false;
        await tx.gateways.roots.patch(bound.gatewayId, {
          lastPreStopFlush: { ...event, ...(ephemeral ? { podUid, podName } : {}), at: { serverNow: true } },
        }, ephemeral ? { revision: gateway.revision } : undefined);
        return true;
      });
      if (!accepted) {
        res.status(409).json({ error: "gateway_config_missing", gatewayId: bound.gatewayId });
        return;
      }
      res.status(204).end();
    });
  });

  router.post("/usage-event", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const body = objectBody(req);
    const agentId = validAgentId(body.agentId);
    if (!agentId) {
      res.status(400).json({ error: "invalid_agent_id" });
      return;
    }
    const usage = validFleetBrokerUsageData(body.usage);
    if (!usage) {
      res.status(400).json({ error: "invalid_usage" });
      return;
    }
    const assigned = await findAssignedUserByAgentId(deps.store, bound.gatewayId, agentId);
    if (!assigned) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    await runBrokered(res, async () => {
      await records.recordUsageEvent({
        uid: assigned.uid,
        agentId,
        usage,
        gatewayId: bound.gatewayId,
        workspaceSlug: assigned.slug,
      });
      res.status(204).end();
    });
  });
}
