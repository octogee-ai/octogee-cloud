import { afterEach, beforeEach, describe, expect, it } from "vitest";
import type { UserProvisioningSpec } from "@octogee/shared/types/provisioning-service";
import { startFakeProvisioningService, type FakeProvisioningService } from "./fixtures/provisioning-service-fake.js";
import {
  createProvisioningServiceClient,
  provisioningServiceConfigFromEnvironment,
  ProvisioningServiceError,
  startProvisioningWatch,
  type ProvisioningChange,
  type ProvisioningServiceClientOptions,
  type ProvisioningServiceRequestOutcome,
} from "./provisioning-service-client.js";

const SPEC: UserProvisioningSpec = {
  slug: "lin",
  displayName: { first: "lin", last: "Wu" },
  email: "lin@example.test",
  avatarUrl: null,
  chat: { teamDisplayName: "Lin's Workspace", defaultAgent: { enabled: true } },
  git: { repositories: ["workspace", "project-coaches"], systemConfigRepository: true },
  agentIds: ["octogee-lin-coach"],
};

const describeChange = (change: ProvisioningChange) => change.kind === "deleted" ? `deleted ${change.uid}` : `upsert ${change.resource.uid}`;
const versionOf = (change: ProvisioningChange) => change.kind === "deleted" ? change.resourceVersion : change.resource.resourceVersion;

async function until(condition: () => boolean): Promise<void> {
  for (let attempt = 0; attempt < 200 && !condition(); attempt += 1) await new Promise((resolve) => setTimeout(resolve, 10));
  expect(condition()).toBe(true);
}

let fake: FakeProvisioningService;
let token: string;
let outcomes: ProvisioningServiceRequestOutcome[];
let sleeps: number[];

function client(overrides: Partial<ProvisioningServiceClientOptions> = {}) {
  return createProvisioningServiceClient({
    baseUrl: fake.url,
    tokenPath: "/var/run/secrets/provisioning-service/token",
    readToken: async () => token,
    sleep: async (ms) => {
      sleeps.push(ms);
    },
    random: () => 0.5,
    onRequest: (outcome) => outcomes.push(outcome),
    ...overrides,
  });
}

beforeEach(async () => {
  fake = await startFakeProvisioningService({ tokens: ["token-1"] });
  token = "token-1";
  outcomes = [];
  sleeps = [];
});

afterEach(async () => {
  await fake.close();
});

describe("provisioning service configuration", () => {
  it("is off when no service URL is set", () => {
    expect(provisioningServiceConfigFromEnvironment({})).toBeNull();
  });

  it("refuses a service URL without a token path", () => {
    expect(() => provisioningServiceConfigFromEnvironment({ PROVISIONING_SERVICE_URL: "http://svc" })).toThrow(/TOKEN_PATH/);
  });

  it("reads the URL and token path", () => {
    expect(provisioningServiceConfigFromEnvironment({
      PROVISIONING_SERVICE_URL: "http://svc",
      PROVISIONING_SERVICE_TOKEN_PATH: "/token",
    })).toEqual({ baseUrl: "http://svc", tokenPath: "/token" });
  });
});

