import {
  createPrivateKey,
  createPublicKey,
  sign as cryptoSign,
  verify as cryptoVerify,
} from "node:crypto";

export function canonicalPayload(jobId: string, rawBody: string): string {
  return `${jobId}\n${rawBody}`;
}

export function gatewayScopedJobId(jobId: string, gatewayId: string): string {
  return `${jobId}@${gatewayId}`;
}

export function sourceActivationReadinessJobId(migrationId: string, gatewayId: string): string {
  return gatewayScopedJobId(`source-activation-ready/${migrationId}`, gatewayId);
}

export function signFleetRequest(
  privateKeyPem: string,
  jobId: string,
  rawBody: string,
): string {
  const payload = Buffer.from(canonicalPayload(jobId, rawBody), "utf8");
  return cryptoSign(null, payload, createPrivateKey(normalizeKeyMaterial(privateKeyPem)))
    .toString("base64url");
}

export const FLEET_HTTP_SIGNATURE_WINDOW_MS = 60_000;

export interface FleetHttpRequest {
  method: string;
  path: string;
  jobId: string;
  rawBody: string;
}

export function canonicalHttpPayload(request: FleetHttpRequest, timestampMs: number): string {
  return [
    "octogee-fleet-http-v1",
    request.method.toUpperCase(),
    request.path,
    String(timestampMs),
    request.jobId,
    request.rawBody,
  ].join("\n");
}

export function signFleetHttpRequest(
  privateKeyPem: string,
  request: FleetHttpRequest,
  nowMs: number = Date.now(),
): string {
  const timestampMs = Math.trunc(nowMs);
  const payload = Buffer.from(canonicalHttpPayload(request, timestampMs), "utf8");
  const signature = cryptoSign(null, payload, createPrivateKey(normalizeKeyMaterial(privateKeyPem)))
    .toString("base64url");
  return `${timestampMs}.${signature}`;
}

export function verifyFleetHttpRequest(
  publicKeyPem: string,
  request: FleetHttpRequest,
  headerValue: string | undefined,
  nowMs: number = Date.now(),
): boolean {
  if (
    !request.method.trim() ||
    !request.path.startsWith("/") ||
    !request.jobId.trim() ||
    /[\r\n]/.test(request.method) ||
    /[\r\n]/.test(request.path) ||
    /[\r\n]/.test(request.jobId)
  ) {
    return false;
  }
  const match = /^(\d{1,16})\.([A-Za-z0-9_-]+)$/.exec(headerValue ?? "");
  if (!match) return false;
  const timestampMs = Number(match[1]);
  if (Math.abs(nowMs - timestampMs) > FLEET_HTTP_SIGNATURE_WINDOW_MS) return false;
  try {
    const signature = Buffer.from(match[2]!, "base64url");
    if (signature.length !== 64) return false;
    return cryptoVerify(
      null,
      Buffer.from(canonicalHttpPayload(request, timestampMs), "utf8"),
      createPublicKey(normalizeKeyMaterial(publicKeyPem)),
      signature,
    );
  } catch {
    return false;
  }
}

export function verifyFleetRequest(
  publicKeyPem: string,
  jobId: string,
  rawBody: string,
  headerValue: string | undefined,
): boolean {
  if (!headerValue) return false;
  try {
    const signature = Buffer.from(headerValue, "base64url");
    if (signature.length !== 64) return false;
    return cryptoVerify(
      null,
      Buffer.from(canonicalPayload(jobId, rawBody), "utf8"),
      createPublicKey(normalizeKeyMaterial(publicKeyPem)),
      signature,
    );
  } catch {
    return false;
  }
}

function normalizeKeyMaterial(raw: string): string {
  const value = raw.trim().replace(/\\n/g, "\n");
  if (value.includes("-----BEGIN ")) return value;

  for (const encoding of ["base64url", "base64"] as const) {
    try {
      const decoded = Buffer.from(value, encoding).toString("utf8").trim().replace(/\\n/g, "\n");
      if (decoded.includes("-----BEGIN ")) return decoded;
    } catch {
      // Try the next encoding.
    }
  }

  return value;
}

export function heldNativeSourceReconcileJobId(migrationId: string, gatewayId: string): string {
  return gatewayScopedJobId(`held-native-source-reconcile/${migrationId}`, gatewayId);
}

export interface FleetHttpLegacyFallbackOptions {
  readonly allowLegacyFallback?: boolean;
}

function isLegacyHttpFallbackEnabled(options?: FleetHttpLegacyFallbackOptions): boolean {
  if (options?.allowLegacyFallback !== undefined) {
    return options.allowLegacyFallback;
  }
  return process.env.FLEET_HTTP_LEGACY_SIGNATURE_FALLBACK?.trim().toLowerCase() !== "false";
}

export async function sendSignedFleetHttpWithLegacyFallback<T>(
  privateKeyPem: string,
  request: FleetHttpRequest,
  send: (signature: string) => Promise<{
    readonly status: number;
    readonly result: T;
    readonly drain?: () => Promise<void>;
  }>,
  options?: FleetHttpLegacyFallbackOptions,
): Promise<T> {
  const first = await send(signFleetHttpRequest(privateKeyPem, request));
  if (first.status !== 401 || !isLegacyHttpFallbackEnabled(options)) {
    return first.result;
  }
  await first.drain?.();
  const second = await send(signFleetRequest(privateKeyPem, request.jobId, request.rawBody));
  return second.result;
}
