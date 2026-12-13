import * as fs from "fs";
import * as os from "os";
import * as path from "path";
import { execFileSync } from "node:child_process";
import { DatabaseSync } from "node:sqlite";
import { publishAnchor } from "../lib/postgres-anchor-file.js";
import * as heldFiles from "../lib/held-files.js";

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import {
  generateUserSshKey,
  gitExec,
  setRepoSshCommand,
} from "../lib/git.js";
import { brokeredGitHost } from "../lib/gitea-admin-broker-client.js";
import {
  auditSystemConfigForSlug,
  prepareIsolatedPrelaunchConfig,
  runGatewayClassPolicy,
  checkpointDurableSystemConfigForSlug,
  readAcceptedUserConfig,
  recordDurableConfigProjection,
  extractLegacyMattermostAccountSecrets,
  pushDirtySystemConfigForSlug,
  ensureBuilderHandoffSystemConfigCommit,
  readDurableSystemConfigHeadForSlug,
  readDurableConfigForProjection,
  reconcileSystemConfigSchema,
  removeLegacyMacConfig,
  removeLegacyMacState,
  restoreSystemConfigForSlug,
  syncSystemConfigForSlug,
  systemConfigPath,
  systemConfigDir,
  defaultSystemConfigTemplatePath,
} from "../lib/system-config.js";
import { createSystemConfigWatcher, systemConfigFingerprint } from "../lib/system-config-watcher.js";
import { runSystemConfigWatch } from "../entrypoints/system-config-watch.js";
import { resolveUserIdentityBoot } from "../entrypoints/user-identity.js";
import { disableSystemConfigWatch } from "../lib/system-config-watch-state.js";
import { buildProjectAgents } from "../lib/openclaw-config-users.js";
import {
  assertPlatformInvariants,
  reconcilePlatformInvariants,
} from "../lib/system-config-invariants.js";
import { SHARED_COACH_ALLOWED_TOOLS, USER_CODE_DENIED_TOOLS } from "@octogee/core/system-config-invariants";
import { CURRENT_SYSTEM_CONFIG_SCHEMA_VERSION, readSystemConfigCommitBlob } from "../lib/system-config-durable-files.js";
import { withUserClaim } from "./helpers/user-claim.js";
import { applyAgentStoreDatabasePatch } from "../entrypoints/pre-boot-config.js";

vi.mock("../lib/git.js", () => ({
  giteaHttpRemoteUrl: vi.fn((org: string, repo: string) => `http://gitea-http.octogee.svc.cluster.local:3000/${org}/${repo}.git`),
  userSshKeyPath: vi.fn((slug: string) => `/tmp/customer-keys/${slug}/id_ed25519`),
  generateUserSshKey: vi.fn(() => "ssh-ed25519 AAA octogee-acme@gateway"),
  gitExec: vi.fn(() => "ok"),
  setRepoSshCommand: vi.fn(),
}));

vi.mock("../lib/gitea-admin-broker-client.js", () => ({
  brokeredGitHost: {
    registerKey: vi.fn(async () => {}),
    ensureOwner: vi.fn(async () => {}),
    ensureRepo: vi.fn(async () => {}),
  },
}));

function writeJson(filePath: string, value: unknown): void {
  fs.mkdirSync(path.dirname(filePath), { recursive: true });
  fs.writeFileSync(filePath, `${JSON.stringify(value, null, 2)}\n`, "utf-8");
}

