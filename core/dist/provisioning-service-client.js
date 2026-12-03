import { readFile } from "node:fs/promises";
import { PROVISIONING_API_VERSION, } from "@octogee/shared/types/provisioning-service";
export const PROVISIONING_SERVICE_URL_ENV = "PROVISIONING_SERVICE_URL";
export const PROVISIONING_SERVICE_TOKEN_PATH_ENV = "PROVISIONING_SERVICE_TOKEN_PATH";
const TOKEN_REFRESH_MS = 60_000;
const REQUEST_TIMEOUT_MS = 30_000;
const LONG_POLL_GRACE_MS = 15_000;
const UNADDRESSABLE_UIDS = new Set(["", ".", ".."]);
const PUT_OUTCOMES = { 201: "created", 202: "changed" };
export const DEFAULT_PROVISIONING_SERVICE_RETRY = {
    attempts: 4,
    baseDelayMs: 500,
    maxDelayMs: 10_000,
};
const UNEXPECTED_RESPONSE = "unexpected-response";
export class ProvisioningServiceError extends Error {
    status;
    code;
    retryAfterMs;
    constructor(status, code, message, retryAfterMs = null) {
        super(message);
        this.status = status;
        this.code = code;
        this.retryAfterMs = retryAfterMs;
        this.name = "ProvisioningServiceError";
    }
    get transient() {
        return this.code === "unreachable" || this.status === 429 || this.status >= 500;
    }
}
export const PROVISIONING_WATCH_PAGE_LIMIT = 500;
export function compareResourceVersions(left, right) {
    const difference = BigInt(left) - BigInt(right);
    if (difference === 0n)
        return 0;
    return difference < 0n ? -1 : 1;
}
function changeVersion(change) {
    return change.kind === "deleted" ? change.resourceVersion : change.resource.resourceVersion;
}
export function orderedChanges(page) {
    const changes = [
        ...page.items.map((resource) => ({ kind: "upsert", resource })),
        ...(page.deleted ?? []).map((deletion) => ({ kind: "deleted", uid: deletion.uid, resourceVersion: deletion.resourceVersion })),
    ];
    return changes.sort((left, right) => compareResourceVersions(changeVersion(left), changeVersion(right)));
}
export function provisioningServiceConfigFromEnvironment(env) {
    const baseUrl = env[PROVISIONING_SERVICE_URL_ENV]?.trim() ?? "";
    if (baseUrl === "")
        return null;
    const tokenPath = env[PROVISIONING_SERVICE_TOKEN_PATH_ENV]?.trim() ?? "";
    if (tokenPath === "") {
        throw new Error(`${PROVISIONING_SERVICE_URL_ENV} is set but ${PROVISIONING_SERVICE_TOKEN_PATH_ENV} is not`);
    }
    return { baseUrl, tokenPath };
}
export function isAddressableUid(uid) {
    return !UNADDRESSABLE_UIDS.has(uid);
}
function userSegment(uid) {
    if (!isAddressableUid(uid))
        throw new ProvisioningServiceError(400, "invalid-request", "an empty or dot-segment uid cannot name a URL path segment");
    return encodeURIComponent(uid);
}
export function backoffDelayMs(attempt, policy, random) {
    const capped = Math.min(policy.baseDelayMs * 2 ** attempt, policy.maxDelayMs);
    return Math.round(capped * (0.8 + 0.4 * random()));
}
function retryAfterMs(header) {
    if (header === null)
        return null;
    const seconds = Number(header);
    return Number.isFinite(seconds) && seconds >= 0 ? seconds * 1000 : null;
}
function errorMessage(error) {
    return error instanceof Error ? error.message : String(error);
}
function isRecord(value) {
    return typeof value === "object" && value !== null && !Array.isArray(value);
}
function errorFromAnswer(answer, retryAfter) {
    let body = null;
    try {
        body = JSON.parse(answer.text);
    }
    catch {
        body = null;
    }
    const code = isRecord(body) && typeof body.code === "string" ? body.code : UNEXPECTED_RESPONSE;
    const message = isRecord(body) && typeof body.error === "string" ? body.error : `provisioning service answered ${answer.status}`;
    return new ProvisioningServiceError(answer.status, code, message, retryAfterMs(retryAfter));
}
function outcomeOf(error) {
    if (!(error instanceof ProvisioningServiceError))
        return "unreachable";
    if (error.code === "unreachable" || error.code === "aborted")
        return error.code;
    return error.status >= 500 ? "server-error" : "client-error";
}
function gitKeyRelease(body) {
    const remaining = isRecord(body) ? body.remaining : undefined;
    if (typeof remaining !== "number" || !Number.isInteger(remaining) || remaining < 0) {
        throw new ProvisioningServiceError(200, UNEXPECTED_RESPONSE, "provisioning service answered a git key release without a count of remaining rows");
    }
    return { remaining };
}
function credentialFrom(text, name) {
    let body;
    try {
        body = JSON.parse(text);
    }
    catch {
        throw new ProvisioningServiceError(200, UNEXPECTED_RESPONSE, `provisioning service answered an unreadable ${name} credential`);
    }
    if (!isRecord(body) || body.name !== name || typeof body.value !== "string" || body.value === "" || typeof body.version !== "number") {
        throw new ProvisioningServiceError(200, UNEXPECTED_RESPONSE, `provisioning service answered a malformed ${name} credential`);
    }
    return { name, value: body.value, version: body.version };
}
function abortedError(input) {
    return new ProvisioningServiceError(0, "aborted", `provisioning service ${input.method} ${input.path} was aborted by its caller`);
}
function json(answer, emptyBody) {
    if (answer.text === "" && emptyBody !== undefined)
        return emptyBody;
    try {
        return JSON.parse(answer.text);
    }
    catch (error) {
        throw new ProvisioningServiceError(answer.status, UNEXPECTED_RESPONSE, `provisioning service answered unreadable JSON: ${errorMessage(error)}`);
    }
}
function gitKeyMethods(request) {
    return {
        async putGitKey(uid, holder, spec, keyOptions) {
            const response = await request({
                method: "PUT",
                path: `users/${userSegment(uid)}/git-keys/${encodeURIComponent(holder)}`,
                body: { spec },
                ...(keyOptions?.signal === undefined ? {} : { signal: keyOptions.signal }),
            });
            return { outcome: PUT_OUTCOMES[response.status] ?? "unchanged", key: json(response) };
        },
        async getGitKey(uid, holder, keyOptions) {
            const response = await request({
                method: "GET",
                path: `users/${userSegment(uid)}/git-keys/${encodeURIComponent(holder)}`,
                allowNotFound: true,
                ...(keyOptions?.signal === undefined ? {} : { signal: keyOptions.signal }),
            });
            return response.status === 404 ? null : json(response);
        },
        async deleteGitKey(uid, holder, keyOptions) {
            try {
                await request({
                    method: "DELETE",
                    path: `users/${userSegment(uid)}/git-keys/${encodeURIComponent(holder)}`,
                    body: { expectedPublicKey: keyOptions.expectedPublicKey },
                    ...(keyOptions.signal === undefined ? {} : { signal: keyOptions.signal }),
                });
            }
            catch (error) {
                if (error instanceof ProvisioningServiceError && error.status === 409 && error.code === "precondition-failed")
                    return "superseded";
                throw error;
            }
            return "deleted";
        },
        async listGitKeyHolders(keyOptions) {
            const response = await request({ method: "GET", path: "git-key-holders", ...(keyOptions?.signal === undefined ? {} : { signal: keyOptions.signal }) });
            const { holders, asOf } = json(response);
            return { holders, asOf: new Date(asOf) };
        },
        async releaseGitKeyHolder(holder, keyOptions) {
            const response = await request({
                method: "DELETE",
                path: `git-key-holders/${encodeURIComponent(holder)}`,
                body: { putBefore: keyOptions.putBefore.toISOString() },
                ...(keyOptions.signal === undefined ? {} : { signal: keyOptions.signal }),
            });
            return gitKeyRelease(json(response));
        },
        async releaseGatewayGitKeys(gatewayId, keyOptions) {
            const response = await request({
                method: "DELETE",
                path: `gateways/${encodeURIComponent(gatewayId)}/git-keys`,
                ...(keyOptions?.signal === undefined ? {} : { signal: keyOptions.signal }),
            });
            return gitKeyRelease(json(response));
        },
    };
}
export function createProvisioningServiceClient(options) {
    const fetchImpl = options.fetch ?? fetch;
    const readToken = options.readToken ?? (async (path) => (await readFile(path, "utf8")).trim());
    const retry = options.retry ?? DEFAULT_PROVISIONING_SERVICE_RETRY;
    const sleep = options.sleep ?? ((ms) => new Promise((resolve) => setTimeout(resolve, ms)));
    const random = options.random ?? Math.random;
    const now = options.now ?? Date.now;
    const base = new URL(`/${PROVISIONING_API_VERSION}/`, options.baseUrl);
    let cachedToken = null;
    async function token(forceRead) {
        if (!forceRead && cachedToken !== null && now() - cachedToken.readAt < TOKEN_REFRESH_MS)
            return cachedToken.value;
        const value = await readToken(options.tokenPath);
        if (value === "")
            throw new ProvisioningServiceError(0, "unreachable", `service account token at ${options.tokenPath} is empty`);
        cachedToken = { value, readAt: now() };
        return value;
    }
    function urlOf(input) {
        const url = new URL(input.path, base);
        for (const [key, value] of Object.entries(input.query ?? {})) {
            if (value !== undefined)
                url.searchParams.set(key, String(value));
        }
        return url;
    }
    function requestSignal(input) {
        const timeout = AbortSignal.timeout(input.timeoutMs ?? REQUEST_TIMEOUT_MS);
        return input.signal === undefined ? timeout : AbortSignal.any([input.signal, timeout]);
    }
    async function once(input, forceTokenRead) {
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
        }
        catch (error) {
            if (input.signal?.aborted === true)
                throw abortedError(input);
            throw new ProvisioningServiceError(0, "unreachable", `provisioning service ${input.method} ${input.path} failed: ${errorMessage(error)}`);
        }
    }
    async function read(response, input) {
        try {
            return { status: response.status, text: await response.text() };
        }
        catch (error) {
            if (input.signal?.aborted === true)
                throw abortedError(input);
            const brokeOff = `provisioning service ${input.method} ${input.path} broke off its answer: ${errorMessage(error)}`;
            if (input.method === "GET")
                throw new ProvisioningServiceError(0, "unreachable", brokeOff);
            throw new ProvisioningServiceError(0, UNEXPECTED_RESPONSE, `${brokeOff}; not retried, since the service may already have applied it`);
        }
    }
    async function attempt(input) {
        let response = await once(input, false);
        if (response.status === 401)
            response = await once(input, true);
        const answer = await read(response, input);
        if (response.ok || (input.allowNotFound === true && response.status === 404))
            return answer;
        throw errorFromAnswer(answer, response.headers.get("retry-after"));
    }
    async function request(input) {
        for (let attemptIndex = 0;; attemptIndex += 1) {
            try {
                if (input.signal?.aborted === true)
                    throw abortedError(input);
                const response = await attempt(input);
                options.onRequest?.("ok");
                return response;
            }
            catch (error) {
                options.onRequest?.(outcomeOf(error));
                const transient = error instanceof ProvisioningServiceError && error.transient;
                if (!transient || attemptIndex + 1 >= retry.attempts)
                    throw error;
                const delay = error.retryAfterMs ?? backoffDelayMs(attemptIndex, retry, random);
                await sleep(Math.min(delay, retry.maxDelayMs));
            }
        }
    }
    const userPath = (uid) => `users/${userSegment(uid)}/provisioning`;
    const client = {
        async initializeSharedSystemConfig(uid, input) {
            const response = await request({ method: "POST", path: `${userPath(uid)}/initial-shared-system-config`, body: input });
            const { commit } = json(response);
            if (commit === null)
                return null;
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
            return { outcome: PUT_OUTCOMES[response.status] ?? "unchanged", resource: json(response) };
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
            return response.status === 404 ? null : json(response);
        },
        async deleteProvisioning(uid, sourceRevision) {
            if (!isAddressableUid(uid))
                return "unnameable";
            try {
                await request({ method: "DELETE", path: userPath(uid), body: { sourceRevision }, allowNotFound: true });
            }
            catch (error) {
                if (error instanceof ProvisioningServiceError && error.status === 400 && error.code === "invalid-request")
                    return "unnameable";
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
            return json(response);
        },
        async listAllProvisionings(query) {
            const items = [];
            let pageToken;
            let resourceVersion = null;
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
            return json(response);
        },
        async retryProvisioning(uid, retryRequest, idempotencyKey) {
            const response = await request({
                method: "POST",
                path: `${userPath(uid)}/retry`,
                body: retryRequest,
                headers: { "idempotency-key": idempotencyKey },
            });
            return json(response, {});
        },
        async getProvisioningEvents(uid, eventOptions) {
            const response = await request({
                method: "GET",
                path: `${userPath(uid)}/events`,
                allowNotFound: true,
                ...(eventOptions?.signal === undefined ? {} : { signal: eventOptions.signal }),
            });
            return response.status === 404 ? null : json(response);
        },
        async getCredential(uid, name, credentialOptions) {
            let response;
            try {
                response = await request({
                    method: "GET",
                    path: `users/${userSegment(uid)}/credentials/${encodeURIComponent(name)}`,
                    ...(credentialOptions?.signal === undefined ? {} : { signal: credentialOptions.signal }),
                });
            }
            catch (error) {
                if (error instanceof ProvisioningServiceError && error.status === 409 && error.code === "not-issued")
                    return null;
                throw error;
            }
            return credentialFrom(response.text, name);
        },
        ...gitKeyMethods(request),
    };
    return client;
}
export const PROVISIONING_WATCH_RETRY = { baseDelayMs: 1_000, maxDelayMs: 60_000 };
export function startProvisioningWatch(client, handlers, options = {}) {
    const sleep = options.sleep ?? ((ms) => new Promise((resolve) => setTimeout(resolve, ms)));
    const random = options.random ?? Math.random;
    const retry = options.retry ?? PROVISIONING_WATCH_RETRY;
    let stopping = false;
    async function step(resourceVersion) {
        if (resourceVersion === null) {
            const listed = await client.listAllProvisionings();
            if (stopping)
                return null;
            await handlers.onSnapshot(listed.items);
            return { resourceVersion: listed.resourceVersion, watched: false };
        }
        const changed = await client.watchProvisionings({
            resourceVersion,
            timeoutSeconds: options.timeoutSeconds ?? 60,
            limit: options.pageLimit ?? PROVISIONING_WATCH_PAGE_LIMIT,
        });
        if (stopping)
            return null;
        const changes = orderedChanges(changed);
        if (changes.length > 0)
            await handlers.onChanges(changes);
        return { resourceVersion: changed.resourceVersion, watched: true };
    }
    async function run() {
        let resourceVersion = null;
        let failures = 0;
        let expiries = 0;
        while (!stopping) {
            try {
                const next = await step(resourceVersion);
                if (next === null)
                    return;
                resourceVersion = next.resourceVersion;
                if (next.watched)
                    expiries = 0;
                failures = 0;
            }
            catch (error) {
                if (error instanceof ProvisioningServiceError && error.code === "resource-version-expired") {
                    resourceVersion = null;
                    expiries += 1;
                    if (expiries > 1)
                        await sleep(backoffDelayMs(expiries - 2, retry, random));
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
