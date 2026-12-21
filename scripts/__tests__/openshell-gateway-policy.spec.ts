import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, expect, it } from "vitest";

const repoRoot = path.resolve(__dirname, "../..");
const policyScript = path.join(repoRoot, "gateway", "apply-gateway-class-policy.mjs");
const sharedTemplatePath = path.join(repoRoot, "gateway", "openclaw.template.json");
const isolatedTemplatePath = path.join(repoRoot, "gateway", "openclaw.isolated.template.json");

const FORBIDDEN_SHARED_ADMIN_TOOLS = [
  "process",
  "subagents",
  "sessions_spawn",
  "terminal",
  "browser",
  "computer",
  "gateway",
  "plugins",
  "secrets",
  "apply_patch",
  "code_execution",
  "sessions",
  "sessions_create",
  "sessions_search",
  "session_project",
];

function expectedWorkspaceName(agentId: string): string {
  const digest = createHash("sha256").update(agentId).digest("hex").slice(0, 15);
  return `ocw-${digest}`;
}

function buildValidVmOpenShellFragment(overrides?: {
  sandbox?: Record<string, unknown>;
  openshellEntry?: Record<string, unknown>;
  openshellConfig?: Record<string, unknown>;
  elevated?: Record<string, unknown>;
}) {
  return {
    agents: {
      defaults: {
        sandbox: {
          mode: "all",
          backend: "openshell",
          scope: "session",
          workspaceAccess: "rw",
          ...overrides?.sandbox,
        },
      },
    },
    plugins: {
      allow: ["openshell"],
      entries: {
        openshell: {
          enabled: true,
          ...overrides?.openshellEntry,
          config: {
            from: "ghcr.io/octogee-ai/openshell-sandbox:v1",
            mode: "mirror",
            workspace: "octogee",
            policy: "/etc/octogee/openshell/policy.yaml",
            providers: ["github-broker"],
            autoProviders: false,
            remoteWorkspaceDir: "/sandbox/workspace",
            remoteAgentWorkspaceDir: "/sandbox/agent",
            timeoutSeconds: 180,
            gatewayEndpoint: "https://openshell.internal:8443",
            command: "/usr/local/bin/openshell",
            ...overrides?.openshellConfig,
          },
        },
      },
    },
    tools: {
      elevated: {
        enabled: false,
        ...overrides?.elevated,
      },
    },
  };
}

function runPolicy(
  gatewayClass: "shared" | "isolated",
  config: Record<string, unknown>,
  envOverrides: Record<string, string> = {},
) {
  const dir = mkdtempSync(path.join(tmpdir(), "octogee-openshell-policy-"));
  const home = path.join(dir, "home");
  mkdirSync(home, { recursive: true });
  const configPath = path.join(dir, "openclaw.json");
  const initialRaw = JSON.stringify(config, null, 2);
  writeFileSync(configPath, initialRaw);

  const env: Record<string, string> = {
    ...(process.env as Record<string, string>),
    OPENCLAW_DIR: dir,
    OPENCLAW_CONFIG_PATH: configPath,
    HOME: home,
    GATEWAY_CLASS: gatewayClass,
    GATEWAY_PROFILE: "",
    ANTHROPIC_BASE_URL: "",
    OPENROUTER_BASE_URL: "",
    PLATFORM_OPENAI_BASE_URL: "",
    PLATFORM_VERTEX_BASE_URL: "",
    PLATFORM_META_BASE_URL: "",
    OCTOGEE_SANDBOX_BACKEND: "",
    OCTOGEE_OPENSHELL_CONFIG_PATH: "",
    OCTOGEE_SHARED_OPENSHELL_ENABLED: "",
    OCTOGEE_SHARED_OPENSHELL_STAGED: "",
    OCTOGEE_SHARED_OPENSHELL_GATEWAY_ENDPOINT: "",
    OCTOGEE_SHARED_OPENSHELL_POLICY: "",
    OCTOGEE_SHARED_OPENSHELL_IMAGE: "",
    OCTOGEE_SHARED_OPENSHELL_COMMAND: "",
    OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST: "",
    OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES: "",
    OCTOGEE_SHARED_OPENSHELL_WORKSPACE: "",
    OCTOGEE_SHARED_OPENSHELL_MODE: "",
    OCTOGEE_SHARED_OPENSHELL_AUTO_PROVIDERS: "",
    ...envOverrides,
  };

  const result = spawnSync(process.execPath, [policyScript], {
    encoding: "utf8",
    env,
  });

  const afterRaw = readFileSync(configPath, "utf8");
  return {
    dir,
    home,
    configPath,
    initialRaw,
    afterRaw,
    status: result.status,
    stdout: result.stdout,
    stderr: result.stderr,
    config: JSON.parse(afterRaw) as any,
    cleanup: () => rmSync(dir, { recursive: true, force: true }),
    rerun: (nextEnvOverrides: Record<string, string> = {}) =>
      spawnSync(process.execPath, [policyScript], {
        encoding: "utf8",
        env: { ...env, ...nextEnvOverrides },
      }),
  };
}