describe("system_config restore", () => {
  let dir: string;
  let openclawDir: string;
  let repoDir: string;
  let templatePath: string;

  beforeEach(() => {
    dir = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-system-config-"));
    openclawDir = path.join(dir, ".openclaw");
    repoDir = systemConfigDir(openclawDir);
    templatePath = path.join(dir, "openclaw.template.json");
    fs.mkdirSync(path.join(repoDir, ".git"), { recursive: true });
    vi.clearAllMocks();
    vi.mocked(gitExec).mockReset().mockReturnValue("ok");
  });

  afterEach(() => {
    fs.rmSync(dir, { recursive: true, force: true });
  });

  it("skips invalid user slugs before touching brokered Gitea", async () => {
    const result = await restoreSystemConfigForSlug("../bad", {
      openclawDir,
      templatePath,
      log: () => {},
    });

    expect(result).toEqual({ skipped: "invalid-builder-slug", seeded: false, restored: false });
    expect(generateUserSshKey).not.toHaveBeenCalled();
    expect(brokeredGitHost.ensureRepo).not.toHaveBeenCalled();
  });

  it("reads the accepted system config commit without requiring a local checkout", () => {
    const acceptedCommit = "a".repeat(40);
    vi.mocked(gitExec).mockReturnValue(`${acceptedCommit}\trefs/heads/main`);

    expect(readDurableSystemConfigHeadForSlug("alice", { openclawDir })).toBe(acceptedCommit);
    expect(gitExec).toHaveBeenCalledWith(
      openclawDir,
      ["ls-remote", "http://gitea-http.octogee.svc.cluster.local:3000/alice/system_config.git", "refs/heads/main"],
      "",
    );
  });

  it("fails when the durable system config head is unavailable", () => {
    vi.mocked(gitExec).mockReturnValue(null);

    expect(() => readDurableSystemConfigHeadForSlug("alice", { openclawDir }))
      .toThrow("durable system config head unavailable for alice");
  });

  it("does not publish a Builder seed when the remote read fails", () => {
    vi.mocked(gitExec).mockReturnValue(null);

    expect(() => ensureBuilderHandoffSystemConfigCommit("alice", openclawDir))
      .toThrow("durable system config head unavailable for alice");
    expect(vi.mocked(gitExec).mock.calls.some(([, args]) => args[0] === "push")).toBe(false);
  });

  it("keeps rejecting a Builder checkout that differs from the accepted remote head", () => {
    vi.mocked(gitExec).mockImplementation((_cwd, args) =>
      args[0] === "ls-remote" ? `${"a".repeat(40)}\trefs/heads/main` : "b".repeat(40),
    );

    expect(() => ensureBuilderHandoffSystemConfigCommit("alice", openclawDir))
      .toThrow("Builder handoff local system config for alice is not the accepted revision");
    expect(vi.mocked(gitExec).mock.calls.some(([, args]) => args[0] === "push")).toBe(false);
  });

  it("reruns schema migration after Doctor repairs invalid legacy JSON", async () => {
    const configPath = path.join(repoDir, "openclaw.json");
    fs.writeFileSync(configPath, "not-json\n");
    const env = withUserClaim({
      GATEWAY_CLASS: "isolated",
      GATEWAY_ID: "walter",
    }, "fixture");

    await expect(reconcileSystemConfigSchema(openclawDir, env)).resolves.toBe(false);
    expect(fs.existsSync(path.join(repoDir, ".octogee.json"))).toBe(false);

    fs.writeFileSync(configPath, JSON.stringify({
      agents: {
        list: [
          {
            id: "octogee-ops-walter",
            workspace: "/home/node/.openclaw/workspace/ops",
            identity: { name: "Mac" },
          },
          { id: "octogee-fixture-coach" },
        ],
      },
      channels: {
        mattermost: {
          accounts: {
            "fixture-coach": { botToken: "user-pat" },
          },
        },
      },
    }));

    await expect(reconcileSystemConfigSchema(openclawDir, env)).resolves.toBe(true);
    const migrated = JSON.parse(fs.readFileSync(configPath, "utf8"));
    expect(migrated.agents.list).toEqual([{ id: "octogee-fixture-coach", default: true }]);
    expect(migrated.channels.mattermost.accounts["fixture-coach"].botToken).toEqual({
      source: "file",
      provider: "octogee-mattermost",
      id: "/fixture-coach",
    });
    expect(JSON.parse(fs.readFileSync(path.join(repoDir, ".octogee.json"), "utf8")))
      .toMatchObject({ schemaVersion: 5 });
    expect(JSON.parse(fs.readFileSync(
      path.join(openclawDir, "secrets", "mattermost-accounts.json"),
      "utf8",
    ))).toEqual({ "fixture-coach": "user-pat" });
  });

  it("seeds a missing repo config from the safe template without resolving secrets", async () => {
    fs.writeFileSync(
      templatePath,
      JSON.stringify({
        agents: { list: [] },
        channels: {
          mattermost: {
            baseUrl: "${MM_URL}",
            accounts: {},
          },
        },
      }),
      "utf-8",
    );
    vi.mocked(gitExec).mockImplementation((_cwd: string, argv: string[]) =>
      argv.join(" ") === "rev-parse --verify HEAD" ? null : "ok"
    );

    const result = await restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      env: withUserClaim({
        GATEWAY_ID: "walter-green",
        MM_URL: "http://mm",
      }, "walter"),
      log: () => {},
    });

    expect(result).toEqual({
      seeded: true,
      restored: true,
      configPath: path.join(repoDir, "openclaw.json"),
    });
    expect(brokeredGitHost.registerKey).not.toHaveBeenCalled();
    expect(brokeredGitHost.ensureOwner).toHaveBeenCalledWith("acme");
    expect(brokeredGitHost.ensureRepo).toHaveBeenCalledWith("acme", { kind: "system-config" });
    expect(setRepoSshCommand).toHaveBeenCalledWith(repoDir, "acme");
    expect(gitExec).toHaveBeenCalledWith(repoDir, ["add", "openclaw.json", ".octogee.json", ".gitignore"]);
    expect(gitExec).toHaveBeenCalledWith(
      repoDir,
      ["commit", "-m", "initial system_config openclaw template"],
    );
    const tracked = fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf-8");
    const mattermost = JSON.parse(tracked).channels.mattermost;
    expect(mattermost.accounts).toEqual({});
    expect(mattermost).not.toHaveProperty("baseUrl");
    expect(mattermost.interactions.callbackBaseUrl).toBe("${MM_INTERACTIONS_CALLBACK_BASE_URL}");
    expect(tracked).not.toContain("http://mm");
    expect(tracked).not.toContain("Mac");
    expect(tracked).not.toContain("botToken");
    expect(JSON.parse(fs.readFileSync(path.join(repoDir, ".octogee.json"), "utf-8"))).toEqual({
      schemaVersion: 5,
      lastMigration: "initial",
    });
    expect(fs.readFileSync(path.join(repoDir, ".gitignore"), "utf-8")).toContain("*.tmp");
  });

  it("does not write a seed through an existing link or use a predictable metadata file", async () => {
    fs.writeFileSync(templatePath, JSON.stringify({ agents: { list: [] } }));
    const outsideConfig = path.join(dir, "outside-config.json");
    const outsideMetadata = path.join(dir, "outside-metadata.json");
    const config = path.join(repoDir, "openclaw.json");
    fs.writeFileSync(outsideMetadata, "unchanged");
    fs.symlinkSync(outsideConfig, config);
    fs.symlinkSync(outsideMetadata, path.join(repoDir, ".octogee.json.tmp"));
    vi.mocked(gitExec).mockImplementation((_cwd: string, argv: string[]) => argv.join(" ") === "rev-parse --verify HEAD" ? null : "ok");
    const restore = () => restoreSystemConfigForSlug("acme", {
      openclawDir, templatePath,
      env: withUserClaim({ GATEWAY_ID: "walter-green", MM_URL: "http://mm" }, "walter"), log: () => {},
    });
    await expect(restore()).rejects.toMatchObject({ code: "EEXIST" });
    expect(fs.existsSync(outsideConfig)).toBe(false);
    fs.unlinkSync(config);
    await expect(restore()).resolves.toMatchObject({ seeded: true, restored: true });
    expect(fs.readFileSync(outsideMetadata, "utf8")).toBe("unchanged");
  });

  it("does not force shared-class Google write approval into a new user system config", async () => {
    templatePath = path.resolve(__dirname, "../../gateway/openclaw.template.json");
    vi.mocked(gitExec).mockImplementation((_cwd: string, argv: string[]) =>
      argv.join(" ") === "rev-parse --verify HEAD" ? null : "ok"
    );

    await restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      env: withUserClaim({
        GATEWAY_CLASS: "isolated",
        GATEWAY_ID: "user-green",
        API_PUBLIC_URL: "https://api.example.com",
      }, "acme"),
      log: () => {},
    });

    const seeded = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(seeded.plugins.entries["octogee-connector-tools"].config)
      .not.toHaveProperty("requireWriteApproval");
  });

  it("stamps the isolated platform shape onto a config seeded from the shared template", async () => {
    templatePath = path.resolve(__dirname, "../../gateway/openclaw.template.json");
    vi.mocked(gitExec).mockImplementation((_cwd: string, argv: string[]) =>
      argv.join(" ") === "rev-parse --verify HEAD" ? null : "ok"
    );
    const env = withUserClaim({
      GATEWAY_CLASS: "isolated",
      GATEWAY_ID: "robert-xs-bd6a8f5a",
      API_PUBLIC_URL: "https://api.example.com",
    }, "robert");

    await restoreSystemConfigForSlug("robert", {
      openclawDir,
      templatePath,
      env,
      log: () => {},
    });

    const seeded = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(() => assertPlatformInvariants(seeded, env)).not.toThrow();
    expect(seeded.gateway.controlUi).toMatchObject({
      allowedOrigins: ["https://api.example.com"],
      basePath: "/g/robert-xs-bd6a8f5a/openclaw",
    });
    expect(seeded.gateway.controlUi).not.toHaveProperty("allowInsecureAuth");
    expect(seeded.gateway.controlUi).not.toHaveProperty("dangerouslyDisableDeviceAuth");
  });

  it("seeds a isolated gateway from the slim boot template by default", async () => {
    vi.mocked(gitExec).mockImplementation((_cwd: string, argv: string[]) =>
      argv.join(" ") === "rev-parse --verify HEAD" ? null : "ok"
    );
    const env = withUserClaim({
      GATEWAY_CLASS: "isolated",
      GATEWAY_ID: "robert-xs-bd6a8f5a",
      API_PUBLIC_URL: "https://api.example.com",
    }, "robert");
    expect(defaultSystemConfigTemplatePath(env)).toMatch(/openclaw\.isolated\.template\.json$/);
    expect(defaultSystemConfigTemplatePath({ GATEWAY_CLASS: "shared" }))
      .toMatch(/openclaw\.template\.json$/);

    await restoreSystemConfigForSlug("robert", {
      openclawDir,
      templatePath: path.resolve(__dirname, "../../gateway/openclaw.isolated.template.json"),
      env,
      log: () => {},
    });

    const seeded = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(() => assertPlatformInvariants(seeded, env)).not.toThrow();
    expect(seeded.tools).toEqual({
      profile: "coding",
      sessions: { visibility: "agent" },
      alsoAllow: expect.arrayContaining(["octogee_project_create", "workspace_commit", "browser", "memory_search", "memory_get"]),
      web: expect.any(Object),
    });
    expect(seeded.memory.search).toMatchObject({
      sources: ["memory", "sessions"],
      experimental: { sessionMemory: true },
    });
    expect(seeded.tools).not.toHaveProperty("deny");
    expect(seeded.tools).not.toHaveProperty("exec");
    expect(seeded.gateway.terminal).toEqual({ enabled: true });
    expect(seeded.commands).not.toHaveProperty("bash");
    expect(seeded).not.toHaveProperty("cron");
    expect(seeded.plugins.allow).toContain("browser");
    expect(seeded.plugins.allow).toContain("codex");
    expect(seeded.plugins.entries.browser).toEqual({ enabled: false });
    expect(seeded.plugins.entries.codex).toEqual({ enabled: true });
    expect(seeded.browser).toEqual({
      enabled: false,
      defaultProfile: "openclaw",
      headless: true,
      noSandbox: true,
      evaluateEnabled: true,
      executablePath: "/usr/bin/chromium",
    });
    expect(seeded.channels.mattermost).not.toHaveProperty("baseUrl");
    expect(seeded.gateway.controlUi.basePath).toBe("/g/robert-xs-bd6a8f5a/openclaw");
  });

  it("persists PostgreSQL selectors before fresh user bootstrap creates its state anchor", async () => {
    vi.mocked(gitExec).mockImplementation((_cwd: string, argv: string[]) =>
      argv.join(" ") === "rev-parse --verify HEAD" ? null : "ok"
    );
    const env = withUserClaim({ GATEWAY_CLASS: "isolated", GATEWAY_ID: "acme-user", API_PUBLIC_URL: "https://api.example.com" }, "acme");
    await restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath: path.resolve(__dirname, "../../gateway/openclaw.isolated.template.json"),
      env,
      log: () => {},
    });
    const config = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(() => applyAgentStoreDatabasePatch(config, env, "anchor")).not.toThrow();
    expect(config.database).toEqual({
      engine: "postgres",
      postgres: {
        connection: { source: "env", provider: "default", id: "OPENCLAW_AGENT_STORE_DSN" },
        schemaPrefix: "octogee",
      },
    });
    expect(applyAgentStoreDatabasePatch(config, env, "anchor")).toBe(false);
  });

  it.each([
    { database: undefined, stateStore: "sqlite" as const },
    { database: { engine: "sqlite", families: { state: { engine: "postgres" } } }, stateStore: "anchor" as const },
  ])(
    "preserves retained SQLite selection when restoring with the PostgreSQL user template: %j",
    async ({ database, stateStore }) => {
      writeJson(path.join(repoDir, "openclaw.json"), database ? { database } : {});
      const env = withUserClaim({ GATEWAY_CLASS: "isolated", GATEWAY_ID: "acme-user", API_PUBLIC_URL: "https://api.example.com" }, "acme");
      await restoreSystemConfigForSlug("acme", {
        openclawDir,
        templatePath: path.resolve(__dirname, "../../gateway/openclaw.isolated.template.json"),
        env,
        log: () => {},
      });
      const config = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
      expect(config.database).toEqual(database);
      expect(() => applyAgentStoreDatabasePatch(config, env, stateStore)).toThrow("database port --family");
      expect(config.database).toEqual(database);
    },
  );

  it("restores an empty legacy user roster using keyed entries for native prelaunch", async () => {
    writeJson(path.join(repoDir, "openclaw.json"), { agents: { list: [] } });
    writeJson(path.join(repoDir, ".octogee.json"), {
      schemaVersion: CURRENT_SYSTEM_CONFIG_SCHEMA_VERSION,
      lastMigration: "initial",
    });
    const env = withUserClaim({
      GATEWAY_CLASS: "isolated", GATEWAY_ID: "pipio-user", API_PUBLIC_URL: "https://api.example.com",
    }, "pipio");

    await restoreSystemConfigForSlug("pipio", { openclawDir, env, log: () => {} });

    const restored = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(restored.agents).not.toHaveProperty("list");
    expect(Object.keys(restored.agents.entries)).toEqual(["octogee-pipio-coach", "octogee-unmatched-route"]);
    expect(restored.agents.ownership).toBe("explicit");
    expect(restored.agents.defaults.authInheritance).toEqual({ agentId: "octogee-unmatched-route" });
    expect(restored.agents.defaults.systemAgent).toEqual({ agentId: "octogee-pipio-coach" });
  });

  it("seeds a user roster that leads with the configured agent and keeps the anchor last", async () => {
    vi.mocked(gitExec).mockImplementation((_cwd: string, argv: string[]) =>
      argv.join(" ") === "rev-parse --verify HEAD" ? null : "ok"
    );
    const env = withUserClaim({
      GATEWAY_CLASS: "isolated",
      GATEWAY_ID: "robert-xs-bd6a8f5a",
      API_PUBLIC_URL: "https://api.example.com",
    }, "robert");

    await restoreSystemConfigForSlug("robert", {
      openclawDir,
      templatePath: path.resolve(__dirname, "../../gateway/openclaw.isolated.template.json"),
      env,
      log: () => {},
    });

    const seeded = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(seeded.agents.ownership).toBe("explicit");
    expect(Object.keys(seeded.agents.entries)).toEqual(["octogee-robert-coach", "octogee-unmatched-route"]);
    expect(seeded.agents.entries["octogee-robert-coach"]).toMatchObject({
      workspace: expect.stringMatching(/\/robert$/),
      agentDir: expect.stringMatching(/octogee-robert-coach\/agent$/),
      model: "platform-openai/gpt-6.1-terra",
    });
    expect(seeded.agents.entries["octogee-unmatched-route"]).not.toHaveProperty("heartbeat");
    expect(seeded.agents.defaults.authInheritance).toEqual({ agentId: "octogee-unmatched-route" });
    expect(seeded.agents.defaults.systemAgent).toEqual({ agentId: "octogee-robert-coach" });
    expect(() => assertPlatformInvariants(seeded, env)).not.toThrow();
  });

  it("removes a materialized main agent and restores coach-first order on a user restore", async () => {
    const configPath = path.join(repoDir, "openclaw.json");
    fs.writeFileSync(configPath, JSON.stringify({
      agents: {
        ownership: "explicit",
        defaults: {
          authInheritance: { agentId: "main" },
          systemAgent: { agentId: "main" },
        },
        entries: {
          main: {},
          "octogee-robert-proj-golf-coach": { workspace: "/customers/robert/projects/golf", model: "house" },
          "octogee-unmatched-route": { name: "Unmatched Mattermost route" },
          "octogee-robert-coach": { workspace: "/customers/robert", model: { primary: "house", fallbacks: [] } },
        },
      },
      talk: { agentId: "main" },
    }));
    fs.writeFileSync(path.join(repoDir, ".octogee.json"), `${JSON.stringify({ schemaVersion: CURRENT_SYSTEM_CONFIG_SCHEMA_VERSION, lastMigration: "initial" })}\n`);
    const env = withUserClaim({
      GATEWAY_CLASS: "isolated",
      GATEWAY_ID: "robert-xs-bd6a8f5a",
      API_PUBLIC_URL: "https://api.example.com",
    }, "robert");

    await restoreSystemConfigForSlug("robert", { openclawDir, env, log: () => {} });

    const restored = JSON.parse(fs.readFileSync(configPath, "utf8"));
    expect(Object.keys(restored.agents.entries)).toEqual([
      "octogee-robert-coach",
      "octogee-robert-proj-golf-coach",
      "octogee-unmatched-route",
    ]);
    expect(restored.agents.entries["octogee-robert-coach"].model).toEqual({ primary: "house", fallbacks: [] });
    expect(restored.agents.defaults).toMatchObject({
      authInheritance: { agentId: "octogee-unmatched-route" },
      systemAgent: { agentId: "octogee-robert-coach" },
    });
    expect(restored.talk).toEqual({ agentId: "octogee-robert-coach" });
  });

  it("leaves a detached agent out of a retained user roster so the import's agents.create brings it back", async () => {
    const configPath = path.join(repoDir, "openclaw.json");
    fs.writeFileSync(configPath, JSON.stringify({
      agents: {
        ownership: "explicit",
        defaults: {
          authInheritance: { agentId: "octogee-unmatched-route" },
          systemAgent: { agentId: "octogee-unmatched-route" },
        },
        entries: {
          "octogee-unmatched-route": { name: "Unmatched Mattermost route" },
        },
      },
    }));
    fs.writeFileSync(path.join(repoDir, ".octogee.json"), `${JSON.stringify({ schemaVersion: CURRENT_SYSTEM_CONFIG_SCHEMA_VERSION, lastMigration: "initial" })}\n`);
    const env = withUserClaim({
      GATEWAY_CLASS: "isolated",
      GATEWAY_ID: "robert-m-2271ce5a",
      API_PUBLIC_URL: "https://api.example.com",
    }, "robert");

    await restoreSystemConfigForSlug("robert", { openclawDir, env, log: () => {} });

    const restored = JSON.parse(fs.readFileSync(configPath, "utf8"));
    expect(Object.keys(restored.agents.entries)).toEqual(["octogee-unmatched-route"]);
    expect(restored.agents.defaults.systemAgent).toEqual({ agentId: "octogee-unmatched-route" });
    expect(restored.agents.ownership).toBe("explicit");
  });

  it("refuses to seed an isolated gateway that cannot resolve its own api origin", async () => {
    templatePath = path.resolve(__dirname, "../../gateway/openclaw.template.json");
    vi.mocked(gitExec).mockImplementation((_cwd: string, argv: string[]) =>
      argv.join(" ") === "rev-parse --verify HEAD" ? null : "ok"
    );

    await expect(restoreSystemConfigForSlug("robert", {
      openclawDir,
      templatePath,
      env: { GATEWAY_CLASS: "isolated", GATEWAY_ID: "robert-xs-bd6a8f5a" },
      log: () => {},
    })).rejects.toThrow(/apiOrigin/);
  });

  it("leaves a shared-class seeded config on the shared platform shape", async () => {
    templatePath = path.resolve(__dirname, "../../gateway/openclaw.template.json");
    vi.mocked(gitExec).mockImplementation((_cwd: string, argv: string[]) =>
      argv.join(" ") === "rev-parse --verify HEAD" ? null : "ok"
    );
    const env = withUserClaim({ GATEWAY_ID: "shared-a", }, "acme");

    await restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      env,
      log: () => {},
    });

    const seeded = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(() => assertPlatformInvariants(seeded, env)).not.toThrow();
    expect(seeded.gateway.controlUi.basePath).toBeUndefined();
    expect(seeded.agents.defaults?.systemAgent).toBeUndefined();
  });

  it("does not report a seeded durable config until its initial commit is pushed", async () => {
    fs.rmSync(repoDir, { recursive: true, force: true });
    fs.mkdirSync(path.join(repoDir, ".git"), { recursive: true });
    fs.writeFileSync(templatePath, "{\"agents\":{\"list\":[]}}\n");
    vi.mocked(gitExec).mockImplementation((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "rev-parse --verify HEAD") return null;
      return args === "push -u origin main" ? null : "ok";
    });

    await expect(restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      log: () => {},
    })).rejects.toThrow(/initial push failed/);
  });

  it("seeds main when an empty remote clones with a different default branch", async () => {
    const remote = path.join(dir, "remote.git");
    execFileSync("git", ["init", "--bare", "--initial-branch=master", remote], { stdio: "pipe" });
    fs.rmSync(repoDir, { recursive: true });
    execFileSync("git", ["clone", remote, repoDir], { stdio: "pipe" });
    execFileSync("git", ["-C", repoDir, "config", "user.name", "Test"]);
    execFileSync("git", ["-C", repoDir, "config", "user.email", "test@example.test"]);
    fs.writeFileSync(templatePath, '{"agents":{"list":[]}}\n');
    vi.mocked(gitExec).mockImplementation((cwd, args) => {
      try { return execFileSync("git", args, { cwd, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }).trim(); }
      catch { return null; }
    });

    await expect(restoreSystemConfigForSlug("acme", {
      openclawDir, templatePath, env: {}, log: () => {},
    })).resolves.toMatchObject({ seeded: true, restored: true });
    expect(execFileSync("git", ["-C", repoDir, "symbolic-ref", "--short", "HEAD"], { encoding: "utf8" }).trim()).toBe("main");
    expect(execFileSync("git", ["--git-dir", remote, "show", "refs/heads/main:openclaw.json"], { encoding: "utf8" })).toContain('"agents"');
  });

  it("seeds a reused checkout only when both local and remote history are empty", async () => {
    fs.writeFileSync(templatePath, '{"agents":{"list":[]}}\n');
    vi.mocked(gitExec).mockImplementation((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "fetch origin main") return null;
      if (args === "ls-remote origin refs/heads/main") return "";
      if (args === "rev-parse --verify HEAD") return null;
      return "ok";
    });

    await expect(restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      log: () => {},
    })).resolves.toMatchObject({ seeded: true, restored: true });
  });

  it("retries a retained valid initial commit when the first seed push transiently fails", async () => {
    fs.writeFileSync(templatePath, "{\"agents\":{\"list\":[]}}\n");
    let initialCommitted = false;
    let pushAttempts = 0;
    vi.mocked(gitExec).mockImplementation((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "fetch origin main") return initialCommitted ? null : "ok";
      if (args === "rev-parse --verify HEAD") return initialCommitted ? "a".repeat(40) : null;
      if (args === "merge --ff-only origin/main") return "ok";
      if (args === "commit -m initial system_config openclaw template") {
        initialCommitted = true;
        return "ok";
      }
      if (args === "push -u origin main") {
        pushAttempts += 1;
        return pushAttempts === 1 ? null : "ok";
      }
      if (args === "ls-remote origin refs/heads/main") return "";
      if (args === "rev-parse HEAD") return "a".repeat(40);
      if (args === "symbolic-ref --short HEAD") return "main";
      if (args === `rev-list --count ${"a".repeat(40)}`) return "1";
      if (args === `log -1 --pretty=%s ${"a".repeat(40)}`) return "initial system_config openclaw template";
      if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") return "";
      if (args === `diff-tree --root --no-commit-id --name-only -r ${"a".repeat(40)}`) {
        return ".gitignore\n.octogee.json\nopenclaw.json";
      }
      return "ok";
    });

    await expect(restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      log: () => {},
    })).rejects.toThrow(/initial push failed/);
    await expect(restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      log: () => {},
    })).resolves.toMatchObject({ restored: true, seeded: false });
    expect(pushAttempts).toBe(2);
  });

  it("does not push a retained seed when empty-remote recovery history is not the initial commit", async () => {
    writeJson(path.join(repoDir, "openclaw.json"), { agents: { list: [] } });
    writeJson(path.join(repoDir, ".octogee.json"), {
      schemaVersion: 1,
      lastMigration: "initial",
    });
    fs.writeFileSync(path.join(repoDir, ".gitignore"), "*.bak\n*.tmp\n");
    vi.mocked(gitExec).mockImplementation((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "fetch origin main") return null;
      if (args === "ls-remote origin refs/heads/main") return "";
      if (args === "rev-parse HEAD") return "a".repeat(40);
      if (args === "symbolic-ref --short HEAD") return "main";
      if (args === `rev-list --count ${"a".repeat(40)}`) return "2";
      return "ok";
    });

    await expect(restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      log: () => {},
    })).resolves.toEqual({ skipped: "checkout-unavailable", seeded: false, restored: false });
    expect(gitExec).not.toHaveBeenCalledWith(
      repoDir,
      ["push", "-u", "origin", "main"],
    );
  });

  it.each([
    { outcome: "publishes the deferred standby seed", competingWriter: false },
    { outcome: "preserves a concurrently created remote main", competingWriter: true },
  ])("Builder handoff $outcome and leaves the runtime projection intact", async ({ competingWriter }) => {
    const remote = path.join(dir, "standby-remote.git");
    execFileSync("git", ["init", "--bare", "--initial-branch=main", remote], { stdio: "pipe" });
    fs.rmSync(repoDir, { recursive: true });
    execFileSync("git", ["clone", remote, repoDir], { stdio: "pipe" });
    execFileSync("git", ["-C", repoDir, "config", "user.name", "Test"]);
    execFileSync("git", ["-C", repoDir, "config", "user.email", "test@example.test"]);
    fs.writeFileSync(templatePath, '{"agents":{"list":[]}}\n');

    let currentToken = {
      username: "ws-acme",
      token: "standby-ro-tok",
      authorizationHeader: "Basic d3MtYWNtZTpzdGFuZGJ5LXJvLXRvaw==",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: Date.now() + 300_000,
      scopes: ["read:repository"] as readonly string[],
    };
    const brokerMutable = brokeredGitHost as unknown as Record<string, unknown>;
    const prevCached = brokerMutable.cachedHttpToken;
    const prevEnsure = brokerMutable.ensureHttpToken;
    const prevEnsureSync = brokerMutable.ensureHttpTokenSync;
    brokerMutable.cachedHttpToken = vi.fn(() => currentToken);
    brokerMutable.ensureHttpToken = vi.fn(async () => currentToken);
    brokerMutable.ensureHttpTokenSync = vi.fn(() => currentToken);

    let competingCommit: string | undefined;
    const remoteUrl = "http://gitea-http.octogee.svc.cluster.local:3000/acme/system_config.git";
    vi.mocked(gitExec).mockImplementation((cwd, args) => {
      if (args[0] === "push" && competingCommit) {
        // Another writer creates main after ls-remote but before this push.
        execFileSync("git", ["push", remote, `${competingCommit}:refs/heads/main`], { cwd, stdio: "pipe" });
      }
      try {
        return execFileSync("git", args.map((arg) => arg === remoteUrl ? remote : arg),
          { cwd, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }).trim();
      } catch { return null; }
    });

    try {
      const logs: string[] = [];
      const env = competingWriter ? {} : withUserClaim({
        OPENCLAW_DIR: openclawDir, GATEWAY_CLASS: "isolated", GATEWAY_ID: "acme-user", API_PUBLIC_URL: "https://api.example.test",
      }, "acme");
      const first = await restoreSystemConfigForSlug("acme", {
        openclawDir,
        templatePath,
        env,
        log: (msg) => logs.push(msg),
      });
      expect(first).toEqual({
        seeded: true,
        restored: true,
        configPath: path.join(repoDir, "openclaw.json"),
      });
      expect(logs.join("\n")).toContain("deferring initial push until serving write access");
      expect(execFileSync("git", ["--git-dir", remote, "ls-remote", remote, "refs/heads/main"], { encoding: "utf8" }).trim()).toBe("");

      // A Go standby seed has sorted JSON keys. The runtime roster overlays
      // the checkout before the remote has a main branch.
      if (!competingWriter) {
        const configPath = path.join(repoDir, "openclaw.json");
        const seed = execFileSync("git", ["-C", repoDir, "show", "HEAD:openclaw.json"], { encoding: "utf8" });
        const sorted = JSON.stringify(JSON.parse(seed), (_key, value) => value && typeof value === "object" && !Array.isArray(value)
          ? Object.fromEntries(Object.keys(value).sort().map(key => [key, value[key]])) : value, 2);
        fs.writeFileSync(configPath, `${sorted}\n`);
        execFileSync("git", ["-C", repoDir, "commit", "--amend", "--no-edit", "--", "openclaw.json"], { stdio: "pipe" });
        await disableSystemConfigWatch(openclawDir, "acme", { runtimeProjection: true });
        writeJson(configPath, { bindings: [], cron: { enabled: false } });
      }
      // Exercise both the projected and clean retained seed on restart.
      logs.length = 0;
      const second = await restoreSystemConfigForSlug("acme", {
        openclawDir,
        templatePath,
        env,
        log: (msg) => logs.push(msg),
      });
      expect(second).toEqual({
        seeded: false,
        restored: true,
        configPath: path.join(repoDir, "openclaw.json"),
      });
      expect(logs.join("\n")).toContain("deferring push until serving write access");
      expect(execFileSync("git", ["--git-dir", remote, "ls-remote", remote, "refs/heads/main"], { encoding: "utf8" }).trim()).toBe("");

      // The target has applied its dormant runtime projection while config publication is paused.
      await disableSystemConfigWatch(openclawDir, "acme", { runtimeProjection: true });
      writeJson(path.join(repoDir, "openclaw.json"), { bindings: [], cron: { enabled: false } });
      const seed = execFileSync("git", ["-C", repoDir, "rev-parse", "HEAD"], { encoding: "utf8" }).trim();
      const seedConfig = execFileSync("git", ["-C", repoDir, "show", "HEAD:openclaw.json"], { encoding: "utf8" });

      currentToken = {
        ...currentToken,
        token: "serving-rw-tok",
        authorizationHeader: "Basic d3MtYWNtZTpzZXJ2aW5nLXJ3LXRvaw==",
        scopes: ["write:repository"],
      };
      const readHandoffCommit = () =>
        ensureBuilderHandoffSystemConfigCommit("acme", openclawDir, { env, templatePath });
      if (competingWriter) {
        competingCommit = execFileSync("git", ["commit-tree", "HEAD^{tree}", "-p", seed, "-m", "concurrent initial publication"],
          { cwd: repoDir, encoding: "utf8" }).trim();
        expect(readHandoffCommit).toThrow("Builder handoff local system config for acme is not the accepted revision");
      } else {
        expect(readHandoffCommit()).toBe(seed);
      }
      expect(brokerMutable.ensureHttpTokenSync).toHaveBeenCalledWith("acme", { requireWrite: true });
      expect(execFileSync("git", ["--git-dir", remote, "rev-parse", "refs/heads/main"], { encoding: "utf8" }).trim())
        .toBe(competingCommit ?? seed);
      expect(execFileSync("git", ["--git-dir", remote, "show", "refs/heads/main:openclaw.json"], { encoding: "utf8" })).toBe(seedConfig);
      expect(JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"))).toEqual({
        bindings: [], cron: { enabled: false },
      });

      vi.mocked(gitExec).mockClear();
      if (competingWriter) {
        expect(readHandoffCommit).toThrow("Builder handoff local system config for acme is not the accepted revision");
      } else {
        expect(readHandoffCommit()).toBe(seed);
      }
      expect(vi.mocked(gitExec).mock.calls.some(([, args]) => args[0] === "push")).toBe(false);
    } finally {
      brokerMutable.cachedHttpToken = prevCached;
      brokerMutable.ensureHttpToken = prevEnsure;
      brokerMutable.ensureHttpTokenSync = prevEnsureSync;
    }
  });

  it("keeps a fresh prelaunch Builder on the published config while boot edits are present", async () => {
    const slug = "alice";
    const remote = path.join(dir, "published-system-config.git");
    const remoteUrl = "http://gitea-http.octogee.svc.cluster.local:3000/alice/system_config.git";
    execFileSync("git", ["init", "--bare", "--initial-branch=main", remote], { stdio: "pipe" });
    fs.rmSync(repoDir, { recursive: true });
    writeJson(templatePath, { agents: { entries: {} } });

    let standby = false;
    vi.mocked(gitExec).mockImplementation((cwd, args) => {
      if (standby && args[0] === "push") return null;
      try {
        return execFileSync("git", args.map(arg => arg === remoteUrl ? remote : arg),
          { cwd, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }).trim();
      } catch { return null; }
    });
    // The first Builder has already published main. The follow-up Builder has a new home.
    await restoreSystemConfigForSlug(slug, { openclawDir, templatePath, env: {}, log: () => {} });
    const accepted = readDurableSystemConfigHeadForSlug(slug, { openclawDir });
    fs.rmSync(repoDir, { recursive: true });
    standby = true;

    const configPath = systemConfigPath(openclawDir);
    const env = {
      GATEWAY_CLASS: "isolated", GATEWAY_RUNTIME_KIND: "cluster", GATEWAY_ID: "second-builder",
      API_PUBLIC_URL: "https://api.example.test", OPENCLAW_DIR: openclawDir, OPENCLAW_CONFIG_PATH: configPath,
    };
    await expect(resolveUserIdentityBoot({
      env, now: Date.now, log: () => {},
      fetchIdentity: async () => ({
        state: "claimed", gatewayId: env.GATEWAY_ID, ownerUid: "uid-alice", builderSlug: slug,
        leaseId: "lease-2", generation: 2, bootMode: "prelaunch",
      }),
    })).resolves.toMatchObject({ exitCode: 0 });

    await expect(restoreSystemConfigForSlug(slug, { openclawDir, templatePath, env, log: () => {} }))
      .resolves.toMatchObject({ restored: true, seeded: false });
    const config = JSON.parse(fs.readFileSync(configPath, "utf8"));
    config.cron = { ...config.cron, enabled: false };
    writeJson(configPath, config);

    // Auxiliary startup can flush the watcher while the supervisor is still preparing stores.
    const createWatcher = vi.fn((options: Parameters<typeof createSystemConfigWatcher>[0]) =>
      createSystemConfigWatcher({ ...options, watch: () => ({ close() {} }), pollMs: 0 }));
    runSystemConfigWatch({ env, createWatcher, installSignalHandlers: false });
    const watcher = createWatcher.mock.results[0]!.value;
    try {
      await watcher.flush();
      expect(ensureBuilderHandoffSystemConfigCommit(slug, openclawDir)).toBe(accepted);
      expect(readDurableSystemConfigHeadForSlug(slug, { openclawDir })).toBe(accepted);
    } finally {
      watcher.close();
    }
  });

  it("still fails initial seed push when the gateway holds write scope and push fails", async () => {
    fs.writeFileSync(templatePath, '{"agents":{"list":[]}}\n');
    const writeToken = {
      username: "ws-acme",
      token: "serving-rw-tok",
      authorizationHeader: "Basic d3MtYWNtZTpzZXJ2aW5nLXJ3LXRvaw==",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: Date.now() + 300_000,
      scopes: ["write:repository"] as readonly string[],
    };
    const brokerMutable = brokeredGitHost as unknown as Record<string, unknown>;
    const prevCached = brokerMutable.cachedHttpToken;
    const prevEnsure = brokerMutable.ensureHttpToken;
    brokerMutable.cachedHttpToken = vi.fn(() => writeToken);
    brokerMutable.ensureHttpToken = vi.fn(async () => writeToken);
    vi.mocked(gitExec).mockImplementation((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "rev-parse --verify HEAD") return null;
      return args === "push -u origin main" ? null : "ok";
    });
    try {
      await expect(restoreSystemConfigForSlug("acme", {
        openclawDir,
        templatePath,
        log: () => {},
      })).rejects.toThrow(/initial push failed/);
    } finally {
      brokerMutable.cachedHttpToken = prevCached;
      brokerMutable.ensureHttpToken = prevEnsure;
    }
  });

  it("recovers a committed config deletion instead of seeding the stock template over history", async () => {
    fs.writeFileSync(templatePath, '{"stock":true}\n');
    writeJson(path.join(repoDir, ".octogee.json"), { schemaVersion: 1 });
    fs.writeFileSync(path.join(repoDir, ".gitignore"), "*.bak\n*.tmp\n");
    const recover = vi.fn(() => {
      writeJson(path.join(repoDir, "openclaw.json"), { recovered: true });
      return {
        outcome: "recovered" as const,
        rejectedCommit: "a".repeat(40),
        recoveredFromCommit: "b".repeat(40),
        acceptedCommit: "c".repeat(40),
      };
    });
    vi.mocked(gitExec).mockImplementation((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "rev-parse --verify HEAD") return "a".repeat(40);
      return "ok";
    });

    await expect(restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      log: () => {},
      recover,
    })).resolves.toMatchObject({ seeded: false, restored: true });
    expect(recover).toHaveBeenCalledOnce();
    const restored = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(restored).toMatchObject({ recovered: true });
    expect(restored).not.toHaveProperty("stock");
    expect(gitExec).not.toHaveBeenCalledWith(
      repoDir,
      ["commit", "-m", "initial system_config openclaw template"],
    );
  });

  it("fast-forwards a reused checkout before reading its authoritative config", async () => {
    writeJson(path.join(repoDir, "openclaw.json"), { agents: { list: [] } });
    writeJson(path.join(repoDir, ".octogee.json"), { schemaVersion: 1 });

    await restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      log: () => {},
    });

    expect(gitExec).toHaveBeenCalledWith(repoDir, ["fetch", "origin", "main"]);
    expect(gitExec).toHaveBeenCalledWith(repoDir, ["merge", "--ff-only", "origin/main"]);
  });

  it.each([
    ["acme", true, true, true],
    ["other", true, true, false],
    [null, true, true, false],
    ["acme", false, true, false],
    ["acme", true, false, false],
  ])("restores only a fenced runtime projection before fast-forward (%s, %s, %s)", async (fenceSlug, ancestor, restoreSucceeds, restored) => {
    writeJson(path.join(repoDir, "openclaw.json"), { projected: true, agents: { entries: {} } });
    writeJson(path.join(repoDir, ".octogee.json"), { schemaVersion: CURRENT_SYSTEM_CONFIG_SCHEMA_VERSION, lastMigration: "initial" });
    if (fenceSlug) writeJson(path.join(openclawDir, "system_config.watch.disabled"), { slug: fenceSlug, generation: "projection", runtimeProjection: true });
    let cleared = false;
    vi.mocked(gitExec).mockImplementation((_cwd, argv) => {
      if (argv.join(" ") === "merge-base --is-ancestor HEAD origin/main") return ancestor ? "" : null;
      if (argv[0] === "restore") {
        if (!restoreSucceeds) return null;
        cleared = true;
        writeJson(path.join(repoDir, "openclaw.json"), { accepted: true, agents: { entries: {} } });
        return "";
      }
      if (argv.join(" ") === "merge --ff-only origin/main") return cleared ? "ok" : null;
      return "ok";
    });
    const result = await restoreSystemConfigForSlug("acme", { openclawDir, templatePath, log: () => {},
      env: withUserClaim({ GATEWAY_CLASS: "isolated", API_PUBLIC_URL: "https://api.example.com" }, "acme") });
    expect(result.restored).toBe(restored);
    if (restored) {
      expect(gitExec).toHaveBeenCalledWith(repoDir, ["restore", "--source=HEAD", "--staged", "--worktree", "--", "openclaw.json", ".octogee.json"]);
      expect(JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"))).toHaveProperty("accepted", true);
    } else expect(cleared).toBe(false);
  });

  it("one-time cleanup removes only the historical Mac lane and preserves user identities", () => {
    const config = {
      agents: {
        list: [
          {
            id: "octogee-ops-${GATEWAY_ID}",
            name: "Mac (${GATEWAY_ID})",
            workspace: "/home/node/.openclaw/workspace/ops",
            agentDir: "/home/node/.openclaw/agents/octogee-ops-${GATEWAY_ID}/agent",
          },
          {
            id: "octogee-fixture-coach",
            name: "BenderEcho (fixture)",
            workspace: "/home/node/.openclaw/customers/fixture",
          },
        ],
      },
      bindings: [
        { agentId: "octogee-ops-${GATEWAY_ID}", match: { channel: "mattermost" } },
        { agentId: "octogee-fixture-coach", match: { channel: "mattermost" } },
      ],
      channels: {
        mattermost: {
          defaultAccount: "default",
          accounts: {
            default: {
              botToken: "${MM_BOT_TOKEN}",
              commands: { native: false },
            },
            "fixture-coach": { botToken: { source: "file", provider: "octogee-mattermost", id: "/fixture-coach" } },
          },
        },
      },
    };

    expect(removeLegacyMacConfig(config, withUserClaim({ GATEWAY_ID: "walter", }, "fixture"))).toBe(true);
    expect(config.agents.list).toEqual([
      expect.objectContaining({ id: "octogee-fixture-coach", default: true }),
    ]);
    expect(config.bindings).toEqual([
      expect.objectContaining({ agentId: "octogee-fixture-coach" }),
    ]);
    expect(config.channels.mattermost.accounts).toEqual({
      "fixture-coach": expect.any(Object),
    });
    expect(config.channels.mattermost).not.toHaveProperty("defaultAccount");
  });

  it("preserves user-owned Mattermost defaults and root tokens while removing exact Mac state", () => {
    const config = {
      agents: {
        list: [
          {
            id: "octogee-ops-walter",
            identity: { name: "Mac" },
            workspace: "/home/node/.openclaw/workspace/ops",
          },
          { id: "octogee-fixture-coach" },
        ],
      },
      bindings: [
        { agentId: "octogee-ops-walter", match: { channel: "mattermost" } },
        { agentId: "octogee-fixture-coach", match: { channel: "mattermost", accountId: "default" } },
      ],
      channels: {
        mattermost: {
          defaultAccount: "default",
          botToken: "user-root-bot-token",
          token: "user-root-token",
          accounts: {
            default: {
              botToken: "user-default-token",
              groupPolicy: "open",
            },
          },
        },
      },
    };

    expect(removeLegacyMacConfig(config, withUserClaim({
      GATEWAY_ID: "walter",
    }, "fixture"))).toBe(true);
    expect(config.agents.list).toEqual([
      expect.objectContaining({ id: "octogee-fixture-coach", default: true }),
    ]);
    expect(config.bindings).toEqual([
      expect.objectContaining({ agentId: "octogee-fixture-coach" }),
    ]);
    expect(config.channels.mattermost).toMatchObject({
      defaultAccount: "default",
      botToken: "user-root-bot-token",
      token: "user-root-token",
      accounts: {
        default: {
          botToken: "user-default-token",
          groupPolicy: "open",
        },
      },
    });
  });

  it("removes only exact historical Mattermost placeholder shapes", () => {
    const config = {
      channels: {
        mattermost: {
          defaultAccount: "default",
          botToken: "${MM_BOT_TOKEN}",
          token: "${MM_BOT_TOKEN}",
          accounts: {
            default: {
              botToken: "${MM_BOT_TOKEN}",
              commands: { native: false },
            },
          },
        },
      },
    };

    expect(removeLegacyMacConfig(config, {})).toBe(true);
    expect(config.channels.mattermost.accounts).toEqual({});
    expect(config.channels.mattermost).not.toHaveProperty("defaultAccount");
    expect(config.channels.mattermost).not.toHaveProperty("botToken");
    expect(config.channels.mattermost).not.toHaveProperty("token");
  });

  // openclaw 2026.7.2 migrates agents.list into keyed agents.entries at pre-boot,
  // where the key is the id and the entry carries none. Reading only the list
  // leaves the user's agent un-defaulted on every current pod.
  it("selects the user agent out of a migrated keyed roster", () => {
    const config = {
      agents: {
        entries: {
          "octogee-fixture-coach": { name: "BenderEcho (fixture)" },
          "octogee-bob-coach": { name: "Bob" },
        },
      },
    };

    expect(removeLegacyMacConfig(config, withUserClaim({ }, "fixture"))).toBe(true);
    expect(config.agents.entries["octogee-fixture-coach"]).toMatchObject({ default: true });
    expect(config.agents.entries["octogee-bob-coach"]).not.toHaveProperty("default");
  });

  it("is a no-op on a keyed roster whose user agent is already the default", () => {
    const config = {
      agents: { entries: { "octogee-fixture-coach": { default: true } } },
    };

    expect(removeLegacyMacConfig(config, withUserClaim({ }, "fixture"))).toBe(false);
  });

  it("does not add a legacy default selector under explicit ownership", () => {
    const config = {
      agents: {
        ownership: "explicit",
        entries: { "octogee-fixture-coach": { name: "BenderEcho (fixture)" } },
      },
    };

    expect(removeLegacyMacConfig(config, withUserClaim({ }, "fixture"))).toBe(false);
    expect(config.agents.entries["octogee-fixture-coach"]).not.toHaveProperty("default");
  });

  it("does not default a agent when no user slug is configured", () => {
    const config = { agents: { entries: { "octogee-fixture-coach": {} } } };

    expect(removeLegacyMacConfig(config, {})).toBe(false);
    expect(config.agents.entries["octogee-fixture-coach"]).not.toHaveProperty("default");
  });

  it("preserves historical-looking Mattermost variants and never externalizes the placeholder", () => {
    const missingDefaultSelector = {
      channels: {
        mattermost: {
          accounts: {
            default: {
              botToken: "${MM_BOT_TOKEN}",
              commands: { native: false },
            },
          },
        },
      },
    };
    const customizedDefault = {
      channels: {
        mattermost: {
          defaultAccount: "default",
          accounts: {
            default: {
              botToken: "${MM_BOT_TOKEN}",
              commands: { native: true },
            },
          },
        },
      },
    };

    expect(removeLegacyMacConfig(missingDefaultSelector, {})).toBe(false);
    expect(removeLegacyMacConfig(customizedDefault, {})).toBe(false);
    expect(extractLegacyMattermostAccountSecrets(missingDefaultSelector)).toEqual({});
    expect(extractLegacyMattermostAccountSecrets(customizedDefault)).toEqual({});
    expect(missingDefaultSelector.channels.mattermost.accounts.default.botToken)
      .toBe("${MM_BOT_TOKEN}");
    expect(customizedDefault.channels.mattermost.accounts.default.botToken)
      .toBe("${MM_BOT_TOKEN}");
  });

  // 2026.7.2 rewrites agents.list into keyed agents.entries at pre-boot, so a
  // list-only reader silently keeps the legacy Mac lane on every current pod.
  it("removes the shape-matched legacy Mac agent from the keyed roster", () => {
    const config: Record<string, unknown> = {
      agents: {
        entries: {
          "octogee-ops-walter": {
            identity: { name: "Mac" },
            workspace: "/home/node/.openclaw/workspace/ops",
          },
          "octogee-fixture-coach": { model: "house" },
        },
      },
      bindings: [
        { agentId: "octogee-ops-walter", match: { channel: "mattermost" } },
        { agentId: "octogee-fixture-coach", match: { channel: "mattermost" } },
      ],
    };

    expect(removeLegacyMacConfig(config, withUserClaim({
      GATEWAY_ID: "walter",
    }, "fixture"))).toBe(true);
    expect(Object.keys((config.agents as { entries: object }).entries)).toEqual([
      "octogee-fixture-coach",
    ]);
    expect(config.bindings).toEqual([
      expect.objectContaining({ agentId: "octogee-fixture-coach" }),
    ]);
  });

  it("removes an exact-id legacy Mac agent from the keyed roster", () => {
    const config: Record<string, unknown> = {
      agents: {
        entries: {
          "octogee-ops-${GATEWAY_ID}": { model: "house" },
          "octogee-fixture-coach": { model: "house" },
        },
      },
      bindings: [],
    };

    expect(removeLegacyMacConfig(config, { GATEWAY_ID: "walter" })).toBe(true);
    expect(Object.keys((config.agents as { entries: object }).entries)).toEqual([
      "octogee-fixture-coach",
    ]);
  });

  it("leaves a keyed roster without a legacy Mac lane untouched", () => {
    const config: Record<string, unknown> = {
      agents: { entries: { "octogee-fixture-coach": { model: "house" } } },
      bindings: [{ agentId: "octogee-fixture-coach" }],
    };

    expect(removeLegacyMacConfig(config, { GATEWAY_ID: "walter" })).toBe(false);
    expect(Object.keys((config.agents as { entries: object }).entries)).toEqual([
      "octogee-fixture-coach",
    ]);
  });

  it("one-time state cleanup deletes only exact Mac directories and memory files", () => {
    const removedAgentDir = path.join(openclawDir, "agents", "octogee-ops-fixture");
    const keptAgentDir = path.join(openclawDir, "agents", "octogee-fixture-coach");
    fs.mkdirSync(removedAgentDir, { recursive: true });
    fs.mkdirSync(keptAgentDir, { recursive: true });
    fs.mkdirSync(path.join(openclawDir, "memory"), { recursive: true });
    fs.writeFileSync(path.join(openclawDir, "memory", "octogee-ops-fixture.sqlite"), "legacy");
    fs.writeFileSync(path.join(openclawDir, "memory", "octogee-fixture-coach.sqlite"), "user");

    removeLegacyMacState(openclawDir, withUserClaim({ GATEWAY_ID: "walter", }, "fixture"));

    expect(fs.existsSync(removedAgentDir)).toBe(false);
    expect(fs.existsSync(path.join(openclawDir, "memory", "octogee-ops-fixture.sqlite"))).toBe(false);
    expect(fs.existsSync(keptAgentDir)).toBe(true);
    expect(fs.existsSync(path.join(openclawDir, "memory", "octogee-fixture-coach.sqlite"))).toBe(true);
  });

  it("restores an existing repo config without reseeding", async () => {
    writeJson(path.join(repoDir, "openclaw.json"), {
      channels: { mattermost: { baseUrl: "${MM_URL}", accounts: { default: {} } } },
    });

    const result = await restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      env: { MM_URL: "http://mm2" },
      log: () => {},
    });

    expect(result).toEqual({
      seeded: false,
      restored: true,
      configPath: path.join(repoDir, "openclaw.json"),
    });
    expect(gitExec).not.toHaveBeenCalledWith(repoDir, ["add", "openclaw.json", ".octogee.json", ".gitignore"]);
    const tracked = fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf-8");
    const mattermost = JSON.parse(tracked).channels.mattermost;
    expect(mattermost.accounts).toEqual({});
    expect(mattermost).not.toHaveProperty("baseUrl");
    expect(tracked).not.toContain("http://mm2");
  });

  it("leaves an invalid checked-out head for accepted-ancestor recovery instead of blocking restore", async () => {
    fs.writeFileSync(path.join(repoDir, "openclaw.json"), "{ invalid\n", "utf8");
    writeJson(path.join(repoDir, ".octogee.json"), { schemaVersion: 1 });

    await expect(restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      log: () => {},
    })).resolves.toMatchObject({ restored: true, configPath: path.join(repoDir, "openclaw.json") });
    expect(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8")).toBe("{ invalid\n");
  });

  it("adopts legacy user Mattermost tokens into the untracked file provider", async () => {
    writeJson(path.join(repoDir, "openclaw.json"), {
      agents: { list: [{ id: "octogee-acme-coach" }] },
      channels: {
        mattermost: {
          accounts: {
            "acme-coach": { botToken: "legacy-coach-pat", groupPolicy: "open" },
          },
        },
      },
    });

    await restoreSystemConfigForSlug("acme", { openclawDir, templatePath, log: () => {} });

    const tracked = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(tracked.channels.mattermost.accounts["acme-coach"].botToken).toEqual({
      source: "file",
      provider: "octogee-mattermost",
      id: "/acme-coach",
    });
    expect(JSON.parse(fs.readFileSync(path.join(openclawDir, "secrets", "mattermost-accounts.json"), "utf8"))).toEqual({
      "acme-coach": "legacy-coach-pat",
    });
    expect(JSON.parse(fs.readFileSync(path.join(repoDir, ".octogee.json"), "utf8"))).toEqual({
      schemaVersion: 5,
      lastMigration: "lift-builder-agent-shared-host-code-fence",
      pendingStateCleanup: "legacy-mac",
    });
  });

  it("makes the isolated user agent default even when no Mac agent remains", async () => {
    writeJson(path.join(repoDir, "openclaw.json"), {
      agents: {
        list: [{ id: "octogee-acme-coach" }],
      },
      channels: {
        mattermost: {
          accounts: { default: {} },
          defaultAccount: "default",
        },
      },
    });

    await restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      env: withUserClaim({ }, "acme"),
      log: () => {},
    });

    const tracked = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(tracked.agents.list).toEqual([
      expect.objectContaining({ id: "octogee-acme-coach", default: true }),
    ]);
    expect(tracked.channels.mattermost.accounts).toEqual({});
    expect(tracked.channels.mattermost.defaultAccount).toBe("default");
  });

  it("does not silently adopt plaintext tokens after the one-time migration", async () => {
    writeJson(path.join(repoDir, ".octogee.json"), {
      schemaVersion: 1,
      lastMigration: "remove-mac-and-externalize-mattermost-tokens",
    });
    writeJson(path.join(repoDir, "openclaw.json"), {
      agents: { list: [{ id: "octogee-acme-coach" }] },
      channels: {
        mattermost: {
          accounts: {
            "acme-coach": { botToken: "must-be-rejected-by-audit" },
          },
        },
      },
    });

    await restoreSystemConfigForSlug("acme", { openclawDir, templatePath, log: () => {} });

    const tracked = fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8");
    expect(JSON.parse(tracked).channels.mattermost.accounts["acme-coach"].botToken).toEqual({
      source: "file",
      provider: "octogee-mattermost",
      id: "/acme-coach",
    });
    expect(tracked).not.toContain("must-be-rejected-by-audit");
    expect(fs.existsSync(path.join(openclawDir, "secrets", "mattermost-accounts.json"))).toBe(false);
    expect(JSON.parse(fs.readFileSync(path.join(repoDir, ".octogee.json"), "utf8"))).toEqual({
      schemaVersion: 5,
      lastMigration: "lift-builder-agent-shared-host-code-fence",
    });
  });

  it("lifts only the exact platform host-code lockdown from a v1 user config and keeps user edits", async () => {
    writeJson(path.join(repoDir, ".octogee.json"), {
      schemaVersion: 1,
      lastMigration: "remove-mac-and-externalize-mattermost-tokens",
    });
    writeJson(path.join(repoDir, "openclaw.json"), {
      gateway: { terminal: { enabled: false } },
      commands: { native: "auto", bash: false, config: false, mcp: false, plugins: false, debug: false },
      cron: { triggers: { enabled: false } },
      skills: {
        load: {},
        workshop: { autonomous: { mode: "off" }, approvalPolicy: "pending", allowSymlinkTargetWrites: false },
      },
      tools: {
        profile: "coding",
        elevated: { enabled: false },
        fs: { workspaceOnly: true },
        deny: ["exec", "process", "subagents", "sessions_spawn", "terminal", "browser", "isolated-tool"],
        alsoAllow: ["octogee_project_create"],
        exec: { mode: "deny" },
        sessions: { visibility: "self" },
        subagents: { tools: { deny: ["exec", "process", "user-subagent-deny"] } },
      },
      plugins: {
        allow: ["mattermost"],
        entries: {
          codex: {
            enabled: false,
            config: { appServer: { sandbox: "workspace-write", approvalPolicy: "never" } },
          },
        },
      },
      agents: {
        list: [
          {
            id: "octogee-acme-coach",
            default: true,
            tools: {
              profile: "coding",
              alsoAllow: ["octogee_project_create"],
              deny: ["exec", "process", "terminal", "browser"],
              fs: { workspaceOnly: true },
              toolsBySender: {},
            },
          },
          {
            id: "octogee-acme-proj-garden-coach",
            tools: { profile: "minimal", deny: ["exec", "process"], exec: { mode: "deny", host: "node" } },
          },
        ],
      },
    });

    await expect(reconcileSystemConfigSchema(openclawDir, withUserClaim({
      GATEWAY_CLASS: "isolated",
    }, "acme"))).resolves.toBe(true);

    const migrated = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(migrated.gateway.terminal).toEqual({ enabled: true });
    expect(migrated.commands).toEqual({ native: "auto" });
    expect(migrated).not.toHaveProperty("cron");
    expect(migrated).not.toHaveProperty("skills");
    expect(migrated.tools).toEqual({
      profile: "coding",
      deny: ["isolated-tool"],
      alsoAllow: ["octogee_project_create", "browser"],
      subagents: { tools: { deny: ["user-subagent-deny"] } },
    });
    expect(migrated.plugins).toEqual({
      allow: ["mattermost", "codex", "browser"],
      entries: { codex: { enabled: true }, browser: { enabled: true } },
    });
    expect(migrated.agents.list).toEqual([
      {
        id: "octogee-acme-coach",
        default: true,
      },
      {
        id: "octogee-acme-proj-garden-coach",
      },
    ]);
    expect(JSON.parse(fs.readFileSync(path.join(repoDir, ".octogee.json"), "utf8"))).toEqual({
      schemaVersion: 5,
      lastMigration: "lift-builder-agent-shared-host-code-fence",
    });
    await expect(reconcileSystemConfigSchema(openclawDir, withUserClaim({
      GATEWAY_CLASS: "isolated",
    }, "acme"))).resolves.toBe(false);
  });

  it("drops the agent fence from a keyed agents.entries roster", async () => {
    writeJson(path.join(repoDir, ".octogee.json"), { schemaVersion: 1 });
    writeJson(path.join(repoDir, "openclaw.json"), {
      skills: {
        workshop: { approvalPolicy: "pending", allowSymlinkTargetWrites: false, autonomous: { mode: "off" } },
      },
      agents: {
        entries: {
          "octogee-acme-coach": {
            default: true,
            tools: { profile: "coding", deny: ["exec", "process", "terminal", "browser"], fs: { workspaceOnly: true } },
          },
        },
      },
    });

    await expect(reconcileSystemConfigSchema(openclawDir, withUserClaim({
      GATEWAY_CLASS: "isolated",
    }, "acme"))).resolves.toBe(true);

    const migrated = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(migrated).not.toHaveProperty("skills");
    expect(migrated.agents.entries["octogee-acme-coach"]).toEqual({ default: true });
  });

  it("leaves a User-authored codex or exec policy alone when lifting the lockdown", async () => {
    writeJson(path.join(repoDir, ".octogee.json"), { schemaVersion: 1 });
    writeJson(path.join(repoDir, "openclaw.json"), {
      tools: { exec: { mode: "deny", host: "sandbox" }, deny: ["user-only"] },
      plugins: {
        allow: ["mattermost", "codex"],
        entries: {
          codex: {
            enabled: true,
            config: { appServer: { sandbox: "danger-full-access", approvalPolicy: "never" } },
          },
        },
      },
      agents: { list: [{ id: "octogee-acme-coach" }] },
    });

    await reconcileSystemConfigSchema(openclawDir, withUserClaim({
      GATEWAY_CLASS: "isolated",
    }, "acme"));

    const migrated = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(migrated.tools).toEqual({
      exec: { mode: "deny", host: "sandbox" },
      deny: ["user-only"],
      alsoAllow: ["browser"],
    });
    expect(migrated.plugins.entries.codex).toEqual({
      enabled: true,
      config: { appServer: { sandbox: "danger-full-access", approvalPolicy: "never" } },
    });
    expect(migrated.plugins.entries.browser).toEqual({ enabled: true });
    expect(migrated.plugins.allow).toEqual(["mattermost", "codex", "browser"]);
  });

  it("adds managed browser defaults to a v2 user config without replacing user settings", async () => {
    writeJson(path.join(repoDir, ".octogee.json"), {
      schemaVersion: 2,
      lastMigration: "lift-platform-host-code-lockdown",
    });
    writeJson(path.join(repoDir, "openclaw.json"), {
      tools: { profile: "coding", alsoAllow: ["isolated-tool"] },
      plugins: { allow: ["mattermost"], entries: {} },
      agents: { list: [{ id: "octogee-acme-coach", default: true }] },
    });

    await expect(reconcileSystemConfigSchema(openclawDir, withUserClaim({
      GATEWAY_CLASS: "isolated",
    }, "acme"))).resolves.toBe(true);

    const migrated = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(migrated.tools).toEqual({
      profile: "coding",
      alsoAllow: ["isolated-tool", "browser"],
    });
    expect(migrated.plugins).toEqual({
      allow: ["mattermost", "browser"],
      entries: { browser: { enabled: true } },
    });
    expect(migrated.browser).toEqual({
      enabled: true,
      defaultProfile: "openclaw",
      headless: true,
      noSandbox: true,
      evaluateEnabled: true,
      executablePath: "/usr/bin/chromium",
    });
    expect(JSON.parse(fs.readFileSync(path.join(repoDir, ".octogee.json"), "utf8"))).toEqual({
      schemaVersion: 5,
      lastMigration: "lift-builder-agent-shared-host-code-fence",
    });
    await expect(reconcileSystemConfigSchema(openclawDir, withUserClaim({
      GATEWAY_CLASS: "isolated",
    }, "acme"))).resolves.toBe(false);
  });

  it("lifts Shared platform tools.allow without allow/alsoAllow coexistence and merges browser into custom tools.allow", async () => {
    writeJson(path.join(repoDir, ".octogee.json"), {
      schemaVersion: 1,
      lastMigration: "initial",
    });
    writeJson(path.join(repoDir, "openclaw.json"), {
      tools: {
        allow: [...SHARED_COACH_ALLOWED_TOOLS],
        deny: [...USER_CODE_DENIED_TOOLS],
        exec: { mode: "deny" },
        fs: { workspaceOnly: true },
      },
      plugins: { allow: ["mattermost"], entries: {} },
      agents: { entries: { "octogee-acme-coach": { tools: { allow: [...SHARED_COACH_ALLOWED_TOOLS], deny: [...USER_CODE_DENIED_TOOLS], fs: { workspaceOnly: true } } } } },
    });

    await expect(reconcileSystemConfigSchema(openclawDir, withUserClaim({
      GATEWAY_CLASS: "isolated",
    }, "acme"))).resolves.toBe(true);

    const lifted = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(lifted.tools).toEqual({ alsoAllow: ["browser"] });
    expect(lifted.tools.allow).toBeUndefined();
    expect(lifted.agents.entries["octogee-acme-coach"]).not.toHaveProperty("tools");

    writeJson(path.join(repoDir, ".octogee.json"), {
      schemaVersion: 2,
      lastMigration: "lift-platform-host-code-lockdown",
    });
    writeJson(path.join(repoDir, "openclaw.json"), {
      tools: { allow: ["read", "write"] },
      plugins: { allow: ["mattermost"], entries: {} },
      agents: { entries: { "octogee-acme-coach": {} } },
    });

    await expect(reconcileSystemConfigSchema(openclawDir, withUserClaim({
      GATEWAY_CLASS: "isolated",
    }, "acme"))).resolves.toBe(true);

    const customAllowed = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(customAllowed.tools).toEqual({ allow: ["read", "write", "browser"] });
    expect(customAllowed.tools.alsoAllow).toBeUndefined();
  });

  it("lifts the platform project-agent fence from a v3 user config", async () => {
    writeJson(path.join(repoDir, ".octogee.json"), {
      schemaVersion: 3,
      lastMigration: "enable-isolated-browser",
    });
    const [platformProjectAgent] = buildProjectAgents({
      slug: "acme",
      customerDir: "/customers/acme",
      agentsDir: "/agents",
      defaultAgent: { name: "Coach", emoji: "🤖", model: "house" },
      projectAgents: [{ projectId: "garden", enabled: true, token: "pat", mmUserId: "bot" }],
    });
    const builderTools = { profile: "full", deny: ["browser"] };
    writeJson(path.join(repoDir, "openclaw.json"), {
      agents: {
        list: [
          platformProjectAgent,
          { id: "octogee-acme-proj-custom-coach", tools: builderTools },
        ],
      },
    });

    await expect(reconcileSystemConfigSchema(openclawDir, withUserClaim({
      GATEWAY_CLASS: "isolated",
    }, "acme"))).resolves.toBe(true);

    const migrated = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(migrated.agents.list[0]).not.toHaveProperty("tools");
    expect(migrated.agents.list[1].tools).toEqual(builderTools);
    expect(JSON.parse(fs.readFileSync(path.join(repoDir, ".octogee.json"), "utf8"))).toEqual({
      schemaVersion: 5,
      lastMigration: "lift-builder-agent-shared-host-code-fence",
    });
  });

  it("lifts drifted shared host-code fences from the owner's agent and project agents in a v4 user config", async () => {
    writeJson(path.join(repoDir, ".octogee.json"), {
      schemaVersion: 4,
      lastMigration: "lift-user-project-agent-host-code-lockdown",
    });
    const builderTools = { profile: "full", deny: ["browser"] };
    const foreignFence = { deny: ["exec", "process"], fs: { workspaceOnly: true } };
    writeJson(path.join(repoDir, "openclaw.json"), {
      agents: {
        entries: {
          "octogee-acme-coach": {
            tools: {
              profile: "full",
              alsoAllow: ["browser", "computer", "message"],
              deny: ["exec", "process", "subagents", "terminal", "automations"],
              toolsBySender: {},
              fs: { workspaceOnly: true },
            },
          },
          "octogee-acme-proj-garden-coach": {
            tools: {
              deny: ["exec", "process", "terminal", "computer", "nodes", "file-transfer", "ollama"],
              profile: "minimal",
              exec: { mode: "deny", host: "node" },
            },
          },
          "octogee-acme-proj-custom-coach": { tools: builderTools },
          "octogee-other-coach": { tools: foreignFence },
        },
      },
    });

    await expect(reconcileSystemConfigSchema(openclawDir, withUserClaim({
      GATEWAY_CLASS: "isolated",
    }, "acme"))).resolves.toBe(true);

    const migrated = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(migrated.agents.entries["octogee-acme-coach"]).not.toHaveProperty("tools");
    expect(migrated.agents.entries["octogee-acme-proj-garden-coach"]).not.toHaveProperty("tools");
    expect(migrated.agents.entries["octogee-acme-proj-custom-coach"].tools).toEqual(builderTools);
    expect(migrated.agents.entries["octogee-other-coach"].tools).toEqual(foreignFence);
    expect(JSON.parse(fs.readFileSync(path.join(repoDir, ".octogee.json"), "utf8"))).toEqual({
      schemaVersion: 5,
      lastMigration: "lift-builder-agent-shared-host-code-fence",
    });
  });

  it("drops a drifted shared agent fence whole when migrating a pre-v2 user config", async () => {
    writeJson(path.join(repoDir, ".octogee.json"), {
      schemaVersion: 1,
      lastMigration: "remove-mac-and-externalize-mattermost-tokens",
    });
    writeJson(path.join(repoDir, "openclaw.json"), {
      agents: {
        entries: {
          "octogee-acme-coach": {
            tools: {
              profile: "full",
              alsoAllow: ["browser", "computer", "message"],
              deny: ["exec", "process", "subagents", "terminal", "automations"],
              toolsBySender: {},
              fs: { workspaceOnly: true },
            },
          },
        },
      },
    });

    await expect(reconcileSystemConfigSchema(openclawDir, withUserClaim({
      GATEWAY_CLASS: "isolated",
    }, "acme"))).resolves.toBe(true);

    const migrated = JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8"));
    expect(migrated.agents.entries["octogee-acme-coach"]).not.toHaveProperty("tools");
  });

  it("preserves an explicit user browser opt-out during the v3 migration", async () => {
    writeJson(path.join(repoDir, ".octogee.json"), {
      schemaVersion: 2,
      lastMigration: "lift-platform-host-code-lockdown",
    });
    const disabled = {
      browser: { enabled: false, headless: false },
      tools: { profile: "coding", deny: ["browser"], alsoAllow: ["isolated-tool"] },
      plugins: {
        allow: ["mattermost"],
        entries: { browser: { enabled: false } },
      },
    };
    writeJson(path.join(repoDir, "openclaw.json"), disabled);

    await expect(reconcileSystemConfigSchema(openclawDir, withUserClaim({
      GATEWAY_CLASS: "isolated",
    }, "acme"))).resolves.toBe(true);

    expect(JSON.parse(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf8")))
      .toEqual(disabled);
    expect(JSON.parse(fs.readFileSync(path.join(repoDir, ".octogee.json"), "utf8"))).toEqual({
      schemaVersion: 5,
      lastMigration: "lift-builder-agent-shared-host-code-fence",
    });
  });

  it("fails closed when tracked migration metadata is malformed", async () => {
    fs.writeFileSync(path.join(repoDir, ".octogee.json"), "{ invalid", "utf-8");
    writeJson(path.join(repoDir, "openclaw.json"), {
      agents: { list: [{ id: "octogee-acme-coach" }] },
    });

    await expect(restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      log: () => {},
    })).resolves.toEqual({
      skipped: "accepted-head-unavailable",
      seeded: false,
      restored: false,
    });

    expect(fs.readFileSync(path.join(repoDir, ".octogee.json"), "utf-8")).toBe("{ invalid");
    expect(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf-8")).toContain(
      "octogee-acme-coach",
    );
  });

  it("rejects and restores malformed dirty metadata", () => {
    const durableEnv = {
      GATEWAY_CLASS: "isolated",
      GATEWAY_ID: "walter",
      API_PUBLIC_URL: "https://api.example.test",
    };
    const config: Record<string, unknown> = {};
    reconcilePlatformInvariants(config, durableEnv);
    writeJson(path.join(repoDir, "openclaw.json"), config);
    fs.writeFileSync(path.join(repoDir, ".octogee.json"), "{ invalid");
    fs.writeFileSync(path.join(repoDir, ".gitignore"), "*.bak\n*.tmp\n");
    const head = "a".repeat(40);
    const git = vi.fn((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "rev-parse HEAD") return head;
      if (args === "ls-remote origin refs/heads/main") return `${head}\trefs/heads/main`;
      if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") {
        return " M .octogee.json";
      }
      if (args === "show HEAD:.octogee.json") return '{"schemaVersion":1}\n';
      if (args === "show HEAD:.gitignore") return "*.bak\n*.tmp\n";
      return "ok";
    });

    expect(syncSystemConfigForSlug("acme", {
      openclawDir,
      env: durableEnv,
      durablePolicy: true,
      validateConfig: () => {
        throw new Error("validation failed");
      },
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
      log: () => {},
    })).toMatchObject({ rejected: true, errorCode: "validation-failed" });
    expect(JSON.parse(fs.readFileSync(path.join(repoDir, ".octogee.json"), "utf8")))
      .toEqual({ schemaVersion: 1 });
    expect(git).not.toHaveBeenCalledWith(
      repoDir,
      "add openclaw.json .octogee.json .gitignore",
      "/tmp/key",
    );
  });

  it("uses the tracked repository file as the active config without expanding secrets", async () => {
    writeJson(path.join(repoDir, "openclaw.json"), {
      agents: { list: [{ id: "octogee-acme-coach" }] },
      channels: {
        mattermost: {
          baseUrl: "${MM_URL}",
          accounts: { "acme-coach": { botToken: "${MM_BOT_TOKEN}" } },
        },
      },
    });

    const result = await restoreSystemConfigForSlug("acme", {
      openclawDir,
      templatePath,
      env: { MM_URL: "http://mm", MM_BOT_TOKEN: "must-not-enter-git" },
      log: () => {},
    });

    expect(result).toMatchObject({ restored: true, configPath: systemConfigPath(openclawDir) });
    const tracked = fs.readFileSync(systemConfigPath(openclawDir), "utf-8");
    const mattermost = JSON.parse(tracked).channels.mattermost;
    expect(mattermost.accounts).toEqual({
      "acme-coach": {
        baseUrl: "${MM_URL}",
        botToken: { source: "file", provider: "octogee-mattermost", id: "/acme-coach" },
        dmPolicy: "disabled",
      },
    });
    expect(mattermost).not.toHaveProperty("baseUrl");
    expect(tracked).not.toContain("http://mm");
    expect(tracked).not.toContain("must-not-enter-git");
    expect(fs.existsSync(path.join(openclawDir, "openclaw.json"))).toBe(false);
  });

  it("restores user account endpoints and secret references without resolving owner placeholders", async () => {
    const accounts = {
      "acme-coach": {
        baseUrl: "${OWNER_MM_URL}",
        botToken: { source: "file", provider: "octogee-mattermost", id: "/acme-coach" },
      },
      "acme-proj-orbit": {
        baseUrl: "https://owner-project.example",
        botToken: { source: "file", provider: "octogee-mattermost", id: "/acme-proj-orbit" },
      },
    };
    writeJson(path.join(repoDir, "openclaw.json"), {
      agents: { list: [{ id: "octogee-acme-coach" }, { id: "octogee-acme-proj-orbit-coach" }] },
      channels: { mattermost: { accounts } },
    });

    await restoreSystemConfigForSlug("acme", {
      openclawDir, templatePath,
      env: withUserClaim({
        GATEWAY_CLASS: "isolated", GATEWAY_ID: "acme-xs-12345678", 
        API_PUBLIC_URL: "https://api.example.test",
        MM_URL: "http://runtime-mattermost", OWNER_MM_URL: "https://runtime-owner.example",
        MM_BOT_TOKEN: "must-not-enter-git",
      }, "acme"),
      log: () => {},
    });

    const tracked = fs.readFileSync(systemConfigPath(openclawDir), "utf8");
    const mattermost = JSON.parse(tracked).channels.mattermost;
    for (const [accountId, account] of Object.entries(accounts)) {
      expect(mattermost.accounts[accountId]).toEqual({ ...account, dmPolicy: "disabled" });
    }
    expect(tracked).not.toContain("http://runtime-mattermost");
    expect(tracked).not.toContain("https://runtime-owner.example");
    expect(tracked).not.toContain("must-not-enter-git");
  });

  it("preStop sync commits and pushes only dirty system_config openclaw.json", () => {
    writeJson(path.join(repoDir, "openclaw.json"), { agents: { list: [] } });
    const calls: Array<{ cwd: string; args: string; sshKeyPath?: string }> = [];
    const logs: string[] = [];
    const result = pushDirtySystemConfigForSlug("acme", {
      openclawDir,
      now: () => new Date("2026-06-20T14:00:00.000Z"),
      log: (msg) => logs.push(msg),
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: vi.fn((cwd: string, argsArgv: string[], sshKeyPath?: string) => {
        const args = argsArgv.join(" ");
        calls.push({ cwd, args, sshKeyPath });
        if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") return " M openclaw.json";
        return "ok";
      }),
    });

    expect(result).toEqual({ committed: true, pushed: true });
    expect(calls.map((call) => call.args)).toEqual([
      "status --porcelain -- openclaw.json .octogee.json .gitignore",
      "add openclaw.json .octogee.json .gitignore",
      expect.stringContaining("Octogee-Config-Source: auto-watch"),
      "push origin main",
      "rev-parse HEAD",
    ]);
    expect(logs.join("\n")).toMatch(/auto-watch pushed/);
  });

  it("preStop sync skips a clean system_config checkout", () => {
    writeJson(path.join(repoDir, "openclaw.json"), { agents: { list: [] } });
    const git = vi.fn((cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") return "";
      return "unexpected";
    });

    const result = pushDirtySystemConfigForSlug("acme", {
      openclawDir,
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    });

    expect(result).toEqual({ committed: false, pushed: false });
    expect(git).toHaveBeenCalledTimes(1);
  });

  it("preStop sync treats git status failure as skipped, not clean", () => {
    writeJson(path.join(repoDir, "openclaw.json"), { agents: { list: [] } });
    const logs: string[] = [];

    const result = pushDirtySystemConfigForSlug("acme", {
      openclawDir,
      log: (msg) => logs.push(msg),
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: vi.fn(() => null),
    });

    expect(result).toEqual({ skipped: "status-failed", committed: false, pushed: false });
    expect(logs.join("\n")).toMatch(/status check failed/);
  });

  it("watcher sync retries a previously committed change even when the worktree is clean", () => {
    writeJson(path.join(repoDir, "openclaw.json"), { agents: { list: [] } });
    const git = vi.fn((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") return "";
      if (args === "push origin main") return "ok";
      return null;
    });

    const result = syncSystemConfigForSlug("acme", {
      openclawDir,
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    });

    expect(result).toMatchObject({ committed: false, pushed: true, pending: false });
    expect(git).toHaveBeenCalledWith(repoDir, ["push", "origin", "main"], "/tmp/key");
  });

  it("watcher sync marks a local commit pending when push fails", () => {
    writeJson(path.join(repoDir, "openclaw.json"), { agents: { list: [] } });
    const git = vi.fn((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") return " M openclaw.json";
      if (args === "push origin main") return null;
      return "ok";
    });

    const result = syncSystemConfigForSlug("acme", {
      openclawDir,
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    });

    expect(result).toMatchObject({ committed: true, pushed: false, pending: true });
  });

  it("reports the staged fingerprint so an edit racing the commit receives another pass", () => {
    const configPath = path.join(repoDir, "openclaw.json");
    writeJson(configPath, { version: 1 });
    const stagedFingerprint = systemConfigFingerprint(configPath);
    const git = vi.fn((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") return " M openclaw.json";
      if (args.startsWith("commit -m ")) {
        writeJson(configPath, { version: 2 });
      }
      return "ok";
    });

    const result = syncSystemConfigForSlug("acme", {
      openclawDir,
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    });

    expect(result.processedFingerprint).toBe(stagedFingerprint);
    expect(systemConfigFingerprint(configPath)).not.toBe(result.processedFingerprint);
  });

  it("backs off and retries a transient staging failure instead of spinning", () => {
    const configPath = path.join(repoDir, "openclaw.json");
    writeJson(configPath, { version: 1 });
    const git = vi.fn((_cwd: string, argv: string[]) =>
      argv.join(" ") === "status --porcelain -- openclaw.json .octogee.json .gitignore" ? " M openclaw.json" : null
    );

    const result = syncSystemConfigForSlug("acme", {
      openclawDir,
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    });

    expect(result).toMatchObject({
      skipped: "stage-failed",
      pending: true,
      processedFingerprint: systemConfigFingerprint(configPath),
    });
  });

  it("defers when another config-sync process owns the gateway lock", () => {
    const configPath = path.join(repoDir, "openclaw.json");
    writeJson(configPath, { version: 1 });
    fs.writeFileSync(path.join(openclawDir, "system_config.sync.lock"), `${process.pid}\n`);
    const git = vi.fn(() => "unexpected");

    const result = syncSystemConfigForSlug("acme", {
      openclawDir,
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    });

    expect(result).toMatchObject({
      skipped: "sync-locked",
      pending: true,
      processedFingerprint: systemConfigFingerprint(configPath),
    });
    expect(git).not.toHaveBeenCalled();
  });

  it("uses an already-held writer lock without racing itself", () => {
    const configPath = path.join(repoDir, "openclaw.json");
    writeJson(configPath, { version: 1 });
    fs.writeFileSync(path.join(openclawDir, "system_config.sync.lock"), `${process.pid}\n`);
    const git = vi.fn((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") return " M openclaw.json";
      if (args === "rev-parse HEAD") return "a".repeat(40);
      return "ok";
    });

    const result = syncSystemConfigForSlug("acme", {
      openclawDir,
      lockHeld: true,
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    });

    expect(result).toMatchObject({ pushed: true, acceptedCommit: "a".repeat(40) });
    expect(fs.existsSync(path.join(openclawDir, "system_config.sync.lock"))).toBe(true);
  });

  it("adopts the pinned remote commit under the config writer lock before checkpointing", () => {
    const configPath = path.join(repoDir, "openclaw.json");
    writeJson(configPath, { version: 1 });
    fs.writeFileSync(path.join(repoDir, ".octogee.json"), '{"schemaVersion":1}\n');
    fs.writeFileSync(path.join(repoDir, ".gitignore"), "*.bak\n*.tmp\n");
    const sourceCommit = "a".repeat(40);
    const targetCommit = "b".repeat(40);
    const lockPath = path.join(openclawDir, "system_config.sync.lock");
    const convergeRemoteCommit = vi.fn(() => {
      expect(fs.existsSync(lockPath)).toBe(true);
      return { outcome: "adopted" as const, adoptedCommit: sourceCommit };
    });
    const git = vi.fn((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") return "";
      if (args === "push origin main") return "";
      if (args === "rev-parse HEAD") return targetCommit;
      return null;
    });

    const result = syncSystemConfigForSlug("acme", {
      openclawDir,
      expectedRemoteCommit: sourceCommit,
      convergeRemoteCommit,
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    });

    expect(convergeRemoteCommit).toHaveBeenCalledWith(expect.objectContaining({
      slug: "acme",
      expectedCommit: sourceCommit,
      repoDir,
      configPath,
    }));
    expect(result).toMatchObject({ pushed: true, acceptedCommit: targetCommit });
    expect(fs.existsSync(lockPath)).toBe(false);
  });

  it("passes HTTP-authenticated gitExec and exact binary blob reader into remote convergence", () => {
    const configPath = path.join(repoDir, "openclaw.json");
    writeJson(configPath, { version: 1 });
    fs.writeFileSync(path.join(repoDir, ".octogee.json"), '{"schemaVersion":1}\n');
    fs.writeFileSync(path.join(repoDir, ".gitignore"), "*.bak\n*.tmp\n");
    const sourceCommit = "a".repeat(40);
    const targetCommit = "b".repeat(40);
    const token = {
      username: "ws-acme",
      token: "converge-http-tok",
      authorizationHeader: "Basic d3MtYWNtZTpjb252ZXJnZS1odHRwLXRvaw==",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: Date.now() + 300_000,
      scopes: ["write:repository"] as readonly string[],
    };
    const brokerMutable = brokeredGitHost as unknown as Record<string, unknown>;
    const prevEnsureSync = brokerMutable.ensureHttpTokenSync;
    brokerMutable.ensureHttpTokenSync = vi.fn(() => token);
    const convergeRemoteCommit = vi.fn((options) => {
      expect(options.gitExec).toBeTypeOf("function");
      expect(options.readCommitBlob).toBe(readSystemConfigCommitBlob);
      options.gitExec?.(options.repoDir, ["fetch", "origin", "main"], options.keyPath);
      return { outcome: "adopted" as const, adoptedCommit: sourceCommit };
    });
    vi.mocked(gitExec).mockImplementation((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "fetch origin main") return "";
      if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") return "";
      if (args === "push origin main") return "";
      if (args === "rev-parse HEAD") return targetCommit;
      return null;
    });

    try {
      expect(syncSystemConfigForSlug("acme", {
        openclawDir,
        expectedRemoteCommit: sourceCommit,
        convergeRemoteCommit,
        log: () => {},
        setRepoSshCommand: vi.fn(),
        userSshKeyPath: () => "/tmp/key",
      })).toMatchObject({ pushed: true, acceptedCommit: targetCommit });
      expect(gitExec).toHaveBeenCalledWith(repoDir, ["fetch", "origin", "main"], "/tmp/key", undefined, token);
    } finally {
      brokerMutable.ensureHttpTokenSync = prevEnsureSync;
    }
  });

  it("checkpointDurableSystemConfigForSlug with expectedRemoteCommit and no custom gitExec attaches Wave 2 HTTP token on fetch and preserves raw blob adoption", () => {
    const remote = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-converge-remote-"));
    const localCheckout = systemConfigDir(openclawDir);
    fs.rmSync(localCheckout, { recursive: true, force: true });
    const env = withUserClaim({
      OPENCLAW_DIR: openclawDir,
      GATEWAY_CLASS: "isolated",
      GATEWAY_ID: "builder-acme",
      API_PUBLIC_URL: "https://api.example.test",
    }, "acme");
    const runRealGit = (cwd: string, args: string[]) =>
      execFileSync("git", args, { cwd, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }).trim();

    const token = {
      username: "ws-acme",
      token: "serving-converge-tok",
      authorizationHeader: "Basic d3MtYWNtZTpzZXJ2aW5nLWNvbnZlcmdlLXRvaw==",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: Date.now() + 300_000,
      scopes: ["write:repository"] as readonly string[],
    };
    const brokerMutable = brokeredGitHost as unknown as Record<string, unknown>;
    const prevEnsureSync = brokerMutable.ensureHttpTokenSync;
    brokerMutable.ensureHttpTokenSync = vi.fn(() => token);

    try {
      runRealGit(remote, ["init", "--bare", "--initial-branch=main"]);
      runRealGit(openclawDir, ["clone", remote, "system_config"]);
      runRealGit(localCheckout, ["config", "user.name", "Octo (acme)"]);
      runRealGit(localCheckout, ["config", "user.email", "acme@octogee.com"]);
      const seedConfig: Record<string, unknown> = { agents: { list: [] } };
      reconcilePlatformInvariants(seedConfig, env);
      writeJson(path.join(localCheckout, "openclaw.json"), seedConfig);
      fs.writeFileSync(path.join(localCheckout, ".octogee.json"), `${JSON.stringify({ schemaVersion: CURRENT_SYSTEM_CONFIG_SCHEMA_VERSION })}\n`);
      fs.writeFileSync(path.join(localCheckout, ".gitignore"), "*.bak\n*.tmp\n");
      runRealGit(localCheckout, ["add", "openclaw.json", ".octogee.json", ".gitignore"]);
      runRealGit(localCheckout, ["commit", "-m", "initial"]);
      runRealGit(localCheckout, ["push", "-u", "origin", "main"]);

      // Simulate source gateway pushing a newer commit to origin/main that the target checkout does not yet have.
      const sourceClone = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-converge-source-"));
      try {
        runRealGit(sourceClone, ["clone", remote, "repo"]);
        const sourceRepo = path.join(sourceClone, "repo");
        runRealGit(sourceRepo, ["config", "user.name", "Octo (acme)"]);
        runRealGit(sourceRepo, ["config", "user.email", "acme@octogee.com"]);
        const updatedConfig: Record<string, unknown> = { agents: { list: [] }, customFlag: "from-source" };
        reconcilePlatformInvariants(updatedConfig, env);
        writeJson(path.join(sourceRepo, "openclaw.json"), updatedConfig);
        runRealGit(sourceRepo, ["add", "openclaw.json"]);
        runRealGit(sourceRepo, ["commit", "-m", "source-final"]);
        runRealGit(sourceRepo, ["push", "origin", "main"]);
        const expectedCommit = runRealGit(sourceRepo, ["rev-parse", "HEAD"]);

        const fetchTokens: unknown[] = [];
        vi.mocked(gitExec).mockImplementation((cwd, args, _keyPath, _ghToken, giteaToken) => {
          if (args[0] === "fetch") fetchTokens.push(giteaToken);
          try {
            return runRealGit(cwd, args);
          } catch {
            return null;
          }
        });

        const result = checkpointDurableSystemConfigForSlug("acme", {
          openclawDir,
          expectedRemoteCommit: expectedCommit,
          env,
          setRepoSshCommand: vi.fn(),
          log: () => {},
        });

        expect(result.pushed).toBe(true);
        expect(result.acceptedCommit).toBe(expectedCommit);
        expect(fetchTokens).toEqual([token]);
        expect(JSON.parse(fs.readFileSync(path.join(localCheckout, "openclaw.json"), "utf8"))).toMatchObject({
          customFlag: "from-source",
        });
      } finally {
        fs.rmSync(sourceClone, { recursive: true, force: true });
      }
    } finally {
      brokerMutable.ensureHttpTokenSync = prevEnsureSync;
      fs.rmSync(remote, { recursive: true, force: true });
    }
  });

  it("refreshes expired HTTP tokens on failed fetch/ls-remote (including standby read-only tokens) and push without retrying read-only pushes", () => {
    const configPath = path.join(repoDir, "openclaw.json");
    writeJson(configPath, { version: 1 });
    fs.writeFileSync(path.join(repoDir, ".octogee.json"), '{"schemaVersion":1}\n');
    fs.writeFileSync(path.join(repoDir, ".gitignore"), "*.bak\n*.tmp\n");
    const expectedCommit = "a".repeat(40);
    const staleReadOnly = {
      username: "ws-acme",
      token: "stale-ro-tok",
      authorizationHeader: "Basic d3MtYWNtZTpzdGFsZS1yby10b2s=",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: Date.now() + 300_000,
      scopes: ["read:repository"] as readonly string[],
    };
    const freshReadOnly = {
      ...staleReadOnly,
      token: "fresh-ro-tok",
      authorizationHeader: "Basic d3MtYWNtZTpmcmVzaC1yby10b2s=",
    };
    const staleWrite = {
      ...staleReadOnly,
      token: "stale-rw-tok",
      authorizationHeader: "Basic d3MtYWNtZTpzdGFsZS1ydy10b2s=",
      scopes: ["write:repository"] as readonly string[],
    };
    const freshWrite = {
      ...staleWrite,
      token: "fresh-rw-tok",
      authorizationHeader: "Basic d3MtYWNtZTpmcmVzaC1ydy10b2s=",
    };

    const brokerMutable = brokeredGitHost as unknown as Record<string, unknown>;
    const prevEnsureSync = brokerMutable.ensureHttpTokenSync;
    try {
      // 1. Standby read-only token expires on fetch -> refreshes with forceRefresh: true, requireWrite: false and succeeds.
      const ensureSyncFetch = vi.fn((_slug: string, opts?: { forceRefresh?: boolean; requireWrite?: boolean }) =>
        opts?.forceRefresh ? freshReadOnly : staleReadOnly,
      );
      brokerMutable.ensureHttpTokenSync = ensureSyncFetch;
      const fetchTokens: unknown[] = [];
      vi.mocked(gitExec).mockImplementation((_cwd, args, _keyPath, _gh, tok) => {
        if (args[0] === "fetch") {
          fetchTokens.push(tok?.token);
          return tok?.token === freshReadOnly.token ? "" : null;
        }
        if (args.join(" ") === "rev-parse FETCH_HEAD") return expectedCommit;
        if (args.join(" ") === "rev-parse HEAD") return expectedCommit;
        if (args[0] === "status") return "";
        if (args[0] === "push") return null;
        if (args[0] === "pull") return null;
        return "";
      });

      const readOnlyResult = syncSystemConfigForSlug("acme", {
        openclawDir,
        expectedRemoteCommit: expectedCommit,
        log: () => {},
        setRepoSshCommand: vi.fn(),
      });
      expect(fetchTokens).toEqual(["stale-ro-tok", "fresh-ro-tok"]);
      expect(ensureSyncFetch).toHaveBeenCalledWith("acme", { forceRefresh: true, requireWrite: false });
      // Read-only token must NOT trigger a forceRefresh retry on push.
      expect(ensureSyncFetch).not.toHaveBeenCalledWith("acme", { forceRefresh: true, requireWrite: true });
      expect(readOnlyResult.pushed).toBe(false);

      // 2. Write token expires on push -> refreshes with forceRefresh: true, requireWrite: true and succeeds.
      const ensureSyncPush = vi.fn((_slug: string, opts?: { forceRefresh?: boolean; requireWrite?: boolean }) =>
        opts?.forceRefresh ? freshWrite : staleWrite,
      );
      brokerMutable.ensureHttpTokenSync = ensureSyncPush;
      const pushTokens: unknown[] = [];
      vi.mocked(gitExec).mockImplementation((_cwd, args, _keyPath, _gh, tok) => {
        if (args[0] === "status") return "";
        if (args[0] === "push") {
          pushTokens.push(tok?.token);
          return tok?.token === freshWrite.token ? "" : null;
        }
        if (args.join(" ") === "rev-parse HEAD") return expectedCommit;
        return "";
      });

      const writeResult = syncSystemConfigForSlug("acme", {
        openclawDir,
        log: () => {},
        setRepoSshCommand: vi.fn(),
      });
      expect(writeResult.pushed).toBe(true);
      expect(pushTokens).toEqual(["stale-rw-tok", "fresh-rw-tok"]);
      expect(ensureSyncPush).toHaveBeenCalledWith("acme", { forceRefresh: true, requireWrite: true });
    } finally {
      brokerMutable.ensureHttpTokenSync = prevEnsureSync;
    }
  });

  it("passes HTTP-authenticated gitExec and binary blob reader into restore head recovery", async () => {
    fs.writeFileSync(templatePath, '{"agents":{"list":[]}}\n');
    const token = {
      username: "ws-acme",
      token: "recovery-rw-tok",
      authorizationHeader: "Basic d3MtYWNtZTpyZWNvdmVyeS1ydy10b2s=",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: Date.now() + 300_000,
      scopes: ["write:repository"] as readonly string[],
    };
    const brokerMutable = brokeredGitHost as unknown as Record<string, unknown>;
    const prevEnsureSync = brokerMutable.ensureHttpTokenSync;
    brokerMutable.ensureHttpTokenSync = vi.fn(() => token);
    const recover = vi.fn((options) => {
      expect(options.gitExec).toBeTypeOf("function");
      expect(options.keyPath).toBe("");
      expect(options.readCommitBlob).toBe(readSystemConfigCommitBlob);
      options.gitExec?.(options.repoDir, ["push", "origin", "main"], options.keyPath);
      writeJson(options.configPath, { agents: { list: [] } });
      fs.writeFileSync(path.join(options.repoDir, ".octogee.json"), `${JSON.stringify({ schemaVersion: CURRENT_SYSTEM_CONFIG_SCHEMA_VERSION })}\n`);
      fs.writeFileSync(path.join(options.repoDir, ".gitignore"), "*.bak\n*.tmp\n");
      return { outcome: "accepted" as const, acceptedCommit: "a".repeat(40) };
    });

    try {
      const restored = await restoreSystemConfigForSlug("acme", {
        openclawDir,
        templatePath,
        env: {},
        log: () => {},
        recover,
      });
      expect(restored.restored).toBe(true);
      expect(recover).toHaveBeenCalledOnce();
      expect(gitExec).toHaveBeenCalledWith(repoDir, ["push", "origin", "main"], "", undefined, token);
    } finally {
      brokerMutable.ensureHttpTokenSync = prevEnsureSync;
    }
  });

  it("fails the checkpoint without pushing when pinned remote adoption is unavailable", () => {
    writeJson(path.join(repoDir, "openclaw.json"), { version: 1 });
    const git = vi.fn();

    expect(syncSystemConfigForSlug("acme", {
      openclawDir,
      expectedRemoteCommit: "a".repeat(40),
      convergeRemoteCommit: () => ({
        outcome: "unavailable",
        errorCode: "remote-commit-mismatch",
      }),
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    })).toMatchObject({
      committed: false,
      pushed: false,
      pending: true,
      errorCode: "remote-commit-mismatch",
    });
    expect(git).not.toHaveBeenCalled();
  });

  it("attributes a target normalization commit to the exact source checkpoint", () => {
    writeJson(path.join(repoDir, "openclaw.json"), { version: 1 });
    fs.writeFileSync(path.join(repoDir, ".octogee.json"), '{"schemaVersion":1}\n');
    fs.writeFileSync(path.join(repoDir, ".gitignore"), "*.bak\n*.tmp\n");
    const sourceCommit = "a".repeat(40);
    const targetCommit = "b".repeat(40);
    const commands: string[] = [];
    const git = vi.fn((_cwd: string, argsArgv: string[]) => {
      const command = argsArgv.join(" ");
      commands.push(command);
      if (command === "status --porcelain -- openclaw.json .octogee.json .gitignore") {
        return " M openclaw.json";
      }
      if (command === "rev-parse HEAD") return targetCommit;
      return "";
    });

    expect(syncSystemConfigForSlug("acme", {
      openclawDir,
      expectedRemoteCommit: sourceCommit,
      source: "migration-checkpoint",
      convergeRemoteCommit: () => ({
        outcome: "adopted",
        adoptedCommit: sourceCommit,
      }),
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    })).toMatchObject({ pushed: true, acceptedCommit: targetCommit });
    const commit = commands.find((command) => command.startsWith("commit "));
    expect(commit).toContain("Octogee-Config-Source: migration-checkpoint");
    expect(commit).toContain(`Octogee-Migration-Source: ${sourceCommit}`);
  });

  it("syncs through a leftover roll-era freeze marker — the freeze plane is retired", () => {
    const configPath = path.join(repoDir, "openclaw.json");
    writeJson(configPath, { version: 1 });
    fs.writeFileSync(path.join(openclawDir, "system_config.freeze.json"), JSON.stringify({
      migrationId: "migration-1",
      slug: "acme",
      directoryMode: 0o700,
      configMode: 0o600,
    }));
    const git = vi.fn((_cwd: string, argv: string[]) =>
      argv.join(" ") === "status --porcelain -- openclaw.json .octogee.json .gitignore" ? "" : "ok"
    );

    const result = syncSystemConfigForSlug("acme", {
      openclawDir,
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    });

    expect(result).toMatchObject({ pushed: true, pending: false });
    expect(git).toHaveBeenCalled();
  });

  it("reclaims a stale incomplete config-sync lock after a crashed writer", () => {
    writeJson(path.join(repoDir, "openclaw.json"), { version: 1 });
    const lockPath = path.join(openclawDir, "system_config.sync.lock");
    fs.writeFileSync(lockPath, "");
    fs.utimesSync(lockPath, new Date(0), new Date(0));
    const git = vi.fn((_cwd: string, argv: string[]) =>
      argv.join(" ") === "status --porcelain -- openclaw.json .octogee.json .gitignore" ? "" : "ok"
    );

    const result = syncSystemConfigForSlug("acme", {
      openclawDir,
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    });

    expect(result).toMatchObject({ pushed: true, pending: false });
    expect(fs.existsSync(lockPath)).toBe(false);
  });

  it("rejects and restores a config that fails validation before staging", () => {
    fs.writeFileSync(path.join(repoDir, "openclaw.json"), "{ invalid", "utf-8");
    const git = vi.fn((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") return " M openclaw.json";
      if (args === "show HEAD:openclaw.json") return "{\"accepted\":true}\n";
      return "unexpected";
    });

    const result = syncSystemConfigForSlug("acme", {
      openclawDir,
      now: () => new Date("2026-07-14T17:00:00.000Z"),
      validateConfig: () => {
        throw new Error("config invalid");
      },
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
      readCommitBlob: () => Buffer.from("{\"accepted\":true}\n"),
    });

    expect(result).toMatchObject({
      committed: false,
      pushed: false,
      rejected: true,
      errorCode: "validation-failed",
    });
    expect(fs.readFileSync(path.join(repoDir, "openclaw.json"), "utf-8")).toBe(
      "{\"accepted\":true}\n",
    );
    const rejected = path.join(
      openclawDir,
      "rejected_config",
      "openclaw.2026-07-14T17-00-00-000Z.json",
    );
    expect(fs.readFileSync(rejected, "utf-8")).toBe("{ invalid");
    expect(fs.statSync(rejected).mode & 0o777).toBe(0o600);
    expect(git).not.toHaveBeenCalledWith(repoDir, ["add", "openclaw.json", ".octogee.json", ".gitignore"], "/tmp/key");
  });

  it("restores rejected config from Git bytes without newline-only follow-up churn", () => {
    fs.rmSync(path.join(repoDir, ".git"), { recursive: true, force: true });
    execFileSync("git", ["init", "-q", repoDir]);
    execFileSync("git", ["-C", repoDir, "config", "user.name", "Octogee Test"]);
    execFileSync("git", ["-C", repoDir, "config", "user.email", "test@octogee.invalid"]);
    const configPath = path.join(repoDir, "openclaw.json");
    const acceptedBytes = Buffer.from("{\"accepted\":true}\n");
    fs.writeFileSync(configPath, acceptedBytes);
    fs.writeFileSync(path.join(repoDir, ".octogee.json"), '{"schemaVersion":1}\n');
    fs.writeFileSync(path.join(repoDir, ".gitignore"), "*.bak\n*.tmp\n");
    execFileSync("git", ["-C", repoDir, "add", "openclaw.json", ".octogee.json", ".gitignore"]);
    execFileSync("git", ["-C", repoDir, "commit", "-q", "-m", "accepted"]);
    const head = execFileSync("git", ["-C", repoDir, "rev-parse", "HEAD"], {
      encoding: "utf8",
    }).trim();
    const tree = execFileSync("git", ["-C", repoDir, "rev-parse", "HEAD^{tree}"], {
      encoding: "utf8",
    }).trim();
    fs.writeFileSync(configPath, "{ invalid");
    const git = vi.fn((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") {
        return execFileSync("git", ["-C", repoDir, "status", "--porcelain", "--", "openclaw.json"], {
          encoding: "utf8",
        }).trim();
      }
      if (args === "rev-parse HEAD") return head;
      if (args === "rev-parse HEAD^{tree}" || args === "write-tree") return tree;
      if (args === "ls-remote origin refs/heads/main") return `${head}\trefs/heads/main`;
      if (args === "push origin main") return "ok";
      return null;
    });

    const rejected = syncSystemConfigForSlug("acme", {
      openclawDir,
      now: () => new Date("2026-07-14T17:00:00.000Z"),
      validateConfig: () => {
        throw new Error("config invalid");
      },
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
      readCommitBlob: readSystemConfigCommitBlob,
    });

    expect(rejected).toMatchObject({ rejected: true, errorCode: "validation-failed" });
    expect(fs.readFileSync(configPath)).toEqual(acceptedBytes);
    expect(auditSystemConfigForSlug("acme", {
      openclawDir,
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    })).toMatchObject({ state: "clean", needsSync: false, worktreeDirty: false });
    const followUp = syncSystemConfigForSlug("acme", {
      openclawDir,
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    });
    expect(followUp).toMatchObject({ committed: false, pushed: true });
    expect(git.mock.calls.map(([, argv]) => argv.join(" ")).filter((args) =>
      args.startsWith("add ") || args.startsWith("commit ")
    )).toEqual([]);
  });

  it("preserves a newer edit when validation rejects the preceding candidate", () => {
    const configPath = path.join(repoDir, "openclaw.json");
    const candidate = '{"candidate":"invalid"}\n';
    const newer = '{"candidate":"newer-valid"}\n';
    fs.writeFileSync(configPath, candidate, "utf-8");
    const candidateFingerprint = systemConfigFingerprint(configPath);
    const git = vi.fn((_cwd: string, argsArgv: string[]) => {
      const args = argsArgv.join(" ");
      if (args === "status --porcelain -- openclaw.json .octogee.json .gitignore") return " M openclaw.json";
      if (args === "show HEAD:openclaw.json") return '{"accepted":true}\n';
      return "unexpected";
    });

    const result = syncSystemConfigForSlug("acme", {
      openclawDir,
      now: () => new Date("2026-07-14T18:00:00.000Z"),
      validateConfig: () => {
        fs.writeFileSync(configPath, newer, "utf-8");
        throw new Error("candidate invalid");
      },
      log: () => {},
      setRepoSshCommand: vi.fn(),
      userSshKeyPath: () => "/tmp/key",
      gitExec: git,
    });

    expect(result).toMatchObject({
      committed: false,
      pushed: false,
      rejected: true,
      pending: true,
      errorCode: "validation-failed",
      processedFingerprint: candidateFingerprint,
    });
    expect(fs.readFileSync(configPath, "utf-8")).toBe(newer);
    const rejected = path.join(
      openclawDir,
      "rejected_config",
      "openclaw.2026-07-14T18-00-00-000Z.json",
    );
    expect(fs.readFileSync(rejected, "utf-8")).toBe(candidate);
    expect(git).not.toHaveBeenCalledWith(repoDir, ["show", "HEAD:openclaw.json"], "/tmp/key");
  });
});


