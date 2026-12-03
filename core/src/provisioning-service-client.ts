import { readFile } from "node:fs/promises";
import {
  PROVISIONING_API_VERSION,
  type GitKey,
  type GitKeyHolderSummary,
  type GitKeyHoldersResponse,
  type GitKeyRelease,
  type GitKeySpec,
  type ProvisioningCredential,
  type ProvisioningCredentialName,
  type ProvisioningErrorCode,
  type ProvisioningEventsResponse,
  type RetryProvisioningRequest,
  type UserProvisioning,
  type UserProvisioningList,
  type UserProvisioningListQuery,
  type UserProvisioningSpec,
  type UserProvisioningWatchResponse,
} from "@octogee/shared/types/provisioning-service";

export const PROVISIONING_SERVICE_URL_ENV = "PROVISIONING_SERVICE_URL";
export const PROVISIONING_SERVICE_TOKEN_PATH_ENV = "PROVISIONING_SERVICE_TOKEN_PATH";

const TOKEN_REFRESH_MS = 60_000;
const REQUEST_TIMEOUT_MS = 30_000;
const LONG_POLL_GRACE_MS = 15_000;
const UNADDRESSABLE_UIDS = new Set(["", ".", ".."]);
const PUT_OUTCOMES: Readonly<Record<number, PutProvisioningResult["outcome"]>> = { 201: "created", 202: "changed" };

export interface ProvisioningServiceRetryPolicy {
  readonly attempts: number;
  readonly baseDelayMs: number;
  readonly maxDelayMs: number;
}

export const DEFAULT_PROVISIONING_SERVICE_RETRY: ProvisioningServiceRetryPolicy = {
  attempts: 4,
  baseDelayMs: 500,
  maxDelayMs: 10_000,
};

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

const UNEXPECTED_RESPONSE = "unexpected-response";

export class ProvisioningServiceError extends Error {
  constructor(
    readonly status: number,
    readonly code: ProvisioningErrorCode | "unreachable" | "unexpected-response" | "aborted",
    message: string,
    readonly retryAfterMs: number | null = null,
  ) {
    super(message);
    this.name = "ProvisioningServiceError";
  }

