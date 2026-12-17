import { strict as assert } from "node:assert";
import { test } from "node:test";
import {
  evaluateSandboxEnvHygiene,
  openshellSandboxConfig,
  openshellWorkerConfig,
  renderOpenShellPolicy,
  renderOpenShellProviderProfile,
  renderOpenShellWorkerSetupCommands,
  validateOpenShellWorkerSandboxName,
  validateOpenShellWorkspace,
} from "./openshell.mjs";

test("validateOpenShellWorkspace enforces OpenShell workspace contract", () => {
  assert.equal(validateOpenShellWorkspace("octogee"), "octogee");
  assert.equal(validateOpenShellWorkspace("team-orders-1"), "team-orders-1");
  assert.throws(() => validateOpenShellWorkspace("-bad"), /Invalid OpenShell workspace/);
  assert.throws(() => validateOpenShellWorkspace("bad--name"), /Invalid OpenShell workspace/);
  assert.throws(() => validateOpenShellWorkspace("UPPERCASE"), /Invalid OpenShell workspace/);
  assert.throws(() => validateOpenShellWorkspace("a".repeat(20)), /Invalid OpenShell workspace/);
});

const PRIVATE_CIDR = ["10", "0", "0", "0/8"].join(".");
const STAGING_HOST = "host.openshell.internal";
const NODE_BIN = "/usr/local/bin/node";

test("renderOpenShellPolicy defaults to strict Landlock and binary-scoped L7 egress", () => {
  const denyAll = renderOpenShellPolicy();
  assert.match(denyAll, /compatibility: hard_requirement/);
  assert.match(denyAll, /run_as_user: sandbox/);
  assert.doesNotMatch(denyAll, /network_policies:/);

  const scoped = renderOpenShellPolicy({
    networkPolicies: [
      {
        key: "staging_verify",
        name: "staging-verify",
        host: STAGING_HOST,
        port: 4040,
        allowedIps: [PRIVATE_CIDR],
        rules: [
          { method: "GET", path: "/healthz" },
          { method: "POST", path: "/v1/staging/verify" },
        ],
        binaries: [NODE_BIN],
      },
    ],
  });
  assert.match(scoped, /host: host\.openshell\.internal/);
  assert.match(scoped, /port: 4040/);
  assert.match(scoped, /method: POST, path: "\/v1\/staging\/verify"/);
  assert.match(scoped, /path: "\/usr\/local\/bin\/node"/);

  assert.throws(
    () =>
      renderOpenShellPolicy({
        networkPolicies: [{ key: "bad", host: "example.com", port: 443, binaries: [] }],
      }),
    /at least one allowed binary/,
  );
  assert.throws(
    () =>
      renderOpenShellPolicy({
        networkPolicies: [
          {
            key: "inject",
            name: "safe\n    endpoints:\n      - host: evil.example",
            host: STAGING_HOST,
            port: 4040,
            binaries: [NODE_BIN],
          },
        ],
      }),
    /single-line text/,
  );
  assert.throws(
    () =>
      renderOpenShellPolicy({
        networkPolicies: [
          {
            key: "bad_proto",
            host: STAGING_HOST,
            port: 4040,
            protocol: "rest\n        access: full",
            binaries: [NODE_BIN],
          },
        ],
      }),
    /Unsupported protocol/,
  );
});

test("renderOpenShellProviderProfile emits valid OpenShell v0.1.9 provider YAML", () => {
  const yaml = renderOpenShellProviderProfile({
    id: "staging-api",
    displayName: "Staging API",
    category: "other",
    envVar: "STAGING_API_TOKEN",
    host: STAGING_HOST,
    port: 4040,
    allowedIps: [PRIVATE_CIDR],
    rules: [{ method: "POST", path: "/v1/staging/verify" }],
    binaries: [NODE_BIN],
  });
  assert.match(yaml, /^id: staging-api$/m);
  assert.match(yaml, /^display_name: "Staging API"$/m);
  assert.match(yaml, /^category: other$/m);
  assert.match(yaml, /env_vars: \[STAGING_API_TOKEN\]/);
  assert.match(yaml, /binaries: \[\/usr\/local\/bin\/node\]/);
  assert.throws(
    () =>
      renderOpenShellProviderProfile({
        id: "bad-cat",
        category: "custom",
        envVar: "TOK",
        host: "example.com",
        binaries: [NODE_BIN],
      }),
    /Unsupported provider profile category/,
  );
  assert.throws(
    () =>
      renderOpenShellProviderProfile({
        id: "inject-desc",
        description: "ok\nendpoints:\n  - host: evil.example",
        envVar: "TOK",
        host: STAGING_HOST,
        port: 4040,
        binaries: [NODE_BIN],
      }),
    /single-line text/,
  );
  assert.throws(
    () =>
      renderOpenShellProviderProfile({
        id: "bad-cred",
        credentialName: "api_token\n  - name: extra",
        envVar: "TOK",
        host: STAGING_HOST,
        port: 4040,
        binaries: [NODE_BIN],
      }),
    /Invalid provider credentialName/,
  );
});

