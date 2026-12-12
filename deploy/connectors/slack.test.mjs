import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { slack } from "./slack.mjs";

const env = {
  SLACK_BOT_TOKEN: "xoxb-bot-fixture",
  SLACK_APP_TOKEN: "xapp-app-fixture",
  SLACK_CHANNEL_ID: "C0123456789",
  SLACK_USER_IDS: "U0123456789, W0987654321,U0123456789",
};

test("Socket Mode uses secret references and leaves tokens out of the generated file", () => {
  const config = slack(env);
  const account = config.channels.slack;
  assert.equal(config.plugins.entries.slack.enabled, true);
  assert.equal(account.enabled, true);
  assert.equal(account.mode, "socket");
  assert.equal(account.postAs, "bot");
  assert.equal(account.configWrites, false);
  for (const [field, id] of [["botToken", "SLACK_BOT_TOKEN"], ["appToken", "SLACK_APP_TOKEN"]]) {
    assert.deepEqual(account[field], { source: "env", provider: "default", id });
    assert.equal(JSON.stringify(config).includes(env[id]), false);
  }
});

test("only the named people and channel can address the bot", () => {
  for (const channel of [env.SLACK_CHANNEL_ID, "G0123456789"]) {
    const account = slack({ ...env, SLACK_CHANNEL_ID: channel }).channels.slack;
    assert.equal(account.dmPolicy, "disabled");
    assert.deepEqual(account.dm, { enabled: false, groupEnabled: false });
    assert.equal(account.groupPolicy, "allowlist");
    assert.deepEqual(account.channels, {
      [channel]: { enabled: true, users: ["U0123456789", "W0987654321"] },
    });
    assert.equal(account.allowBots, false);
    assert.equal(account.joinIntro, false);
    assert.equal(account.contextVisibility, "allowlist");
  }
});

test("replies stay in the original thread and follow-ups require a mention", () => {
  const account = slack(env).channels.slack;
  assert.equal(account.requireMention, true);
  assert.equal(account.requireMentionInBotThreads, true);
  assert.deepEqual(account.implicitMentions, {
    replyToBot: false, threadParticipation: false, quotedBot: false,
  });
  assert.equal(account.replyToMode, "all");
  assert.deepEqual(account.thread, { historyScope: "thread", inheritParent: false, initialHistoryLimit: 0 });
});

test("missing, mixed or malformed settings fail without echoing the supplied values", () => {
  const invalid = {
    SLACK_BOT_TOKEN: [env.SLACK_APP_TOKEN, "xoxb-", "xoxb-two words"],
    SLACK_APP_TOKEN: [env.SLACK_BOT_TOKEN, "xapp-", "xapp-extra\nline"],
    SLACK_CHANNEL_ID: ["*", "#octogee", "D0123456789", "C0123456789,C0123456790"],
    SLACK_USER_IDS: ["*", "U0123456789,*", "U0123456789,", "B0123456789", "@ada", "<@U0123456789>"],
  };
  for (const [key, values] of Object.entries(invalid)) {
    for (const value of [undefined, "", "  ", ...values]) {
      assert.throws(() => slack({ ...env, [key]: value }), (error) => {
        assert.ok(error.message.includes(key));
        assert.ok(!error.message.includes(env.SLACK_BOT_TOKEN));
        assert.ok(!error.message.includes(env.SLACK_APP_TOKEN));
        return true;
      });
    }
  }
});

test("the private pilot subscribes only to mentions and requests only bot scopes", () => {
  const manifest = JSON.parse(readFileSync(new URL("./slack-manifest.json", import.meta.url), "utf8"));
  assert.equal(manifest.settings.socket_mode_enabled, true);
  assert.equal(manifest.settings.org_deploy_enabled, false);
  assert.deepEqual(manifest.settings.event_subscriptions, { bot_events: ["app_mention"] });
  assert.deepEqual(manifest.oauth_config.scopes, { bot: ["app_mentions:read", "groups:read", "chat:write"] });
});