  get transient(): boolean {
    return this.code === "unreachable" || this.status === 429 || this.status >= 500;
  }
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

export const PROVISIONING_WATCH_PAGE_LIMIT = 500;

export type ProvisioningChange =
  | { readonly kind: "upsert"; readonly resource: UserProvisioning }
  | { readonly kind: "deleted"; readonly uid: string; readonly resourceVersion: string };

export function compareResourceVersions(left: string, right: string): number {
  const difference = BigInt(left) - BigInt(right);
  if (difference === 0n) return 0;
  return difference < 0n ? -1 : 1;
}

function changeVersion(change: ProvisioningChange): string {
  return change.kind === "deleted" ? change.resourceVersion : change.resource.resourceVersion;
}

export function orderedChanges(page: UserProvisioningWatchResponse): ProvisioningChange[] {
  const changes: ProvisioningChange[] = [
    ...page.items.map((resource): ProvisioningChange => ({ kind: "upsert", resource })),
    ...(page.deleted ?? []).map((deletion): ProvisioningChange => ({ kind: "deleted", uid: deletion.uid, resourceVersion: deletion.resourceVersion })),
  ];
  return changes.sort((left, right) => compareResourceVersions(changeVersion(left), changeVersion(right)));
}

export interface ProvisioningServiceClient {
  putProvisioning(uid: string, spec: UserProvisioningSpec, options: PutProvisioningOptions): Promise<PutProvisioningResult>;
  getProvisioning(uid: string, options?: GetProvisioningOptions): Promise<UserProvisioning | null>;
  initializeSharedSystemConfig(uid: string, input: { slug: string; startedAt: number; gitCreatedAt: number }): Promise<string | null>;
  deleteProvisioning(uid: string, sourceRevision: string): Promise<DeleteProvisioningOutcome>;
  listProvisionings(query?: UserProvisioningListQuery, options?: RequestSignalOptions): Promise<UserProvisioningList>;
  listAllProvisionings(query?: Omit<UserProvisioningListQuery, "pageToken">): Promise<UserProvisioningWatchResponse>;
  watchProvisionings(options: WatchProvisioningsOptions): Promise<UserProvisioningWatchResponse>;
  retryProvisioning(uid: string, request: RetryProvisioningRequest, idempotencyKey: string): Promise<unknown>;
  getProvisioningEvents(uid: string, options?: RequestSignalOptions): Promise<ProvisioningEventsResponse | null>;
  getCredential(uid: string, name: ProvisioningCredentialName, options?: RequestSignalOptions): Promise<ProvisioningCredential | null>;
  putGitKey(uid: string, holder: string, spec: GitKeySpec, options?: RequestSignalOptions): Promise<PutGitKeyResult>;
  getGitKey(uid: string, holder: string, options?: RequestSignalOptions): Promise<GitKey | null>;
  deleteGitKey(uid: string, holder: string, options: { expectedPublicKey: string } & RequestSignalOptions): Promise<DeleteGitKeyOutcome>;
  listGitKeyHolders(options?: RequestSignalOptions): Promise<GitKeyHolderListing>;
  releaseGitKeyHolder(holder: string, options: { putBefore: Date } & RequestSignalOptions): Promise<GitKeyRelease>;
  releaseGatewayGitKeys(gatewayId: string, options?: RequestSignalOptions): Promise<GitKeyRelease>;
}

export interface ProvisioningServiceConfig {
  readonly baseUrl: string;
  readonly tokenPath: string;
}

export function provisioningServiceConfigFromEnvironment(env: NodeJS.ProcessEnv): ProvisioningServiceConfig | null {
  const baseUrl = env[PROVISIONING_SERVICE_URL_ENV]?.trim() ?? "";
  if (baseUrl === "") return null;
  const tokenPath = env[PROVISIONING_SERVICE_TOKEN_PATH_ENV]?.trim() ?? "";
  if (tokenPath === "") {
    throw new Error(`${PROVISIONING_SERVICE_URL_ENV} is set but ${PROVISIONING_SERVICE_TOKEN_PATH_ENV} is not`);
  }
  return { baseUrl, tokenPath };
}

export function isAddressableUid(uid: string): boolean {
  return !UNADDRESSABLE_UIDS.has(uid);
}

function userSegment(uid: string): string {
  if (!isAddressableUid(uid)) throw new ProvisioningServiceError(400, "invalid-request", "an empty or dot-segment uid cannot name a URL path segment");
  return encodeURIComponent(uid);
}

export function backoffDelayMs(attempt: number, policy: Pick<ProvisioningServiceRetryPolicy, "baseDelayMs" | "maxDelayMs">, random: () => number): number {
  const capped = Math.min(policy.baseDelayMs * 2 ** attempt, policy.maxDelayMs);
  return Math.round(capped * (0.8 + 0.4 * random()));
}

function retryAfterMs(header: string | null): number | null {
  if (header === null) return null;
  const seconds = Number(header);
  return Number.isFinite(seconds) && seconds >= 0 ? seconds * 1000 : null;
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

interface Answer {
  readonly status: number;
  readonly text: string;
}

function errorFromAnswer(answer: Answer, retryAfter: string | null): ProvisioningServiceError {
  let body: unknown = null;
  try {
    body = JSON.parse(answer.text);
  } catch {
    body = null;
  }
  const code = isRecord(body) && typeof body.code === "string" ? body.code : UNEXPECTED_RESPONSE;
  const message = isRecord(body) && typeof body.error === "string" ? body.error : `provisioning service answered ${answer.status}`;
  return new ProvisioningServiceError(
    answer.status,
    code as ProvisioningServiceError["code"],
    message,
    retryAfterMs(retryAfter),
  );
}

function outcomeOf(error: unknown): ProvisioningServiceRequestOutcome {
  if (!(error instanceof ProvisioningServiceError)) return "unreachable";
  if (error.code === "unreachable" || error.code === "aborted") return error.code;
  return error.status >= 500 ? "server-error" : "client-error";
}

function gitKeyRelease(body: unknown): GitKeyRelease {
  const remaining = isRecord(body) ? body.remaining : undefined;
  if (typeof remaining !== "number" || !Number.isInteger(remaining) || remaining < 0) {
    throw new ProvisioningServiceError(200, UNEXPECTED_RESPONSE, "provisioning service answered a git key release without a count of remaining rows");
  }
  return { remaining };
}

function credentialFrom(text: string, name: ProvisioningCredentialName): ProvisioningCredential {
  let body: unknown;
  try {
    body = JSON.parse(text);
  } catch {
    throw new ProvisioningServiceError(200, UNEXPECTED_RESPONSE, `provisioning service answered an unreadable ${name} credential`);
  }
  if (!isRecord(body) || body.name !== name || typeof body.value !== "string" || body.value === "" || typeof body.version !== "number") {
    throw new ProvisioningServiceError(200, UNEXPECTED_RESPONSE, `provisioning service answered a malformed ${name} credential`);
  }
  return { name, value: body.value, version: body.version };
}

interface RequestInput {
  readonly method: "GET" | "PUT" | "POST" | "DELETE";
  readonly path: string;
  readonly query?: Record<string, string | number | boolean | undefined>;
  readonly body?: unknown;
  readonly headers?: Record<string, string>;
  readonly timeoutMs?: number;
  readonly allowNotFound?: boolean;
  readonly signal?: AbortSignal;
}

function abortedError(input: RequestInput): ProvisioningServiceError {
  return new ProvisioningServiceError(0, "aborted", `provisioning service ${input.method} ${input.path} was aborted by its caller`);
}

function json<T>(answer: Answer, emptyBody?: T): T {
  if (answer.text === "" && emptyBody !== undefined) return emptyBody;
  try {
    return JSON.parse(answer.text) as T;
  } catch (error) {
    throw new ProvisioningServiceError(answer.status, UNEXPECTED_RESPONSE, `provisioning service answered unreadable JSON: ${errorMessage(error)}`);
  }
}

type GitKeyMethods = Pick<ProvisioningServiceClient, "putGitKey" | "getGitKey" | "deleteGitKey" | "listGitKeyHolders" | "releaseGitKeyHolder" | "releaseGatewayGitKeys">;

function gitKeyMethods(request: (input: RequestInput) => Promise<Answer>): GitKeyMethods {
  return {
    async putGitKey(uid, holder, spec, keyOptions) {
      const response = await request({
        method: "PUT",
        path: `users/${userSegment(uid)}/git-keys/${encodeURIComponent(holder)}`,
        body: { spec },
        ...(keyOptions?.signal === undefined ? {} : { signal: keyOptions.signal }),
      });
      return { outcome: PUT_OUTCOMES[response.status] ?? "unchanged", key: json<GitKey>(response) };
    },

    async getGitKey(uid, holder, keyOptions) {
      const response = await request({
        method: "GET",
        path: `users/${userSegment(uid)}/git-keys/${encodeURIComponent(holder)}`,
        allowNotFound: true,
        ...(keyOptions?.signal === undefined ? {} : { signal: keyOptions.signal }),
      });
      return response.status === 404 ? null : json<GitKey>(response);
    },

    async deleteGitKey(uid, holder, keyOptions) {
      try {
        await request({
          method: "DELETE",
          path: `users/${userSegment(uid)}/git-keys/${encodeURIComponent(holder)}`,
          body: { expectedPublicKey: keyOptions.expectedPublicKey },
          ...(keyOptions.signal === undefined ? {} : { signal: keyOptions.signal }),
        });
      } catch (error) {
        if (error instanceof ProvisioningServiceError && error.status === 409 && error.code === "precondition-failed") return "superseded";
        throw error;
      }
      return "deleted";
    },

    async listGitKeyHolders(keyOptions) {
      const response = await request({ method: "GET", path: "git-key-holders", ...(keyOptions?.signal === undefined ? {} : { signal: keyOptions.signal }) });
      const { holders, asOf } = json<GitKeyHoldersResponse>(response);
      return { holders, asOf: new Date(asOf) };
    },

    async releaseGitKeyHolder(holder, keyOptions) {
      const response = await request({
        method: "DELETE",
        path: `git-key-holders/${encodeURIComponent(holder)}`,
        body: { putBefore: keyOptions.putBefore.toISOString() },
        ...(keyOptions.signal === undefined ? {} : { signal: keyOptions.signal }),
      });
      return gitKeyRelease(json<unknown>(response));
    },

    async releaseGatewayGitKeys(gatewayId, keyOptions) {
      const response = await request({
        method: "DELETE",
        path: `gateways/${encodeURIComponent(gatewayId)}/git-keys`,
        ...(keyOptions?.signal === undefined ? {} : { signal: keyOptions.signal }),
      });
      return gitKeyRelease(json<unknown>(response));
    },
  };
}

export function createProvisioningServiceClient(options: ProvisioningServiceClientOptions): ProvisioningServiceClient {
  const fetchImpl = options.fetch ?? fetch;
  const readToken = options.readToken ?? (async (path: string) => (await readFile(path, "utf8")).trim());
  const retry = options.retry ?? DEFAULT_PROVISIONING_SERVICE_RETRY;
  const sleep = options.sleep ?? ((ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms)));
  const random = options.random ?? Math.random;
  const now = options.now ?? Date.now;
  const base = new URL(`/${PROVISIONING_API_VERSION}/`, options.baseUrl);
  let cachedToken: { value: string; readAt: number } | null = null;

  async function token(forceRead: boolean): Promise<string> {
    if (!forceRead && cachedToken !== null && now() - cachedToken.readAt < TOKEN_REFRESH_MS) return cachedToken.value;
    const value = await readToken(options.tokenPath);
    if (value === "") throw new ProvisioningServiceError(0, "unreachable", `service account token at ${options.tokenPath} is empty`);
    cachedToken = { value, readAt: now() };
    return value;
  }

  function urlOf(input: RequestInput): URL {
    const url = new URL(input.path, base);
    for (const [key, value] of Object.entries(input.query ?? {})) {
      if (value !== undefined) url.searchParams.set(key, String(value));
    }
    return url;
  }

  function requestSignal(input: RequestInput): AbortSignal {
    const timeout = AbortSignal.timeout(input.timeoutMs ?? REQUEST_TIMEOUT_MS);
    return input.signal === undefined ? timeout : AbortSignal.any([input.signal, timeout]);
  }

  async function once(input: RequestInput, forceTokenRead: boolean): Promise<Response> {
    const bearer = await token(forceTokenRead);
    try {
      return await fetchImpl(urlOf(input), {
        method: input.method,
        redirect: "error",
        headers: {
          authorization: `Bearer ${bearer}`,
          accept: "application/json",
          ...(input.body === undefined ? {} : { "content-type": "application/json" }),
          ...input.headers,
        },
        ...(input.body === undefined ? {} : { body: JSON.stringify(input.body) }),
        signal: requestSignal(input),
      });
    } catch (error) {
      if (input.signal?.aborted === true) throw abortedError(input);
      throw new ProvisioningServiceError(0, "unreachable", `provisioning service ${input.method} ${input.path} failed: ${errorMessage(error)}`);
    }
  }

  async function read(response: Response, input: RequestInput): Promise<Answer> {
    try {
      return { status: response.status, text: await response.text() };
    } catch (error) {
      if (input.signal?.aborted === true) throw abortedError(input);
      const brokeOff = `provisioning service ${input.method} ${input.path} broke off its answer: ${errorMessage(error)}`;
      if (input.method === "GET") throw new ProvisioningServiceError(0, "unreachable", brokeOff);
      throw new ProvisioningServiceError(0, UNEXPECTED_RESPONSE, `${brokeOff}; not retried, since the service may already have applied it`);
    }
  }

  async function attempt(input: RequestInput): Promise<Answer> {
    let response = await once(input, false);
    if (response.status === 401) response = await once(input, true);
    const answer = await read(response, input);
    if (response.ok || (input.allowNotFound === true && response.status === 404)) return answer;
    throw errorFromAnswer(answer, response.headers.get("retry-after"));
  }

  async function request(input: RequestInput): Promise<Answer> {
    for (let attemptIndex = 0; ; attemptIndex += 1) {
      try {
        if (input.signal?.aborted === true) throw abortedError(input);
        const response = await attempt(input);
        options.onRequest?.("ok");
        return response;
      } catch (error) {
        options.onRequest?.(outcomeOf(error));
        const transient = error instanceof ProvisioningServiceError && error.transient;
        if (!transient || attemptIndex + 1 >= retry.attempts) throw error;
        const delay = error.retryAfterMs ?? backoffDelayMs(attemptIndex, retry, random);
        await sleep(Math.min(delay, retry.maxDelayMs));
      }
    }
  }

  const userPath = (uid: string) => `users/${userSegment(uid)}/provisioning`;

  const client: ProvisioningServiceClient = {
    async initializeSharedSystemConfig(uid, input) {
      const response = await request({ method: "POST", path: `${userPath(uid)}/initial-shared-system-config`, body: input });
      const { commit } = json<{ commit?: unknown }>(response);
      if (commit === null) return null;
      if (typeof commit !== "string" || !/^[a-f0-9]{40}$/u.test(commit)) {
        throw new ProvisioningServiceError(502, UNEXPECTED_RESPONSE, "Initial Shared system config returned an invalid commit");
      }
      return commit;
    },

    async putProvisioning(uid, spec, putOptions) {
      const response = await request({
        method: "PUT",
        path: userPath(uid),
        body: {
          spec,
          sourceRevision: putOptions.sourceRevision,
          ...(putOptions.expectedResourceVersion === undefined ? {} : { expectedResourceVersion: putOptions.expectedResourceVersion }),
        },
      });
      return { outcome: PUT_OUTCOMES[response.status] ?? "unchanged", resource: json<UserProvisioning>(response) };
    },

    async getProvisioning(uid, getOptions) {
      const timeoutSeconds = getOptions?.timeoutSeconds;
      const response = await request({
        method: "GET",
        path: userPath(uid),
        query: { waitForGeneration: getOptions?.waitForGeneration, timeoutSeconds },
        ...(timeoutSeconds === undefined ? {} : { timeoutMs: timeoutSeconds * 1000 + LONG_POLL_GRACE_MS }),
        allowNotFound: true,
        ...(getOptions?.signal === undefined ? {} : { signal: getOptions.signal }),
      });
      return response.status === 404 ? null : json<UserProvisioning>(response);
    },

    async deleteProvisioning(uid, sourceRevision) {
      if (!isAddressableUid(uid)) return "unnameable";
      try {
        await request({ method: "DELETE", path: userPath(uid), body: { sourceRevision }, allowNotFound: true });
      } catch (error) {
        if (error instanceof ProvisioningServiceError && error.status === 400 && error.code === "invalid-request") return "unnameable";
        throw error;
      }
      return "deleted";
    },

    async listProvisionings(query, listOptions) {
      const response = await request({
        method: "GET",
        path: "provisionings",
        ...(listOptions?.signal === undefined ? {} : { signal: listOptions.signal }),
        query: {
          ready: query?.ready,
          reason: query?.reason,
          workState: query?.workState,
          limit: query?.limit,
          pageToken: query?.pageToken,
        },
      });
      return json<UserProvisioningList>(response);
    },

    async listAllProvisionings(query) {
      const items: UserProvisioning[] = [];
      let pageToken: string | undefined;
      let resourceVersion: string | null = null;
      do {
        const page = await client.listProvisionings({ ...query, ...(pageToken === undefined ? {} : { pageToken }) });
        resourceVersion ??= page.resourceVersion;
        items.push(...page.items);
        pageToken = page.nextPageToken;
      } while (pageToken !== undefined);
      return { items, resourceVersion: resourceVersion ?? "0" };
    },

    async watchProvisionings(watchOptions) {
      const timeoutSeconds = watchOptions.timeoutSeconds ?? 60;
      const response = await request({
        method: "GET",
        path: "provisionings",
        query: { watch: true, resourceVersion: watchOptions.resourceVersion, timeoutSeconds, limit: watchOptions.limit ?? PROVISIONING_WATCH_PAGE_LIMIT },
        timeoutMs: timeoutSeconds * 1000 + LONG_POLL_GRACE_MS,
      });
      return json<UserProvisioningWatchResponse>(response);
    },

    async retryProvisioning(uid, retryRequest, idempotencyKey) {
      const response = await request({
        method: "POST",
        path: `${userPath(uid)}/retry`,
        body: retryRequest,
        headers: { "idempotency-key": idempotencyKey },
      });
      return json<unknown>(response, {});
    },

    async getProvisioningEvents(uid, eventOptions) {
      const response = await request({
        method: "GET",
        path: `${userPath(uid)}/events`,
        allowNotFound: true,
        ...(eventOptions?.signal === undefined ? {} : { signal: eventOptions.signal }),
      });
      return response.status === 404 ? null : json<ProvisioningEventsResponse>(response);
    },

    async getCredential(uid, name, credentialOptions) {
      let response: Answer;
      try {
        response = await request({
          method: "GET",
          path: `users/${userSegment(uid)}/credentials/${encodeURIComponent(name)}`,
          ...(credentialOptions?.signal === undefined ? {} : { signal: credentialOptions.signal }),
        });
      } catch (error) {
        if (error instanceof ProvisioningServiceError && error.status === 409 && error.code === "not-issued") return null;
        throw error;
      }
      return credentialFrom(response.text, name);
    },
    ...gitKeyMethods(request),
  };
  return client;
}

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

export const PROVISIONING_WATCH_RETRY = { baseDelayMs: 1_000, maxDelayMs: 60_000 } as const;

export function startProvisioningWatch(
  client: Pick<ProvisioningServiceClient, "listAllProvisionings" | "watchProvisionings">,
  handlers: ProvisioningWatchHandlers,
  options: ProvisioningWatchOptions = {},
): { stop(): void; stopped: Promise<void> } {
  const sleep = options.sleep ?? ((ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms)));
  const random = options.random ?? Math.random;
  const retry = options.retry ?? PROVISIONING_WATCH_RETRY;
  let stopping = false;