describe("Isolated prelaunch config", () => {
  const unchangedPolicy = async () => {};

  it.each([false, true])("boots only the gateway-local agent and preserves accepted config (already detached=%s)", async detached => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "isolated-prelaunch-config-"));
    const repo = path.join(root, "system_config");
    fs.mkdirSync(repo);
    const env = withUserClaim({ OPENCLAW_DIR: root, GATEWAY_CLASS: "isolated", API_PUBLIC_URL: "https://api.example.test" }, "alice");
    const config = { agents: { entries: { "octogee-alice-coach": { workspace: path.join(root, "customers/alice"), model: "custom/model" } } },
      channels: {
        mattermost: { enabled: true, baseUrl: "${MM_URL}", accounts: { "alice-coach": {} } },
        slack: { enabled: true, accounts: { primary: {} } },
      },
      bindings: [{ agentId: "octogee-alice-coach" }], cron: { enabled: true },
      meta: { lastTouchedVersion: "2026.11.1", migrations: { modelPolicyAllowlist: true } } };
    writeJson(path.join(repo, "openclaw.json"), config);
    execFileSync("git", ["init", "-b", "main"], { cwd: repo });
    execFileSync("git", ["add", "openclaw.json"], { cwd: repo });
    execFileSync("git", ["-c", "user.name=Synthetic Test", "-c", "user.email=test@example.invalid", "commit", "-m", "fixture"], { cwd: repo });
    if (detached) writeJson(path.join(repo, "openclaw.json"), { ...config, agents: { entries: {} }, bindings: [] });
    const nativeWrite = vi.fn(async (args: string[], options: { env: NodeJS.ProcessEnv }) => {
      expect(args.slice(0, 2)).toEqual(["config", "patch"]);
      expect(args).toContain("--allow-size-drop");
      expect(options.env.OPENCLAW_CONFIG_PATH).toBe(path.join(repo, "openclaw.json"));
      expect(options.env.OPENCLAW_STATE_DIR).toBe(root);
      const patchFile = args[args.indexOf("--file") + 1];
      const fd = fs.openSync(patchFile, "r");
      let patch;
      try {
        expect(fs.fstatSync(fd).mode & 0o777).toBe(0o600);
        patch = JSON.parse(fs.readFileSync(fd, "utf8"));
      } finally { fs.closeSync(fd); }
      expect(patch).not.toHaveProperty("meta");
      expect(args).not.toContain("meta");
      if (nativeWrite.mock.calls.length === 1) expect(patch.agents.entries["octogee-alice-coach"]).toBeNull();
      for (const id of Object.keys(patch.agents.entries)) if (patch.agents.entries[id] === null) delete patch.agents.entries[id];
      writeJson(path.join(repo, "openclaw.json"), { ...patch, meta: config.meta });
      return { code: 0, stdout: "" };
    });
    try {
      const before = fs.readFileSync(path.join(repo, "openclaw.json"), "utf8");
      await expect(prepareIsolatedPrelaunchConfig(root, "alice", env, async () => ({ code: 1, stdout: "" }), unchangedPolicy)).rejects.toThrow("Native isolated prelaunch config write failed");
      await expect(prepareIsolatedPrelaunchConfig(root, "alice", env, async () => ({ code: 1, stdout: "", stderr: "Gateway holder namespace is unknown; password=example-secret" }), unchangedPolicy))
        .rejects.toThrow("Gateway holder namespace is unknown; password=[redacted]");
      expect(fs.readFileSync(path.join(repo, "openclaw.json"), "utf8")).toBe(before);
      await prepareIsolatedPrelaunchConfig(root, "alice", env, nativeWrite, unchangedPolicy);
      const live = JSON.parse(fs.readFileSync(path.join(repo, "openclaw.json"), "utf8"));
      expect(Object.keys(live.agents.entries)).toEqual(["octogee-unmatched-route"]);
      expect(live.channels.mattermost.enabled).toBe(true);
      expect(live.channels.mattermost.accounts["alice-coach"].enabled).toBe(false);
      expect(live.channels.slack.enabled).toBe(false);
      expect(live.channels.slack.accounts.primary.enabled).toBe(false);
      expect(live.bindings).toEqual([]);
      expect(live.cron.enabled).toBe(false);
      expect(live.database).toMatchObject({ engine: "postgres", postgres: { connection: { source: "env", provider: "default", id: "OPENCLAW_AGENT_STORE_DSN" } } });
      const head = execFileSync("git", ["rev-parse", "HEAD"], { cwd: repo, encoding: "utf8" }).trim();
      const sync = vi.fn();
      await disableSystemConfigWatch(root, "alice");
      expect(checkpointDurableSystemConfigForSlug("alice", { openclawDir: root, gitExec: () => `${head}\trefs/heads/main` }, sync)).toMatchObject({ acceptedCommit: head, committed: false });
      expect(sync).not.toHaveBeenCalled();
      const accepted = readAcceptedUserConfig(root, env);
      expect(accepted.agents).toMatchObject({ entries: config.agents.entries });
      expect(accepted.cron).toEqual({ enabled: true });
      expect(accepted.channels).toMatchObject({ mattermost: { enabled: true } });
      await prepareIsolatedPrelaunchConfig(root, "alice", env, nativeWrite, unchangedPolicy);
      expect(readAcceptedUserConfig(root, env).agents).toMatchObject({ entries: config.agents.entries });
      expect(nativeWrite).toHaveBeenCalledTimes(2);
      writeJson(path.join(repo, "openclaw.json"), { ...config, database: { engine: "sqlite" } });
      execFileSync("git", ["add", "openclaw.json"], { cwd: repo });
      execFileSync("git", ["-c", "user.name=Synthetic Test", "-c", "user.email=test@example.invalid", "commit", "-m", "retained sqlite"], { cwd: repo });
      await expect(prepareIsolatedPrelaunchConfig(root, "alice", env, nativeWrite, unchangedPolicy)).rejects.toThrow("Retained SQLite-configured Gateway stores cannot start");
      expect(nativeWrite).toHaveBeenCalledTimes(2);
      expect(fs.readdirSync(root).filter(name => name.startsWith(".prelaunch-config-"))).toEqual([]);
    } finally { fs.rmSync(root, { recursive: true, force: true }); }
  });

  it.each(["omarchy", "x11"])("keeps the computer browser on a %s VM gateway whose accepted config predates it", async desktop => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "isolated-prelaunch-browser-"));
    const repo = path.join(root, "system_config");
    fs.mkdirSync(repo);
    const env = withUserClaim({ OPENCLAW_DIR: root, GATEWAY_CLASS: "isolated", GATEWAY_RUNTIME_KIND: "gce-vm",
      GATEWAY_COMPUTER_DESKTOP: desktop, API_PUBLIC_URL: "https://api.example.test" }, "alice");
    writeJson(path.join(repo, "openclaw.json"), {
      agents: { entries: { "octogee-alice-coach": { workspace: path.join(root, "customers/alice") } } },
      browser: { enabled: false },
      plugins: { allow: ["mattermost", "anthropic"], entries: { browser: { enabled: false } } },
      tools: { profile: "coding" },
    });
    execFileSync("git", ["init", "-b", "main"], { cwd: repo });
    execFileSync("git", ["add", "openclaw.json"], { cwd: repo });
    execFileSync("git", ["-c", "user.name=Synthetic Test", "-c", "user.email=test@example.invalid", "commit", "-m", "fixture"], { cwd: repo });
    type PrelaunchPatch = { browser: object; plugins: { allow: string[]; entries: Record<string, unknown> };
      desktop: { host: object }; tools: { profile: string } };
    let patch = {} as PrelaunchPatch;
    const nativeWrite = vi.fn(async (args: string[]) => {
      patch = JSON.parse(fs.readFileSync(args[args.indexOf("--file") + 1], "utf8")) as PrelaunchPatch;
      return { code: 0, stdout: "" };
    });
    try {
      await prepareIsolatedPrelaunchConfig(root, "alice", env, nativeWrite, unchangedPolicy);
      expect(patch.browser).toMatchObject({ enabled: true, defaultProfile: "computer", attachOnly: true });
      expect(patch.plugins.allow).toEqual(expect.arrayContaining(["browser", "cua-computer", "file-transfer"]));
      expect(patch.plugins.entries.browser).toEqual({ enabled: true });
      expect(patch.desktop.host).toMatchObject({ enabled: true, port: 5901 });
      expect(patch.tools.profile).toBe("full");
    } finally { fs.rmSync(root, { recursive: true, force: true }); }
  });

  it("projects current Builder config while preserving the accepted config commit", async () => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "isolated-prelaunch-policy-"));
    const repo = path.join(root, "system_config");
    fs.mkdirSync(repo);
    const env = withUserClaim({ OPENCLAW_DIR: root, GATEWAY_CLASS: "builder", GATEWAY_RUNTIME_KIND: "gce-vm",
      GATEWAY_COMPUTER_DESKTOP: "omarchy", API_PUBLIC_URL: "https://api.example.test" }, "alice");
    const accepted = {
      agents: {
        defaults: { compaction: { mode: "safeguard", keepRecentTokens: 4096 } },
        entries: { "octogee-alice-coach": { workspace: path.join(root, "customers/alice") } },
      },
      plugins: { allow: ["mattermost", "anthropic"], entries: { "octogee-voice-tools": { config: {} } } },
    };
    const anchor = { storeId: "d5599efc-319e-455b-8e54-27e941fd29dc", schema: "octogee_retained" };
    const agentIds = ["octogee-alice-coach", "octogee-alice-proj-car-coach", "octogee-bob-coach"];
    const stores = agentIds.map(id => path.join(root, "agents", id, "agent", "openclaw-agent.sqlite"));
    for (const file of stores) await publishAnchor(file, anchor);
    const legacy = path.join(root, "agents", "octogee-alice-proj-legacy-coach", "agent", "openclaw-agent.sqlite");
    fs.mkdirSync(path.dirname(legacy), { recursive: true });
    const legacyDatabase = new DatabaseSync(legacy);
    legacyDatabase.exec("CREATE TABLE conversations (id INTEGER)");
    legacyDatabase.close();
    const retainedBytes = stores.slice(0, 2).map(file => fs.readFileSync(file));
    writeJson(path.join(repo, "openclaw.json"), accepted);
    execFileSync("git", ["init", "-b", "main"], { cwd: repo });
    execFileSync("git", ["add", "openclaw.json"], { cwd: repo });
    execFileSync("git", ["-c", "user.name=Synthetic Test", "-c", "user.email=test@example.invalid", "commit", "-m", "fixture"], { cwd: repo });
    const policy = vi.fn(async (configPath: string, policyEnv: NodeJS.ProcessEnv) => {
      expect(configPath).not.toBe(path.join(repo, "openclaw.json"));
      expect(policyEnv).toMatchObject({ GATEWAY_CLASS: "isolated", OPENCLAW_DIR: root });
      const config = JSON.parse(fs.readFileSync(configPath, "utf8"));
      expect(config.plugins.entries.browser).toEqual({ enabled: true });
      config.plugins.allow.push("octogee-voice-tools", "talk-voice");
      config.plugins.entries["octogee-voice-tools"].enabled = true;
      fs.writeFileSync(configPath, JSON.stringify(config));
    });
    let patch = {} as { agents: { defaults: { compaction: object } }; plugins: { allow: string[]; entries: Record<string, { enabled?: boolean }> } };
    const nativeWrite = vi.fn(async (args: string[]) => {
      patch = JSON.parse(fs.readFileSync(args[args.indexOf("--file") + 1], "utf8")) as typeof patch;
      return { code: 0, stdout: "" };
    });
    const checkedDescriptor = path.join(root, "proc", "123", "fd", "7");
    fs.mkdirSync(path.dirname(checkedDescriptor), { recursive: true });
    fs.symlinkSync(fs.realpathSync(stores[0]), checkedDescriptor);
    const assertNotHeld = heldFiles.assertNotHeld;
    const checkHeld = vi.spyOn(heldFiles, "assertNotHeld")
      .mockImplementation((match, _procRoot, options) => assertNotHeld(match, path.join(root, "proc"), options));
    try {
      await expect(prepareIsolatedPrelaunchConfig(root, "alice", env, nativeWrite, policy)).rejects.toThrow("still held open");
      expect(stores.every(file => fs.existsSync(file))).toBe(true);
      fs.unlinkSync(checkedDescriptor);
      await prepareIsolatedPrelaunchConfig(root, "alice", env, nativeWrite, policy);
      expect(policy).toHaveBeenCalledTimes(2);
      const backupRoot = path.join(root, ".octogee-prelaunch-anchors");
      const [backup] = fs.readdirSync(backupRoot);
      for (const [index, file] of stores.slice(0, 2).entries()) {
        expect(fs.existsSync(file)).toBe(false);
        expect(fs.readFileSync(path.join(backupRoot, backup, `${agentIds[index]}.sqlite`))).toEqual(retainedBytes[index]);
      }
      expect(fs.existsSync(stores[2])).toBe(true);
      expect(fs.existsSync(legacy)).toBe(true);
      expect(patch.agents.defaults.compaction).toEqual({ keepRecentTokens: 4096 });
      expect(patch.plugins.allow).toEqual(expect.arrayContaining(["octogee-voice-tools", "talk-voice", "browser"]));
      expect(patch.plugins.entries["octogee-voice-tools"].enabled).toBe(true);
      expect(JSON.parse(fs.readFileSync(path.join(repo, "openclaw.json"), "utf8"))).toEqual({
        ...accepted, agents: { ...accepted.agents, defaults: { compaction: { keepRecentTokens: 4096 } } },
      });
      expect(JSON.parse(execFileSync("git", ["show", "HEAD:openclaw.json"], { cwd: repo, encoding: "utf8" }))).toEqual(accepted);
      expect(fs.readdirSync(root).filter(name => name.startsWith(".prelaunch-"))).toEqual([]);
    } finally {
      checkHeld.mockRestore();
      fs.rmSync(root, { recursive: true, force: true });
    }
  });

  describe("when the gateway class policy fails", () => {
    const longTail = "x".repeat(3000);
    it.each([
      { scenario: "exits non-zero", script: `process.stderr.write("policy refused; password=example-secret ${longTail}"); process.exit(1);`,
        timeoutMs: 10_000, message: /^Gateway class policy failed for the isolated prelaunch config: policy refused; password=\[redacted\] x+$/ },
      { scenario: "times out", script: "setTimeout(() => {}, 60_000);",
        timeoutMs: 200, message: /^Gateway class policy failed for the isolated prelaunch config$/ },
      { scenario: "leaves unreadable JSON", script: `require("node:fs").writeFileSync(process.env.OPENCLAW_CONFIG_PATH, "{not json");`,
        timeoutMs: 10_000, message: /^Gateway class policy left an unreadable isolated prelaunch config$/ },
    ])("stops the prelaunch when the policy $scenario", async ({ script, timeoutMs, message }) => {
      const root = fs.mkdtempSync(path.join(os.tmpdir(), "isolated-prelaunch-policy-failure-"));
      const scripts = fs.mkdtempSync(path.join(os.tmpdir(), "isolated-prelaunch-policy-script-"));
      const repo = path.join(root, "system_config");
      fs.mkdirSync(repo);
      const policyPath = path.join(scripts, "policy.cjs");
      fs.writeFileSync(policyPath, script);
      const env = withUserClaim({ OPENCLAW_DIR: root, GATEWAY_CLASS: "isolated", GATEWAY_CLASS_POLICY_PATH: policyPath,
        API_PUBLIC_URL: "https://api.example.test" }, "alice");
      writeJson(path.join(repo, "openclaw.json"), { agents: { entries: {} } });
      execFileSync("git", ["init", "-b", "main"], { cwd: repo });
      execFileSync("git", ["add", "openclaw.json"], { cwd: repo });
      execFileSync("git", ["-c", "user.name=Synthetic Test", "-c", "user.email=test@example.invalid", "commit", "-m", "fixture"], { cwd: repo });
      const nativeWrite = vi.fn(async () => ({ code: 0, stdout: "" }));
      try {
        const failure = prepareIsolatedPrelaunchConfig(root, "alice", env, nativeWrite,
          (configPath, policyEnv) => runGatewayClassPolicy(configPath, policyEnv, timeoutMs));
        await expect(failure).rejects.toThrow(message);
        const error = await failure.catch((caught: Error) => caught);
        expect(error.message.length).toBeLessThanOrEqual("Gateway class policy failed for the isolated prelaunch config: ".length + 2000);
        expect(error.message).not.toContain("example-secret");
        expect(nativeWrite).not.toHaveBeenCalled();
        expect(fs.readdirSync(root).filter(name => name.startsWith(".prelaunch-"))).toEqual([]);
      } finally {
        fs.rmSync(root, { recursive: true, force: true });
        fs.rmSync(scripts, { recursive: true, force: true });
      }
    });
  });
});

