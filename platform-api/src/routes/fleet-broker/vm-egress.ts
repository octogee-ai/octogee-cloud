import { readVmEgress, recordVmEgress } from "../../lib/vm-egress-state.js";
import { isGatewayEgressMode, type GatewayVmEgressState } from "@octogee/shared/types/glm";
import { Router } from "express";
import { logger } from "@octogee/core/http/logging";
import type { FleetBrokerVmEgress } from "@octogee/shared/types/fleet-broker";
import { boundGateway } from "./auth.js";
import type { ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { objectBody } from "./shared.js";

export function installVmEgressRoutes(router: Router, deps: ResolvedFleetBrokerRouteDeps): void {
  const { store, now } = deps;
  router.post("/computer-egress", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const requested = objectBody(req).mode;
    if (requested !== undefined && !isGatewayEgressMode(requested)) {
      res.status(400).json({ error: "invalid_egress_mode" });
      return;
    }
    const record = await readVmEgress(store, bound.gatewayId);
    if (record.kind === "missing") {
      res.status(404).json({ error: "gateway_not_found" });
      return;
    }
    let egress: GatewayVmEgressState | null = null;
    if (requested) {
      egress = { mode: requested, updatedAt: now() };
      if (await recordVmEgress(store, bound.gatewayId, egress) === "missing") {
        res.status(404).json({ error: "gateway_not_found" });
        return;
      }
    } else if (record.kind === "malformed") {
      logger.error("[fleet-broker] stored VM egress record is malformed", { gatewayId: bound.gatewayId, stored: record.stored });
      res.status(409).json({ error: "egress_record_malformed" });
      return;
    } else if (record.kind === "stored") {
      egress = record.egress;
    }
    const response: FleetBrokerVmEgress = { egress };
    res.set("cache-control", "no-store").json(response);
  });
}
