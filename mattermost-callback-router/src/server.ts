import type http from "node:http";
import { createVmRoutesResolver } from "@octogee/shared/server/vm-routes";
import { createAgentControlCallbackRouter } from "./router.js";

export const GATEWAY_EDGE_PORT = 3001;

type Log = (message: string, meta?: Record<string, unknown>) => void;

export interface MattermostCallbackRouterServerOptions {
  env: Record<string, string | undefined>;
  log: Log;
  warn: Log;
  info: Log;
  edgePort?: number;
  apiOrigin?: string;
  targetOrigin?: (gatewayId: string) => string;
}

export function createMattermostCallbackRouterServer(opts: MattermostCallbackRouterServerOptions): http.Server {
  const vmRoutesFile = opts.env.GATEWAY_VM_ROUTES_FILE;
  const resolveVmOrigin = vmRoutesFile
    ? createVmRoutesResolver({ filePath: vmRoutesFile, edgePort: opts.edgePort ?? GATEWAY_EDGE_PORT, log: opts.warn, logInfo: opts.info })
    : undefined;
  return createAgentControlCallbackRouter({
    namespace: opts.env.K8S_NAMESPACE || "default",
    signingKey: opts.env.AGENT_CONTROL_ROUTER_KEY ?? "",
    resolveVmOrigin,
    apiOrigin: opts.apiOrigin,
    targetOrigin: opts.targetOrigin,
    log: opts.log,
  });
}