describe("projected system_config checkpoint", () => {
  it.each(["held-seed", "legacy-no-metadata", "same-metadata-retry", "wrong-revision", "unexpected-file", "effects-enabled", "symlinked-seed"] as const)(
    "retains only an authorized checkout while preserving the live %s", async (scenario) => {
      const root = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-config-projection-retain-"));
      const remote = path.join(root, "source");
      const openclawDir = path.join(root, "target");
      const checkout = systemConfigDir(openclawDir);
      const runtimeFile = systemConfigPath(openclawDir);
      const backup = path.join(checkout, "openclaw.json.bak.1");
      const desired = { agents: { defaults: { thinkingDefault: "high" } } };
      const baseline = { cron: { enabled: scenario === "effects-enabled" },
        agents: { entries: { "octogee-unmatched-route": {}, "octogee-alice-coach": {} } } };
      const git = (cwd: string, argv: string[]) => execFileSync("git", argv, {
        cwd, stdio: ["ignore", "pipe", "pipe"], encoding: "utf8",
      }).trim();
      try {
        fs.mkdirSync(remote);
        git(remote, ["init", "--initial-branch=main"]);
        writeJson(path.join(remote, "openclaw.json"), desired);
        if (scenario !== "legacy-no-metadata") {
          fs.writeFileSync(path.join(remote, ".gitignore"), "*.bak*\nopenclaw.json.last-good\n");
          writeJson(path.join(remote, ".octogee.json"), { schemaVersion: CURRENT_SYSTEM_CONFIG_SCHEMA_VERSION });
        }
        git(remote, ["add", "."]);
        git(remote, ["-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-m", "source"]);
        const revision = git(remote, ["rev-parse", "HEAD"]);
        writeJson(runtimeFile, baseline);
        writeJson(backup, baseline);
        await disableSystemConfigWatch(openclawDir, "alice", { runtimeProjection: true });
        const original = fs.readFileSync(runtimeFile);
        if (scenario === "same-metadata-retry") fs.copyFileSync(path.join(remote, ".gitignore"), path.join(checkout, ".gitignore"));
        if (scenario === "unexpected-file") fs.writeFileSync(path.join(checkout, "private-untracked"), "known only to the target");
        if (scenario === "symlinked-seed") {
          fs.unlinkSync(runtimeFile);
          fs.symlinkSync(backup, runtimeFile);
        }
        vi.mocked(gitExec).mockImplementation((cwd, argv) => {
          if (argv[0] === "clone") return git(cwd, ["clone", remote, argv[2]!]);
          if (argv[0] === "ls-remote") return git(cwd, ["ls-remote", remote, "refs/heads/main"]);
          return git(cwd, argv);
        });
        const read = (commit: string) => readDurableConfigForProjection("alice", commit, openclawDir, {
          retainCheckout: true, heldRebuild: true,
        });
        if (["held-seed", "legacy-no-metadata", "same-metadata-retry"].includes(scenario)) {
          expect(read(revision)).toEqual(desired);
          expect(git(checkout, ["rev-parse", "HEAD"])).toBe(revision);
          expect(git(checkout, ["show", "HEAD:openclaw.json"])).toEqual(expect.stringContaining("high"));
          if (scenario === "legacy-no-metadata") {
            expect(fs.existsSync(path.join(checkout, ".octogee.json"))).toBe(false);
          } else {
            expect(fs.readFileSync(path.join(checkout, ".octogee.json"))).toEqual(fs.readFileSync(path.join(remote, ".octogee.json")));
          }
          expect(read(revision)).toEqual(desired);
          fs.writeFileSync(path.join(checkout, ".gitignore"), "unproven local edit");
          expect(() => read(revision)).toThrow("durable metadata");
        } else {
          expect(() => read(scenario === "wrong-revision" ? "c".repeat(40) : revision)).toThrow();
          expect(fs.existsSync(path.join(checkout, ".git"))).toBe(false);
        }
        expect(fs.readFileSync(runtimeFile)).toEqual(original);
        expect(fs.readFileSync(backup)).toEqual(original);
      } finally {
        vi.mocked(gitExec).mockReset().mockReturnValue("ok");
        fs.rmSync(root, { recursive: true, force: true });
      }
    },
  );

  it("publishes only supported edits and deletions, rejecting invalid writes and stale revisions", () => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-config-projection-checkpoint-"));
    const remote = path.join(root, "remote.git");
    const openclawDir = path.join(root, "runtime");
    const checkout = systemConfigDir(openclawDir);
    const configPath = systemConfigPath(openclawDir);
    const agent = "octogee-alice-coach";
    const desired = {
      agents: { defaults: { thinkingDefault: "high" }, entries: { [agent]: { name: "Original", persona: "Delete me" } } },
    };
    const baseline = {
      agents: { entries: { [agent]: { name: "Original", persona: "Delete me" } } },
    };
    const git = (cwd: string, argv: string[]) => execFileSync("git", argv, {
      cwd, stdio: ["ignore", "pipe", "pipe"], encoding: "utf8",
    }).trim();
    const safeGit = (cwd: string, argv: string[]) => {
      try { return git(cwd, argv); } catch { return null; }
    };
    try {
      git(root, ["init", "--bare", "--initial-branch=main", remote]);
      fs.mkdirSync(openclawDir);
      git(root, ["clone", remote, checkout]);
      git(checkout, ["config", "user.name", "Fixture"]);
      git(checkout, ["config", "user.email", "fixture@example.com"]);
      writeJson(configPath, desired);
      const trackedCompanion = "owner-metadata.md";
      const companionContents = "Already tracked in the accepted revision";
      fs.writeFileSync(path.join(checkout, trackedCompanion), companionContents);
      git(checkout, ["add", "openclaw.json", trackedCompanion]);
      git(checkout, ["commit", "-m", "seed"]);
      git(checkout, ["push", "origin", "main"]);
      const revision = git(checkout, ["rev-parse", "HEAD"]);
      fs.rmSync(path.join(checkout, trackedCompanion));
      expect(git(checkout, ["status", "--porcelain"])).toBe(`D ${trackedCompanion}`);
      const env = withUserClaim({ OPENCLAW_DIR: openclawDir, GATEWAY_CLASS: "isolated", GATEWAY_ID: "builder-test", API_PUBLIC_URL: "https://api.example.test" }, "alice");
      reconcilePlatformInvariants(baseline, env);
      assertPlatformInvariants(baseline, env);
      writeJson(configPath, baseline);
      recordDurableConfigProjection(openclawDir, "alice", revision, [agent], { config: baseline });
      expect(syncSystemConfigForSlug("alice", { openclawDir, gitExec: safeGit })).toMatchObject({
        committed: false, acceptedCommit: revision,
      });

      const edited = structuredClone(baseline);
      edited.agents.entries[agent] = { name: "Edited" } as typeof edited.agents.entries[typeof agent];
      writeJson(configPath, edited);
      const validateConfig = vi.fn(() => { throw Error("native rejected"); });
      const options = { openclawDir, env, gitExec: safeGit, validateConfig, log: () => {} };
      expect(syncSystemConfigForSlug("alice", options)).toMatchObject({ rejected: true, pushed: false });
      expect(git(remote, ["rev-parse", "main"])).toBe(revision);

      validateConfig.mockImplementation(() => {});
      expect(syncSystemConfigForSlug("alice", { ...options, expectedRemoteCommit: "d".repeat(40) }))
        .toMatchObject({ pushed: false, errorCode: "projected-revision-mismatch" });
      const checkpoint = syncSystemConfigForSlug("alice", { ...options, expectedRemoteCommit: revision });
      expect(checkpoint.errorCode).toBeUndefined();
      expect(checkpoint).toMatchObject({ committed: true, pushed: true });
      expect(git(remote, ["rev-parse", "main"])).toBe(checkpoint.acceptedCommit);
      expect(JSON.parse(git(remote, ["show", "main:openclaw.json"]))).toEqual({
        agents: { defaults: { thinkingDefault: "high" }, entries: { [agent]: { name: "Edited" } } },
      });
      expect(git(remote, ["show", `main:${trackedCompanion}`])).toBe(companionContents);
      expect(JSON.parse(fs.readFileSync(configPath, "utf8"))).toEqual(edited);
    } finally {
      fs.rmSync(root, { recursive: true, force: true });
    }
  });
});
