import { strict as assert } from "node:assert";
import { randomUUID } from "node:crypto";
import { test } from "node:test";
import { mattermost } from "./mattermost.mjs";

const validChannel = "a".repeat(26);
const validUserA = "b".repeat(26);
const validUserB = "c".repeat(26);

const baseEnv = {
  MATTERMOST_URL: "https://chat.example.com/",
  MATTERMOST_BOT_TOKEN: randomUUID(),
  MATTERMOST_CHANNEL_ID: validChannel,
  MATTERMOST_USER_IDS: `${validUserA}, ${validUserB}`,
};

test("mattermost builds allowlisted oncall thread config and keeps bot token as SecretRef", () => {
  const { channels, plugins } = mattermost(baseEnv);
  assert.equal(plugins.entries.mattermost.enabled, true);
  assert.equal(channels.mattermost.baseUrl, "https://chat.example.com");
  assert.deepEqual(channels.mattermost.botToken, {
    source: "env",
    provider: "default",
    id: "MATTERMOST_BOT_TOKEN",
  });
  assert.equal(channels.mattermost.dmPolicy, "disabled");
  assert.equal(channels.mattermost.groupPolicy, "allowlist");
  assert.equal(channels.mattermost.chatmode, "oncall");
  assert.equal(channels.mattermost.replyToMode, "all");
  assert.deepEqual(channels.mattermost.groupAllowFrom, [validUserA, validUserB]);
  assert.equal(channels.mattermost.network, undefined);
  assert(!JSON.stringify(channels).includes(baseEnv.MATTERMOST_BOT_TOKEN));
});

test("mattermost requires https unless MATTERMOST_ALLOW_PRIVATE_NETWORK=1 is explicitly set", () => {
  const localUrl = ["http", "://127.0.0.1:8065"].join("");
  assert.throws(
    () => mattermost({ ...baseEnv, MATTERMOST_URL: localUrl }),
    /must use https/,
  );

  const localCfg = mattermost({
    ...baseEnv,
    MATTERMOST_URL: localUrl,
    MATTERMOST_ALLOW_PRIVATE_NETWORK: "1",
  });
  assert.equal(localCfg.channels.mattermost.baseUrl, localUrl);
  assert.equal(localCfg.channels.mattermost.network.dangerouslyAllowPrivateNetwork, true);
});

test("mattermost rejects invalid channel or user IDs", () => {
  assert.throws(
    () => mattermost({ ...baseEnv, MATTERMOST_CHANNEL_ID: "short" }),
    /26-character Mattermost channel ID/,
  );
  assert.throws(
    () => mattermost({ ...baseEnv, MATTERMOST_USER_IDS: "not-valid" }),
    /26-character Mattermost user IDs/,
  );
});
