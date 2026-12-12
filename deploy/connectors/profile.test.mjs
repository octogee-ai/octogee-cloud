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
  GITHUB_TOKEN: randomUUID(),
};

for (const target of ["slack", "teams"]) {
  const { config, secrets } = profile(target, env);
  test(target + " has no Git credentials, shell or other chat plugin", () => {
    assert.deepEqual(config.tools.allow, ["read", "write", "edit"]);
    assert.equal(config.tools.fs.workspaceOnly, true);
    assert.equal(config.gateway.controlUi.enabled, false);
    assert.deepEqual(Object.keys(config.channels), [target === "teams" ? "msteams" : "slack"]);
    assert.deepEqual(secrets, ["OPENAI_API_KEY", "OPENCLAW_GATEWAY_TOKEN",
      ...target === "teams" ? ["MSTEAMS_APP_PASSWORD"] : ["SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"]]);
    for (const name of [...secrets, "GITHUB_TOKEN"]) assert(!JSON.stringify(config).includes(env[name]));
    assert.throws(() => profile(target, { ...env, OPENAI_API_KEY: "" }), /OPENAI_API_KEY/);
    assert.throws(() => profile(target, { ...env, OCTOGEE_MODEL: "other/model" }), /model/);
  });

  test(target + " validates against installed OpenClaw without network", {
    skip: process.env.TEST_CONNECTOR_IMAGE !== "1",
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
