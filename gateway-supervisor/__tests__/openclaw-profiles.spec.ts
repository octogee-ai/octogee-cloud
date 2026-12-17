import { expect, it, vi } from "vitest";
import { mkdirSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { readAuthProfileStore, writeAuthProfileStore } from "@octogee/core/auth-profile-store";
import { DatabaseSync } from "node:sqlite";
import { updateOpenClawProfiles } from "../lib/openclaw-profiles.js";

vi.mock("@octogee/core/byot-sync-runtime", () => ({
  applyOauthRuntimeModelAllowlist: async () => ({ patched: true, restartRequired: false }),
}));

it("restores and removes a subscription without replacing an unrelated OpenClaw profile", async () => {
  const dir = mkdtempSync(join(tmpdir(), "openclaw-profiles-"));
  try {
    const agentId = "octogee-alice-coach";
    const agentDir = join(dir, "agents", agentId, "agent");
    mkdirSync(agentDir, { recursive: true });
    const db = new DatabaseSync(join(agentDir, "openclaw-agent.sqlite"));
    try {
      db.exec(`
        CREATE TABLE auth_profile_store (store_key TEXT PRIMARY KEY, store_json TEXT NOT NULL, updated_at INTEGER NOT NULL);
        CREATE TABLE auth_profile_state (state_key TEXT PRIMARY KEY, state_json TEXT NOT NULL, updated_at INTEGER NOT NULL);
        CREATE TABLE schema_meta (meta_key TEXT PRIMARY KEY, role TEXT NOT NULL, schema_version INTEGER NOT NULL, agent_id TEXT, app_version TEXT, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
        PRAGMA user_version = 16;
      `);
      db.prepare("INSERT INTO schema_meta VALUES ('primary', 'agent', 16, ?, NULL, 0, 0)").run(agentId);
    } finally {
      db.close();
    }
    const other = { "other:default": { provider: "other", key: "fixture" } };
    await writeAuthProfileStore(agentDir, { version: 1, profiles: other });
    const input = { action: "reconcile" as const, agentId, agentIds: [agentId] };
    const result = await updateOpenClawProfiles(dir, {
      ...input, disconnected: ["openai", "google"],
      credentials: [{ provider: "anthropic", secretName: "byosub-owner-anthropic", credential: "sk-ant-oat-fixture" }],
    }, dir);
    expect(result.ready).toBe(true);
    expect(await readAuthProfileStore(agentDir)).toMatchObject({ profiles: {
      ...other, "anthropic:claude-cli": { provider: "anthropic" },
    } });
    await updateOpenClawProfiles(dir, {
      ...input, disconnected: ["openai", "google", "anthropic"], credentials: [],
    }, dir);
    expect(await readAuthProfileStore(agentDir)).toEqual({ version: 1, profiles: other });
    const expiredSso = JSON.stringify({
      claudeAiOauth: { accessToken: "a", refreshToken: "r", expiresAt: 1000 },
    });
    const expiredResult = await updateOpenClawProfiles(dir, {
      ...input, disconnected: ["openai", "google"],
      credentials: [{ provider: "anthropic", secretName: "byosub-owner-anthropic", credential: expiredSso }],
    }, dir, 2000);
    expect(expiredResult).toEqual({ ready: true, expired: ["anthropic"] });
    expect(await readAuthProfileStore(agentDir)).toEqual({ version: 1, profiles: other });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