test("openshellSandboxConfig sets mirror mode, autoProviders=false, and rejects relative policy", () => {
  const result = openshellSandboxConfig({
    OCTOGEE_OPENSHELL_POLICY_PATH: "/etc/octogee/openshell-policy.yaml",
    OCTOGEE_OPENSHELL_WORKSPACE: "workshop",
    OCTOGEE_OPENSHELL_PROVIDERS: "staging-api, staging-api",
    OCTOGEE_OPENSHELL_GATEWAY: "openshell",
  });
  assert.equal(result.sandbox.backend, "openshell");
  assert.equal(result.sandbox.mode, "all");
  assert.equal(result.pluginEntry.config.mode, "mirror");
  assert.equal(result.pluginEntry.config.autoProviders, false);
  assert.deepEqual(result.pluginEntry.config.providers, ["staging-api"]);
  assert.equal(result.pluginEntry.config.gateway, "openshell");

  assert.throws(
    () => openshellSandboxConfig({ OCTOGEE_OPENSHELL_POLICY_PATH: "relative/policy.yaml" }),
    /single-line absolute path/,
  );
});

test("evaluateSandboxEnvHygiene passes placeholder tokens and flags raw or forbidden secrets", () => {
  const clean = evaluateSandboxEnvHygiene(
    "USER=sandbox\nSTAGING_API_TOKEN=openshell:resolve:env:v123_STAGING_API_TOKEN\n",
    { brokeredEnvVars: ["STAGING_API_TOKEN"] },
  );
  assert.equal(clean.ok, true);
  assert.deepEqual(clean.findings, []);

  const leaked = evaluateSandboxEnvHygiene(
    "GITHUB_TOKEN=ghp_example\nSTAGING_API_TOKEN=raw-secret\n",
    { brokeredEnvVars: ["STAGING_API_TOKEN"] },
  );
  assert.equal(leaked.ok, false);
  assert.equal(leaked.findings.length, 2);

  const workerBrokered = evaluateSandboxEnvHygiene(
    "USER=sandbox\nREQUESTY_API_KEY=openshell:resolve:env:v1_REQUESTY_API_KEY\n",
    { brokeredEnvVars: ["REQUESTY_API_KEY"] },
  );
  assert.equal(workerBrokered.ok, true);

  const rawModelKey = evaluateSandboxEnvHygiene("REQUESTY_API_KEY=rq_raw_value\n", {
    brokeredEnvVars: ["REQUESTY_API_KEY"],
  });
  assert.equal(rawModelKey.ok, false);

  const undeclaredModelKey = evaluateSandboxEnvHygiene(
    "REQUESTY_API_KEY=openshell:resolve:env:v1_REQUESTY_API_KEY\n",
  );
  assert.equal(undeclaredModelKey.ok, false);

  const forbiddenNonModel = evaluateSandboxEnvHygiene(
    "GITHUB_TOKEN=openshell:resolve:env:v1_GITHUB_TOKEN\n",
    { brokeredEnvVars: ["GITHUB_TOKEN"] },
  );
  assert.equal(forbiddenNonModel.ok, false);
});

const POLICY_PATH = "/etc/octogee/openshell-worker-policy.yaml";
const DEVICE_HEX = "a".repeat(64);
const WORKER_BASE_ENV = {
  OCTOGEE_OPENSHELL_POLICY_PATH: POLICY_PATH,
  OCTOGEE_OPENSHELL_WORKSPACE: "workers",
  OCTOGEE_OPENSHELL_PROVIDERS: "model-broker",
};

