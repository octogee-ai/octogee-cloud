import { type GitKey, type GitKeyHolderSummary, type GitKeyRelease, type GitKeySpec, type ProvisioningCredential, type ProvisioningCredentialName, type ProvisioningErrorCode, type ProvisioningEventsResponse, type RetryProvisioningRequest, type UserProvisioning, type UserProvisioningList, type UserProvisioningListQuery, type UserProvisioningSpec, type UserProvisioningWatchResponse } from "@octogee/shared/types/provisioning-service";
export declare const PROVISIONING_SERVICE_URL_ENV = "PROVISIONING_SERVICE_URL";
export declare const PROVISIONING_SERVICE_TOKEN_PATH_ENV = "PROVISIONING_SERVICE_TOKEN_PATH";
export interface ProvisioningServiceRetryPolicy {
    readonly attempts: number;
    readonly baseDelayMs: number;
    readonly maxDelayMs: number;
}
export declare const DEFAULT_PROVISIONING_SERVICE_RETRY: ProvisioningServiceRetryPolicy;
export type ProvisioningServiceRequestOutcome = "ok" | "client-error" | "server-error" | "unreachable" | "aborted";
export interface GitKeyHolderListing {
    holders: GitKeyHolderSummary[];
    asOf: Date;
}
export interface ProvisioningServiceClientOptions {
    readonly baseUrl: string;
    readonly tokenPath: string;
    readonly fetch?: typeof fetch;
    readonly readToken?: (path: string) => Promise<string>;
    readonly retry?: ProvisioningServiceRetryPolicy;
    readonly sleep?: (ms: number) => Promise<void>;
    readonly random?: () => number;
    readonly now?: () => number;
    readonly onRequest?: (outcome: ProvisioningServiceRequestOutcome) => void;
}
export declare class ProvisioningServiceError extends Error {
    readonly status: number;
    readonly code: ProvisioningErrorCode | "unreachable" | "unexpected-response" | "aborted";
    readonly retryAfterMs: number | null;
    constructor(status: number, code: ProvisioningErrorCode | "unreachable" | "unexpected-response" | "aborted", message: string, retryAfterMs?: number | null);
    get transient(): boolean;
}
export type DeleteProvisioningOutcome = "deleted" | "unnameable";
export interface PutProvisioningOptions {
    readonly sourceRevision: string;
    readonly expectedResourceVersion?: string;
}
export interface PutProvisioningResult {
    readonly outcome: "created" | "changed" | "unchanged";
    readonly resource: UserProvisioning;
}
export type DeleteGitKeyOutcome = "deleted" | "superseded";
export interface PutGitKeyResult {
    readonly outcome: "created" | "changed" | "unchanged";
    readonly key: GitKey;
}
export interface RequestSignalOptions {
    readonly signal?: AbortSignal;
}
export interface GetProvisioningOptions extends RequestSignalOptions {
    readonly waitForGeneration?: number;
    readonly timeoutSeconds?: number;
}
export interface WatchProvisioningsOptions {
    readonly resourceVersion: string;
    readonly timeoutSeconds?: number;
    readonly limit?: number;
}
export declare const PROVISIONING_WATCH_PAGE_LIMIT = 500;
export type ProvisioningChange = {
    readonly kind: "upsert";
    readonly resource: UserProvisioning;
} | {
    readonly kind: "deleted";
    readonly uid: string;
    readonly resourceVersion: string;
};
export declare function compareResourceVersions(left: string, right: string): number;
export declare function orderedChanges(page: UserProvisioningWatchResponse): ProvisioningChange[];
export interface ProvisioningServiceClient {
    putProvisioning(uid: string, spec: UserProvisioningSpec, options: PutProvisioningOptions): Promise<PutProvisioningResult>;
    getProvisioning(uid: string, options?: GetProvisioningOptions): Promise<UserProvisioning | null>;
    initializeSharedSystemConfig(uid: string, input: {
        slug: string;
        startedAt: number;
        gitCreatedAt: number;
    }): Promise<string | null>;
    deleteProvisioning(uid: string, sourceRevision: string): Promise<DeleteProvisioningOutcome>;
    listProvisionings(query?: UserProvisioningListQuery, options?: RequestSignalOptions): Promise<UserProvisioningList>;
    listAllProvisionings(query?: Omit<UserProvisioningListQuery, "pageToken">): Promise<UserProvisioningWatchResponse>;
    watchProvisionings(options: WatchProvisioningsOptions): Promise<UserProvisioningWatchResponse>;
    retryProvisioning(uid: string, request: RetryProvisioningRequest, idempotencyKey: string): Promise<unknown>;
    getProvisioningEvents(uid: string, options?: RequestSignalOptions): Promise<ProvisioningEventsResponse | null>;
    getCredential(uid: string, name: ProvisioningCredentialName, options?: RequestSignalOptions): Promise<ProvisioningCredential | null>;
    putGitKey(uid: string, holder: string, spec: GitKeySpec, options?: RequestSignalOptions): Promise<PutGitKeyResult>;
    getGitKey(uid: string, holder: string, options?: RequestSignalOptions): Promise<GitKey | null>;
    deleteGitKey(uid: string, holder: string, options: {
        expectedPublicKey: string;
    } & RequestSignalOptions): Promise<DeleteGitKeyOutcome>;
    listGitKeyHolders(options?: RequestSignalOptions): Promise<GitKeyHolderListing>;
    releaseGitKeyHolder(holder: string, options: {
        putBefore: Date;
    } & RequestSignalOptions): Promise<GitKeyRelease>;
    releaseGatewayGitKeys(gatewayId: string, options?: RequestSignalOptions): Promise<GitKeyRelease>;
}
export interface ProvisioningServiceConfig {
    readonly baseUrl: string;
    readonly tokenPath: string;
}
export declare function provisioningServiceConfigFromEnvironment(env: NodeJS.ProcessEnv): ProvisioningServiceConfig | null;
export declare function isAddressableUid(uid: string): boolean;
export declare function backoffDelayMs(attempt: number, policy: Pick<ProvisioningServiceRetryPolicy, "baseDelayMs" | "maxDelayMs">, random: () => number): number;
export declare function createProvisioningServiceClient(options: ProvisioningServiceClientOptions): ProvisioningServiceClient;
export interface ProvisioningWatchHandlers {
    onSnapshot(items: readonly UserProvisioning[]): Promise<void>;
    onChanges(changes: readonly ProvisioningChange[]): Promise<void>;
    onError(error: unknown, consecutiveFailures: number): void;
}
export interface ProvisioningWatchOptions {
    readonly timeoutSeconds?: number;
    readonly pageLimit?: number;
    readonly retry?: Pick<ProvisioningServiceRetryPolicy, "baseDelayMs" | "maxDelayMs">;
    readonly sleep?: (ms: number) => Promise<void>;
    readonly random?: () => number;
}
export declare const PROVISIONING_WATCH_RETRY: {
    readonly baseDelayMs: 1000;
    readonly maxDelayMs: 60000;
};
export declare function startProvisioningWatch(client: Pick<ProvisioningServiceClient, "listAllProvisionings" | "watchProvisionings">, handlers: ProvisioningWatchHandlers, options?: ProvisioningWatchOptions): {
    stop(): void;
    stopped: Promise<void>;
};
