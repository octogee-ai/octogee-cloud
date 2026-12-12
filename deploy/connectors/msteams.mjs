const entraId = /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/i;
const conversationId = /^19:[a-zA-Z0-9_.+/=-]+@thread\.(?:tacv2|skype)$/;

function required(env, key) {
  const value = env[key];
  if (typeof value !== "string" || !value.trim()) {
    throw new Error(key + " is required for Microsoft Teams");
  }
  return value.trim();
}

function objectId(key, value) {
  if (!entraId.test(value)) {
    throw new Error(key + " must contain Microsoft Entra GUIDs");
  }
  return value.toLowerCase();
}

function routeId(env, key) {
  const value = required(env, key);
  if (!conversationId.test(value)) {
    throw new Error(key + " must be a decoded Teams conversation ID such as 19:abc@thread.tacv2");
  }
  return value;
}

export function msteams(env) {
  const appId = objectId("MSTEAMS_APP_ID", required(env, "MSTEAMS_APP_ID"));
  const tenantId = objectId("MSTEAMS_TENANT_ID", required(env, "MSTEAMS_TENANT_ID"));
  required(env, "MSTEAMS_APP_PASSWORD");
  if (/\s/.test(env.MSTEAMS_APP_PASSWORD)) {
    throw new Error("MSTEAMS_APP_PASSWORD must be a client secret value without whitespace");
  }
  const team = routeId(env, "MSTEAMS_TEAM_ID");
  const channel = routeId(env, "MSTEAMS_CHANNEL_ID");
  const senders = required(env, "MSTEAMS_USER_IDS").split(",")
    .map(id => objectId("MSTEAMS_USER_IDS", id.trim()));

  return {
    channels: {
      msteams: {
        enabled: true,
        appId,
        tenantId,
        appPassword: { source: "env", provider: "default", id: "MSTEAMS_APP_PASSWORD" },
        webhook: { path: "/api/messages" },
        legacyWebhook: false,
        configWrites: false,
        dmPolicy: "disabled",
        groupPolicy: "allowlist",
        groupAllowFrom: [...new Set(senders)],
        contextVisibility: "allowlist",
        historyLimit: 0,
        requireMention: true,
        requireMentionInBotThreads: true,
        replyStyle: "thread",
        groupWelcomeCard: false,
        teams: { [team]: { channels: { [channel]: {} } } },
      },
    },
    plugins: { entries: { msteams: { enabled: true } } },
  };
}
