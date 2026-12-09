import { createPrivateKey, createPublicKey, sign as cryptoSign, verify as cryptoVerify, } from "node:crypto";
export function canonicalPayload(jobId, rawBody) {
    return `${jobId}\n${rawBody}`;
}
export function gatewayScopedJobId(jobId, gatewayId) {
    return `${jobId}@${gatewayId}`;
}
export function sourceActivationReadinessJobId(migrationId, gatewayId) {
    return gatewayScopedJobId(`source-activation-ready/${migrationId}`, gatewayId);
}
export function signFleetRequest(privateKeyPem, jobId, rawBody) {
    const payload = Buffer.from(canonicalPayload(jobId, rawBody), "utf8");
    return cryptoSign(null, payload, createPrivateKey(normalizeKeyMaterial(privateKeyPem)))
        .toString("base64url");
}
export const FLEET_HTTP_SIGNATURE_WINDOW_MS = 60_000;
export function canonicalHttpPayload(request, timestampMs) {
    return [
        "octogee-fleet-http-v1",
        request.method.toUpperCase(),
        request.path,
        String(timestampMs),
        request.jobId,
        request.rawBody,
    ].join("\n");
}
export function signFleetHttpRequest(privateKeyPem, request, nowMs = Date.now()) {
    const timestampMs = Math.trunc(nowMs);
    const payload = Buffer.from(canonicalHttpPayload(request, timestampMs), "utf8");
    const signature = cryptoSign(null, payload, createPrivateKey(normalizeKeyMaterial(privateKeyPem)))
        .toString("base64url");
    return `${timestampMs}.${signature}`;
}
export function verifyFleetHttpRequest(publicKeyPem, request, headerValue, nowMs = Date.now()) {
    if (!request.method.trim() ||
        !request.path.startsWith("/") ||
        !request.jobId.trim() ||
        /[\r\n]/.test(request.method) ||
        /[\r\n]/.test(request.path) ||
        /[\r\n]/.test(request.jobId)) {
        return false;
    }
    const match = /^(\d{1,16})\.([A-Za-z0-9_-]+)$/.exec(headerValue ?? "");
    if (!match)
        return false;
    const timestampMs = Number(match[1]);
    if (Math.abs(nowMs - timestampMs) > FLEET_HTTP_SIGNATURE_WINDOW_MS)
        return false;
    try {
        const signature = Buffer.from(match[2], "base64url");
        if (signature.length !== 64)
            return false;
        return cryptoVerify(null, Buffer.from(canonicalHttpPayload(request, timestampMs), "utf8"), createPublicKey(normalizeKeyMaterial(publicKeyPem)), signature);
    }
    catch {
        return false;
    }
}
export function verifyFleetRequest(publicKeyPem, jobId, rawBody, headerValue) {
    if (!headerValue)
        return false;
    try {
        const signature = Buffer.from(headerValue, "base64url");
        if (signature.length !== 64)
            return false;
        return cryptoVerify(null, Buffer.from(canonicalPayload(jobId, rawBody), "utf8"), createPublicKey(normalizeKeyMaterial(publicKeyPem)), signature);
    }
    catch {
        return false;
    }
}
function normalizeKeyMaterial(raw) {
    const value = raw.trim().replace(/\\n/g, "\n");
    if (value.includes("-----BEGIN "))
        return value;
    for (const encoding of ["base64url", "base64"]) {
        try {
            const decoded = Buffer.from(value, encoding).toString("utf8").trim().replace(/\\n/g, "\n");
            if (decoded.includes("-----BEGIN "))
                return decoded;
        }
        catch {
            // Try the next encoding.
        }
    }
    return value;
}
export function heldNativeSourceReconcileJobId(migrationId, gatewayId) {
    return gatewayScopedJobId(`held-native-source-reconcile/${migrationId}`, gatewayId);
}
