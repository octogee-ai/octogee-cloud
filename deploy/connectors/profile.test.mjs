import { strict as assert } from "node:assert";
import { randomUUID } from "node:crypto";
import { mkdtempSync, mkdirSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { bindProject, containerOptions, docker } from "./start.mjs";
import { mergeOpenShellPluginEntry, profile } from "./profile.mjs";

const env = {
  OPENAI_API_KEY: randomUUID(), OPENCLAW_GATEWAY_TOKEN: randomUUID(),
  SLACK_CHANNEL_ID: "C123456789", SLACK_USER_IDS: "U123456789",
  SLACK_BOT_TOKEN: "xoxb-" + randomUUID(), SLACK_APP_TOKEN: "xapp-" + randomUUID(),
  MSTEAMS_APP_ID: randomUUID(), MSTEAMS_TENANT_ID: randomUUID(),
  MSTEAMS_APP_PASSWORD: randomUUID(), MSTEAMS_USER_IDS: randomUUID(),
  MSTEAMS_TEAM_ID: "19:Example@thread.tacv2", MSTEAMS_CHANNEL_ID: "19:Pilot@thread.tacv2",
  MATTERMOST_URL: "https://chat.example.com",
  MATTERMOST_BOT_TOKEN: randomUUID(),
  MATTERMOST_CHANNEL_ID: "a".repeat(26),
  MATTERMOST_USER_IDS: "b".repeat(26),
  GITHUB_TOKEN: randomUUID(),
};

const TARGET_CHANNEL = { slack: "slack", teams: "msteams", mattermost: "mattermost" };
const TARGET_SECRETS = {
  slack: ["SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"],
  teams: ["MSTEAMS_APP_PASSWORD"],
  mattermost: ["MATTERMOST_BOT_TOKEN"],
};

for (const target of ["slack", "teams", "mattermost"]) {
  const { config, secrets } = profile(target, env);
  test(target + " has no Git credentials, shell or other chat plugin", () => {
    assert.deepEqual(config.tools.allow, ["read", "write", "edit"]);
    assert.equal(config.tools.fs.workspaceOnly, true);
    assert.equal(config.gateway.controlUi.enabled, false);
    assert.deepEqual(Object.keys(config.channels), [TARGET_CHANNEL[target]]);
    assert.deepEqual(secrets, ["OPENAI_API_KEY", "OPENCLAW_GATEWAY_TOKEN", ...TARGET_SECRETS[target]]);
    for (const name of [...secrets, "GITHUB_TOKEN"]) assert(!JSON.stringify(config).includes(env[name]));
    assert.throws(() => profile(target, { ...env, OPENAI_API_KEY: "" }), /OPENAI_API_KEY/);
    assert.throws(() => profile(target, { ...env, OCTOGEE_MODEL: "other/model" }), /model/);
  });

  test(target + " unlocks exec strictly inside OpenShell when OCTOGEE_SANDBOX_BACKEND=openshell", () => {
    const result = profile(target, {
      ...env,
      OCTOGEE_SANDBOX_BACKEND: "openshell",
      OCTOGEE_OPENSHELL_POLICY_PATH: "/etc/octogee/openshell-policy.yaml",
      OCTOGEE_OPENSHELL_WORKSPACE: "workshop",
      OCTOGEE_OPENSHELL_PROVIDERS: "staging-api",
    });
    const { config: fenced } = result;
    assert.deepEqual(fenced.tools.allow, ["read", "write", "edit", "exec"]);
    assert.equal(fenced.tools.elevated.enabled, false);
    assert.equal(fenced.agents.defaults.sandbox.backend, "openshell");
    assert.equal(fenced.agents.defaults.sandbox.mode, "all");
    assert.equal(fenced.plugins.entries.openshell.enabled, true);
    assert.equal(fenced.plugins.entries.openshell.config.mode, "mirror");
    assert.equal(fenced.plugins.entries.openshell.config.autoProviders, false);
    assert.equal(fenced.plugins.entries.openshell.config.worker, undefined);
    assert.deepEqual(fenced.plugins.entries.openshell.config.providers, ["staging-api"]);
    assert(fenced.plugins.allow.includes("openshell"));
    assert.equal(fenced.cloudWorkers, undefined);
    assert.equal(result.workerSetup, undefined);
  });

  test(target + " runs credential-free Gateway when OCTOGEE_OPENSHELL_INFERENCE_MODE=worker", () => {
    const { OPENAI_API_KEY: _dropKey, ...keylessEnv } = env;
    const workerEnv = {
      ...keylessEnv,
      OCTOGEE_OPENSHELL_INFERENCE_MODE: "worker",
      OCTOGEE_OPENSHELL_POLICY_PATH: "/etc/octogee/openshell-worker-policy.yaml",
      OCTOGEE_OPENSHELL_WORKSPACE: "workers",
      OCTOGEE_OPENSHELL_PROVIDERS: "requesty-broker",
      OCTOGEE_MODEL: "requesty/openai/gpt-4.1-mini",
    };
    const { config: workerCfg, secrets: workerSecrets, workerSetup } = profile(target, workerEnv);
    assert.deepEqual(workerSecrets, ["OPENCLAW_GATEWAY_TOKEN", ...TARGET_SECRETS[target]]);
    assert(!workerSecrets.includes("OPENAI_API_KEY"));
    assert(!workerSecrets.includes("REQUESTY_API_KEY"));
    assert.deepEqual(workerCfg.tools.allow, ["read", "write", "edit"]);
    assert.equal(workerCfg.agents.defaults.sandbox, undefined);
    assert.equal(workerCfg.agents.defaults.model.primary, "requesty/openai/gpt-4.1-mini");
    assert.deepEqual(workerCfg.agents.defaults.models, {
      "requesty/openai/gpt-4.1-mini": { agentRuntime: { id: "openclaw" } },
    });
    assert.equal(workerCfg.plugins.entries.openshell.enabled, true);
    assert.equal(workerCfg.plugins.entries.openshell.config.autoProviders, false);
    assert.equal(workerCfg.plugins.entries.openshell.config.worker.model.credentialEnv, "REQUESTY_API_KEY");
    assert(workerCfg.plugins.allow.includes("openshell"));
    assert(workerCfg.plugins.allow.includes("requesty"));
    assert.equal(workerSetup.create, "openclaw openshell worker create octogee-worker");

    const withAmbientKeys = profile(target, {
      ...workerEnv,
      OPENAI_API_KEY: env.OPENAI_API_KEY,
      REQUESTY_API_KEY: randomUUID(),
    });
    assert.deepEqual(withAmbientKeys.secrets, ["OPENCLAW_GATEWAY_TOKEN", ...TARGET_SECRETS[target]]);
    assert(!JSON.stringify(withAmbientKeys.config).includes(env.OPENAI_API_KEY));

    const combined = profile(target, {
      ...workerEnv,
      OCTOGEE_SANDBOX_BACKEND: "openshell",
    });
    assert.equal(combined.config.agents.defaults.sandbox.backend, "openshell");
    assert.equal(combined.config.plugins.entries.openshell.config.mode, "mirror");
    assert.equal(combined.config.plugins.entries.openshell.config.worker.model.provider, "requesty");
    assert.deepEqual(combined.secrets, ["OPENCLAW_GATEWAY_TOKEN", ...TARGET_SECRETS[target]]);
  });

  test(target + " validates against installed OpenClaw without network", {
    skip: process.env.TEST_CONNECTOR_IMAGE !== "1" || target === "mattermost",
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

test("OCTOGEE_OPENSHELL_INFERENCE_MODE validates values and keeps custom providers off plugins.allow", () => {
  const gatewayExplicit = profile("slack", {
    ...env,
    OCTOGEE_OPENSHELL_INFERENCE_MODE: "gateway",
  });
  assert.deepEqual(gatewayExplicit.secrets, [
    "OPENAI_API_KEY",
    "OPENCLAW_GATEWAY_TOKEN",
    "SLACK_BOT_TOKEN",
    "SLACK_APP_TOKEN",
  ]);
  assert.equal(gatewayExplicit.workerSetup, undefined);

  assert.throws(
    () => profile("slack", { ...env, OCTOGEE_OPENSHELL_INFERENCE_MODE: "invalid" }),
    /Unsupported OCTOGEE_OPENSHELL_INFERENCE_MODE/,
  );

  const { OPENAI_API_KEY: _dropKey, ...keylessEnv } = env;
  const custom = profile("slack", {
    ...keylessEnv,
    OCTOGEE_OPENSHELL_INFERENCE_MODE: "worker",
    OCTOGEE_OPENSHELL_POLICY_PATH: "/etc/octogee/openshell-worker-policy.yaml",
    OCTOGEE_OPENSHELL_PROVIDERS: "corp-broker",
    OCTOGEE_OPENSHELL_WORKER_MODEL_PROVIDER: "corp-proxy",
    OCTOGEE_OPENSHELL_WORKER_MODEL_ID: "internal-coder",
    OCTOGEE_OPENSHELL_WORKER_MODEL_API: "openai-responses",
    OCTOGEE_OPENSHELL_WORKER_MODEL_BASE_URL: "https://llm.corp.example/v1",
    OCTOGEE_OPENSHELL_WORKER_CREDENTIAL_ENV: "CORP_LLM_TOKEN",
    OCTOGEE_OPENSHELL_WORKER_DEVICE_ID: "b".repeat(64),
  });
  assert.deepEqual(custom.config.plugins.allow, ["slack", "openshell"]);
  assert.equal(custom.config.cloudWorkers.requiredProfile, "openshell-native");
  assert.equal(custom.config.cloudWorkers.profiles["openshell-native"].settings.inference, "worker");
});

const SHARED_POLICY = "/etc/octogee/shared-policy.yaml";
const SHARED_IMAGE = "example/shared:v1";
const STAGING_PROVIDER = "staging-api";

test("combined sandbox + worker mode unions providers, preserves sandbox settings, and rejects conflicts", () => {
  const { OPENAI_API_KEY: _dropKey, ...keylessEnv } = env;
  const combinedBase = {
    ...keylessEnv,
    OCTOGEE_SANDBOX_BACKEND: "openshell",
    OCTOGEE_OPENSHELL_INFERENCE_MODE: "worker",
    OCTOGEE_OPENSHELL_POLICY_PATH: SHARED_POLICY,
    OCTOGEE_OPENSHELL_WORKSPACE: "shared-ws",
    OCTOGEE_OPENSHELL_PROVIDERS: `${STAGING_PROVIDER}, model-broker`,
  };

  const defaultsCombined = profile("slack", combinedBase);
  const openshellCfg = defaultsCombined.config.plugins.entries.openshell.config;
  assert.equal(openshellCfg.from, "octogee-openshell-sandbox:local");
  assert.equal(openshellCfg.workspace, "shared-ws");
  assert.equal(openshellCfg.policy, SHARED_POLICY);
  assert.deepEqual(openshellCfg.providers, [STAGING_PROVIDER, "model-broker"]);
  assert.equal(openshellCfg.mode, "mirror");
  assert.equal(openshellCfg.worker.model.provider, "openai");

  const workerExplicitImg = profile("slack", {
    ...combinedBase,
    OCTOGEE_OPENSHELL_WORKER_IMAGE: "example/openclaw-worker:v2",
  });
  assert.equal(
    workerExplicitImg.config.plugins.entries.openshell.config.from,
    "example/openclaw-worker:v2",
  );

  const sharedExplicitImg = profile("slack", {
    ...combinedBase,
    OCTOGEE_OPENSHELL_IMAGE: SHARED_IMAGE,
    OCTOGEE_OPENSHELL_WORKER_IMAGE: SHARED_IMAGE,
  });
  assert.equal(sharedExplicitImg.config.plugins.entries.openshell.config.from, SHARED_IMAGE);

  assert.throws(
    () =>
      profile("slack", {
        ...combinedBase,
        OCTOGEE_OPENSHELL_IMAGE: "example/sandbox:v1",
        OCTOGEE_OPENSHELL_WORKER_IMAGE: "example/worker:v2",
      }),
    /Conflicting OpenShell plugin config for "from"/,
  );

  const sandboxEntry = {
    pluginEntry: {
      enabled: true,
      config: {
        from: SHARED_IMAGE,
        mode: "mirror",
        workspace: "shared-ws",
        policy: SHARED_POLICY,
        providers: [STAGING_PROVIDER, "shared-provider"],
        autoProviders: false,
      },
    },
  };
  const workerEntry = {
    pluginEntry: {
      enabled: true,
      config: {
        from: SHARED_IMAGE,
        workspace: "shared-ws",
        policy: SHARED_POLICY,
        providers: ["shared-provider", "model-broker"],
        autoProviders: false,
        gatewayEndpoint: "https://127.0.0.1:8080",
        worker: { stateDir: "/sandbox/.openclaw-node" },
      },
    },
  };

  const merged = mergeOpenShellPluginEntry(sandboxEntry, workerEntry);
  assert.deepEqual(merged.config.providers, [STAGING_PROVIDER, "shared-provider", "model-broker"]);
  assert.equal(merged.config.from, SHARED_IMAGE);
  assert.equal(merged.config.workspace, "shared-ws");
  assert.equal(merged.config.policy, SHARED_POLICY);
  assert.equal(merged.config.gatewayEndpoint, "https://127.0.0.1:8080");
  assert.deepEqual(merged.config.worker, { stateDir: "/sandbox/.openclaw-node" });

  assert.throws(
    () =>
      mergeOpenShellPluginEntry(sandboxEntry, {
        pluginEntry: {
          enabled: true,
          config: { ...workerEntry.pluginEntry.config, workspace: "other-ws" },
        },
      }),
    /Conflicting OpenShell plugin config for "workspace"/,
  );
  assert.throws(
    () =>
      mergeOpenShellPluginEntry(sandboxEntry, {
        pluginEntry: {
          enabled: true,
          config: { ...workerEntry.pluginEntry.config, policy: "/etc/octogee/other.yaml" },
        },
      }),
    /Conflicting OpenShell plugin config for "policy"/,
  );
  assert.throws(
    () =>
      mergeOpenShellPluginEntry(sandboxEntry, {
        pluginEntry: {
          enabled: true,
          config: { ...workerEntry.pluginEntry.config, from: "example/other:v2" },
        },
      }),
    /Conflicting OpenShell plugin config for "from"/,
  );
});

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
