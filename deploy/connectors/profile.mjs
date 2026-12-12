import { slack } from "./slack.mjs";
import { msteams } from "./msteams.mjs";

export function profile(target, env) {
  if (target !== "slack" && target !== "teams") throw new Error("Choose slack or teams");
  const plugin = target === "teams" ? "msteams" : "slack";
  const { channels, plugins } = target === "teams" ? msteams(env) : slack(env);
  if (!env.OPENAI_API_KEY?.trim()) throw new Error("Set OPENAI_API_KEY");
  const model = env.OCTOGEE_MODEL || "openai/gpt-5-mini";
  if (!/^openai\/[a-zA-Z0-9._-]+$/.test(model)) throw new Error("Use an openai/<model> ID");
  const secrets = target === "teams" ? ["MSTEAMS_APP_PASSWORD"] : ["SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"];
  return {
    secrets: ["OPENAI_API_KEY", "OPENCLAW_GATEWAY_TOKEN", ...secrets],
    config: {
      channels,
      plugins: {
        ...plugins,
        load: { paths: ["/opt/octogee/node_modules/@openclaw/" + plugin] },
        allow: [plugin, "openai"],
        slots: { memory: "none" },
      },
      secrets: { providers: { default: { source: "env" } } },
      gateway: {
        mode: "local", bind: target === "teams" ? "lan" : "loopback", port: 18789,
        controlUi: { enabled: false },
        auth: { mode: "token", token: { source: "env", provider: "default", id: "OPENCLAW_GATEWAY_TOKEN" } },
      },
      agents: {
        defaults: {
          model: { primary: model }, workspace: "/work", skipBootstrap: true, maxConcurrent: 1,
        },
      },
      tools: {
        allow: ["read", "write", "edit"], fs: { workspaceOnly: true }, elevated: { enabled: false },
      },
      commands: { native: false, nativeSkills: false, text: false, restart: false },
      discovery: { mdns: { mode: "off" } },
    },
  };
}
