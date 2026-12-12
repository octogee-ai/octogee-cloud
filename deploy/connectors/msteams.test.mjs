import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { msteams } from "./msteams.mjs";

const people = [randomUUID(), randomUUID()];
const env = {
  MSTEAMS_APP_ID: randomUUID(),
  MSTEAMS_APP_PASSWORD: randomUUID(),
  MSTEAMS_TENANT_ID: randomUUID(),
  MSTEAMS_TEAM_ID: "19:Team_A-1@thread.tacv2",
  MSTEAMS_CHANNEL_ID: "19:ChannelB@thread.tacv2",
  MSTEAMS_USER_IDS: [...people, people[1].toUpperCase()].join(", "),
};

test("keeps the client secret out of the config and uses the Gateway callback", () => {
  const config = msteams(env);
  const teams = config.channels.msteams;
  assert.equal(config.plugins.entries.msteams.enabled, true);
  assert.equal(teams.enabled, true);
  assert.equal(teams.appId, env.MSTEAMS_APP_ID);
  assert.equal(teams.tenantId, env.MSTEAMS_TENANT_ID);
  assert.deepEqual(teams.appPassword, { source: "env", provider: "default", id: "MSTEAMS_APP_PASSWORD" });
  assert.equal(JSON.stringify(config).includes(env.MSTEAMS_APP_PASSWORD), false);
  assert.equal(teams.webhook.path, "/api/messages");
  assert.equal(teams.legacyWebhook, false);
});

test("only the selected people can trigger the bot in the configured channel", () => {
  const teams = msteams(env).channels.msteams;
  assert.equal(teams.dmPolicy, "disabled");
  assert.equal(teams.groupPolicy, "allowlist");
  assert.deepEqual(teams.groupAllowFrom, people);
  assert.deepEqual(teams.teams, { [env.MSTEAMS_TEAM_ID]: { channels: { [env.MSTEAMS_CHANNEL_ID]: {} } } });
  assert.equal(teams.contextVisibility, "allowlist");
  assert.equal(teams.historyLimit, 0);
  assert.equal(teams.requireMention, true);
  assert.equal(teams.requireMentionInBotThreads, true);
  assert.equal(teams.replyStyle, "thread");
  assert.equal(teams.groupWelcomeCard, false);
  assert.equal(teams.configWrites, false);
});

test("requires each setting and never echoes input values in validation errors", () => {
  assert.throws(() => msteams({ ...env, MSTEAMS_APP_PASSWORD: env.MSTEAMS_APP_PASSWORD + "\n" }),
    error => error.message.includes("MSTEAMS_APP_PASSWORD") && !error.message.includes(env.MSTEAMS_APP_PASSWORD));
  for (const key of Object.keys(env)) {
    for (const value of [undefined, "  "]) {
      assert.throws(() => msteams({ ...env, [key]: value }), error =>
        error.message.includes(key) && !error.message.includes(env.MSTEAMS_APP_PASSWORD));
    }
  }
});

test("rejects team names, group IDs, encoded links, message IDs and broad sender grants", () => {
  for (const key of ["MSTEAMS_TEAM_ID", "MSTEAMS_CHANNEL_ID"]) {
    for (const value of ["*", "General", randomUUID(), "19%3Ateam%40thread.tacv2", "19:x@thread.tacv2;messageid=1"]) {
      assert.throws(() => msteams({ ...env, [key]: value }), /conversation ID/);
    }
  }
  for (const value of ["*", "lin@example.org", people[0] + ",", env.MSTEAMS_CHANNEL_ID, people[0] + ", *"]) {
    assert.throws(() => msteams({ ...env, MSTEAMS_USER_IDS: value }), /MSTEAMS_USER_IDS/);
  }
  for (const key of ["MSTEAMS_APP_ID", "MSTEAMS_TENANT_ID"]) {
    assert.throws(() => msteams({ ...env, [key]: "common" }), /GUID/);
  }
});

test("allows legacy Teams conversation IDs without losing their case", () => {
  const id = "19:TeamB@thread.skype";
  const teams = msteams({ ...env, MSTEAMS_TEAM_ID: id }).channels.msteams;
  assert.deepEqual(Object.keys(teams.teams), [id]);
});

test("app manifest requests only team conversations and no extra permissions", () => {
  const manifest = JSON.parse(readFileSync(new URL("./teams-manifest.json", import.meta.url), "utf8"));
  assert.equal(manifest.bots.length, 1);
  assert.deepEqual(manifest.bots[0].scopes, ["team"]);
  assert.equal(manifest.bots[0].supportsFiles, false);
  assert.equal(manifest.authorization, undefined);
  assert.equal(manifest.permissions, undefined);
});