const VALID_SHARED_OPENSHELL_ENV = {
  OCTOGEE_SHARED_OPENSHELL_STAGED: "true",
  OCTOGEE_SHARED_OPENSHELL_GATEWAY_ENDPOINT: "https://openshell-barn.internal:8443",
  OCTOGEE_SHARED_OPENSHELL_POLICY: "/etc/octogee/openshell/barn-policy.yaml",
  OCTOGEE_SHARED_OPENSHELL_IMAGE: "ghcr.io/octogee-ai/openshell-barn:ubuntu-24.04",
};

describe("OpenShell gateway class policy convergence", () => {
  describe("default behavior unchanged when OpenShell flags are off", () => {
    it("leaves Builder (isolated) config completely unchanged when OCTOGEE_SANDBOX_BACKEND is unset or non-openshell", () => {
      const template = JSON.parse(readFileSync(isolatedTemplatePath, "utf8"));
      const baseline = runPolicy("isolated", template);
      const nonOpenShell = runPolicy("isolated", template, {
        OCTOGEE_SANDBOX_BACKEND: "docker",
        OCTOGEE_OPENSHELL_CONFIG_PATH: "/nonexistent/openclaw-sandbox.json",
      });
      try {
        expect(baseline.status, baseline.stderr).toBe(0);
        expect(nonOpenShell.status, nonOpenShell.stderr).toBe(0);
        const normalize = (run: typeof baseline) =>
          JSON.parse(JSON.stringify(run.config).replaceAll(run.dir, "<dir>"));
        expect(normalize(nonOpenShell)).toEqual(normalize(baseline));
        expect(baseline.config.agents.defaults.sandbox).toBeUndefined();
        expect(baseline.config.plugins.allow).not.toContain("openshell");
        expect(baseline.config.plugins.entries.openshell).toBeUndefined();
        expect(baseline.config.tools.elevated).toBeUndefined();
      } finally {
        baseline.cleanup();
        nonOpenShell.cleanup();
      }
    });

    it("keeps Shared Barn 100% shell-free when OCTOGEE_SHARED_OPENSHELL_ENABLED is unset or false", () => {
      const template = JSON.parse(readFileSync(sharedTemplatePath, "utf8"));
      template.agents.list = [{ id: "octogee-alice-coach" }];
      const baseline = runPolicy("shared", template);
      const explicitOff = runPolicy("shared", template, {
        ...VALID_SHARED_OPENSHELL_ENV,
        OCTOGEE_SHARED_OPENSHELL_STAGED: "false",
        OCTOGEE_SANDBOX_BACKEND: "openshell",
      });
      try {
        expect(baseline.status, baseline.stderr).toBe(0);
        expect(explicitOff.status, explicitOff.stderr).toBe(0);
        const normalize = (run: typeof baseline) =>
          JSON.parse(JSON.stringify(run.config).replaceAll(run.dir, "<dir>"));
        expect(normalize(explicitOff)).toEqual(normalize(baseline));
        expect(baseline.config.agents.defaults.sandbox).toBeUndefined();
        expect(baseline.config.plugins.allow).not.toContain("openshell");
        expect(baseline.config.plugins.entries.openshell).toBeUndefined();
        expect(baseline.config.tools.exec).toEqual({ mode: "deny" });
        expect(baseline.config.tools.deny).toContain("exec");
        expect(baseline.config.tools.allow).not.toContain("exec");
        expect(baseline.config.agents.list[0].tools.deny).toContain("exec");
        expect(baseline.config.agents.list[0].tools.allow).not.toContain("exec");
      } finally {
        baseline.cleanup();
        explicitOff.cleanup();
      }
    });

    it("does not include openshell in exported USER_APPROVED_PLUGINS by default", () => {
      const probe = spawnSync(
        process.execPath,
        [
          "--input-type=module",
          "-e",
          `import { USER_APPROVED_PLUGINS } from ${JSON.stringify(policyScript)}; console.log(JSON.stringify(USER_APPROVED_PLUGINS));`,
        ],
        { encoding: "utf8" },
      );
      expect(probe.status, probe.stderr).toBe(0);
      const approved = JSON.parse(probe.stdout) as string[];
      expect(approved).not.toContain("openshell");
    });
  });

  describe("Dedicated Builder VM OpenShell convergence (applyIsolatedPolicy)", () => {
    it("merges a valid vm-gateway-agent OpenShell fragment, forces elevated=false, updates allowlist, and is idempotent", () => {
      const fragmentDir = mkdtempSync(path.join(tmpdir(), "octogee-vm-openshell-"));
      const fragmentPath = path.join(fragmentDir, "openclaw-sandbox.json");
      const fragment = buildValidVmOpenShellFragment();
      writeFileSync(fragmentPath, JSON.stringify(fragment, null, 2));

      const template = JSON.parse(readFileSync(isolatedTemplatePath, "utf8"));
      template.tools.elevated = { enabled: true, allowFrom: ["*"] };
      template.tools.exec = { host: "gateway", mode: "ask" };
      template.agents.list = [
        {
          id: "octogee-alice-coach",
          sandbox: { mode: "off" },
          tools: { elevated: { enabled: true }, exec: { host: "node", mode: "deny" } },
        },
      ];
      template.secrets.hostEnvLeak = { source: "env", provider: "default", id: "INTERNAL_SERVICE_KEY" };

      const run = runPolicy("isolated", template, {
        OCTOGEE_SANDBOX_BACKEND: "openshell",
        OCTOGEE_OPENSHELL_CONFIG_PATH: fragmentPath,
      });
      try {
        expect(run.status, run.stderr).toBe(0);
        expect(run.config.agents.defaults.sandbox).toEqual(fragment.agents.defaults.sandbox);
        expect(run.config.plugins.entries.openshell).toEqual(fragment.plugins.entries.openshell);
        expect(run.config.plugins.allow).toContain("openshell");
        expect(run.config.plugins.allow).toContain("mattermost");
        expect(run.config.tools.elevated).toEqual({ enabled: false });
        expect(run.config.agents.list[0].tools.elevated).toEqual({ enabled: false });
        expect(run.config.agents.list[0].sandbox).toBeUndefined();
        expect(run.config.agents.list[0].tools.exec).toEqual({ mode: "deny" });
        expect(run.config.tools.exec).toEqual({ host: "sandbox", mode: "ask" });
        expect(run.config.secrets.hostEnvLeak).toBeUndefined();

        const second = run.rerun();
        expect(second.status, second.stderr).toBe(0);
        expect(second.stdout).toContain("skipped: already-set");
      } finally {
        run.cleanup();
        rmSync(fragmentDir, { recursive: true, force: true });
      }
    });

    it("withdraws a managed local VM placement without switching execution to the host", () => {
      const fragment = buildValidVmOpenShellFragment({
        openshellConfig: { gateway: "openshell", gatewayEndpoint: "https://127.0.0.1:17670" },
      });
      const run = runPolicy("isolated", fragment);
      try {
        expect(run.status, run.stderr).toBe(0);
        expect(run.config.agents.defaults.sandbox).toBeUndefined();
        expect(run.config.plugins.entries.openshell).toBeUndefined();
        expect(run.config.plugins.allow).not.toContain("openshell");
        expect(run.config.tools.exec.mode).toBe("deny");
        expect(run.config.tools.deny).toContain("exec");
      } finally {
        run.cleanup();
      }
    });

    it("does not materialize plugins.allow on Builder VM when no allowlist existed", () => {
      const fragmentDir = mkdtempSync(path.join(tmpdir(), "octogee-vm-openshell-noallow-"));
      const fragmentPath = path.join(fragmentDir, "openclaw-sandbox.json");
      writeFileSync(fragmentPath, JSON.stringify(buildValidVmOpenShellFragment(), null, 2));

      const run = runPolicy(
        "isolated",
        { tools: { profile: "coding" } },
        {
          OCTOGEE_SANDBOX_BACKEND: "openshell",
          OCTOGEE_OPENSHELL_CONFIG_PATH: fragmentPath,
        },
      );
      try {
        expect(run.status, run.stderr).toBe(0);
        expect(run.config.plugins.allow).toBeUndefined();
        expect(run.config.plugins.entries.openshell.enabled).toBe(true);
        expect(run.config.agents.defaults.sandbox.backend).toBe("openshell");
        expect(run.config.tools.elevated).toEqual({ enabled: false });
      } finally {
        run.cleanup();
        rmSync(fragmentDir, { recursive: true, force: true });
      }
    });

    it("fails closed when the Builder VM OpenShell fragment path is a symlink and leaves openclaw.json untouched", () => {
      const fragmentDir = mkdtempSync(path.join(tmpdir(), "octogee-vm-openshell-symlink-"));
      const targetPath = path.join(fragmentDir, "target.json");
      const linkPath = path.join(fragmentDir, "openclaw-sandbox.json");
      writeFileSync(targetPath, JSON.stringify(buildValidVmOpenShellFragment(), null, 2));
      symlinkSync(targetPath, linkPath);

      const run = runPolicy(
        "isolated",
        { tools: { profile: "coding" } },
        {
          OCTOGEE_SANDBOX_BACKEND: "openshell",
          OCTOGEE_OPENSHELL_CONFIG_PATH: linkPath,
        },
      );
      try {
        expect(run.status).not.toBe(0);
        expect(run.stderr).toMatch(/ELOOP|OpenShell config fragment unavailable/u);
        expect(run.afterRaw).toBe(run.initialRaw);
      } finally {
        run.cleanup();
        rmSync(fragmentDir, { recursive: true, force: true });
      }
    });

    it("fails closed when the Builder VM OpenShell fragment file is missing and leaves openclaw.json untouched", () => {
      const missingPath = path.join(tmpdir(), "octogee-nonexistent-openshell-sandbox.json");
      const run = runPolicy(
        "isolated",
        { tools: { profile: "coding" } },
        {
          OCTOGEE_SANDBOX_BACKEND: "openshell",
          OCTOGEE_OPENSHELL_CONFIG_PATH: missingPath,
        },
      );
      try {
        expect(run.status).not.toBe(0);
        expect(run.stderr).toContain("OpenShell config fragment unavailable");
        expect(run.afterRaw).toBe(run.initialRaw);
      } finally {
        run.cleanup();
      }
    });

    it.each([
      {
        label: "wrong sandbox backend",
        payload: buildValidVmOpenShellFragment({ sandbox: { backend: "docker" } }),
        expectedError: /agents\.defaults\.sandbox\.backend must be "openshell"/u,
      },
      {
        label: "wrong sandbox mode",
        payload: buildValidVmOpenShellFragment({ sandbox: { mode: "non-main" } }),
        expectedError: /agents\.defaults\.sandbox\.mode must be "all"/u,
      },
      {
        label: "disabled openshell plugin",
        payload: buildValidVmOpenShellFragment({ openshellEntry: { enabled: false } }),
        expectedError: /plugins\.entries\.openshell\.enabled must be true/u,
      },
      {
        label: "autoProviders enabled",
        payload: buildValidVmOpenShellFragment({ openshellConfig: { autoProviders: true } }),
        expectedError: /autoProviders must be false/u,
      },
      {
        label: "autoProviders omitted",
        payload: (() => {
          const frag = buildValidVmOpenShellFragment();
          delete (frag.plugins.entries.openshell.config as Record<string, unknown>).autoProviders;
          return frag;
        })(),
        expectedError: /autoProviders must be false/u,
      },
      {
        label: "elevated tools enabled",
        payload: buildValidVmOpenShellFragment({ elevated: { enabled: true } }),
        expectedError: /tools\.elevated\.enabled must be false/u,
      },
      {
        label: "omitted policy path",
        payload: buildValidVmOpenShellFragment({ openshellConfig: { policy: undefined } }),
        expectedError: /plugins\.entries\.openshell\.config\.policy/u,
      },
      {
        label: "hidden policy path",
        payload: buildValidVmOpenShellFragment({
          openshellConfig: { policy: "/home/node/.octogee/policy.yaml" },
        }),
        expectedError: /must not contain hidden segment/u,
      },
      {
        label: "smuggled inline secret inside fragment",
        payload: buildValidVmOpenShellFragment({
          openshellConfig: { apiKey: "sk-host-secret" },
        }),
        expectedError: /must not contain inline secrets or SecretRefs/u,
      },
      {
        label: "non-object JSON root",
        payload: ["not-an-object"],
        expectedError: /must be a JSON object/u,
      },
    ])("fails closed on Builder VM fragment with $label", ({ payload, expectedError }) => {
      const fragmentDir = mkdtempSync(path.join(tmpdir(), "octogee-vm-openshell-bad-"));
      const fragmentPath = path.join(fragmentDir, "openclaw-sandbox.json");
      writeFileSync(fragmentPath, JSON.stringify(payload, null, 2));

      const run = runPolicy(
        "isolated",
        { tools: { profile: "coding" } },
        {
          OCTOGEE_SANDBOX_BACKEND: "openshell",
          OCTOGEE_OPENSHELL_CONFIG_PATH: fragmentPath,
        },
      );
      try {
        expect(run.status).not.toBe(0);
        expect(run.stderr).toMatch(expectedError);
        expect(run.afterRaw).toBe(run.initialRaw);
      } finally {
        run.cleanup();
        rmSync(fragmentDir, { recursive: true, force: true });
      }
    });
  });

  describe("Shared Gateway (Barn) multi-tenant OpenShell convergence (applySharedPolicy)", () => {
    it("converges strict multi-tenant remote OpenShell with deterministic per-agent workspaces without granting exec", () => {
      const aliceCoach = "octogee-alice-coach";
      const aliceProject = "octogee-alice-proj-app-coach";
      const bobCoach = "octogee-bob-coach";
      const unmatched = "octogee-unmatched-route";

      const run = runPolicy(
        "shared",
        {
          agents: {
            defaults: {
              sandbox: { mode: "off", backend: "docker", scope: "shared", workspaceAccess: "none" },
            },
            list: [
              {
                id: aliceCoach,
                sandbox: { mode: "off", backend: "docker" },
                tools: {
                  elevated: { enabled: true },
                  exec: { host: "gateway" },
                },
              },
              { id: aliceProject, sandbox: { mode: "off" } },
              { id: bobCoach },
              { id: unmatched },
            ],
          },
          plugins: {
            entries: {
              openshell: {
                enabled: true,
                config: {
                  mode: "mirror",
                  workspace: "default",
                  autoProviders: true,
                  requireIsolatedWorkspace: false,
                },
              },
            },
          },
          tools: {
            elevated: { enabled: true },
            exec: { host: "gateway", mode: "full" },
          },
        },
        {
          ...VALID_SHARED_OPENSHELL_ENV,
          OCTOGEE_SHARED_OPENSHELL_COMMAND: "/usr/local/bin/openshell",
        },
      );

      try {
        expect(run.status, run.stderr).toBe(0);
        const out = run.config;

        expect(out.agents.defaults.sandbox).toEqual({
          mode: "all",
          backend: "openshell",
          scope: "agent",
          workspaceAccess: "rw",
        });

        for (const agent of out.agents.list) {
          expect(agent.sandbox).toBeUndefined();
          expect(agent.tools.exec).toBeUndefined();
        }

        const expectedAliceWs = expectedWorkspaceName(aliceCoach);
        const expectedAliceProjWs = expectedWorkspaceName(aliceProject);
        const expectedBobWs = expectedWorkspaceName(bobCoach);
        expect(new Set([expectedAliceWs, expectedAliceProjWs, expectedBobWs]).size).toBe(3);
        for (const ws of [expectedAliceWs, expectedAliceProjWs, expectedBobWs]) {
          expect(ws).toMatch(/^ocw-[a-f0-9]{15}$/u);
          expect(ws.length).toBe(19);
          expect(ws).not.toBe("default");
        }

        expect(out.plugins.entries.openshell).toEqual({
          enabled: true,
          config: {
            command: "/usr/local/bin/openshell",
            gatewayEndpoint: VALID_SHARED_OPENSHELL_ENV.OCTOGEE_SHARED_OPENSHELL_GATEWAY_ENDPOINT,
            mode: "remote",
            autoProviders: false,
            requireIsolatedWorkspace: true,
            policy: VALID_SHARED_OPENSHELL_ENV.OCTOGEE_SHARED_OPENSHELL_POLICY,
            from: VALID_SHARED_OPENSHELL_ENV.OCTOGEE_SHARED_OPENSHELL_IMAGE,
            agentOverrides: {
              [aliceCoach]: {
                workspace: expectedAliceWs,
                policy: VALID_SHARED_OPENSHELL_ENV.OCTOGEE_SHARED_OPENSHELL_POLICY,
                from: VALID_SHARED_OPENSHELL_ENV.OCTOGEE_SHARED_OPENSHELL_IMAGE,
                autoProviders: false,
              },
              [aliceProject]: {
                workspace: expectedAliceProjWs,
                policy: VALID_SHARED_OPENSHELL_ENV.OCTOGEE_SHARED_OPENSHELL_POLICY,
                from: VALID_SHARED_OPENSHELL_ENV.OCTOGEE_SHARED_OPENSHELL_IMAGE,
                autoProviders: false,
              },
              [bobCoach]: {
                workspace: expectedBobWs,
                policy: VALID_SHARED_OPENSHELL_ENV.OCTOGEE_SHARED_OPENSHELL_POLICY,
                from: VALID_SHARED_OPENSHELL_ENV.OCTOGEE_SHARED_OPENSHELL_IMAGE,
                autoProviders: false,
              },
            },
          },
        });
        expect(out.plugins.entries.openshell.config.workspace).toBeUndefined();
        expect(out.plugins.entries.openshell.config.agentOverrides[unmatched]).toBeUndefined();
        expect(out.plugins.allow).toContain("openshell");
        expect(out.plugins.allow).not.toContain("codex");
        expect(out.plugins.entries.codex).toEqual({ enabled: false });

        expect(out.tools.elevated).toEqual({ enabled: false });
        expect(out.tools.exec).toEqual({ mode: "deny" });
        expect(out.tools.subagents.tools.deny).toEqual(expect.arrayContaining(["exec", "process"]));
        expect(out.tools.allow).not.toContain("exec");
        expect(out.tools.deny).toContain("exec");
        expect(out.tools.deny).toEqual(expect.arrayContaining(FORBIDDEN_SHARED_ADMIN_TOOLS));
        expect(out.gateway.terminal).toEqual({ enabled: false });
        expect(out.commands).toMatchObject({
          bash: false,
          config: false,
          mcp: false,
          plugins: false,
          debug: false,
          restart: false,
        });

        const [aliceEntry, aliceProjEntry, bobEntry, unmatchedEntry] = out.agents.list;
        for (const customer of [aliceEntry, aliceProjEntry, bobEntry]) {
          expect(customer.tools.allow).not.toContain("exec");
          expect(customer.tools.deny).toContain("exec");
          expect(customer.tools.deny).toEqual(expect.arrayContaining(FORBIDDEN_SHARED_ADMIN_TOOLS));
        }
        expect(aliceEntry.tools.elevated).toEqual({ enabled: false });
        expect(aliceProjEntry.tools.deny).toContain("octogee_project_publish");

        expect(unmatchedEntry.tools.allow).toEqual(["session_status"]);
        expect(unmatchedEntry.tools.deny).toContain("exec");
        expect(unmatchedEntry.tools.deny).toEqual(
          expect.arrayContaining(FORBIDDEN_SHARED_ADMIN_TOOLS),
        );

        const second = run.rerun();
        expect(second.status, second.stderr).toBe(0);
        expect(second.stdout).toContain("skipped: already-set");
      } finally {
        run.cleanup();
      }
    });

    it("keeps legacy chart opt-in shell-free and removes managed defaults on rollback", () => {
      const run = runPolicy("shared", {
        agents: { list: [{ id: "octogee-alice-coach", tools: { allow: ["exec"] } }] },
        tools: { allow: ["exec"], exec: { host: "sandbox" } },
      }, {
        ...VALID_SHARED_OPENSHELL_ENV,
        OCTOGEE_SHARED_OPENSHELL_STAGED: "",
        OCTOGEE_SHARED_OPENSHELL_ENABLED: "true",
      });
      try {
        expect(run.status, run.stderr).toBe(0);
        expect(run.config.plugins.allow).toContain("openshell");
        expect(run.config.tools.exec.mode).toBe("deny");
        expect(run.config.agents.list[0].tools.allow).not.toContain("exec");
        const rollback = run.rerun({ OCTOGEE_SHARED_OPENSHELL_ENABLED: "" });
        expect(rollback.status, rollback.stderr).toBe(0);
        const config = JSON.parse(readFileSync(run.configPath, "utf8"));
        expect(config.plugins.entries.openshell).toBeUndefined();
        expect(config.agents.defaults.sandbox).toBeUndefined();
        expect(config.tools.deny).toContain("exec");
      } finally {
        run.cleanup();
      }
    });

    it("declaratively converges per-agent --from OS images from env and reverts removed agents to default", () => {
      const alice = "octogee-alice-coach";
      const bob = "octogee-bob-coach";
      const defaultV1 = "ghcr.io/octogee-ai/openshell-barn:ubuntu-24.04";
      const defaultV2 = "ghcr.io/octogee-ai/openshell-barn:ubuntu-24.04-v2";
      const pythonImg = "ghcr.io/octogee-ai/openshell-barn:python-3.12";
      const rustImg = "ghcr.io/octogee-ai/openshell-barn:rust-1.82";
      const allowlist = [defaultV1, defaultV2, pythonImg, rustImg].join(",");

      const run = runPolicy(
        "shared",
        {
          agents: { list: [{ id: alice }, { id: bob }] },
        },
        {
          ...VALID_SHARED_OPENSHELL_ENV,
          OCTOGEE_SHARED_OPENSHELL_IMAGE: defaultV1,
          OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST: allowlist,
          OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES: JSON.stringify({
            [alice]: pythonImg,
            [bob]: rustImg,
          }),
        },
      );
      try {
        expect(run.status, run.stderr).toBe(0);
        expect(run.config.plugins.entries.openshell.config.agentOverrides[alice].from).toBe(
          pythonImg,
        );
        expect(run.config.plugins.entries.openshell.config.agentOverrides[bob].from).toBe(rustImg);

        // Removing alice from OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES reverts alice to the default
        // image even though pythonImg remains allowlisted, while bob keeps its declared override.
        const removeAlice = run.rerun({
          OCTOGEE_SHARED_OPENSHELL_IMAGE: defaultV2,
          OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES: JSON.stringify({ [bob]: rustImg }),
        });
        expect(removeAlice.status, removeAlice.stderr).toBe(0);
        const afterRemoveAlice = JSON.parse(readFileSync(run.configPath, "utf8"));
        expect(afterRemoveAlice.plugins.entries.openshell.config.from).toBe(defaultV2);
        expect(afterRemoveAlice.plugins.entries.openshell.config.agentOverrides[alice].from).toBe(
          defaultV2,
        );
        expect(afterRemoveAlice.plugins.entries.openshell.config.agentOverrides[bob].from).toBe(
          rustImg,
        );

        // Clearing OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES reverts all agents to default.
        const clearAll = run.rerun({
          OCTOGEE_SHARED_OPENSHELL_IMAGE: defaultV2,
          OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES: "",
        });
        expect(clearAll.status, clearAll.stderr).toBe(0);
        const afterClear = JSON.parse(readFileSync(run.configPath, "utf8"));
        expect(afterClear.plugins.entries.openshell.config.agentOverrides[alice].from).toBe(
          defaultV2,
        );
        expect(afterClear.plugins.entries.openshell.config.agentOverrides[bob].from).toBe(
          defaultV2,
        );
      } finally {
        run.cleanup();
      }
    });

    it("ignores pre-existing openclaw.json per-agent from overrides whether allowlist is set or unset, while failing closed on disallowed env overrides", () => {
      const alice = "octogee-alice-coach";
      const bob = "octogee-bob-coach";
      const defaultImg = VALID_SHARED_OPENSHELL_ENV.OCTOGEE_SHARED_OPENSHELL_IMAGE;
      const allowlistedImg = "ghcr.io/octogee-ai/openshell-barn:python-3.12";

      const run = runPolicy(
        "shared",
        {
          agents: { list: [{ id: alice }, { id: bob }] },
          plugins: {
            entries: {
              openshell: {
                enabled: true,
                config: {
                  from: defaultImg,
                  agentOverrides: {
                    [alice]: { from: allowlistedImg },
                    [bob]: { from: "ghcr.io/untrusted/attacker:latest" },
                  },
                },
              },
            },
          },
        },
        {
          ...VALID_SHARED_OPENSHELL_ENV,
          OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST: [defaultImg, allowlistedImg].join(","),
        },
      );
      try {
        expect(run.status, run.stderr).toBe(0);
        expect(run.config.plugins.entries.openshell.config.agentOverrides[alice].from).toBe(
          defaultImg,
        );
        expect(run.config.plugins.entries.openshell.config.agentOverrides[bob].from).toBe(
          defaultImg,
        );

        const explicitDisallowed = run.rerun({
          OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST: [defaultImg].join(","),
          OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES: JSON.stringify({ [alice]: allowlistedImg }),
        });
        expect(explicitDisallowed.status).not.toBe(0);
        expect(explicitDisallowed.stderr).toContain("not in OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST");
      } finally {
        run.cleanup();
      }
    });

    it.each([
      {
        label: "missing OCTOGEE_SHARED_OPENSHELL_GATEWAY_ENDPOINT",
        env: { ...VALID_SHARED_OPENSHELL_ENV, OCTOGEE_SHARED_OPENSHELL_GATEWAY_ENDPOINT: "" },
        expectedError: /OCTOGEE_SHARED_OPENSHELL_GATEWAY_ENDPOINT/u,
      },
      {
        label: "missing OCTOGEE_SHARED_OPENSHELL_POLICY",
        env: { ...VALID_SHARED_OPENSHELL_ENV, OCTOGEE_SHARED_OPENSHELL_POLICY: "" },
        expectedError: /OCTOGEE_SHARED_OPENSHELL_POLICY/u,
      },
      {
        label: "missing OCTOGEE_SHARED_OPENSHELL_IMAGE",
        env: { ...VALID_SHARED_OPENSHELL_ENV, OCTOGEE_SHARED_OPENSHELL_IMAGE: "" },
        expectedError: /OCTOGEE_SHARED_OPENSHELL_IMAGE/u,
      },
      {
        label: "relative policy path",
        env: { ...VALID_SHARED_OPENSHELL_ENV, OCTOGEE_SHARED_OPENSHELL_POLICY: "openshell/policy.yaml" },
        expectedError: /single-line absolute path/u,
      },
      {
        label: "hidden dot-directory in policy path",
        env: {
          ...VALID_SHARED_OPENSHELL_ENV,
          OCTOGEE_SHARED_OPENSHELL_POLICY: "/home/node/.octogee/policy.yaml",
        },
        expectedError: /must not contain hidden segment/u,
      },
      {
        label: "hidden policy filename",
        env: {
          ...VALID_SHARED_OPENSHELL_ENV,
          OCTOGEE_SHARED_OPENSHELL_POLICY: "/etc/octogee/.policy.yaml",
        },
        expectedError: /must not contain hidden segment/u,
      },
      {
        label: "parent directory traversal in policy path",
        env: {
          ...VALID_SHARED_OPENSHELL_ENV,
          OCTOGEE_SHARED_OPENSHELL_POLICY: "/etc/octogee/../secrets/policy.yaml",
        },
        expectedError: /parent directory traversal/u,
      },
      {
        label: "forbidden default shared workspace env var",
        env: {
          ...VALID_SHARED_OPENSHELL_ENV,
          OCTOGEE_SHARED_OPENSHELL_WORKSPACE: "default",
        },
        expectedError: /OCTOGEE_SHARED_OPENSHELL_WORKSPACE is forbidden/u,
      },
      {
        label: "forbidden mirror mode env var",
        env: {
          ...VALID_SHARED_OPENSHELL_ENV,
          OCTOGEE_SHARED_OPENSHELL_MODE: "mirror",
        },
        expectedError: /requires mode "remote"/u,
      },
      {
        label: "forbidden autoProviders=true env var",
        env: {
          ...VALID_SHARED_OPENSHELL_ENV,
          OCTOGEE_SHARED_OPENSHELL_AUTO_PROVIDERS: "true",
        },
        expectedError: /requires autoProviders=false/u,
      },
      {
        label: "per-agent image not in allowlist",
        env: {
          ...VALID_SHARED_OPENSHELL_ENV,
          OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST: VALID_SHARED_OPENSHELL_ENV.OCTOGEE_SHARED_OPENSHELL_IMAGE,
          OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES: JSON.stringify({
            "octogee-alice-coach": "ghcr.io/unapproved/image:latest",
          }),
        },
        expectedError: /not in OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST/u,
      },
      {
        label: "leading-dash image injection",
        env: {
          ...VALID_SHARED_OPENSHELL_ENV,
          OCTOGEE_SHARED_OPENSHELL_IMAGE: "--privileged",
        },
        expectedError: /must not start with "-"/u,
      },
    ])("fails closed on Shared Barn with $label", ({ env, expectedError }) => {
      const run = runPolicy(
        "shared",
        { agents: { list: [{ id: "octogee-alice-coach" }] } },
        env,
      );
      try {
        expect(run.status).not.toBe(0);
        expect(run.stderr).toMatch(expectedError);
        expect(run.afterRaw).toBe(run.initialRaw);
      } finally {
        run.cleanup();
      }
    });

    it("rejects the 'default' workspace name in validateOpenShellWorkspaceName", () => {
      const probe = spawnSync(
        process.execPath,
        [
          "--input-type=module",
          "-e",
          `import { validateOpenShellWorkspaceName, deriveSharedOpenShellWorkspaceName } from ${JSON.stringify(policyScript)};
           const derived = deriveSharedOpenShellWorkspaceName("octogee-alice-coach");
           let rejectedDefault = false;
           try {
             validateOpenShellWorkspaceName("default", { rejectDefault: true });
           } catch (err) {
             rejectedDefault = /"default" is forbidden/.test(err.message);
           }
           console.log(JSON.stringify({ derived, rejectedDefault }));`,
        ],
        { encoding: "utf8" },
      );
      expect(probe.status, probe.stderr).toBe(0);
      const result = JSON.parse(probe.stdout) as { derived: string; rejectedDefault: boolean };
      expect(result.derived).toBe(expectedWorkspaceName("octogee-alice-coach"));
      expect(result.rejectedDefault).toBe(true);
    });
  });

  describe("octogee_openshell_egress_request isolated-only capability gating", () => {
    it("excludes the egress approval tool from shared workflow tools and denies it on Shared gateways", () => {
      const probe = spawnSync(
        process.execPath,
        [
          "--input-type=module",
          "-e",
          `import { OCTOGEE_WORKFLOW_TOOLS, USER_CODE_DENIED_TOOLS } from ${JSON.stringify(policyScript)};
           console.log(JSON.stringify({
             inWorkflow: OCTOGEE_WORKFLOW_TOOLS.includes("octogee_openshell_egress_request"),
             inUserDenied: USER_CODE_DENIED_TOOLS.includes("octogee_openshell_egress_request"),
           }));`,
        ],
        { encoding: "utf8" },
      );
      expect(probe.status, probe.stderr).toBe(0);
      expect(JSON.parse(probe.stdout)).toEqual({ inWorkflow: false, inUserDenied: true });

      const run = runPolicy("shared", {
        agents: {
          list: [
            { id: "octogee-alice-coach" },
            { id: "octogee-alice-proj-app-coach" },
          ],
        },
      });
      try {
        expect(run.status).toBe(0);
        const cfg = run.config as {
          tools: { allow?: string[]; deny?: string[] };
          agents: { list: Array<{ id: string; tools: { allow?: string[]; deny?: string[] } }> };
        };
        expect(cfg.tools.deny).toContain("octogee_openshell_egress_request");
        expect(cfg.tools.allow).not.toContain("octogee_openshell_egress_request");
        for (const agent of cfg.agents.list) {
          expect(agent.tools.deny).toContain("octogee_openshell_egress_request");
          expect(agent.tools.allow).not.toContain("octogee_openshell_egress_request");
        }
      } finally {
        run.cleanup();
      }
    });

    it("grants octogee_openshell_egress_request on isolated gateways only while OpenShell is enabled and withdraws it on disable", () => {
      const dir = mkdtempSync(path.join(tmpdir(), "octogee-os-egress-"));
      try {
        const fragmentPath = path.join(dir, "openclaw-sandbox.json");
        writeFileSync(
          fragmentPath,
          JSON.stringify(
            buildValidVmOpenShellFragment({
              openshellConfig: {
                gateway: "openshell",
                gatewayEndpoint: "https://127.0.0.1:17670",
              },
            }),
          ),
        );
        const enabledRun = runPolicy("isolated", {}, {
          OCTOGEE_SANDBOX_BACKEND: "openshell",
          OCTOGEE_OPENSHELL_CONFIG_PATH: fragmentPath,
        });
        let enabledCfg: Record<string, unknown>;
        try {
          expect(enabledRun.status, enabledRun.stderr).toBe(0);
          enabledCfg = enabledRun.config as Record<string, unknown>;
          const tools = enabledCfg.tools as { alsoAllow?: string[]; allow?: string[] };
          const granted = [...(tools.allow ?? []), ...(tools.alsoAllow ?? [])];
          expect(granted).toContain("octogee_openshell_egress_request");
        } finally {
          enabledRun.cleanup();
        }

        const withdrawnRun = runPolicy("isolated", enabledCfg, {});
        try {
          expect(withdrawnRun.status, withdrawnRun.stderr).toBe(0);
          const tools = (withdrawnRun.config as { tools: { alsoAllow?: string[]; allow?: string[] } }).tools;
          const granted = [...(tools.allow ?? []), ...(tools.alsoAllow ?? [])];
          expect(granted).not.toContain("octogee_openshell_egress_request");
        } finally {
          withdrawnRun.cleanup();
        }
      } finally {
        rmSync(dir, { recursive: true, force: true });
      }
    });
  });
});