  async function step(resourceVersion: string | null): Promise<{ resourceVersion: string; watched: boolean } | null> {
    if (resourceVersion === null) {
      const listed = await client.listAllProvisionings();
      if (stopping) return null;
      await handlers.onSnapshot(listed.items);
      return { resourceVersion: listed.resourceVersion, watched: false };
    }
    const changed = await client.watchProvisionings({
      resourceVersion,
      timeoutSeconds: options.timeoutSeconds ?? 60,
      limit: options.pageLimit ?? PROVISIONING_WATCH_PAGE_LIMIT,
    });
    if (stopping) return null;
    const changes = orderedChanges(changed);
    if (changes.length > 0) await handlers.onChanges(changes);
    return { resourceVersion: changed.resourceVersion, watched: true };
  }

  async function run(): Promise<void> {
    let resourceVersion: string | null = null;
    let failures = 0;
    let expiries = 0;
    while (!stopping) {
      try {
        const next = await step(resourceVersion);
        if (next === null) return;
        resourceVersion = next.resourceVersion;
        if (next.watched) expiries = 0;
        failures = 0;
      } catch (error) {
        if (error instanceof ProvisioningServiceError && error.code === "resource-version-expired") {
          resourceVersion = null;
          expiries += 1;
          if (expiries > 1) await sleep(backoffDelayMs(expiries - 2, retry, random));
          continue;
        }
        failures += 1;
        handlers.onError(error, failures);
        await sleep(backoffDelayMs(failures - 1, retry, random));
      }
    }
  }

  const stopped = run();
  return {
    stop() {
      stopping = true;
    },
    stopped,
  };
}
