function tokenRef(env, name, prefix) {
  const token = env[name];
  if (
    typeof token !== "string" || !token.startsWith(prefix) ||
    token.length === prefix.length || /\s/.test(token)
  ) {
    throw new Error(`Set ${name} to a ${prefix} token. See docs/slack.md.`);
  }
  return { source: "env", provider: "default", id: name };
}

/** One workspace installation, one private channel, one conversation per thread. */
export function slack(env) {
  const botToken = tokenRef(env, "SLACK_BOT_TOKEN", "xoxb-");
  const appToken = tokenRef(env, "SLACK_APP_TOKEN", "xapp-");
  const channel = env.SLACK_CHANNEL_ID?.trim();
  if (!channel || !/^[CG][A-Z0-9]{8,}$/.test(channel)) {
    throw new Error("Set SLACK_CHANNEL_ID to one Slack channel ID starting with C or G.");
  }
  const users = (env.SLACK_USER_IDS ?? "").split(",").map((id) => id.trim());
  // An omitted or empty users policy would admit everyone in the channel.
  if (!users.every((id) => /^[UW][A-Z0-9]{8,}$/.test(id))) {
    throw new Error("Set SLACK_USER_IDS to comma-separated Slack member IDs starting with U or W.");
  }
  return {
    plugins: { entries: { slack: { enabled: true } } },
    channels: {
      slack: {
        enabled: true,
        mode: "socket",
        // The plugin schema requires this default even when using Socket Mode.
        webhookPath: "/slack/events",
        postAs: "bot",
        userTokenReadOnly: true,
        configWrites: false,
        botToken,
        appToken,
        dmPolicy: "disabled",
        dm: { enabled: false, groupEnabled: false },
        groupPolicy: "allowlist",
        allowBots: false,
        joinIntro: false,
        requireMention: true,
        requireMentionInBotThreads: true,
        implicitMentions: { replyToBot: false, threadParticipation: false, quotedBot: false },
        channels: { [channel]: { enabled: true, users: [...new Set(users)] } },
        replyToMode: "all",
        contextVisibility: "allowlist",
        thread: { historyScope: "thread", inheritParent: false, initialHistoryLimit: 0 },
        // Only the normal reply path needs chat:write. No message tool or reactions.
        actions: { messages: false, reactions: false, pins: false },
        streaming: { mode: "off" },
        ackReaction: "",
        typingReaction: "",
      },
    },
  };
}