describe("provisioning service client", () => {
  it("creates, leaves unchanged and changes a user's spec with the projected token", async () => {
    const api = client();

    const created = await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });
    const unchanged = await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });
    const changed = await api.putProvisioning("u1", { ...SPEC, email: "new@example.test" }, { sourceRevision: "1" });

    expect([created.outcome, unchanged.outcome, changed.outcome]).toEqual(["created", "unchanged", "changed"]);
    expect(changed.resource.generation).toBe(2);
    expect(fake.requests[0]).toMatchObject({ method: "PUT", path: "/v1/users/u1/provisioning", authorization: "Bearer token-1" });
  });

  it("sends expectedResourceVersion and surfaces precondition-failed without retrying", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });

    const error = await api.putProvisioning("u1", SPEC, { sourceRevision: "1", expectedResourceVersion: "999" }).catch((caught: unknown) => caught);

    expect(error).toBeInstanceOf(ProvisioningServiceError);
    expect(error).toMatchObject({ status: 409, code: "precondition-failed" });
    expect(fake.requests.at(-1)?.body).toEqual({ spec: SPEC, sourceRevision: "1", expectedResourceVersion: "999" });
    expect(sleeps).toEqual([]);
  });

  it("answers null for a user the service does not manage", async () => {
    await expect(client().getProvisioning("nobody")).resolves.toBeNull();
    await expect(client().getProvisioningEvents("nobody")).resolves.toBeNull();
  });

  it("long-polls a single resource with waitForGeneration", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });

    await api.getProvisioning("u1", { waitForGeneration: 1, timeoutSeconds: 5 });

    expect(fake.requests.at(-1)?.query).toEqual({ waitForGeneration: "1", timeoutSeconds: "5" });
  });

  it("retries transient failures with backoff, honouring Retry-After", async () => {
    fake.failNext(503, 1, 2);
    fake.failNext(500);

    await client().putProvisioning("u1", SPEC, { sourceRevision: "1" });

    expect(sleeps).toEqual([2000, 1000]);
    expect(outcomes).toEqual(["server-error", "server-error", "ok"]);
  });

  it("gives up after the configured attempts and reports the last error", async () => {
    fake.failNext(503, 5);

    await expect(client().putProvisioning("u1", SPEC, { sourceRevision: "1" })).rejects.toMatchObject({ status: 503, transient: true });
    expect(outcomes).toEqual(["server-error", "server-error", "server-error", "server-error"]);
  });

  it("reports an unreachable service as a transient error", async () => {
    await fake.close();
    const api = client({ retry: { attempts: 2, baseDelayMs: 1, maxDelayMs: 1 } });

    await expect(api.listProvisionings()).rejects.toMatchObject({ code: "unreachable", transient: true });
    expect(outcomes).toEqual(["unreachable", "unreachable"]);
    fake = await startFakeProvisioningService();
  });

  it("re-reads a rotated token when the service rejects the cached one", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });
    fake.acceptedTokens = new Set(["token-2"]);
    token = "token-2";

    await api.getProvisioning("u1");

    expect(fake.requests.slice(-2).map((request) => request.authorization)).toEqual(["Bearer token-1", "Bearer token-2"]);
  });

  it("does not retry a request the service refuses", async () => {
    fake.acceptedTokens = new Set(["other"]);

    await expect(client().getProvisioning("u1")).rejects.toMatchObject({ status: 401, code: "unauthenticated" });
    expect(sleeps).toEqual([]);
  });

  it("lists every page and returns the first page's resource version", async () => {
    const api = client();
    for (const uid of ["a", "b", "c"]) await api.putProvisioning(uid, SPEC, { sourceRevision: "1" });

    const listed = await api.listAllProvisionings({ limit: 2 });

    expect(listed.items.map((item) => item.uid)).toEqual(["a", "b", "c"]);
    expect(listed.resourceVersion).toBe("3");
  });

  it("passes the ready filter through", async () => {
    await client().listProvisionings({ ready: false });

    expect(fake.requests.at(-1)?.query).toEqual({ ready: "false" });
  });

  it("sends the retry with its idempotency key", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });

    await api.retryProvisioning("u1", { expectedAttempts: 0 }, "key-1");

    expect(fake.requests.at(-1)).toMatchObject({ method: "POST", path: "/v1/users/u1/provisioning/retry", idempotencyKey: "key-1", body: { expectedAttempts: 0 } });
  });

  it("waits out a rate limit with its capped Retry-After, then succeeds", async () => {
    fake.failNext(429, 1, 3600);

    await client().putProvisioning("u1", SPEC, { sourceRevision: "1" });

    expect(sleeps).toEqual([10_000]);
    expect(outcomes).toEqual(["client-error", "ok"]);
    expect(fake.resources.has("u1")).toBe(true);
  });

  it("caps a long Retry-After at the retry policy's maximum delay", async () => {
    fake.failNext(503, 1, 3600);

    await client().putProvisioning("u1", SPEC, { sourceRevision: "1" });

    expect(sleeps).toEqual([10_000]);
  });

  it("sends any uid the platform admits as one encoded path segment", async () => {
    const api = client();

    await api.getProvisioning("lin@example.test/x?y#z %").catch(() => undefined);
    await api.getCredential("../provisionings", "user-chat-token").catch(() => undefined);

    expect(fake.requests.map((request) => request.path)).toEqual([
      "/v1/users/lin%40example.test%2Fx%3Fy%23z%20%25/provisioning",
      "/v1/users/..%2Fprovisionings/credentials/user-chat-token",
    ]);
  });

  it("refuses only the dot segments a URL path cannot carry, without a request", async () => {
    const api = client();

    await expect(api.getProvisioning("..")).rejects.toMatchObject({ status: 400, code: "invalid-request" });
    await expect(api.getProvisioning(".")).rejects.toMatchObject({ status: 400, code: "invalid-request" });
    expect(fake.requests).toEqual([]);
  });

  it("stops a request and its retries when the caller aborts", async () => {
    let fetches = 0;
    const api = client({
      retry: { attempts: 5, baseDelayMs: 1, maxDelayMs: 1 },
      fetch: (_url, init) => {
        fetches += 1;
        return new Promise((_resolve, reject) => init?.signal?.addEventListener("abort", () => reject(init.signal?.reason)));
      },
    });
    const controller = new AbortController();
    setTimeout(() => controller.abort(), 20);

    await expect(api.getProvisioning("u1", { signal: controller.signal })).rejects.toMatchObject({ code: "aborted" });
    await expect(api.listProvisionings({}, { signal: controller.signal })).rejects.toMatchObject({ code: "aborted" });
    await expect(api.getProvisioningEvents("u1", { signal: controller.signal })).rejects.toMatchObject({ code: "aborted" });
    await expect(api.getCredential("u1", "agent-chat-token", { signal: controller.signal })).rejects.toMatchObject({ code: "aborted" });

    expect(fetches).toBe(1);
    expect(sleeps).toEqual([]);
  });

  it.each([200, 503])("reports a caller abort while reading a %i answer as aborted, without retrying", async (status) => {
    let fetches = 0;
    const api = client({
      retry: { attempts: 5, baseDelayMs: 1, maxDelayMs: 1 },
      fetch: async (_url, init) => {
        fetches += 1;
        const body = new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(new TextEncoder().encode("{\"items\""));
            init?.signal?.addEventListener("abort", () => controller.error(init.signal?.reason));
          },
        });
        return new Response(body, { status, headers: { "content-type": "application/json" } });
      },
    });
    const controller = new AbortController();
    setTimeout(() => controller.abort(), 20);

    await expect(api.listProvisionings({}, { signal: controller.signal })).rejects.toMatchObject({ code: "aborted" });

    expect(fetches).toBe(1);
    expect(outcomes).toEqual(["aborted"]);
    expect(sleeps).toEqual([]);
  });

  it("retries an answer whose body fails without a caller abort as unreachable", async () => {
    let fetches = 0;
    const api = client({
      retry: { attempts: 2, baseDelayMs: 1, maxDelayMs: 1 },
      fetch: async () => {
        fetches += 1;
        const body = new ReadableStream<Uint8Array>({ start: (controller) => controller.error(new TypeError("terminated")) });
        return new Response(body, { status: 200 });
      },
    });

    await expect(api.listProvisionings()).rejects.toMatchObject({ code: "unreachable", transient: true });

    expect(fetches).toBe(2);
    expect(outcomes).toEqual(["unreachable", "unreachable"]);
  });

  it("does not retry a write whose answer breaks off, since the service may have applied it", async () => {
    let fetches = 0;
    const api = client({
      retry: { attempts: 3, baseDelayMs: 1, maxDelayMs: 1 },
      fetch: async () => {
        fetches += 1;
        const body = new ReadableStream<Uint8Array>({ start: (controller) => controller.error(new TypeError("terminated")) });
        return new Response(body, { status: 200 });
      },
    });

    await expect(api.putProvisioning("u1", SPEC, { sourceRevision: "1", expectedResourceVersion: "7" })).rejects.toMatchObject({ code: "unexpected-response", transient: false });
    await expect(api.releaseGitKeyHolder("gateway-a/pod-a", { putBefore: new Date() })).rejects.toMatchObject({ code: "unexpected-response", transient: false });

    expect(fetches).toBe(2);
  });

  it("refuses to follow redirects", async () => {
    const seen: RequestInit[] = [];
    const api = client({
      fetch: async (url, init) => {
        seen.push(init ?? {});
        return fetch(url, init);
      },
    });

    await api.getProvisioning("u1");

    expect(seen.map((init) => init.redirect)).toEqual(["error"]);
  });

  it("answers deleted for a provisioning it removes or that was already gone", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });

    await expect(api.deleteProvisioning("u1", "1")).resolves.toBe("deleted");
    await expect(api.deleteProvisioning("u1", "1")).resolves.toBe("deleted");
    expect(fake.requests.at(-1)?.body).toEqual({ sourceRevision: "1" });
  });

  it("surfaces a write or delete from a stale source revision as stale-source-revision without retrying", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "5" });

    await expect(api.deleteProvisioning("u1", "4")).rejects.toMatchObject({ status: 409, code: "stale-source-revision", transient: false });
    await api.deleteProvisioning("u1", "5");
    await expect(api.putProvisioning("u1", SPEC, { sourceRevision: "5" })).rejects.toMatchObject({ status: 409, code: "stale-source-revision", transient: false });
    await expect(api.putProvisioning("u1", SPEC, { sourceRevision: "6" })).resolves.toMatchObject({ outcome: "created", resource: { sourceRevision: "6" } });
    expect(sleeps).toEqual([]);
  });

  it("answers unnameable, not an error, for a uid the service cannot name", async () => {
    await expect(client().deleteProvisioning("lin@example.test", "1")).resolves.toBe("unnameable");
    await expect(client().deleteProvisioning("..", "1")).resolves.toBe("unnameable");
  });

  it.each([["{}"], ['{"remaining":"0"}'], ['{"remaining":-1}'], ['{"remaining":1.5}']])("answers unexpected-response when a git key release answers %s instead of a count of remaining rows", async (body) => {
    const api = client({ fetch: async () => new Response(body, { status: 202, headers: { "content-type": "application/json" } }) });

    await expect(api.releaseGatewayGitKeys("gateway-a")).rejects.toMatchObject({ code: "unexpected-response" });
    await expect(api.releaseGitKeyHolder("gateway-a/pod-a", { putBefore: new Date() })).rejects.toMatchObject({ code: "unexpected-response" });
  });

  it("answers unexpected-response when an accepted retry has a body that is not JSON", async () => {
    const api = client({ fetch: async () => new Response("<html>accepted</html>", { status: 202 }) });

    await expect(api.retryProvisioning("u1", {}, "k1")).rejects.toMatchObject({ status: 202, code: "unexpected-response" });
  });

  it("reads an issued credential and answers null while it is not issued", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });

    await expect(api.getCredential("u1", "user-chat-token")).resolves.toBeNull();
    fake.issueCredential("u1", "user-chat-token", "user-token-1");

    await expect(api.getCredential("u1", "user-chat-token")).resolves.toEqual({ name: "user-chat-token", value: "user-token-1", version: 1 });
    expect(fake.requests.at(-1)?.path).toBe("/v1/users/u1/credentials/user-chat-token");
  });

  it("releases a git key only while it still holds the expected public key, and answers superseded otherwise", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });
    await api.putGitKey("u1", "gateway-a/pod-a", { publicKey: "ssh-ed25519 AAAA old" });
    await api.putGitKey("u1", "gateway-a/pod-a", { publicKey: "ssh-ed25519 BBBB new" });

    await expect(api.deleteGitKey("u1", "gateway-a/pod-a", { expectedPublicKey: "ssh-ed25519 AAAA old" })).resolves.toBe("superseded");
    expect(fake.requests.at(-1)).toMatchObject({ method: "DELETE", path: "/v1/users/u1/git-keys/gateway-a%2Fpod-a", body: { expectedPublicKey: "ssh-ed25519 AAAA old" } });
    await expect(api.deleteGitKey("u1", "gateway-a/pod-a", { expectedPublicKey: "ssh-ed25519 BBBB new" })).resolves.toBe("deleted");
    expect(fake.gitKeys.get("u1/gateway-a/pod-a")?.deletionRequestedAt).toEqual(expect.any(String));
    expect(fake.completeGitKeyReleases()).toBe(1);
    expect(fake.gitKeys.has("u1/gateway-a/pod-a")).toBe(false);
    expect(sleeps).toEqual([]);
  });

  it("releases a retired gateway's git keys across users and answers the rows that remain", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });
    await api.putProvisioning("u2", SPEC, { sourceRevision: "1" });
    await api.putGitKey("u1", "gateway-a/pod-a", { publicKey: "ssh-ed25519 AAAA lin" });
    await api.putGitKey("u2", "gateway-a/pod-a", { publicKey: "ssh-ed25519 AAAA mei" });
    await api.putGitKey("u1", "gateway-b/pod-b", { publicKey: "ssh-ed25519 BBBB lin" });

    await expect(api.releaseGatewayGitKeys("gateway-a")).resolves.toEqual({ remaining: 2 });
    expect(fake.requests.at(-1)).toMatchObject({ method: "DELETE", path: "/v1/gateways/gateway-a/git-keys" });
    fake.completeGitKeyReleases();

    await expect(api.releaseGatewayGitKeys("gateway-a")).resolves.toEqual({ remaining: 0 });
    expect([...fake.gitKeys.keys()]).toEqual(["u1/gateway-b/pod-b"]);
  });

  it("answers each put's sequence and reads a key back with the put sequence its status has observed", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });

    const first = await api.putGitKey("u1", "gateway-a/pod-a", { publicKey: "ssh-ed25519 AAAA one" });
    const again = await api.putGitKey("u1", "gateway-a/pod-a", { publicKey: "ssh-ed25519 AAAA one" });

    expect([first.key.putSequence, again.key.putSequence]).toEqual([1, 2]);
    await expect(api.getGitKey("u1", "gateway-a/pod-a")).resolves.toMatchObject({ putSequence: 2, status: { observedPutSequence: 0 } });
    expect(fake.requests.at(-1)).toMatchObject({ method: "GET", path: "/v1/users/u1/git-keys/gateway-a%2Fpod-a" });
    await expect(api.getGitKey("u1", "gateway-a/pod-b")).resolves.toBeNull();
  });

  it("lists git key holders and releases one holder's keys across users", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });
    await api.putProvisioning("u2", SPEC, { sourceRevision: "1" });
    await api.putGitKey("u1", "gateway-a/pod-old", { publicKey: "ssh-ed25519 AAAA lin" });
    await api.putGitKey("u2", "gateway-a/pod-old", { publicKey: "ssh-ed25519 AAAA mei" });
    await api.putGitKey("u1", "gateway-a/pod-new", { publicKey: "ssh-ed25519 BBBB lin" });

    const before = Date.now();
    const listing = await api.listGitKeyHolders();
    expect(listing.holders).toEqual([
      { holder: "gateway-a/pod-new", gatewayId: "gateway-a" },
      { holder: "gateway-a/pod-old", gatewayId: "gateway-a" },
    ]);
    expect(listing.asOf).toBeInstanceOf(Date);
    expect(listing.asOf.getTime()).toBeGreaterThanOrEqual(before);
    expect(fake.requests.at(-1)).toMatchObject({ method: "GET", path: "/v1/git-key-holders" });
    await expect(api.releaseGitKeyHolder("gateway-a/pod-old", { putBefore: new Date("2026-11-30T12:00:00Z") })).resolves.toEqual({ remaining: 2 });
    expect(fake.requests.at(-1)).toMatchObject({ method: "DELETE", path: "/v1/git-key-holders/gateway-a%2Fpod-old", body: { putBefore: "2026-11-30T12:00:00.000Z" } });
    fake.completeGitKeyReleases();

    await expect(api.releaseGitKeyHolder("gateway-a/pod-old", { putBefore: new Date("2026-11-30T12:00:00Z") })).resolves.toEqual({ remaining: 0 });
    expect([...fake.gitKeys.keys()]).toEqual(["u1/gateway-a/pod-new"]);
  });

  it.each([["gateway-a"], ["gateway-a/Pod_A"], ["gateway a/pod-a"]])("refuses the git key holder %j, which is not a gateway id and a pod name", async (holder) => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });

    await expect(api.putGitKey("u1", holder, { publicKey: "ssh-ed25519 AAAA lin" })).rejects.toMatchObject({ status: 400, code: "invalid-request" });
    await expect(api.releaseGitKeyHolder(holder, { putBefore: new Date() })).rejects.toMatchObject({ status: 400, code: "invalid-request" });
  });

  it("puts a gateway's git key and reports whether the service created, changed or kept it", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });

    const created = await api.putGitKey("u1", "gateway-a/pod-a", { publicKey: "ssh-ed25519 AAAA one" });
    const unchanged = await api.putGitKey("u1", "gateway-a/pod-a", { publicKey: "ssh-ed25519 AAAA one" });
    const changed = await api.putGitKey("u1", "gateway-a/pod-a", { publicKey: "ssh-ed25519 BBBB two" });

    expect([created.outcome, unchanged.outcome, changed.outcome]).toEqual(["created", "unchanged", "changed"]);
    expect(changed.key).toMatchObject({ uid: "u1", gatewayId: "gateway-a", holder: "gateway-a/pod-a", generation: 2, spec: { publicKey: "ssh-ed25519 BBBB two" } });
    expect(fake.requests.at(-1)).toMatchObject({
      method: "PUT",
      path: "/v1/users/u1/git-keys/gateway-a%2Fpod-a",
      authorization: "Bearer token-1",
      body: { spec: { publicKey: "ssh-ed25519 BBBB two" } },
    });
  });

  it("surfaces a git key put for a user the service does not manage as a 404", async () => {
    await expect(client().putGitKey("nobody", "gateway-a/pod-a", { publicKey: "ssh-ed25519 AAAA one" }))
      .rejects.toMatchObject({ status: 404, code: "not-found", transient: false });
  });

  it("stops a git key put when the caller aborts", async () => {
    const api = client({
      fetch: (_url, init) => new Promise((_resolve, reject) => init?.signal?.addEventListener("abort", () => reject(init.signal?.reason))),
    });
    const controller = new AbortController();
    setTimeout(() => controller.abort(), 20);

    await expect(api.putGitKey("u1", "gateway-a/pod-a", { publicKey: "ssh-ed25519 AAAA one" }, { signal: controller.signal }))
      .rejects.toMatchObject({ code: "aborted" });
  });

  it("surfaces a refused credential read as a 403 without retrying", async () => {
    const api = client();
    await api.putProvisioning("u1", SPEC, { sourceRevision: "1" });
    fake.credentialReader = false;

    await expect(api.getCredential("u1", "agent-chat-token")).rejects.toMatchObject({ status: 403, code: "forbidden", transient: false });
    expect(sleeps).toEqual([]);
  });
});

