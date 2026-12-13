import { expect, it, vi } from "vitest";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { readAuthProfileStore, writeAuthProfileStore } from "@octogee/core/auth-profile-store";
import { seedOpenClawAgentDb } from "../../core/src/fixtures/openclaw-agent-db.js";
import { updateOpenClawProfiles } from "../lib/openclaw-profiles.js";

vi.mock("@octogee/core/byot-sync-runtime", () => ({
  applyOauthRuntimeModelAllowlist: async () => ({ patched: true, restartRequired: false }),
}));

it("restores and removes a subscription without replacing an unrelated OpenClaw profile", async () => {
  const dir = mkdtempSync(join(tmpdir(), "openclaw-profiles-"));
  try {
    const agentId = "octogee-alice-coach";
    const agentDir = join(dir, "agents", agentId, "agent");
    seedOpenClawAgentDb(agentDir);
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
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