test("renderOpenShellPolicy supports tls: skip on Gateway rule and rejects invalid tls", () => {
  const gwPolicy = renderOpenShellPolicy({
    networkPolicies: [
      {
        key: "openclaw_gateway",
        name: "openclaw-gateway-wss",
        host: "gateway.example.test",
        port: 443,
        protocol: "https",
        tls: "skip",
        access: "full",
        binaries: [NODE_BIN],
      },
    ],
  });
  assert.match(gwPolicy, /tls: skip/);
  assert.match(gwPolicy, /host: gateway\.example\.test/);

  assert.throws(
    () =>
      renderOpenShellPolicy({
        networkPolicies: [
          {
            key: "bad_tls",
            host: "gateway.example.test",
            port: 443,
            tls: "skip\n        access: full",
            binaries: [NODE_BIN],
          },
        ],
      }),
    /Unsupported endpoint tls mode/,
  );
});

test("validateOpenShellWorkerSandboxName matches OpenClaw worker-cli contract", () => {
  assert.equal(validateOpenShellWorkerSandboxName("native-worker"), "native-worker");
  assert.equal(validateOpenShellWorkerSandboxName("a"), "a");
  assert.throws(() => validateOpenShellWorkerSandboxName("-lead"), /Invalid OpenShell worker/);
  assert.throws(() => validateOpenShellWorkerSandboxName("bad--name"), /Invalid OpenShell worker/);
  assert.throws(() => validateOpenShellWorkerSandboxName("BAD"), /Invalid OpenShell worker/);
  assert.throws(() => validateOpenShellWorkerSandboxName("x".repeat(20)), /Invalid OpenShell worker/);
});

test("openshellWorkerConfig emits valid OpenClaw worker schema for presets and custom models", () => {
  const requesty = openshellWorkerConfig({
    ...WORKER_BASE_ENV,
    OCTOGEE_MODEL: "requesty/openai/gpt-4.1-mini",
    OCTOGEE_OPENSHELL_GATEWAY: "local-container",
    OCTOGEE_OPENSHELL_GATEWAY_ENDPOINT: "https://127.0.0.1:8080",
    OCTOGEE_OPENSHELL_WORKER_IMAGE: "example/openclaw-worker:qualified",
    OCTOGEE_OPENSHELL_WORKER_CONTEXT_WINDOW: "1047576",
    OCTOGEE_OPENSHELL_WORKER_MAX_TOKENS: "32768",
    OCTOGEE_OPENSHELL_WORKER_REASONING: "true",
    OCTOGEE_OPENSHELL_WORKER_INPUT: "text, image, text",
    OCTOGEE_OPENSHELL_WORKER_AGENT_ID: "assistant",
    OCTOGEE_OPENSHELL_WORKER_AGENT_REMOTE_ROOT: "/agent/assistant",
    OCTOGEE_OPENSHELL_WORKER_DEVICE_ID: DEVICE_HEX,
    OCTOGEE_OPENSHELL_WORKER_GATEWAY_CATALOG: "true",
  });

  assert.equal(requesty.modelRef, "requesty/openai/gpt-4.1-mini");
  assert.equal(requesty.isBundledProvider, true);
  assert.deepEqual(requesty.agentModels, {
    "requesty/openai/gpt-4.1-mini": { agentRuntime: { id: "openclaw" } },
  });
  const cfg = requesty.pluginEntry.config;
  assert.equal(cfg.autoProviders, false);
  assert.equal(cfg.gateway, "local-container");
  assert.equal(cfg.gatewayEndpoint, "https://127.0.0.1:8080");
  assert.equal(cfg.from, "example/openclaw-worker:qualified");
  assert.deepEqual(cfg.providers, ["model-broker"]);
  assert.deepEqual(cfg.worker, {
    nodeExecutable: NODE_BIN,
    nodeCommand: "/usr/local/bin/openclaw",
    stateDir: "/sandbox/.openclaw-node",
    agentWorkspace: { agentId: "assistant", remoteRoot: "/agent/assistant" },
    model: {
      provider: "requesty",
      id: "openai/gpt-4.1-mini",
      api: "openai-completions",
      baseUrl: "https://router.requesty.ai/v1",
      credentialEnv: "REQUESTY_API_KEY",
      contextWindow: 1047576,
      maxTokens: 32768,
      reasoning: true,
      input: ["text", "image"],
    },
  });
  assert.deepEqual(requesty.cloudWorkers, {
    profiles: {
      "openshell-native": {
        provider: "device",
        settings: { device: DEVICE_HEX, inference: "worker" },
      },
    },
    requiredProfile: "openshell-native",
  });
  assert.equal(requesty.models.providers.requesty.api, "openai-completions");
  assert.equal(requesty.models.providers.requesty.baseUrl, undefined);
  assert.equal(requesty.models.providers.requesty.apiKey, undefined);

  const custom = openshellWorkerConfig({
    ...WORKER_BASE_ENV,
    OCTOGEE_OPENSHELL_WORKER_MODEL_PROVIDER: "corp-proxy",
    OCTOGEE_OPENSHELL_WORKER_MODEL_ID: "internal-coder",
    OCTOGEE_OPENSHELL_WORKER_MODEL_API: "openai-responses",
    OCTOGEE_OPENSHELL_WORKER_MODEL_BASE_URL: "https://llm.corp.example/v1",
    OCTOGEE_OPENSHELL_WORKER_CREDENTIAL_ENV: "CORP_LLM_TOKEN",
    OCTOGEE_OPENSHELL_WORKER_REQUIRED: "false",
    OCTOGEE_OPENSHELL_WORKER_DEVICE_ID: DEVICE_HEX,
    OCTOGEE_OPENSHELL_WORKER_GATEWAY_CATALOG: "true",
  });
  assert.equal(custom.isBundledProvider, false);
  assert.equal(custom.cloudWorkers.requiredProfile, undefined);
  assert.equal(custom.models.providers["corp-proxy"].baseUrl, "https://llm.corp.example/v1");
  assert.equal(custom.models.providers["corp-proxy"].apiKey, undefined);
});

