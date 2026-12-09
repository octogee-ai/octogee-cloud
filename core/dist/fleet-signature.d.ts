export declare function canonicalPayload(jobId: string, rawBody: string): string;
export declare function gatewayScopedJobId(jobId: string, gatewayId: string): string;
export declare function sourceActivationReadinessJobId(migrationId: string, gatewayId: string): string;
export declare function signFleetRequest(privateKeyPem: string, jobId: string, rawBody: string): string;
export declare const FLEET_HTTP_SIGNATURE_WINDOW_MS = 60000;
export interface FleetHttpRequest {
    method: string;
    path: string;
    jobId: string;
    rawBody: string;
}
export declare function canonicalHttpPayload(request: FleetHttpRequest, timestampMs: number): string;
export declare function signFleetHttpRequest(privateKeyPem: string, request: FleetHttpRequest, nowMs?: number): string;
export declare function verifyFleetHttpRequest(publicKeyPem: string, request: FleetHttpRequest, headerValue: string | undefined, nowMs?: number): boolean;
export declare function verifyFleetRequest(publicKeyPem: string, jobId: string, rawBody: string, headerValue: string | undefined): boolean;
export declare function heldNativeSourceReconcileJobId(migrationId: string, gatewayId: string): string;
