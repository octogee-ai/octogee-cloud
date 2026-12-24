import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, it, expect, vi } from "vitest";
import {
  createCommitClient,
  createWorkspaceCommitProofSignature,
  COMMIT_PATH,
  TURN_CAPABILITY_TOKEN_PATH,
  TURN_TOKEN_HEADER,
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

  it("fetches a turn capability token from gateway-edge when turnToken is not passed directly", async () => {
    const calls: FakeCall[] = [];
    const fetchImpl = async (url: string, init?: { method?: string; headers?: Record<string, string>; body?: string }) => {
      calls.push({ url, method: init?.method ?? "GET", headers: init?.headers ?? {}, body: init?.body ? JSON.parse(init.body) : undefined });
      if (url.endsWith(TURN_CAPABILITY_TOKEN_PATH)) {
        return {
          ok: true,
          status: 200,
          json: async () => ({ token: TURN_TOKEN, expiresAt: 1_900_000_000 }),
        };
      }
      return {
        ok: true,
        status: 200,
        json: async () => ({ committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 }),
      };
    };
    const client = createCommitClient({
      controlUrl: CONTROL,
      fetchImpl,
      gatewayToken: "gw-loopback-token",
    });

    await client.commit(AGENT_ID, "acme", {
      message: "checkpoint",
      channelId: "cccccccccccccccccccccccccc",
      turnId: "turn-99",
    });

    expect(calls).toHaveLength(2);
    expect(calls[0]).toEqual({
      url: `${CONTROL}${TURN_CAPABILITY_TOKEN_PATH}`,
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: "Bearer gw-loopback-token",
      },
      body: {
        agentId: AGENT_ID,
        channelId: "cccccccccccccccccccccccccc",
        turnId: "turn-99",
      },
    });
    expect(calls[1].headers[TURN_TOKEN_HEADER]).toBe(TURN_TOKEN);
    expect(calls[1].body).toEqual({ agentId: AGENT_ID, slug: "acme", message: "checkpoint" });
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

  it("rejects an incomplete success response", async () => {
    const { impl } = fakeFetch({ ok: true, status: 200, payload: { committed: true } });
    const client = createCommitClient(clientOptions(impl));
    await expect(client.commit(AGENT_ID, "acme")).rejects.toMatchObject({ code: "bad-response" });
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

  it("maps a non-ok response to control-error", async () => {
    const { impl } = fakeFetch({ ok: false, status: 500, payload: { error: "push failed" } });
    const client = createCommitClient(clientOptions(impl));
    await expect(client.commit(AGENT_ID, "acme")).rejects.toMatchObject({ code: "control-error" });
  });

  it("carries the gateway-edge code through so the agent can tell the failures apart", async () => {
    const { impl } = fakeFetch({
      ok: false,
      status: 503,
      payload: { error: "Agent identity verification temporarily unavailable.", code: "PROOF_UNAVAILABLE", paths: ["large.zip"] },
    });
    const client = createCommitClient(clientOptions(impl));
    await expect(client.commit(AGENT_ID, "acme")).rejects.toMatchObject({
      code: "control-error",
      edgeCode: "PROOF_UNAVAILABLE",
      paths: ["large.zip"],
    });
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

  it("treats an incomplete success body as bad-response", async () => {
    const { impl } = fakeFetch({ ok: true, status: 200, payload: { pushed: true } });
    const client = createCommitClient(clientOptions(impl));
    await expect(client.commit(AGENT_ID, "acme")).rejects.toMatchObject({ code: "bad-response" });
  });

  it("fails closed before the request when the turn capability token is unavailable", async () => {
    const { impl, calls } = fakeFetch({ ok: true, status: 200, payload: {} });
    const client = createCommitClient({
      controlUrl: CONTROL,
      fetchImpl: impl,
      turnTokenProvider: async () => null,
    });
    await expect(client.commit(AGENT_ID, "acme")).rejects.toMatchObject({ code: "control-error" });
    expect(calls).toEqual([]);
  });

  it("falls back to legacy HMAC proof headers when channelId is absent (Control UI / local owner session)", async () => {
    const { impl, calls } = fakeFetch({
      ok: true,
      status: 200,
      payload: { committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 },
    });
    const fixedNow = 1_700_000_000_000;
    const secret = "legacy-agent-proof-secret";
    const client = createCommitClient({
      controlUrl: CONTROL,
      fetchImpl: impl,
      gatewayToken: "gw-loopback-token",
      agentProofSecretProvider: async () => secret,
      now: () => fixedNow,
    });

    const result = await client.commit(AGENT_ID, "acme", {
      message: "control-ui save",
      turnId: "local-run-id",
      senderIsOwner: true,
    });

    expect(result.pushed).toBe(true);
    expect(calls).toHaveLength(1);
    expect(calls[0]!.url).toBe(`${CONTROL}${COMMIT_PATH}`);
    expect(calls[0]!.headers[TURN_TOKEN_HEADER]).toBeUndefined();
    const expectedBody = JSON.stringify({ agentId: AGENT_ID, slug: "acme", message: "control-ui save" });
    expect(calls[0]!.headers["x-octogee-agent-proof-timestamp"]).toBe(String(fixedNow));
    expect(calls[0]!.headers["x-octogee-agent-proof-signature"]).toBe(
      createWorkspaceCommitProofSignature(secret, String(fixedNow), COMMIT_PATH, expectedBody),
    );
  });

  it.each([404, 503] as const)(
    "falls back to legacy HMAC proof headers when edge token minting returns %d during rollout",
    async (mintStatus) => {
      const calls: FakeCall[] = [];
      const fixedNow = 1_700_000_000_123;
      const secret = "legacy-rollout-secret";
      const fetchImpl = async (url: string, init?: { method?: string; headers?: Record<string, string>; body?: string }) => {
        calls.push({ url, method: init?.method ?? "GET", headers: init?.headers ?? {}, body: init?.body ? JSON.parse(init.body) : undefined });
        if (url.endsWith(TURN_CAPABILITY_TOKEN_PATH)) {
          return {
            ok: false,
            status: mintStatus,
            json: async () => ({ error: "unavailable" }),
          };
        }
        return {
          ok: true,
          status: 200,
          json: async () => ({ committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 }),
        };
      };
      const client = createCommitClient({
        controlUrl: CONTROL,
        fetchImpl,
        gatewayToken: "gw-loopback-token",
        agentProofSecretProvider: async () => secret,
        now: () => fixedNow,
      });

      const result = await client.commit(AGENT_ID, "acme", {
        message: "rollout save",
        channelId: "cccccccccccccccccccccccccc",
        turnId: "turn-rollout-1",
        senderIsOwner: true,
      });

      expect(result.pushed).toBe(true);
      expect(calls).toHaveLength(2);
      expect(calls[0]!.url).toBe(`${CONTROL}${TURN_CAPABILITY_TOKEN_PATH}`);
      expect(calls[1]!.url).toBe(`${CONTROL}${COMMIT_PATH}`);
      expect(calls[1]!.headers[TURN_TOKEN_HEADER]).toBeUndefined();
      const expectedBody = JSON.stringify({ agentId: AGENT_ID, slug: "acme", message: "rollout save" });
      expect(calls[1]!.headers["x-octogee-agent-proof-timestamp"]).toBe(String(fixedNow));
      expect(calls[1]!.headers["x-octogee-agent-proof-signature"]).toBe(
        createWorkspaceCommitProofSignature(secret, String(fixedNow), COMMIT_PATH, expectedBody),
      );
    },
  );

  it("fails closed without falling back to legacy HMAC when edge explicitly denies turn token with 403", async () => {
    const calls: FakeCall[] = [];
    const fetchImpl = async (url: string, init?: { method?: string; headers?: Record<string, string>; body?: string }) => {
      calls.push({ url, method: init?.method ?? "GET", headers: init?.headers ?? {}, body: init?.body ? JSON.parse(init.body) : undefined });
      return {
        ok: false,
        status: 403,
        json: async () => ({ error: "forbidden" }),
      };
    };
    const client = createCommitClient({
      controlUrl: CONTROL,
      fetchImpl,
      gatewayToken: "gw-loopback-token",
      agentProofSecretProvider: async () => "legacy-rollout-secret",
    });

    await expect(
      client.commit(AGENT_ID, "acme", {
        message: "denied turn",
        channelId: "cccccccccccccccccccccccccc",
        turnId: "turn-denied-1",
      }),
    ).rejects.toMatchObject({ code: "control-error" });
    expect(calls).toHaveLength(1);
    expect(calls[0]!.url).toBe(`${CONTROL}${TURN_CAPABILITY_TOKEN_PATH}`);
  });

  it("fails closed without falling back to legacy HMAC when turnTokenProvider throws", async () => {
    const { impl, calls } = fakeFetch({
      ok: true,
      status: 200,
      payload: { committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 },
    });
    const client = createCommitClient({
      controlUrl: CONTROL,
      fetchImpl: impl,
      turnTokenProvider: async () => {
        throw new Error("turn mint denied");
      },
      agentProofSecretProvider: async () => "legacy-rollout-secret",
    });

    await expect(
      client.commit(AGENT_ID, "acme", {
        message: "provider error",
        channelId: "cccccccccccccccccccccccccc",
        turnId: "turn-err-1",
      }),
    ).rejects.toMatchObject({ code: "control-error" });
    expect(calls).toHaveLength(0);
  });

  it("fails closed when channelId is set and turnId is absent without sending a commit request", async () => {
    const { impl, calls } = fakeFetch({
      ok: true,
      status: 200,
      payload: { committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 },
    });
    const client = createCommitClient({
      controlUrl: CONTROL,
      fetchImpl: impl,
      gatewayToken: "gw-loopback-token",
      agentProofSecretProvider: async () => "legacy-rollout-secret",
    });

    await expect(
      client.commit(AGENT_ID, "acme", {
        message: "partial lookup",
        channelId: "cccccccccccccccccccccccccc",
      }),
    ).rejects.toMatchObject({ code: "control-error" });
    expect(calls).toHaveLength(0);
  });

  it.each([false, undefined] as const)(
    "fails closed on 503 rollout fallback when channelId+turnId are set and senderIsOwner is %s",
    async (senderIsOwner) => {
      const calls: FakeCall[] = [];
      const fetchImpl = async (url: string, init?: { method?: string; headers?: Record<string, string>; body?: string }) => {
        calls.push({ url, method: init?.method ?? "GET", headers: init?.headers ?? {}, body: init?.body ? JSON.parse(init.body) : undefined });
        return {
          ok: false,
          status: 503,
          json: async () => ({ error: "unavailable" }),
        };
      };
      const client = createCommitClient({
        controlUrl: CONTROL,
        fetchImpl,
        gatewayToken: "gw-loopback-token",
        agentProofSecretProvider: async () => "legacy-rollout-secret",
      });

      await expect(
        client.commit(AGENT_ID, "acme", {
          message: "non-owner 503",
          channelId: "cccccccccccccccccccccccccc",
          turnId: "turn-rollout-2",
          senderIsOwner,
        }),
      ).rejects.toMatchObject({ code: "control-error" });
      expect(calls).toHaveLength(1);
      expect(calls[0]!.url).toBe(`${CONTROL}${TURN_CAPABILITY_TOKEN_PATH}`);
    },
  );

  it("rejects undefined senderIsOwner when turn metadata is absent without falling back to legacy HMAC", async () => {
    const { impl, calls } = fakeFetch({
      ok: true,
      status: 200,
      payload: { committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 },
    });
    const client = createCommitClient({
      controlUrl: CONTROL,
      fetchImpl: impl,
      gatewayToken: "gw-loopback-token",
      agentProofSecretProvider: async () => "legacy-agent-proof-secret",
    });

    await expect(client.commit(AGENT_ID, "acme", { message: "unverified caller" })).rejects.toMatchObject({
      code: "control-error",
    });
    expect(calls).toHaveLength(0);
  });

  it("fails closed when agentId is empty even if channelId and turnId are both present", async () => {
    const { impl, calls } = fakeFetch({
      ok: true,
      status: 200,
      payload: { committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 },
    });
    const client = createCommitClient({
      controlUrl: CONTROL,
      fetchImpl: impl,
      gatewayToken: "gw-loopback-token",
      agentProofSecretProvider: async () => "legacy-agent-proof-secret",
    });

    await expect(
      client.commit("", "acme", {
        message: "missing agent",
        channelId: "cccccccccccccccccccccccccc",
        turnId: "turn-1",
        senderIsOwner: true,
      }),
    ).rejects.toMatchObject({ code: "control-error" });
    expect(calls).toHaveLength(0);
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