test("openshellWorkerConfig strictly rejects invalid credentials, URLs, paths, and injection", () => {
  assert.throws(
    () => openshellWorkerConfig({ ...WORKER_BASE_ENV, OCTOGEE_OPENSHELL_PROVIDERS: "" }),
    /at least one existing OpenShell credential provider/,
  );
  const badBaseUrls = [
    ["http", "://api.openai.com/v1"].join(""),
    "https://user:pass@api.openai.com/v1",
    "https://api.openai.com/v1?x=1",
    "https://api.openai.com/v1#frag",
    "https://api.openai.com/v1\nevil",
  ];
  for (const badUrl of badBaseUrls) {
    assert.throws(
      () => openshellWorkerConfig({ ...WORKER_BASE_ENV, OCTOGEE_OPENSHELL_WORKER_MODEL_BASE_URL: badUrl }),
      /baseUrl|single-line|whitespace/,
    );
  }
  const badCredEnvs = ["NODE_OPTIONS", "OPENCLAW_GATEWAY_TOKEN", "OPENSHELL_WORKSPACE", "PATH", "HOME", "lower_key"];
  for (const badEnv of badCredEnvs) {
    assert.throws(
      () => openshellWorkerConfig({ ...WORKER_BASE_ENV, OCTOGEE_OPENSHELL_WORKER_CREDENTIAL_ENV: badEnv }),
      /credentialEnv/,
    );
  }
  assert.throws(
    () => openshellWorkerConfig({ ...WORKER_BASE_ENV, OCTOGEE_OPENSHELL_WORKER_STATE_DIR: "/sandbox/../../etc" }),
    /must stay under \/sandbox or \/agent/,
  );
  assert.throws(
    () =>
      openshellWorkerConfig({
        ...WORKER_BASE_ENV,
        OCTOGEE_OPENSHELL_WORKER_AGENT_ID: "assistant",
      }),
    /Set both/,
  );
  const badAgentRoots = ["/agent", "/sandbox", "/agent/a/../b", "/agent/*", "/sandbox/.openclaw-node/sub"];
  for (const root of badAgentRoots) {
    assert.throws(
      () =>
        openshellWorkerConfig({
          ...WORKER_BASE_ENV,
          OCTOGEE_OPENSHELL_WORKER_AGENT_ID: "assistant",
          OCTOGEE_OPENSHELL_WORKER_AGENT_REMOTE_ROOT: root,
        }),
      /remoteRoot|overlap/,
    );
  }
  assert.throws(
    () =>
      openshellWorkerConfig({
        ...WORKER_BASE_ENV,
        OCTOGEE_MODEL: "openai/gpt-5-mini",
        OCTOGEE_OPENSHELL_WORKER_MODEL_PROVIDER: "anthropic",
      }),
    /must match worker model/,
  );
  assert.throws(
    () => openshellWorkerConfig({ ...WORKER_BASE_ENV, OCTOGEE_OPENSHELL_WORKER_PROFILE: "__proto__" }),
    /Invalid worker profile name/,
  );
  assert.throws(
    () => openshellWorkerConfig({ ...WORKER_BASE_ENV, OCTOGEE_OPENSHELL_WORKER_DEVICE_ID: "short" }),
    /64-character lowercase hexadecimal/,
  );
  assert.throws(
    () => openshellWorkerConfig({ ...WORKER_BASE_ENV, OCTOGEE_OPENSHELL_WORKER_CONTEXT_WINDOW: "0" }),
    /positive integer/,
  );
  assert.throws(
    () => openshellWorkerConfig({ ...WORKER_BASE_ENV, OCTOGEE_OPENSHELL_WORKER_REASONING: "yes" }),
    /"true" or "false"/,
  );
  assert.throws(
    () => openshellWorkerConfig({ ...WORKER_BASE_ENV, OCTOGEE_OPENSHELL_WORKER_INPUT: "audio" }),
    /Unsupported worker\.model\.input/,
  );
});

