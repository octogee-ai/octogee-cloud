import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { afterEach, describe, expect, it, vi } from "vitest";
import { readAuthProfileStore, writeAuthProfileStore } from "../lib/auth-profile-store.js";
import { codexAgentDir } from "../lib/byosub-restore.js";
import { realGooglePlanDeps } from "../lib/google-plan-auth-io.js";

const tmpDirs: string[] = [];

function mkTmp(): string {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "google-plan-io-"));
  tmpDirs.push(dir);
  return dir;
}

function initAgentDb(agentDir: string): void {
  fs.mkdirSync(agentDir, { recursive: true });
  const db = new DatabaseSync(path.join(agentDir, "openclaw-agent.sqlite"));
  db.exec(
    "CREATE TABLE auth_profile_store (store_key TEXT NOT NULL PRIMARY KEY, store_json TEXT NOT NULL, updated_at INTEGER NOT NULL)",
  );
  db.close();
}

afterEach(() => {
  for (const dir of tmpDirs.splice(0)) fs.rmSync(dir, { recursive: true, force: true });
});

describe("realGooglePlanDeps", () => {
  it("writes google:octogee-gemini to the canonical SQLite store preserving existing profiles and never creating auth-profiles.json", async () => {
    const openclawDir = mkTmp();
    const agentId = "octogee-alice-coach";
    const agentDir = codexAgentDir(openclawDir, agentId);
    initAgentDb(agentDir);
    await writeAuthProfileStore(agentDir, {
      version: 1,
      profiles: {
        "openai:octogee-chatgpt": { type: "oauth", provider: "openai", access: "acc-oa" },
      },
    });

    const deps = realGooglePlanDeps({ openclawDir, internalServiceKey: "k" });
    await deps.writeAuthProfile!(
      agentId,
      JSON.stringify({
        type: "oauth",
        provider: "google",
        access: "ya29.g",
        refresh: "1//g",
        expires: 1_900_000_000_000,
        accountId: "sub-g",
        subscriptionType: "google-ai-ultra",
        dpop: { jwk: { kty: "EC", crv: "P-256", x: "x", y: "y", d: "d" }, nonce: "n1" },
      }),
    );

    const store = (await readAuthProfileStore(agentDir)) as {
      profiles: Record<string, unknown>;
    };
    expect(store.profiles["openai:octogee-chatgpt"]).toMatchObject({ access: "acc-oa" });
    expect(store.profiles["google:octogee-gemini"]).toMatchObject({
      type: "oauth",
      provider: "google",
      access: "ya29.g",
      dpop: { nonce: "n1" },
      copyToAgents: true,
    });
    expect(fs.existsSync(path.join(agentDir, "auth-profiles.json"))).toBe(false);
  });

  it("posts captured Google plan credentials to the cluster capture endpoint", async () => {
    const realFetch = globalThis.fetch;
    const seen: Array<{ url: string; body: string | null }> = [];
    globalThis.fetch = vi.fn(async (url: unknown, init: RequestInit | undefined) => {
      seen.push({ url: String(url), body: (init?.body as string | undefined) ?? null });
      return { ok: true, text: async () => "", json: async () => ({}) } as Response;
    }) as typeof fetch;

    try {
      const deps = realGooglePlanDeps({
        openclawDir: mkTmp(),
        internalServiceKey: "k",
        gatewayEdgeBaseUrl: "http://octogee-api:3001/",
      });
      await expect(deps.postCapture("flow-g", '{"provider":"google"}')).resolves.toEqual({
        ok: true,
      });
      expect(seen[0]).toEqual({
        url: "http://octogee-api:3001/api/model-credentials/subscription/capture",
        body: JSON.stringify({ flowId: "flow-g", credential: '{"provider":"google"}' }),
      });
    } finally {
      globalThis.fetch = realFetch;
    }
  });
});
