import type http from "node:http";
import { createVmRoutesResolver } from "@octogee/shared/server/vm-routes";
import { gatewayEdgeServiceName } from "@octogee/shared/types/gateway-releases";
import { createGatewayRouter, type GatewayRouterSurface } from "./router.js";

export const GATEWAY_EDGE_PORT = 3001;

type Log = (message: string, meta?: Record<string, unknown>) => void;

export interface GatewayRouterServerOptions {
  env: Record<string, string | undefined>;
  log: Log;
  warn: Log;
  info: Log;
  edgePort?: number;
}

export function gatewayTargetOrigin(opts: {
  namespace: string;
  edgePort: number;
  resolveVmOrigin?: (gatewayId: string) => string | undefined;
}): (surface: GatewayRouterSurface, serviceId: string) => string {
  return (_surface, serviceId) =>
    opts.resolveVmOrigin?.(serviceId)
    ?? `http://${gatewayEdgeServiceName(serviceId)}.${opts.namespace}.svc.cluster.local:${opts.edgePort}`;
}

export function createGatewayRouterServer(opts: GatewayRouterServerOptions): http.Server {
  const namespace = opts.env.K8S_NAMESPACE || "default";
  const edgePort = opts.edgePort ?? GATEWAY_EDGE_PORT;
  const vmRoutesFile = opts.env.GATEWAY_VM_ROUTES_FILE;
  const resolveVmOrigin = vmRoutesFile
    ? createVmRoutesResolver({ filePath: vmRoutesFile, edgePort, log: opts.warn, logInfo: opts.info })
    : undefined;
  return createGatewayRouter({
    namespace,
    log: opts.log,
    targetOriginForGateway: gatewayTargetOrigin({ namespace, edgePort, resolveVmOrigin }),
  });
}
