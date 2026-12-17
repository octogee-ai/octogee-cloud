import { mattermost } from "./mattermost.mjs";
import { msteams } from "./msteams.mjs";
import { openshellSandboxConfig, openshellWorkerConfig } from "./openshell.mjs";
import { slack } from "./slack.mjs";

const CHANNEL_TARGETS = {
  slack: { plugin: "slack", secrets: ["SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"], build: slack },
  teams: { plugin: "msteams", secrets: ["MSTEAMS_APP_PASSWORD"], build: msteams },
  mattermost: { plugin: "mattermost", secrets: ["MATTERMOST_BOT_TOKEN"], build: mattermost },
};

function resolveOpenShellModes(env) {
  const useOpenShellSandbox = env.OCTOGEE_SANDBOX_BACKEND === "openshell";
  if (env.OCTOGEE_SANDBOX_BACKEND && !useOpenShellSandbox) {
    throw new Error(`Unsupported OCTOGEE_SANDBOX_BACKEND "${env.OCTOGEE_SANDBOX_BACKEND}".`);
  }
  const rawInference = (env.OCTOGEE_OPENSHELL_INFERENCE_MODE || "").trim();
  if (rawInference && rawInference !== "gateway" && rawInference !== "worker") {
    throw new Error(
      `Unsupported OCTOGEE_OPENSHELL_INFERENCE_MODE "${rawInference}". Use "gateway" or "worker".`,
    );
  }
  return {
    useOpenShellSandbox,
    useWorkerInference: rawInference === "worker",
  };
}

function resolveModelAndSecrets(spec, env, workerCfg) {
  if (workerCfg) {
    return {
      model: workerCfg.modelRef,
      secrets: ["OPENCLAW_GATEWAY_TOKEN", ...spec.secrets],
      modelPlugin: workerCfg.isBundledProvider
        ? workerCfg.pluginEntry.config.worker.model.provider
        : null,
    };
  }
  if (!env.OPENAI_API_KEY?.trim()) throw new Error("Set OPENAI_API_KEY");
  const model = env.OCTOGEE_MODEL || "openai/gpt-5-mini";
  if (!/^openai\/[a-zA-Z0-9._-]+$/.test(model)) throw new Error("Use an openai/<model> ID");
  return {
    model,
    secrets: ["OPENAI_API_KEY", "OPENCLAW_GATEWAY_TOKEN", ...spec.secrets],
    modelPlugin: "openai",
  };
}

function mergeOpenShellPluginEntry(sandboxCfg, workerCfg) {
  if (sandboxCfg && workerCfg) {
    return {
      enabled: true,
      config: {
        ...sandboxCfg.pluginEntry.config,
        ...workerCfg.pluginEntry.config,
      },
    };
  }
  return (workerCfg || sandboxCfg)?.pluginEntry || null;
}

export function profile(target, env) {
  const spec = CHANNEL_TARGETS[target];
  if (!spec) throw new Error("Choose slack, teams, or mattermost");
  const { channels, plugins } = spec.build(env);
  const { useOpenShellSandbox, useWorkerInference } = resolveOpenShellModes(env);

  const sandboxCfg = useOpenShellSandbox ? openshellSandboxConfig(env) : null;
  const workerCfg = useWorkerInference ? openshellWorkerConfig(env) : null;
  const { model, secrets, modelPlugin } = resolveModelAndSecrets(spec, env, workerCfg);

  const pluginPaths = ["/opt/octogee/node_modules/@openclaw/" + spec.plugin];
  const pluginAllow = modelPlugin ? [spec.plugin, modelPlugin] : [spec.plugin];
  const pluginEntries = { ...plugins.entries };
  const openshellPluginEntry = mergeOpenShellPluginEntry(sandboxCfg, workerCfg);
  if (openshellPluginEntry) {
    pluginPaths.push("/opt/octogee/node_modules/@openclaw/openshell-sandbox");
    pluginAllow.push("openshell");
    pluginEntries.openshell = openshellPluginEntry;
  }

  return {
    secrets,
    ...(workerCfg ? { workerSetup: workerCfg.setupCommands } : {}),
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
        auth: {
          mode: "token",
          token: { source: "env", provider: "default", id: "OPENCLAW_GATEWAY_TOKEN" },
        },
      },
      agents: {
        defaults: {
          model: { primary: model },
          ...(workerCfg ? { models: workerCfg.agentModels } : {}),
          workspace: "/work",
          skipBootstrap: true,
          maxConcurrent: 1,
          ...(sandboxCfg ? { sandbox: sandboxCfg.sandbox } : {}),
        },
      },
      ...(workerCfg?.models ? { models: workerCfg.models } : {}),
      ...(workerCfg?.cloudWorkers ? { cloudWorkers: workerCfg.cloudWorkers } : {}),
      tools: {
        allow: useOpenShellSandbox ? ["read", "write", "edit", "exec"] : ["read", "write", "edit"],
        fs: { workspaceOnly: true },
        elevated: { enabled: false },
      },
      commands: { native: false, nativeSkills: false, text: false, restart: false },
      discovery: { mdns: { mode: "off" } },
    },
  };
}
