import type { MetadataClient } from "./metadata.js";

export const TENANT_TOKEN_AUDIENCE = "octogee-api";
export const CREDENTIAL_TOKEN_AUDIENCE = "octogee-api-gateway-credentials";
export const SIDECAR_BROKER_TOKEN_AUDIENCE = "octogee-api-sidecar-broker";

const CAPABILITIES = {
  credential: { audience: CREDENTIAL_TOKEN_AUDIENCE, header: "x-octogee-gateway-credential-token" },
  sidecar: { audience: SIDECAR_BROKER_TOKEN_AUDIENCE, header: "x-octogee-sidecar-broker-token" },
} as const;

export type BrokerCapability = keyof typeof CAPABILITIES;

export interface BrokerClientDeps {
  gatewayId: string;
  apiUrl: string;
  metadata: Pick<MetadataClient, "identityToken">;
  fetchImpl: typeof fetch;
}

export interface BrokerPostOptions {
  signal?: AbortSignal;
  headers?: Record<string, string>;
  capability?: BrokerCapability;
}

export async function brokerPost(
  deps: BrokerClientDeps, path: string, body: Record<string, unknown>,
  options: BrokerPostOptions = {},
): Promise<Response> {
  const capability = CAPABILITIES[options.capability ?? "credential"];
  const [tenantToken, capabilityToken] = await Promise.all([
    deps.metadata.identityToken(TENANT_TOKEN_AUDIENCE),
    deps.metadata.identityToken(capability.audience),
  ]);
  options.signal?.throwIfAborted();
  const timeout = AbortSignal.timeout(30_000);
  return deps.fetchImpl(`${deps.apiUrl}/internal/fleet/${path}`, {
    method: "POST",
    signal: options.signal ? AbortSignal.any([options.signal, timeout]) : timeout,
    headers: {
      ...options.headers,
      "content-type": "application/json",
      "x-k8s-sa-token": tenantToken,
      [capability.header]: capabilityToken,
    },
    body: JSON.stringify({ gatewayId: deps.gatewayId, ...body }),
  });
}

export async function brokerFailure(label: string, res: Response): Promise<Error> {
  return new Error(`${label}: HTTP ${res.status} ${(await res.text().catch(() => "")).slice(0, 200)}`);
}
