import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { describe, expect, it, vi } from "vitest";
import { mergeProjectedConfigEdits, projectDurableConfig, projectedPreferencePatch, validatePrivateConfigCandidate } from "../lib/durable-config-projection.js";

const agentId = "octogee-alice-coach";
const agentConfig = (entry: Record<string, unknown>, defaults: Record<string, unknown> = {}) => ({
  agents: { defaults, entries: { [agentId]: entry } },
});

describe("durable config projection", () => {
  it("keeps omitted settings durable while merging an explicit edit and deletion", async () => {
    const desired = agentConfig({
      name: "Alice", identity: { emoji: "🐙" }, workspace: "/source",
    }, { thinkingDefault: "high", timeoutSeconds: 600 });
    const baseline = agentConfig({ workspace: "/target" });
    const validateOlder = vi.fn(async (candidate) => candidate.agents.defaults.thinkingDefault
      ? ["agents.defaults.thinkingDefault"] : []);
    const older = await projectDurableConfig(desired, baseline, [agentId], validateOlder);
    expect(older.config).toEqual(agentConfig({
      name: "Alice", identity: { emoji: "🐙" }, workspace: "/target",
    }, { timeoutSeconds: 600 }));
    expect(older.skipped).toEqual([{ path: "agents.defaults.thinkingDefault", reason: "target_rejected" }]);
    const latest = mergeProjectedConfigEdits(desired, older.config, agentConfig({
      name: "New name", workspace: "/target",
    }, { timeoutSeconds: 600 }), [agentId]);
    expect(latest).toEqual(agentConfig({ name: "New name", workspace: "/source" }, {
      thinkingDefault: "high", timeoutSeconds: 600,
    }));
    const newer = await projectDurableConfig(latest, baseline, [agentId], async () => []);
    expect(newer.config).toEqual(agentConfig({
      name: "New name", workspace: "/target",
    }, { thinkingDefault: "high", timeoutSeconds: 600 }));
  });

  it("rejects an invalid baseline and unrelated native errors", async () => {
    const desired = agentConfig({ name: "Alice" });
    const baseline = agentConfig({ workspace: "/target" });
    await expect(projectDurableConfig(desired, baseline, [agentId], async () => ["agents.entries"]))
      .rejects.toThrow("baseline");
    await expect(projectDurableConfig(desired, baseline, [agentId], async (candidate) =>
      "name" in candidate.agents.entries[agentId] ? ["plugins"] : [])).rejects.toThrow("unattributed");
  });

  it("uses stable legacy list IDs and excludes unowned and runtime fields", async () => {
    const desired = { agents: { list: [
      { id: agentId, name: "Alice", agentDir: "/source", model: "local/private" },
      { id: "other", name: "Other" },
    ] }, gateway: { auth: { token: "secret" } } };
    const baseline = agentConfig({ agentDir: "/target" });
    const projected = await projectDurableConfig(desired, baseline, [agentId], async () => []);
    expect(projected.config).toEqual(agentConfig({ name: "Alice", agentDir: "/target" }));
    expect(JSON.stringify(projected.skipped)).not.toContain("secret");
  });
  it("uses the target's native validator in a private directory and returns only issue paths", async () => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-config-projection-native-"));
    let candidatePath: string | undefined;
    try {
      fs.mkdirSync(path.join(root, "npm"));
      fs.mkdirSync(path.join(root, "extensions"));
      const config = agentConfig({ name: "Alice" }, { thinkingDefault: "something new" });
      const issues = await validatePrivateConfigCandidate(root, config, async (args, { env }) => {
        expect(args).toEqual(["config", "validate", "--json"]);
        expect(env.OPENCLAW_OFFLINE).toBe("1");
        expect(env.OPENCLAW_STATE_DIR).not.toBe(root);
        candidatePath = env.OPENCLAW_CONFIG_PATH!;
        expect(JSON.parse(fs.readFileSync(candidatePath, "utf8"))).toEqual(config);
        return { code: 1, stdout: JSON.stringify({ valid: false, issues: [
          { path: "agents.defaults", message: 'Unrecognized key: "thinkingDefault"' },
          { path: `agents.entries.${agentId}.name`, message: "value-dependent secret diagnostic" },
        ] }) };
      });
      expect(issues).toEqual(["agents.defaults.thinkingDefault", `agents.entries.${agentId}.name`]);
      expect(fs.existsSync(candidatePath!)).toBe(false);
    } finally {
      fs.rmSync(root, { recursive: true, force: true });
    }
  });

  it("uses the target roster format for legacy lists and preserves sibling agents", async () => {
    const baseline = { agents: { list: [{ id: agentId, workspace: "/target" }, { id: "other", name: "Other" }] } };
    const { config } = await projectDurableConfig(agentConfig({ name: "Changed" }), baseline, [agentId], async () => []);
    expect(projectedPreferencePatch(baseline, config, [agentId], true)).toEqual({ agents: { list: [
      { id: agentId, workspace: "/target", name: "Changed" }, { id: "other", name: "Other" },
    ] } });
  });

});
