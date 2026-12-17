import { strict as assert } from "node:assert";
import { randomUUID } from "node:crypto";
import { mkdtempSync, mkdirSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { bindProject, containerOptions, docker } from "./start.mjs";
import { profile } from "./profile.mjs";

const env = {
  OPENAI_API_KEY: randomUUID(), OPENCLAW_GATEWAY_TOKEN: randomUUID(),
  SLACK_CHANNEL_ID: "C123456789", SLACK_USER_IDS: "U123456789",
  SLACK_BOT_TOKEN: "xoxb-" + randomUUID(), SLACK_APP_TOKEN: "xapp-" + randomUUID(),
  MSTEAMS_APP_ID: randomUUID(), MSTEAMS_TENANT_ID: randomUUID(),
  MSTEAMS_APP_PASSWORD: randomUUID(), MSTEAMS_USER_IDS: randomUUID(),
  MSTEAMS_TEAM_ID: "19:Example@thread.tacv2", MSTEAMS_CHANNEL_ID: "19:Pilot@thread.tacv2",
  MATTERMOST_URL: "https://chat.example.com",
  MATTERMOST_BOT_TOKEN: randomUUID(),
  MATTERMOST_CHANNEL_ID: "a".repeat(26),
  MATTERMOST_USER_IDS: "b".repeat(26),
  GITHUB_TOKEN: randomUUID(),
};

const TARGET_CHANNEL = { slack: "slack", teams: "msteams", mattermost: "mattermost" };
const TARGET_SECRETS = {
  slack: ["SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"],
  teams: ["MSTEAMS_APP_PASSWORD"],
  mattermost: ["MATTERMOST_BOT_TOKEN"],
};

for (const target of ["slack", "teams", "mattermost"]) {
  const { config, secrets } = profile(target, env);
  test(target + " has no Git credentials, shell or other chat plugin", () => {
    assert.deepEqual(config.tools.allow, ["read", "write", "edit"]);
    assert.equal(config.tools.fs.workspaceOnly, true);
    assert.equal(config.gateway.controlUi.enabled, false);
    assert.deepEqual(Object.keys(config.channels), [TARGET_CHANNEL[target]]);
    assert.deepEqual(secrets, ["OPENAI_API_KEY", "OPENCLAW_GATEWAY_TOKEN", ...TARGET_SECRETS[target]]);
    for (const name of [...secrets, "GITHUB_TOKEN"]) assert(!JSON.stringify(config).includes(env[name]));
    assert.throws(() => profile(target, { ...env, OPENAI_API_KEY: "" }), /OPENAI_API_KEY/);
    assert.throws(() => profile(target, { ...env, OCTOGEE_MODEL: "other/model" }), /model/);
  });

  test(target + " unlocks exec strictly inside OpenShell when OCTOGEE_SANDBOX_BACKEND=openshell", () => {
    const { config: fenced } = profile(target, {
      ...env,
      OCTOGEE_SANDBOX_BACKEND: "openshell",
      OCTOGEE_OPENSHELL_POLICY_PATH: "/etc/octogee/openshell-policy.yaml",
      OCTOGEE_OPENSHELL_WORKSPACE: "workshop",
      OCTOGEE_OPENSHELL_PROVIDERS: "staging-api",
    });
    assert.deepEqual(fenced.tools.allow, ["read", "write", "edit", "exec"]);
    assert.equal(fenced.tools.elevated.enabled, false);
    assert.equal(fenced.agents.defaults.sandbox.backend, "openshell");
    assert.equal(fenced.agents.defaults.sandbox.mode, "all");
    assert.equal(fenced.plugins.entries.openshell.enabled, true);
    assert.equal(fenced.plugins.entries.openshell.config.mode, "mirror");
    assert.equal(fenced.plugins.entries.openshell.config.autoProviders, false);
    assert.deepEqual(fenced.plugins.entries.openshell.config.providers, ["staging-api"]);
    assert(fenced.plugins.allow.includes("openshell"));
  });

  test(target + " validates against installed OpenClaw without network", {
    skip: process.env.TEST_CONNECTOR_IMAGE !== "1" || target === "mattermost",
  }, t => {
    const dir = mkdtempSync(join(tmpdir(), "octogee-check-"));
    t.after(() => rmSync(dir, { recursive: true, force: true }));
    const file = join(dir, "config.json"), state = join(dir, "state"), repo = join(dir, "workspace");
    mkdirSync(state);
    mkdirSync(repo);
    writeFileSync(file, JSON.stringify(config), { mode: 0o600 });
    const args = ["run", "--rm", "--network=none", ...containerOptions(file, state, repo, secrets),
      "octogee-connectors:local", "config", "validate"];
    docker(args, { stdio: "inherit", env: { ...process.env, ...env }, timeout: 90_000 });
  });
}

test("the first binding wins and reading an existing binding never follows a link", t => {
  const dir = mkdtempSync(join(tmpdir(), "octogee-binding-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const lock = join(dir, "project.json"), link = join(dir, "other");
  bindProject(lock, "one");
  assert.throws(() => bindProject(lock, "two"), /Different project/);
  bindProject(lock, "one");
  symlinkSync(lock, link);
  assert.throws(() => bindProject(link, "one"), { code: "ELOOP" });
});
