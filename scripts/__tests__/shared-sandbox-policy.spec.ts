import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { describe, expect, it } from "vitest";

const repoRoot = path.resolve(__dirname, "../..");
const policyScript = path.join(repoRoot, "gateway", "apply-gateway-class-policy.mjs");
const cronScript = path.join(repoRoot, "gateway", "quarantine-user-cron-jobs.mjs");
const NEWLY_DENIED_TOOLS = [
  "gateway",
  "plugins",
  "secrets",
  "apply_patch",
  "code_execution",
  "sessions",
  "sessions_create",
  "sessions_search",
  "session_project",
];

function readPolicyExports(): {
  USER_CODE_DENIED_TOOLS: string[];
  SHARED_COACH_ALLOWED_TOOLS: string[];
  SHARED_UNKNOWN_AGENT_ALLOWED_TOOLS: string[];
} {
  const probe = spawnSync(
    process.execPath,
    [
      "--input-type=module",
      "-e",
      `import { USER_CODE_DENIED_TOOLS, SHARED_COACH_ALLOWED_TOOLS, SHARED_UNKNOWN_AGENT_ALLOWED_TOOLS } from ${JSON.stringify(policyScript)}; console.log(JSON.stringify({ USER_CODE_DENIED_TOOLS, SHARED_COACH_ALLOWED_TOOLS, SHARED_UNKNOWN_AGENT_ALLOWED_TOOLS }));`,
    ],
    { encoding: "utf8" },
  );
  expect(probe.status, probe.stderr).toBe(0);
  return JSON.parse(probe.stdout);
}

