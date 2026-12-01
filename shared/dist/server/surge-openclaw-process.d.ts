import * as http from "node:http";
export declare const SURGE_OPENCLAW_PROCESS_SOCKET_FILE = ".surge-openclaw-process-gate.sock";
export type SurgeOpenClawProcessRole = "normal" | "source" | "target";
export type SurgeOpenClawProcessMode = "held" | "permitted";
export type SurgeOpenClawProcessPhase = "held" | "stopping" | "completing" | "cancelling" | "starting" | "running";
export interface SurgeOpenClawProcessGateState {
    version: 1;
    podUid: string;
    role: SurgeOpenClawProcessRole;
    mode: SurgeOpenClawProcessMode;
    phase: SurgeOpenClawProcessPhase;
    migrationId?: string;
    slug?: string;
    targetPodUid?: string;
    completionStarted?: boolean;
    terminalTarget?: SurgeOpenClawProcessRequest & {
        completionStarted?: boolean;
    };
}
export interface SurgeOpenClawProcessRequest {
    migrationId: string;
    slug: string;
    targetPodUid: string;
}
export declare const SURGE_OPENCLAW_PROCESS_SUPERVISOR_ACTIONS: readonly ["status", "hold", "rehold", "rehold-released-target", "claim", "finalize-cancellation", "release-target", "hold-normal", "migrate-builder-stores", "hydrate", "permit", "permit-normal", "resume", "unreserve", "settle"];
export type SurgeOpenClawProcessSupervisorAction = typeof SURGE_OPENCLAW_PROCESS_SUPERVISOR_ACTIONS[number];
export interface SurgeOpenClawProcessSupervisorRequest {
    action: SurgeOpenClawProcessSupervisorAction;
    awaitReady?: boolean;
    expectedPodUid?: string;
    migrationId?: string;
    slug?: string;
    targetPodUid?: string;
}
export declare function isSurgeOpenClawProcessSupervisorAction(value: unknown): value is SurgeOpenClawProcessSupervisorAction;
export declare function surgeOpenClawProcessActionNamesMigration(action: SurgeOpenClawProcessSupervisorAction): action is "hold" | "rehold" | "rehold-released-target" | "claim" | "finalize-cancellation" | "release-target" | "hydrate" | "permit" | "resume" | "unreserve";
export declare function requireSurgeOpenClawProcessString(value: unknown, name: string): string;
export declare function parseSurgeOpenClawProcessGateState(value: unknown): SurgeOpenClawProcessGateState;
export declare function assertSurgeOpenClawProcessRequest(input: SurgeOpenClawProcessRequest & {
    podUid: string;
}): void;
export declare function surgeOpenClawProcessSocketPath(openclawDir: string): string;
export interface SurgeOpenClawProcessSupervisorClient {
    migrateUserStores: (expectedPodUid: string) => Promise<SurgeOpenClawProcessGateState>;
    status: (options?: {
        timeoutMs?: number;
    }) => Promise<SurgeOpenClawProcessGateState>;
    hold: (input: SurgeOpenClawProcessRequest) => Promise<SurgeOpenClawProcessGateState>;
    rehold: (input: SurgeOpenClawProcessRequest) => Promise<SurgeOpenClawProcessGateState>;
    reholdReleasedTarget: (input: SurgeOpenClawProcessRequest) => Promise<SurgeOpenClawProcessGateState>;
    claimTargetCompletion: (input: SurgeOpenClawProcessRequest) => Promise<SurgeOpenClawProcessGateState>;
    finalizeTargetCancellation: (input: SurgeOpenClawProcessRequest) => Promise<SurgeOpenClawProcessGateState>;
    releaseTarget: (input: SurgeOpenClawProcessRequest) => Promise<SurgeOpenClawProcessGateState>;
    holdNormal: () => Promise<SurgeOpenClawProcessGateState>;
    hydrate: (input: SurgeOpenClawProcessRequest) => Promise<SurgeOpenClawProcessGateState>;
    permitNormal: (options?: {
        awaitReady?: boolean;
    }) => Promise<SurgeOpenClawProcessGateState>;
    permit: (input: SurgeOpenClawProcessRequest) => Promise<SurgeOpenClawProcessGateState>;
    resume: (input: SurgeOpenClawProcessRequest) => Promise<SurgeOpenClawProcessGateState>;
    unreserve: (input: SurgeOpenClawProcessRequest) => Promise<SurgeOpenClawProcessGateState>;
    settle: () => Promise<SurgeOpenClawProcessGateState>;
}
export declare const SURGE_OPENCLAW_PROCESS_READ_TIMEOUT_MS = 5000;
export declare function createSurgeOpenClawProcessSupervisorClient(openclawDir: string, deps?: {
    request?: typeof http.request;
    socketPath?: string;
}): SurgeOpenClawProcessSupervisorClient;
