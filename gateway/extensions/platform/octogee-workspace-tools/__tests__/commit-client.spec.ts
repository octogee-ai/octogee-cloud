import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, it, expect, vi } from "vitest";
import {
  createCommitClient,
  COMMIT_PATH,
  TURN_CAPABILITY_TOKEN_PATH,
  TURN_TOKEN_HEADER,
  type CommitClientOptions,
  type CommitRequest,
} from "../commit-client.js";
import { readMattermostAgentProofSecret } from "../mattermost-agent-proof.js";

interface FakeCall { url: string; method: string; headers: Record<string, string>; body: unknown }

function fakeFetch(res: { ok: boolean; status: number; payload: unknown } | (() => never)) {
  const calls: FakeCall[] = [];
  const impl = async (url: string, init?: { method?: string; headers?: Record<string, string>; body?: string }) => {
    calls.push({ url, method: init?.method ?? "GET", headers: init?.headers ?? {}, body: init?.body ? JSON.parse(init.body) : undefined });
    if (typeof res === "function") res();
    return {
      ok: res.ok,
      status: res.status,
      json: async () => res.payload,
      text: async () => JSON.stringify(res.payload),
    };
  };
  return { impl, calls };
}

const CONTROL = "http://127.0.0.1:3001";
const PUSHED = "0123456789abcdef0123456789abcdef01234567";
const AGENT_ID = "octogee-acme-coach";
const TURN_TOKEN = "v1.signed-turn-payload.signed-ed25519-sig";
const PUSHED_RESULT = { committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 };

function clientOptions(fetchImpl: ReturnType<typeof fakeFetch>["impl"]) {
  return {
    controlUrl: CONTROL,
    fetchImpl,
    turnTokenProvider: async () => TURN_TOKEN,
  };
}

