import { mattermost } from "./mattermost.mjs";
import { msteams } from "./msteams.mjs";
import { openshellSandboxConfig } from "./openshell.mjs";
import { slack } from "./slack.mjs";

const CHANNEL_TARGETS = {
  slack: { plugin: "slack", secrets: ["SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"], build: slack },
  teams: { plugin: "msteams", secrets: ["MSTEAMS_APP_PASSWORD"], build: msteams },
  mattermost: { plugin: "mattermost", secrets: ["MATTERMOST_BOT_TOKEN"], build: mattermost },
};

export function profile(target, env) {
  const spec = CHANNEL_TARGETS[target];
  if (!spec) throw new Error("Choose slack, teams, or mattermost");
  const { channels, plugins } = spec.build(env);
  if (!env.OPENAI_API_KEY?.trim()) throw new Error("Set OPENAI_API_KEY");
  const model = env.OCTOGEE_MODEL || "openai/gpt-5-mini";
  if (!/^openai\/[a-zA-Z0-9._-]+$/.test(model)) throw new Error("Use an openai/<model> ID");

  const useOpenShell = env.OCTOGEE_SANDBOX_BACKEND === "openshell";
  if (env.OCTOGEE_SANDBOX_BACKEND && !useOpenShell) {
    throw new Error(`Unsupported OCTOGEE_SANDBOX_BACKEND "${env.OCTOGEE_SANDBOX_BACKEND}".`);
  }
  const openshell = useOpenShell ? openshellSandboxConfig(env) : null;
  const pluginPaths = ["/opt/octogee/node_modules/@openclaw/" + spec.plugin];
  const pluginAllow = [spec.plugin, "openai"];
  const pluginEntries = { ...plugins.entries };
  if (openshell) {
    pluginPaths.push("/opt/octogee/node_modules/@openclaw/openshell-sandbox");
    pluginAllow.push("openshell");
    pluginEntries.openshell = openshell.pluginEntry;
  }

  return {
    secrets: ["OPENAI_API_KEY", "OPENCLAW_GATEWAY_TOKEN", ...spec.secrets],
    config: {
      channels,
      plugins: {
        ...plugins,
        entries: pluginEntries,
        load: { paths: pluginPaths },
        allow: pluginAllow,
        slots: { memory: "none" },
      },
      secrets: { providers: { default: { source: "env" } } },
      gateway: {
        mode: "local",
        bind: target === "teams" ? "lan" : "loopback",
        port: 18789,
        controlUi: { enabled: false },
        auth: { mode: "token", token: { source: "env", provider: "default", id: "OPENCLAW_GATEWAY_TOKEN" } },
      },
      agents: {
        defaults: {
          model: { primary: model },
          workspace: "/work",
          skipBootstrap: true,
          maxConcurrent: 1,
          ...(openshell ? { sandbox: openshell.sandbox } : {}),
        },
      },
      tools: {
        allow: useOpenShell ? ["read", "write", "edit", "exec"] : ["read", "write", "edit"],
        fs: { workspaceOnly: true },
        elevated: { enabled: false },
      },
      commands: { native: false, nativeSkills: false, text: false, restart: false },
      discovery: { mdns: { mode: "off" } },
    },
  };
}