describe("provisioning watch", () => {
  it("lists, then watches from the list's version, and relists after the version expires", async () => {
    const api = client();
    await api.putProvisioning("a", SPEC, { sourceRevision: "1" });
    const snapshots: string[][] = [];
    const changes: string[][] = [];
    let resolveSecondSnapshot: () => void = () => undefined;
    const secondSnapshot = new Promise<void>((resolve) => {
      resolveSecondSnapshot = resolve;
    });

    const watch = startProvisioningWatch(api, {
      onSnapshot: async (items) => {
        snapshots.push(items.map((item) => item.uid));
        if (snapshots.length === 1) {
          await api.putProvisioning("b", SPEC, { sourceRevision: "1" });
        } else {
          resolveSecondSnapshot();
        }
      },
      onChanges: async (page: readonly ProvisioningChange[]) => {
        changes.push(page.map(describeChange));
        fake.expireBefore(100);
      },
      onError: (error) => {
        throw error;
      },
    }, { timeoutSeconds: 1 });

    await secondSnapshot;
    watch.stop();
    fake.expireBefore(0);
    await api.putProvisioning("c", SPEC, { sourceRevision: "1" });
    await watch.stopped;

    expect(snapshots).toEqual([["a"], ["a", "b"]]);
    expect(changes).toEqual([["upsert b"]]);
  });

  it("applies a page's deletions and changes in resource version order", async () => {
    const api = client();
    const pages: string[][] = [];
    const watch = startProvisioningWatch(api, {
      onSnapshot: async () => {
        await api.putProvisioning("a", SPEC, { sourceRevision: "1" });
        await api.deleteProvisioning("a", "1");
        await api.putProvisioning("a", SPEC, { sourceRevision: "2" });
      },
      onChanges: async (page) => {
        pages.push(page.map((change) => `${describeChange(change)} ${versionOf(change)}`));
      },
      onError: (error) => {
        throw error;
      },
    }, { timeoutSeconds: 1 });

    await until(() => pages.length > 0);
    watch.stop();
    await api.putProvisioning("z", SPEC, { sourceRevision: "1" });
    await watch.stopped;

    expect(pages[0]).toEqual(["deleted a 2", "upsert a 3"]);
  });

  it("follows watch pages until it has caught up", async () => {
    const api = client();
    const seen: string[] = [];
    const watch = startProvisioningWatch(api, {
      onSnapshot: async () => {
        for (const uid of ["a", "b", "c", "d", "e"]) await api.putProvisioning(uid, SPEC, { sourceRevision: "1" });
      },
      onChanges: async (page) => {
        seen.push(...page.map(describeChange));
      },
      onError: (error) => {
        throw error;
      },
    }, { timeoutSeconds: 1, pageLimit: 2 });

    await until(() => seen.length === 5);
    watch.stop();
    await api.putProvisioning("z", SPEC, { sourceRevision: "1" });
    await watch.stopped;

    const watches = fake.requests.filter((request) => request.query.watch === "true");
    expect(seen).toEqual(["upsert a", "upsert b", "upsert c", "upsert d", "upsert e"]);
    expect(watches.slice(0, 3).map((request) => [request.query.limit, request.query.resourceVersion])).toEqual([["2", "0"], ["2", "2"], ["2", "4"]]);
  });

  it("backs off before relisting when the resource version keeps expiring", async () => {
    const watchSleeps: number[] = [];
    let lists = 0;
    const expiring = {
      listAllProvisionings: async () => {
        lists += 1;
        if (lists === 4) watch.stop();
        return { items: [], resourceVersion: "1" };
      },
      watchProvisionings: async () => {
        throw new ProvisioningServiceError(410, "resource-version-expired", "too old");
      },
    };

    const watch = startProvisioningWatch(expiring, {
      onSnapshot: async () => undefined,
      onChanges: async () => undefined,
      onError: () => undefined,
    }, {
      random: () => 0.5,
      retry: { baseDelayMs: 100, maxDelayMs: 1_000 },
      sleep: async (ms) => {
        watchSleeps.push(ms);
      },
    });
    await watch.stopped;

    expect(watchSleeps).toEqual([100, 200]);
  });

  it("backs off and reports while the service is unreachable", async () => {
    const api = client({ retry: { attempts: 1, baseDelayMs: 1, maxDelayMs: 1 } });
    fake.failNext(503, 2);
    const failures: number[] = [];
    let resolveSnapshot: () => void = () => undefined;
    const snapshot = new Promise<void>((resolve) => {
      resolveSnapshot = resolve;
    });
    const watchSleeps: number[] = [];

    const watch = startProvisioningWatch(api, {
      onSnapshot: async () => {
        resolveSnapshot();
      },
      onChanges: async () => undefined,
      onError: (_error, consecutive) => failures.push(consecutive),
    }, {
      timeoutSeconds: 1,
      random: () => 0.5,
      sleep: async (ms) => {
        watchSleeps.push(ms);
      },
    });

    await snapshot;
    watch.stop();
    await watch.stopped;

    expect(failures).toEqual([1, 2]);
    expect(watchSleeps).toEqual([1000, 2000]);
  });
});