describe("commit-client.commit", () => {
  it("POSTs slug + message to the internal commit path with X-Octogee-Turn-Token and returns the result", async () => {
    const { impl, calls } = fakeFetch({ ok: true, status: 200, payload: { committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 } });
    const client = createCommitClient(clientOptions(impl));

    const r = await client.commit(AGENT_ID, "acme", { message: "agent: finished onboarding" });

    expect(r).toEqual({ committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 });
    expect(calls[0]).toMatchObject({
      url: `${CONTROL}${COMMIT_PATH}`,
      method: "POST",
      body: { agentId: AGENT_ID, slug: "acme", message: "agent: finished onboarding" },
    });
    expect(calls[0].headers[TURN_TOKEN_HEADER]).toBe(TURN_TOKEN);
    expect(calls[0].headers["x-octogee-agent-proof-signature"]).toBeUndefined();
  });

  it("sends explicit completion and requires a confirmation from the edge", async () => {
    const pushed = { committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 };
    const { impl, calls } = fakeFetch({ ok: true, status: 200, payload: pushed });
    const client = createCommitClient(clientOptions(impl));
    await expect(client.commit(AGENT_ID, "acme", { completeOnboarding: true })).rejects.toMatchObject({ code: "bad-response" });
    const call = calls[0]!;
    expect(call.body).toEqual({ agentId: AGENT_ID, slug: "acme", completeOnboarding: true });
    expect(call.headers[TURN_TOKEN_HEADER]).toBe(TURN_TOKEN);
    const confirmed = fakeFetch({ ok: true, status: 200, payload: { ...pushed, onboardingComplete: true } });
    await expect(createCommitClient(clientOptions(confirmed.impl)).commit(AGENT_ID, "acme", { completeOnboarding: true })).resolves.toEqual(pushed);
  });

  it("sends the paths to delete and returns what the edge deleted", async () => {
    const pushed = { committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 };
    const deleted = [{ path: "drafts", files: 3 }];
    const { impl, calls } = fakeFetch({ ok: true, status: 200, payload: { ...pushed, deleted } });

    const result = await createCommitClient(clientOptions(impl)).commit(AGENT_ID, "acme", { deletePaths: ["drafts/"] });

    expect(result).toEqual({ ...pushed, deleted });
    expect(calls[0]!.body).toEqual({ agentId: AGENT_ID, slug: "acme", deletePaths: ["drafts/"] });
    expect(calls[0]!.headers[TURN_TOKEN_HEADER]).toBe(TURN_TOKEN);
  });

  it("lets the edge refuse a delete that is not a list", async () => {
    const { impl, calls } = fakeFetch({ ok: false, status: 400, payload: { error: "bad deletePaths", code: "BAD_DELETE_PATHS" } });
    const client = createCommitClient({ fetchImpl: impl, turnTokenProvider: async () => TURN_TOKEN });

    for (const deletePaths of ["drafts", "", 7, 0, false, {}, { length: 0 }]) {
      await expect(client.commit("octogee-acme-coach", "acme", { deletePaths: deletePaths as never })).rejects.toMatchObject({ edgeCode: "BAD_DELETE_PATHS" });
      expect(calls.at(-1)?.body).toMatchObject({ deletePaths });
    }
  });

  it.each([undefined, [], [{ path: "notes", files: 1 }], [{ path: "drafts" }]])("does not report a delete that the edge did not confirm: %j", async (deleted) => {
    const { impl } = fakeFetch({ ok: true, status: 200, payload: { committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0, deleted } });
    await expect(createCommitClient(clientOptions(impl)).commit(AGENT_ID, "acme", { deletePaths: ["drafts"] }))
      .rejects.toMatchObject({ code: "bad-response", message: expect.stringContaining("delete was not confirmed") });
  });

  it("omits message when not provided", async () => {
    const { impl, calls } = fakeFetch({
      ok: true,
      status: 200,
      payload: { committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 },
    });
    const client = createCommitClient(clientOptions(impl));
    await client.commit(AGENT_ID, "acme");
    expect(calls[0].body).toEqual({ agentId: AGENT_ID, slug: "acme" });
  });

  it("reports a clean no-op when there was nothing to commit", async () => {
    const { impl } = fakeFetch({ ok: true, status: 200, payload: { committed: false, pushed: true, nothingToCommit: true, commit: PUSHED, divertedBlobs: 2 } });
    const client = createCommitClient(clientOptions(impl));
    expect(await client.commit(AGENT_ID, "acme")).toEqual({ committed: false, pushed: true, nothingToCommit: true, commit: PUSHED, divertedBlobs: 2 });
  });

  it.each([
    { committed: undefined }, { committed: "true" }, { pushed: undefined }, { nothingToCommit: undefined },
    { divertedBlobs: undefined }, { divertedBlobs: -1 }, { divertedBlobs: 1.5 }, { divertedBlobs: "0" },
  ])("rejects a success response with %j", async (patch) => {
    const { impl } = fakeFetch({ ok: true, status: 200, payload: { ...PUSHED_RESULT, ...patch } });
    await expect(createCommitClient(clientOptions(impl)).commit(AGENT_ID, "acme")).rejects.toMatchObject({ code: "bad-response" });
  });

  it.each([
    ["missing", undefined],
    ["abbreviated", "0123456"],
    ["uppercase", PUSHED.toUpperCase()],
    ["SHA-256 length", `${PUSHED}${"0".repeat(24)}`],
    ["not a string", 7],
  ])("rejects a pushed response whose commit is %s", async (_label, commit) => {
    const { impl } = fakeFetch({
      ok: true,
      status: 200,
      payload: { committed: true, pushed: true, nothingToCommit: false, commit, divertedBlobs: 0 },
    });
    const client = createCommitClient(clientOptions(impl));
    await expect(client.commit(AGENT_ID, "acme")).rejects.toMatchObject({ code: "bad-response" });
  });

  it("rejects a success response when the checkpoint did not reach the remote", async () => {
    const { impl } = fakeFetch({ ok: true, status: 200, payload: { committed: true, pushed: false, nothingToCommit: false, divertedBlobs: 0 } });
    const client = createCommitClient(clientOptions(impl));
    await expect(client.commit(AGENT_ID, "acme")).rejects.toMatchObject({ code: "control-error" });
  });

  it("carries the gateway-edge code through so the agent can tell the failures apart", async () => {
    const { impl } = fakeFetch({
      ok: false,
      status: 503,
      payload: { error: "Agent identity verification temporarily unavailable.", code: "PROOF_UNAVAILABLE", paths: ["large.zip"] },
    });
    await expect(createCommitClient(clientOptions(impl)).commit(AGENT_ID, "acme")).rejects.toMatchObject({
      code: "control-error",
      message: "Agent identity verification temporarily unavailable.",
      edgeCode: "PROOF_UNAVAILABLE",
      paths: ["large.zip"],
    });
  });

  it("carries the message of a failure that has no code", async () => {
    const { impl } = fakeFetch({ ok: false, status: 500, payload: { error: "push failed" } });
    const error = await createCommitClient(clientOptions(impl)).commit(AGENT_ID, "acme").catch((err: unknown) => err);
    expect(error).toMatchObject({ code: "control-error", message: "push failed" });
    expect((error as { edgeCode?: string }).edgeCode).toBeUndefined();
  });

  it("names the status of a failure that carries no detail", async () => {
    const { impl } = fakeFetch({ ok: false, status: 502, payload: undefined });
    await expect(createCommitClient(clientOptions(impl)).commit(AGENT_ID, "acme"))
      .rejects.toMatchObject({ code: "control-error", message: "workspace commit failed (502)" });
  });

  it("maps an unreachable endpoint to control-error", async () => {
    const fetchImpl = (() => { throw new Error("ECONNREFUSED"); }) as never;
    const client = createCommitClient(clientOptions(fetchImpl));
    await expect(client.commit(AGENT_ID, "acme")).rejects.toMatchObject({ code: "control-error" });
  });

  it("bounds a stalled gateway-edge commit request", async () => {
    const fetchImpl = vi.fn((_url: string, init?: { signal?: AbortSignal }) => new Promise<never>((_resolve, reject) => {
      init?.signal?.addEventListener("abort", () => reject(init.signal?.reason), { once: true });
    }));
    const client = createCommitClient({
      controlUrl: CONTROL,
      fetchImpl,
      turnTokenProvider: async () => TURN_TOKEN,
      timeoutMs: 1,
    });

    await expect(client.commit(AGENT_ID, "acme")).rejects.toMatchObject({ code: "control-error" });
    expect(fetchImpl.mock.calls[0]?.[1]).toMatchObject({ signal: expect.any(AbortSignal) });
  });

  it("redacts malformed Mattermost account secrets JSON so sentinel secrets never leak into errors", async () => {
    const dir = mkdtempSync(join(tmpdir(), "mm-proof-malformed-"));
    const secretsFile = join(dir, "mattermost-accounts.json");
    const sentinel = "SUPER_SECRET_SENTINEL_99887766";
    writeFileSync(secretsFile, `{"acme-coach": ${sentinel}}`);
    try {
      const err = await readMattermostAgentProofSecret("acme-coach", secretsFile).catch((e: unknown) => e);
      expect(err).toBeInstanceOf(Error);
      expect((err as Error).message).not.toContain(sentinel);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });
});

describe("commit-client — multi-agent project lane", () => {
  it("sends the project id when given", async () => {
    const calls: Array<{ url: string; body: string }> = [];
    const client = createCommitClient({
      fetchImpl: async (url, init) => {
        calls.push({ url, body: init?.body ?? "" });
        return { ok: true, status: 200, json: async () => ({ committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 }) };
      },
      turnTokenProvider: async () => TURN_TOKEN,
    });

    await client.commit("octogee-alice-proj-orbit-coach", "alice", { message: "checkpoint", project: "orbit" });

    expect(JSON.parse(calls[0].body)).toEqual({
      agentId: "octogee-alice-proj-orbit-coach",
      slug: "alice",
      message: "checkpoint",
      project: "orbit",
    });
  });
});

describe("commit authentication", () => {
  const SECRET = "legacy-agent-proof-secret";
  const AT = 1_700_000_000_123;
  // HMAC-SHA256 under SECRET of "octogee-workspace-commit-v1\n1700000000123\n/internal/workspace/commit\n" and the commit body.
  const SIGNATURE = "333491d3e7693786a7c970aa12c36364e3db036d9d6db90099855a1b3809bf2e";
  const TOKEN_AUTH = { [TURN_TOKEN_HEADER]: TURN_TOKEN };
  const LEGACY_AUTH = { "x-octogee-agent-proof-timestamp": String(AT), "x-octogee-agent-proof-signature": SIGNATURE };
  const wholeSecond = { now: () => 1_700_000_000_000 };
  const WHOLE_SECOND_AUTH = {
    "x-octogee-agent-proof-timestamp": "1700000000000",
    "x-octogee-agent-proof-signature": "c487d9765540c54e0ec491540793902978ee3a33db629afe3b2e6959fbdd793d",
  };

  const TURN = { channelId: "c".repeat(26), turnId: "turn-1", runId: "run-1" };
  const provides = (token: string | null) => ({ turnTokenProvider: async () => token });
  const fails = async () => { throw new Error("lookup failed"); };
  const json = (status: number, body: unknown) => () => Response.json(body, { status });

  interface Scenario {
    agentId?: string;
    request?: CommitRequest;
    /** The edge's answer to a token request. A row without one must not ask. */
    mint?: () => Response;
    options?: CommitClientOptions;
  }

  // Every row is an owner with a readable legacy secret unless it says otherwise, so a wrong fallback sends a commit.
  it.each<[string, Scenario, Record<string, string> | RegExp]>([
    ["a token on the request", { request: { ...TURN, turnToken: ` ${TURN_TOKEN} ` } }, TOKEN_AUTH],
    ["a minted token", { request: TURN, mint: json(200, { token: ` ${TURN_TOKEN} ` }) }, TOKEN_AUTH],
    ["a minted token with its expiry", { request: TURN, mint: json(200, { token: ` ${TURN_TOKEN} `, expiresAt: 1_900_000_000 }) }, TOKEN_AUTH],
    ["a minted token for a turn without a run", { request: { ...TURN, runId: undefined }, mint: json(200, { token: TURN_TOKEN }) }, TOKEN_AUTH],
    ["a minted token for a non-owner", { request: { ...TURN, senderIsOwner: false }, mint: json(200, { token: TURN_TOKEN }) }, TOKEN_AUTH],
    ["a minted token for an unknown sender", { request: { ...TURN, senderIsOwner: undefined }, mint: json(200, { token: TURN_TOKEN }) }, TOKEN_AUTH],
    ["an empty minted token", { request: TURN, mint: json(200, { token: " " }) }, /response was empty/],
    ["a minted body without a token", { request: TURN, mint: json(200, null) }, /response was empty/],
    ["a mint answered 404", { request: TURN, mint: json(404, {}) }, LEGACY_AUTH],
    ["a mint answered 503", { request: TURN, mint: json(503, {}) }, LEGACY_AUTH],
    ["a mint answered 503 on a whole second", { request: TURN, mint: json(503, {}), options: wholeSecond }, WHOLE_SECOND_AUTH],
    ["a mint answered 503 for a non-owner", { request: { ...TURN, senderIsOwner: false }, mint: json(503, {}) }, /not a verified owner/],
    ["a mint answered 503 for an unknown sender", { request: { ...TURN, senderIsOwner: undefined }, mint: json(503, {}) }, /not a verified owner/],
    ["a mint answered 403", { request: TURN, mint: json(403, { token: TURN_TOKEN }) }, /denied \(403\)/],
    ["a mint answered 500", { request: TURN, mint: json(500, {}) }, /denied \(500\)/],
    ["an unreachable mint", { request: TURN, mint: () => { throw new Error("ECONNREFUSED"); } }, /could not obtain .*ECONNREFUSED/],
    ["no gateway token to mint with", { request: TURN, options: { gatewayToken: " " } }, /missing gateway token/],
    ["a turn without an agent", { agentId: "", request: TURN }, /requires agentId/],
    ["a channel without a turn", { request: { channelId: TURN.channelId } }, /both channelId and turnId/],
    ["a turn without a channel", { request: { turnId: "local-run-id" } }, LEGACY_AUTH],
    ["no turn", {}, LEGACY_AUTH],
    ["no turn on a whole second", { options: wholeSecond }, WHOLE_SECOND_AUTH],
    ["no turn for a non-owner", { request: { senderIsOwner: false } }, /not a verified owner/],
    ["no turn for an unknown sender", { request: { senderIsOwner: undefined } }, /not a verified owner/],
    ["no turn and no legacy secret", { options: { agentProofSecretProvider: async () => null } }, /token is unavailable/],
    ["no turn and no legacy secret source", { options: { agentProofSecretProvider: undefined } }, /token is unavailable/],
    ["no turn and an unreadable legacy secret", { options: { agentProofSecretProvider: fails } }, /could not read agent identity proof/],
    ["a provided token", { request: TURN, options: provides(` ${TURN_TOKEN} `) }, TOKEN_AUTH],
    ["a provider without a token for a turn", { request: TURN, options: provides(null) }, /token is unavailable/],
    ["a provider without a token and no turn", { options: provides(null) }, LEGACY_AUTH],
    ["a provider without a token for an unknown sender", { request: { senderIsOwner: undefined }, options: provides(null) }, /not a verified owner/],
    ["a provider that fails for a turn", { request: TURN, options: { turnTokenProvider: fails } }, /could not obtain .*lookup failed/],
    ["a provider asked about a channel without a turn", { request: { channelId: TURN.channelId }, options: provides(TURN_TOKEN) }, /both channelId and turnId/],
  ])("decides %s", async (_name, { agentId = AGENT_ID, request, mint, options }, expected) => {
    const calls: FakeCall[] = [];
    const client = createCommitClient({
      controlUrl: CONTROL,
      gatewayToken: "gw-loopback-token",
      agentProofSecretProvider: async () => SECRET,
      now: () => AT,
      fetchImpl: async (url, init) => {
        calls.push({ url, method: init?.method ?? "GET", headers: init?.headers ?? {}, body: JSON.parse(init?.body ?? "null") });
        if (url.endsWith(TURN_CAPABILITY_TOKEN_PATH)) return mint!();
        return Response.json(PUSHED_RESULT);
      },
      ...options,
    });
    const commit = client.commit(agentId, "acme", { message: "checkpoint", senderIsOwner: true, ...request });

    const sent: FakeCall[] = mint ? [{
      url: `${CONTROL}${TURN_CAPABILITY_TOKEN_PATH}`,
      method: "POST",
      headers: { "Content-Type": "application/json", Authorization: "Bearer gw-loopback-token" },
      body: { agentId: AGENT_ID, ...TURN, runId: request?.runId },
    }] : [];
    if (expected instanceof RegExp) {
      await expect(commit).rejects.toMatchObject({ code: "control-error", message: expect.stringMatching(expected) });
    } else {
      await expect(commit).resolves.toEqual(PUSHED_RESULT);
      sent.push({
        url: `${CONTROL}${COMMIT_PATH}`,
        method: "POST",
        headers: { "Content-Type": "application/json", ...expected },
        body: { agentId: AGENT_ID, slug: "acme", message: "checkpoint" },
      });
    }
    expect(calls).toEqual(sent);
  });
});