test("renderOpenShellWorkerSetupCommands emits exact OpenClaw CLI commands and blocks injection", () => {
  const cmds = renderOpenShellWorkerSetupCommands({
    sandboxName: "native-worker",
    workerProfile: "openshell-native",
    required: true,
    targetFile: "/private/join-target",
    deviceId: DEVICE_HEX,
  });
  assert.equal(cmds.create, "openclaw openshell worker create native-worker");
  assert.equal(cmds.run, "openclaw openshell worker run native-worker --target-file /private/join-target");
  assert.equal(cmds.reconnect, "openclaw openshell worker run native-worker");
  assert.equal(
    cmds.configurePreview,
    `openclaw openshell worker configure native-worker --worker-profile openshell-native --device ${DEVICE_HEX} --required`,
  );
  assert.equal(cmds.configureApply, `${cmds.configurePreview} --apply`);

  assert.throws(
    () => renderOpenShellWorkerSetupCommands({ targetFile: "/private/target; rm -rf /" }),
    /whitespace or shell metacharacters/,
  );

  const badProfiles = [
    "native;id",
    "$(whoami)",
    "foo`id`",
    "foo|bar",
    "foo'bar",
    "-flag",
    "constructor",
    "p".repeat(65),
  ];
  for (const workerProfile of badProfiles) {
    assert.throws(
      () => renderOpenShellWorkerSetupCommands({ workerProfile }),
      /Invalid worker profile name/,
    );
    assert.throws(
      () => openshellWorkerConfig({ ...WORKER_BASE_ENV, OCTOGEE_OPENSHELL_WORKER_PROFILE: workerProfile }),
      /Invalid worker profile name/,
    );
  }
});

test("openshellWorkerConfig blocks trailing-slash bypass in stateDir and remoteRoot overlap", () => {
  const overlapCases = [
    ["/sandbox/.openclaw-node/", "/sandbox/.openclaw-node/sub"],
    ["/sandbox/.openclaw-node/", "/sandbox/.openclaw-node"],
    ["/sandbox/sub/node/", "/sandbox/sub"],
    ["/sandbox/.openclaw-node///", "/sandbox/.openclaw-node/nested"],
  ];
  for (const [stateDir, remoteRoot] of overlapCases) {
    assert.throws(
      () =>
        openshellWorkerConfig({
          ...WORKER_BASE_ENV,
          OCTOGEE_OPENSHELL_WORKER_STATE_DIR: stateDir,
          OCTOGEE_OPENSHELL_WORKER_AGENT_ID: "assistant",
          OCTOGEE_OPENSHELL_WORKER_AGENT_REMOTE_ROOT: remoteRoot,
        }),
      /must not overlap worker\.stateDir/,
    );
  }

  for (const trailingRoot of ["/agent/assistant/", "/agent/", "/sandbox/"]) {
    assert.throws(
      () =>
        openshellWorkerConfig({
          ...WORKER_BASE_ENV,
          OCTOGEE_OPENSHELL_WORKER_AGENT_ID: "assistant",
          OCTOGEE_OPENSHELL_WORKER_AGENT_REMOTE_ROOT: trailingRoot,
        }),
      /remoteRoot must be a normalized directory/,
    );
  }

  const canonical = openshellWorkerConfig({
    ...WORKER_BASE_ENV,
    OCTOGEE_OPENSHELL_WORKER_STATE_DIR: "/sandbox/.openclaw-node/",
    OCTOGEE_OPENSHELL_WORKER_AGENT_ID: "assistant",
    OCTOGEE_OPENSHELL_WORKER_AGENT_REMOTE_ROOT: "/agent/assistant",
  });
  assert.equal(canonical.pluginEntry.config.worker.stateDir, "/sandbox/.openclaw-node");
  assert.equal(canonical.pluginEntry.config.worker.agentWorkspace.remoteRoot, "/agent/assistant");
});
