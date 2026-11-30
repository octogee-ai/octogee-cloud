export type GatewayEdgeMode = "sidecar" | "agent-control-router";

export function gatewayEdgeMode(env: Record<string, string | undefined> = process.env): GatewayEdgeMode {
  return env.GATEWAY_EDGE_MODE === "agent-control-router" ? "agent-control-router" : "sidecar";
}
