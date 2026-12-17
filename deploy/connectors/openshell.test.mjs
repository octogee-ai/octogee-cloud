import { strict as assert } from "node:assert";
import { test } from "node:test";
import {
  evaluateSandboxEnvHygiene,
  openshellSandboxConfig,
  renderOpenShellPolicy,
  renderOpenShellProviderProfile,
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
});