describe("shared gateway sandbox policy hardening", () => {
  it("sets commands.restart to false and denies management/code tools in openclaw.template.json", () => {
    const template = JSON.parse(readFileSync(path.join(repoRoot, "gateway/openclaw.template.json"), "utf8"));
    expect(template.commands.restart).toBe(false);
    expect(template.tools.deny).toEqual(expect.arrayContaining(NEWLY_DENIED_TOOLS));
  });

  it("enforces explicit tools.allow ceilings per shared lane and commands.restart=false without allow/alsoAllow conflict", () => {
    const { USER_CODE_DENIED_TOOLS, SHARED_COACH_ALLOWED_TOOLS, SHARED_UNKNOWN_AGENT_ALLOWED_TOOLS } =
      readPolicyExports();
    const dir = mkdtempSync(path.join(tmpdir(), "octogee-shared-sandbox-"));
    const home = path.join(dir, "home");
    mkdirSync(home, { recursive: true });
    try {
      const configPath = path.join(dir, "openclaw.json");
      writeFileSync(configPath, JSON.stringify({
        commands: { restart: true, bash: true },
        tools: { profile: "full", alsoAllow: ["gateway", "plugins"] },
        agents: {
          list: [
            { id: "octogee-alice-coach", tools: { profile: "coding", alsoAllow: ["gateway"] } },
            { id: "octogee-alice-proj-app-coach", tools: { profile: "minimal", alsoAllow: ["apply_patch"] } },
            { id: "octogee-unmatched-route", tools: { profile: "full", allow: ["*"] } },
          ],
        },
      }));

      const result = spawnSync(process.execPath, [policyScript], {
        encoding: "utf8",
        env: {
          ...process.env,
          OPENCLAW_DIR: dir,
          OPENCLAW_CONFIG_PATH: configPath,
          HOME: home,
          GATEWAY_CLASS: "shared",
        },
      });
      expect(result.status, result.stderr).toBe(0);

      const out = JSON.parse(readFileSync(configPath, "utf8"));
      expect(out.commands.restart).toBe(false);
      expect(out.tools.profile).toBeUndefined();
      expect(out.tools.alsoAllow).toBeUndefined();
      expect(out.tools.allow).toEqual(SHARED_COACH_ALLOWED_TOOLS);
      expect(SHARED_COACH_ALLOWED_TOOLS).toEqual(expect.arrayContaining([
        "skills_search",
        "skills_read",
        "personal_instructions",
        "decision_evaluate",
        "presence",
        "theme",
      ]));
      expect(out.tools.deny).toEqual(expect.arrayContaining(NEWLY_DENIED_TOOLS));
      for (const denied of USER_CODE_DENIED_TOOLS) {
        expect(SHARED_COACH_ALLOWED_TOOLS).not.toContain(denied);
      }

      const [coach, project, unknown] = out.agents.list;
      expect(coach.tools.profile).toBeUndefined();
      expect(coach.tools.alsoAllow).toBeUndefined();
      expect(coach.tools.allow).toEqual(SHARED_COACH_ALLOWED_TOOLS);
      expect(coach.tools.deny).toEqual(expect.arrayContaining(NEWLY_DENIED_TOOLS));

      expect(project.tools.profile).toBeUndefined();
      expect(project.tools.alsoAllow).toBeUndefined();
      expect(project.tools.allow).not.toContain("apply_patch");
      expect(project.tools.allow).not.toContain("gateway");
      expect(project.tools.deny).toEqual(expect.arrayContaining(NEWLY_DENIED_TOOLS));
      for (const tool of project.tools.allow) {
        expect(SHARED_COACH_ALLOWED_TOOLS).toContain(tool);
        expect(project.tools.deny).not.toContain(tool);
      }

      expect(unknown.tools.profile).toBe("minimal");
      expect(unknown.tools.alsoAllow).toBeUndefined();
      expect(unknown.tools.allow).toEqual(SHARED_UNKNOWN_AGENT_ALLOWED_TOOLS);
      expect(unknown.tools.allow.length).toBeGreaterThan(0);
      expect(unknown.tools.deny).toEqual(expect.arrayContaining(NEWLY_DENIED_TOOLS));
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("quarantines scheduled cron jobs requesting code_execution or secrets", () => {
    const dir = mkdtempSync(path.join(tmpdir(), "octogee-cron-hardening-"));
    try {
      const stateDir = path.join(dir, "state");
      mkdirSync(stateDir, { recursive: true });
      const agentId = "octogee-alice-coach";
      const accountId = "alice-coach";
      const sessionKey = `agent:${agentId}:mattermost:channel:chan1`;
      writeFileSync(path.join(dir, "openclaw.json"), JSON.stringify({
        agents: { list: [{ id: agentId }] },
        channels: { mattermost: { accounts: { [accountId]: {} } } },
      }));

      const db = new DatabaseSync(path.join(stateDir, "openclaw.sqlite"));
      db.exec(`
        CREATE TABLE cron_jobs (
          store_key TEXT NOT NULL,
          job_id TEXT NOT NULL,
          owner_agent_id TEXT,
          agent_id TEXT,
          payload_kind TEXT NOT NULL,
          job_json TEXT NOT NULL,
          updated_at INTEGER NOT NULL,
          PRIMARY KEY (store_key, job_id)
        );
      `);
      const insert = db.prepare(
        "INSERT INTO cron_jobs (store_key, job_id, owner_agent_id, agent_id, payload_kind, job_json, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
      );
      for (const [jobId, toolsAllow] of [
        ["job-code-exec", ["code_execution"]],
        ["job-secrets", ["secrets"]],
        ["job-safe", ["read"]],
      ] as const) {
        const job = {
          id: jobId,
          name: jobId,
          enabled: true,
          owner: { agentId, sessionKey, accountId },
          agentId,
          sessionKey,
          sessionTarget: "main",
          schedule: { kind: "cron", expr: "0 * * * *" },
          payload: { kind: "agentTurn", message: "hi", toolsAllow },
          delivery: { mode: "announce", channel: "mattermost", accountId, to: "chan1" },
          scheduledToolPolicy: { version: 1, mode: "account", ownerSessionKey: sessionKey, ownerAccountId: accountId },
        };
        insert.run("/cron", jobId, agentId, agentId, "agentTurn", JSON.stringify(job), 1);
      }
      db.close();

      const result = spawnSync(process.execPath, [cronScript], {
        encoding: "utf8",
        env: { ...process.env, OPENCLAW_DIR: dir, OPENCLAW_STATE_DIR: dir, OPENCLAW_CONFIG_PATH: path.join(dir, "openclaw.json") },
      });
      expect(result.status, result.stderr).toBe(0);
      expect(result.stdout).toContain("quarantined 2 unsafe user cron job(s)");

      const checkDb = new DatabaseSync(path.join(stateDir, "openclaw.sqlite"), { readOnly: true });
      const remaining = checkDb.prepare("SELECT job_id FROM cron_jobs ORDER BY job_id").all();
      checkDb.close();
      expect(remaining).toEqual([{ job_id: "job-safe" }]);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });
});
