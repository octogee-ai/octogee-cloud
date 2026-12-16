const MATTERMOST_ID = /^[a-z0-9]{26}$/;

function required(env, key) {
  const value = env[key];
  if (typeof value !== "string" || !value.trim()) {
    throw new Error(`${key} is required for Mattermost.`);
  }
  return value.trim();
}

function parseBaseUrl(rawUrl, allowPrivate) {
  let parsed;
  try {
    parsed = new URL(rawUrl);
  } catch {
    throw new Error("MATTERMOST_URL must be a valid URL.");
  }
  if (parsed.protocol !== "https:" && !(allowPrivate && parsed.protocol === "http:")) {
    throw new Error(
      "MATTERMOST_URL must use https (set MATTERMOST_ALLOW_PRIVATE_NETWORK=1 only for local/private deployments).",
    );
  }
  let pathname = parsed.pathname;
  while (pathname.endsWith("/")) pathname = pathname.slice(0, -1);
  return parsed.origin + pathname;
}

/** One workspace installation, one Mattermost channel, thread-scoped multiplayer sessions. */
export function mattermost(env) {
  const allowPrivate = env.MATTERMOST_ALLOW_PRIVATE_NETWORK === "1";
  const baseUrl = parseBaseUrl(required(env, "MATTERMOST_URL"), allowPrivate);
  const token = required(env, "MATTERMOST_BOT_TOKEN");
  if (/\s/.test(token)) {
    throw new Error("MATTERMOST_BOT_TOKEN must not contain whitespace.");
  }
  const channel = required(env, "MATTERMOST_CHANNEL_ID");
  if (!MATTERMOST_ID.test(channel)) {
    throw new Error("MATTERMOST_CHANNEL_ID must be a 26-character Mattermost channel ID.");
  }
  const users = required(env, "MATTERMOST_USER_IDS")
    .split(",")
    .map(id => id.trim());
  if (!users.every(id => MATTERMOST_ID.test(id))) {
    throw new Error("MATTERMOST_USER_IDS must contain comma-separated 26-character Mattermost user IDs.");
  }

  return {
    plugins: { entries: { mattermost: { enabled: true } } },
    channels: {
      mattermost: {
        enabled: true,
        baseUrl,
        botToken: { source: "env", provider: "default", id: "MATTERMOST_BOT_TOKEN" },
        configWrites: false,
        dmPolicy: "disabled",
        groupPolicy: "allowlist",
        groupAllowFrom: [...new Set(users)],
        chatmode: "oncall",
        replyToMode: "all",
        requireMentionInBotThreads: true,
        implicitMentions: { threadParticipation: false },
        groups: { [channel]: { requireMention: true } },
        ...(allowPrivate ? { network: { dangerouslyAllowPrivateNetwork: true } } : {}),
      },
    },
  };
}
