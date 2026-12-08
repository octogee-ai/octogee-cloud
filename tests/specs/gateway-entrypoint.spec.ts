import { describe, expect, it } from "vitest";
import { spawnSync } from "node:child_process";
import { lstatSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, readlinkSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";

const repoRoot = path.resolve(__dirname, "../..");
const tsxLoader = path.join(repoRoot, "gateway-supervisor/node_modules/tsx/dist/loader.mjs");
const bootModule = path.join(repoRoot, "gateway-supervisor/lib/boot-phases/index.ts");
const bootPhasesDir = path.join(repoRoot, "gateway-supervisor/lib/boot-phases");

const entrypoint = readFileSync(path.join(repoRoot, "gateway/entrypoint.sh"), "utf8");
const bootIndexFile = readFileSync(path.join(bootPhasesDir, "index.ts"), "utf8");
const bootIndex = bootIndexFile.slice(bootIndexFile.indexOf("export async function runGatewayBoot"));
const envAndClass = readFileSync(path.join(bootPhasesDir, "env-and-class.ts"), "utf8");
const workspaceFs = readFileSync(path.join(bootPhasesDir, "workspace-fs.ts"), "utf8");
const identityAndRestore = readFileSync(path.join(bootPhasesDir, "identity-and-restore.ts"), "utf8");
const preBootConfig = readFileSync(path.join(bootPhasesDir, "pre-boot-config.ts"), "utf8");
const processSupervisor = readFileSync(path.join(bootPhasesDir, "process-supervisor.ts"), "utf8");
const bootTypes = readFileSync(path.join(bootPhasesDir, "types.ts"), "utf8");

const allBootSources = [
  entrypoint,
  readFileSync(path.join(repoRoot, "gateway-supervisor/entrypoints/gateway-boot.ts"), "utf8"),
  ...readdirSync(bootPhasesDir)
    .filter((name) => name.endsWith(".ts"))
    .sort()
    .map((name) => readFileSync(path.join(bootPhasesDir, name), "utf8")),
].join("\n");

const fleetController = readFileSync(
  path.join(repoRoot, "gateway-supervisor/entrypoints/provisioner.ts"),
  "utf8",
);
const gatewayDeployment = readFileSync(
  path.join(repoRoot, "charts/octogee-gateway/templates/deployment.yaml"),
  "utf8",
);
const gatewayValues = readFileSync(
  path.join(repoRoot, "charts/octogee-gateway/values.yaml"),
  "utf8",
);

function runTsxEval(script: string, env: NodeJS.ProcessEnv = process.env) {
  return spawnSync(
    process.execPath,
    ["--import", tsxLoader, "--input-type=module", "-e", script, bootModule],
    { encoding: "utf8", env, timeout: 10_000 },
  );
}

describe("gateway/entrypoint.sh — no permanent platform persona", () => {
  it("does not bootstrap a bot, PAT, operator agent id, or ops workspace", () => {
    expect(allBootSources).not.toMatch(/bootstrap-mac-ops|MAC_OPS|MM_BOT_USERNAME/);
    expect(allBootSources).not.toMatch(/OPERATOR_AGENT_(?:ID|SLUG)|octogee-ops-/);
    expect(allBootSources).not.toMatch(/workspace\/ops/);
  });
});

describe("User plugin-root preparation", () => {
  it("retires config-adjacent aliases without touching their runtime targets", () => {
    const root = mkdtempSync(path.join(tmpdir(), "plugin-roots-"));
    try {
      const config = path.join(root, "system_config");
      mkdirSync(config);
      for (const name of ["npm", "extensions"]) {
        mkdirSync(path.join(root, name));
        writeFileSync(path.join(root, name, "retained"), name);
        symlinkSync(path.join(root, name), path.join(config, name));
      }
      const run = preparePluginRoots(root);
      expect(run.status, run.stderr).toBe(0);
      for (const name of ["npm", "extensions"]) {
        expect(lstatSync(path.join(config, name), { throwIfNoEntry: false })).toBeUndefined();
        expect(readFileSync(path.join(root, name, "retained"), "utf8")).toBe(name);
      }
    } finally { rmSync(root, { recursive: true, force: true }); }
  });

  it("refuses an unrecognized alias without replacing or following it", () => {
    const root = mkdtempSync(path.join(tmpdir(), "plugin-roots-"));
    try {
      const config = path.join(root, "system_config"), unowned = path.join(root, "user-plugins");
      mkdirSync(config);
      mkdirSync(unowned);
      writeFileSync(path.join(unowned, "retained"), "user data");
      symlinkSync(unowned, path.join(config, "npm"));
      const run = preparePluginRoots(root);
      expect(run.status).not.toBe(0);
      expect(readlinkSync(path.join(config, "npm"))).toBe(unowned);
      expect(readFileSync(path.join(unowned, "retained"), "utf8")).toBe("user data");
    } finally { rmSync(root, { recursive: true, force: true }); }
  });
});

const PREPARE_PLUGIN_ROOTS_SCRIPT = `
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const env = { ...process.env };
const deps = mod.createDefaultBootDeps({ env, log: (msg) => console.log(msg) });
try {
  await mod.prepareCanonicalPluginRoots(deps, {
    gatewayClass: "isolated",
    openclawDir: env.OPENCLAW_DIR,
    openclawConfigPath: env.OPENCLAW_CONFIG_PATH,
  });
} catch (error) {
  if (error instanceof mod.BootExit) process.exit(error.exitCode);
  throw error;
}
`;

function preparePluginRoots(root: string) {
  spawnSync("git", ["init", "-q", path.join(root, "system_config")], { stdio: "ignore" });
  return runTsxEval(PREPARE_PLUGIN_ROOTS_SCRIPT, {
    ...process.env,
    GATEWAY_CLASS_EFFECTIVE: "isolated",
    OPENCLAW_DIR: root,
    OPENCLAW_CONFIG_PATH: path.join(root, "system_config", "openclaw.json"),
  });
}

describe("Gateway startup state authority", () => {
  const STATE_AUTHORITY_SCRIPT = `
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const env = { ...process.env };
const deps = mod.createDefaultBootDeps({ env });
mod.prepareBaseEnvAndValidate(deps);
process.stdout.write(JSON.stringify({ state: env.OPENCLAW_STATE_DIR, config: env.OPENCLAW_CONFIG_PATH }));
`;

  it.each([undefined, "/unexpected-state"])("pins preparation children to the canonical state when inherited state is %s", (inheritedState) => {
    const configPath = "/home/node/.openclaw/system_config/openclaw.json";
    const env: NodeJS.ProcessEnv = {
      ...process.env,
      GATEWAY_CLASS: "isolated",
      GATEWAY_RUNTIME_KIND: "",
      OPENCLAW_CONFIG_PATH: configPath,
    };
    if (inheritedState === undefined) delete env.OPENCLAW_STATE_DIR;
    else env.OPENCLAW_STATE_DIR = inheritedState;
    const run = runTsxEval(STATE_AUTHORITY_SCRIPT, env);
    expect(run.status, run.stderr).toBe(0);
    expect(JSON.parse(run.stdout)).toEqual({ state: "/home/node/.openclaw", config: configPath });
  });
});

describe("gateway-boot — identity-pure boot (GATEWAY-SIMPLE-ROLL-SPEC)", () => {
  it("consults no roll, fleet, or boot-transaction state anywhere in boot", () => {
    expect(allBootSources).not.toMatch(/system-config-roll-boot/);
    expect(allBootSources).not.toMatch(/system-config-boot-transaction/);
    expect(allBootSources).not.toMatch(/system-config-status-server/);
    expect(allBootSources).not.toMatch(/SYSTEM_CONFIG_BOOT_ROLE/);
    expect(allBootSources).not.toMatch(/boot-accepted/);
    expect(allBootSources).not.toMatch(/source-frozen|target-candidate/);
    expect(allBootSources).not.toMatch(/GATEWAY_REVISION_ID/);
  });

  it("restores owner-bound runtime system_config before OpenClaw starts", () => {
    const restoreIdx = bootIndex.indexOf("restoreOrSeedRuntimeState");
    const openclawStartIdx = bootIndex.indexOf("startOpenClawRuntime");
    expect(restoreIdx).toBeGreaterThan(-1);
    expect(openclawStartIdx).toBeGreaterThan(-1);
    expect(restoreIdx).toBeLessThan(openclawStartIdx);
    expect(bootTypes).toContain("/octogee/scripts/entrypoints/system-config-restore.ts");
  });

  it("recovers an earlier gateway container's locks once OpenClaw's config path is set and before any step can take them", () => {
    const configIdx = bootIndex.indexOf("configureRuntimeEnv");
    const recoverIdx = bootIndex.indexOf("claimEphemeralWriterAndRecoverLocks");
    expect(configIdx).toBeGreaterThan(-1);
    expect(recoverIdx).toBeGreaterThan(configIdx);
    for (const later of [
      "restoreOrSeedRuntimeState",
      "prepareCanonicalPluginRoots",
      "runPreBootConfigPatches",
      "startOpenClawRuntime",
    ]) {
      expect(bootIndex.indexOf(later)).toBeGreaterThan(recoverIdx);
    }
    expect(identityAndRestore).toContain("BOOT_ENTRYPOINTS.recoverLocks");
    expect(identityAndRestore).toContain("GATEWAY_CLASS: gatewayClass");
  });

  it("hydrates the configured user credential after restore and before OpenClaw", () => {
    const restoreIdx = identityAndRestore.indexOf("BOOT_ENTRYPOINTS.systemConfigRestore");
    const hydrateIdx = identityAndRestore.indexOf("BOOT_ENTRYPOINTS.configuredUserBootstrap");
    expect(hydrateIdx).toBeGreaterThan(restoreIdx);
    expect(bootIndex.indexOf("restoreOrSeedRuntimeState")).toBeLessThan(
      bootIndex.indexOf("startOpenClawRuntime"),
    );
  });

  it("quarantines persisted shared gateway user cron host-execution rows before OpenClaw starts", () => {
    expect(bootTypes).toContain("/octogee/gateway/quarantine-user-cron-jobs.mjs");
    expect(preBootConfig).toContain("deps.paths.quarantineUserCronJobs");
    expect(bootIndex.indexOf("runPreBootConfigPatches")).toBeLessThan(
      bootIndex.indexOf("startOpenClawRuntime"),
    );
  });

  it("gates system_config restore on non-shared class and explicit user slug", () => {
    expect(identityAndRestore).toMatch(/options\.gatewayClass === GATEWAY_CLASS_SHARED/);
    expect(identityAndRestore).toContain("${options.builderSlug}");
  });

  it("reads the user identity from the broker before any owner-scoped pre-boot step", () => {
    const identityIdx = bootIndex.indexOf("resolveUserIdentity");
    expect(identityIdx).toBeGreaterThan(-1);
    expect(identityIdx).toBeLessThan(bootIndex.indexOf("writeGiteaSshConfig"));
    expect(identityIdx).toBeLessThan(bootIndex.indexOf("restoreOrSeedRuntimeState"));
    expect(identityAndRestore).toContain("BOOT_ENTRYPOINTS.userIdentity");
    expect(identityAndRestore).toContain("IDENTITY_FATAL_EXIT");
    expect(allBootSources).not.toMatch(/GATEWAY_BUILDER_SLUG|GATEWAY_OWNER_UID/);
    expect(allBootSources).not.toMatch(/UNOWNED_OPERATOR_PREWARM/);
  });

  it("retries restore and hydration against the data plane without exiting", () => {
    expect(identityAndRestore).toContain("runUntilSuccess");
    expect(identityAndRestore).toContain("BOOT_ENTRYPOINTS.systemConfigRestore");
    expect(identityAndRestore).toContain("BOOT_ENTRYPOINTS.configuredUserBootstrap");
    expect(identityAndRestore).toContain("deps.sleep(retryDelayMs");
  });

  it("restores the user PostgreSQL identity before OpenClaw", () => {
    const hydrateIdx = identityAndRestore.indexOf("BOOT_ENTRYPOINTS.configuredUserBootstrap");
    const runtimeRestoreIdx = identityAndRestore.indexOf("BOOT_ENTRYPOINTS.isolatedRuntimeStateRestore");
    expect(runtimeRestoreIdx).toBeGreaterThan(hydrateIdx);
    expect(bootIndex.indexOf("restoreOrSeedRuntimeState")).toBeLessThan(
      bootIndex.indexOf("startOpenClawRuntime"),
    );
  });

  it("lands recorded PostgreSQL agent anchors after the runtime-state restore and before OpenClaw", () => {
    const runtimeRestoreIdx = identityAndRestore.indexOf("BOOT_ENTRYPOINTS.isolatedRuntimeStateRestore");
    const anchorIdx = identityAndRestore.indexOf("BOOT_ENTRYPOINTS.agentAnchorRestore");
    expect(anchorIdx).toBeGreaterThan(runtimeRestoreIdx);
    expect(bootIndex.indexOf("restoreOrSeedRuntimeState")).toBeLessThan(
      bootIndex.indexOf("startOpenClawRuntime"),
    );
  });

  it("starts the probed runner plane only after the actual OpenClaw process", () => {
    const restoreIdx = bootIndex.indexOf("restoreOrSeedRuntimeState");
    const openclawIdx = bootIndex.indexOf("startOpenClawRuntime");
    const auxIdx = bootIndex.indexOf("startAuxiliaryRunners");
    expect(auxIdx).toBeGreaterThan(restoreIdx);
    expect(auxIdx).toBeGreaterThan(openclawIdx);
    expect(gatewayDeployment).toMatch(/startupProbe:[\s\S]*?path:\s*\/startup-ready[\s\S]*?port:\s*\{\{ \.Values\.env\.fleetControllerPort/);
    expect(gatewayValues).toMatch(
      /startup:\s+initialDelaySeconds:\s*15\s+periodSeconds:\s*10\s+failureThreshold:\s*60/,
    );
  });

  it("prepares canonical plugin roots before Native startup", () => {
    const restoreIdx = bootIndex.indexOf("restoreOrSeedRuntimeState");
    const pluginRootsIdx = bootIndex.indexOf("prepareCanonicalPluginRoots");
    const openclawIdx = bootIndex.indexOf("startOpenClawRuntime");
    const auxIdx = bootIndex.indexOf("startAuxiliaryRunners");

    expect(pluginRootsIdx).toBeGreaterThan(restoreIdx);
    expect(pluginRootsIdx).toBeLessThan(openclawIdx);
    expect(pluginRootsIdx).toBeLessThan(auxIdx);
    expect(workspaceFs).toContain('CANONICAL_RUNTIME_ROOTS = ["npm", "extensions"]');
    expect(workspaceFs).toContain('".git", "info", "exclude"');
    expect(workspaceFs).toContain('"ls-files"');
    expect(workspaceFs).toContain("deps.fs.mkdtemp");
    expect(workspaceFs).toContain("deps.fs.rename(runtimeRoot");
    expect(workspaceFs).not.toMatch(/deps\.fs\.rm\(runtimeRoot/);
  });

  it("keeps one supervised config watcher for isolated gateways", () => {
    expect(processSupervisor.match(/name:\s*"system-config-watch"/g)).toHaveLength(1);
    expect(processSupervisor).toContain("BOOT_ENTRYPOINTS.systemConfigWatch");
  });

  it("claims the user identity before any owner-scoped pre-boot step and never boots unclaimed", () => {
    expect(identityAndRestore).toContain("IDENTITY_FATAL_EXIT = 2");
    expect(allBootSources).not.toMatch(/STANDBY|OVERLAY_GATE|await-overlay/);
    expect(bootIndex.indexOf("resolveUserIdentity")).toBeLessThan(
      bootIndex.indexOf("cleanUserProjectPlaceholders"),
    );
    expect(bootIndex.indexOf("resolveUserIdentity")).toBeLessThan(
      bootIndex.indexOf("writeGiteaSshConfig"),
    );
    expect(bootIndex.indexOf("resolveUserIdentity")).toBeLessThan(
      bootIndex.indexOf("restoreOrSeedRuntimeState"),
    );
  });

  it("stamps a claimed boot's overlay after its config is composed and before OpenClaw starts", () => {
    const runtimeDirsIdx = preBootConfig.indexOf("BOOT_ENTRYPOINTS.ensureConfiguredAgentRuntimeDirs");
    const markIdx = preBootConfig.indexOf("mark-overlay-applied");
    expect(markIdx).toBeGreaterThan(runtimeDirsIdx);
    expect(bootIndex.indexOf("runPreBootConfigPatches")).toBeLessThan(
      bootIndex.indexOf("startOpenClawRuntime"),
    );
  });

  it("starts OpenClaw before the durable watcher and auxiliary runners", () => {
    expect(bootIndex.indexOf("startAuxiliaryRunners")).toBeGreaterThan(
      bootIndex.indexOf("startOpenClawRuntime"),
    );
    expect(processSupervisor).toContain("OpenClaw gateway healthy; starting auxiliary runners");
  });

  it("delegates the user OpenClaw process to the hold-capable surge supervisor", () => {
    const supervisorIdx = processSupervisor.indexOf('name: "surge-openclaw-supervisor"');
    const directStartIdx = processSupervisor.indexOf('"gateway", "run", "--bind", "lan", "--port", "18789"');
    expect(supervisorIdx).toBeGreaterThan(-1);
    expect(directStartIdx).toBeGreaterThan(supervisorIdx);
    const userBranch = processSupervisor.slice(supervisorIdx, directStartIdx);
    expect(userBranch).not.toContain("waitForSharedOpenClawHealthy");
    expect(allBootSources).not.toContain("OPENCLAW_SKIP_CHANNELS");
  });

  it("does not launch OpenClaw validation, Doctor, checkpoint, or session migration CLIs during boot", () => {
    expect(allBootSources).not.toContain("openclaw config validate");
    expect(allBootSources).not.toContain("openclaw secrets audit");
    expect(allBootSources).not.toContain("openclaw doctor");
    expect(allBootSources).not.toContain("system-config-checkpoint.ts");
    expect(allBootSources).not.toContain("OPENCLAW_SESSION_SQLITE_MIGRATION_MODE");
  });

  it("hardens the active config unconditionally — no role-dependent permission arms", () => {
    expect(preBootConfig).toContain("deps.fs.chmod(options.openclawConfigPath, 0o600)");
    expect(preBootConfig).toContain('deps.log("File permissions hardened")');
    expect(preBootConfig).not.toMatch(/SYSTEM_CONFIG_BOOT_ROLE/);
  });

  it("runs pre-boot env patches without requiring the removed Firebase SA key", () => {
    expect(preBootConfig).toContain("BOOT_ENTRYPOINTS.preBootConfig");
    expect(allBootSources).not.toMatch(/SA_KEY_PATH/);
    expect(allBootSources).not.toMatch(/octogee-test-sa-key\.json/);
  });
});

describe("gateway-boot — isolated-only user runtime", () => {
  it("rejects retired user gateway classes and profiles", () => {
    expect(envAndClass).toContain("GATEWAY_CLASS must be shared or isolated");
    expect(envAndClass).toContain("GATEWAY_PROFILE must be standard or isolated");
    expect(allBootSources).not.toMatch(/shared\|user\|operator|standard\|user\|operator/);
  });

  it("loads the native-agent bootstrap only for isolated gateways without weakening Agent policy", () => {
    expect(processSupervisor).toMatch(
      /gatewayClass === GATEWAY_CLASS_ISOLATED && deps\.fs\.isFile\(deps\.paths\.stampClaudeFirstRun\)/,
    );
    expect(allBootSources).not.toMatch(/apply-isolated-codex-sandbox\.mjs/);
    expect(allBootSources).not.toMatch(/apply-operator-codex-sandbox\.mjs/);
    expect(allBootSources).not.toMatch(/operator\.env/);
  });

  it("converges user GitHub auth and defers native runtime stamping", () => {
    expect(processSupervisor).toContain('name: "github-cli-auth"');
    expect(bootTypes).toContain("/octogee/scripts/entrypoints/github-cli-auth-hydrate.ts");
    expect(processSupervisor.indexOf("stampClaudeFirstRun")).toBeGreaterThan(
      processSupervisor.indexOf("OpenClaw gateway healthy"),
    );
  });
});

describe("gateway-boot — supervised in-pod runners + metrics", () => {
  it("routes only non-code auxiliary runners through supervise-runner on user gateways", () => {
    const runners: Array<[string, string]> = [
      ["fleet-controller", "5_000"],
      ["byosub-syncback", "30_000"],
      ["isolated-toolchain-hydrator", "30_000"],
    ];
    for (const [runner, restartDelay] of runners) {
      expect(processSupervisor).toMatch(
        new RegExp(`name:\\s*"${runner}",\\s*restartDelayMs:\\s*${restartDelay}`),
      );
    }
  });

  it("does not start the Firebase-backed local provisioner in gateway pods", () => {
    expect(allBootSources).not.toMatch(/name:\s*"provisioner"/);
    expect(allBootSources).not.toMatch(/entrypoints\/local-provisioner\.ts/);
  });

  it("never starts site-build-api inside the credential-bearing gateway container", () => {
    expect(allBootSources).not.toMatch(/name:\s*"site-build"/);
    expect(processSupervisor).toContain("site-build-api disabled");
  });

  it("never starts the retired in-gateway preview proxy", () => {
    expect(allBootSources).not.toMatch(/name:\s*"preview-proxy"/);
  });

  it("starts the always-on runner-metrics-exporter", () => {
    expect(bootTypes).toContain("/octogee/scripts/entrypoints/runner-metrics-exporter.ts");
    expect(processSupervisor).toContain("startMetricsExporter");
  });

  it("superviseRunner keeps a thin guard so a dead supervisor restarts", () => {
    expect(processSupervisor).toContain("BOOT_ENTRYPOINTS.superviseRunner");
    expect(processSupervisor).toContain("--restart-delay-ms=${spec.restartDelayMs}");
    expect(processSupervisor).toContain("while (!shuttingDown)");
  });

  it("forwards SIGTERM to children and joins OpenClaw before returning its status", () => {
    expect(processSupervisor).toContain('deps.signals.on("SIGTERM", onSignal)');
    expect(processSupervisor).toContain('deps.signals.on("SIGINT", onSignal)');
    expect(processSupervisor).toContain("primary.waitForExit().then((code) => resolveShutdown(code))");
    expect(gatewayDeployment).toMatch(/kind:\s*Deployment/);
    expect(gatewayDeployment).not.toMatch(/restartPolicy:\s*(?:Never|OnFailure)/);
  });
});

describe("gateway-boot — a dead OpenClaw process exits the shared container", () => {
  it("waits on the OpenClaw PID after the runners start and leaves isolated pods on the supervisor", () => {
    expect(processSupervisor).toContain("exitWhenOpenClawDies(deps, supervisor, openclaw)");
    expect(bootIndex.indexOf("awaitLifecycleExit")).toBeGreaterThan(
      bootIndex.indexOf("startAuxiliaryRunners"),
    );
  });

  it("runs the same pre-stop flush the kubelet path runs before exiting", () => {
    expect(bootTypes).toContain("DEFAULT_PRESTOP_FLUSH_TIMEOUT_MS = 10_000");
    expect(bootTypes).toContain("/octogee/scripts/entrypoints/prestop-flush.ts");
    expect(processSupervisor).toContain("BOOT_ENTRYPOINTS.prestopFlush");
    expect(gatewayDeployment).toMatch(/timeout \{\{ \.Values\.preStopFlush\.timeoutSeconds \| default 10 \}\}s [^\n]*prestop-flush\.ts/);
  });

  describe("exitWhenOpenClawDies (child-process harness)", () => {
    it("exits the container with OpenClaw's status after logging FATAL and flushing", () => {
      const run = runExitWhenOpenClawDies({ childExit: "kill -ABRT $$", flushExit: 0 });
      expect(run.status).toBe(134);
      expect(run.stdout).toContain("FATAL: OpenClaw gateway process exited (status=134)");
      expect(run.stdout).toContain("exiting container so Kubernetes restarts it");
      expect(run.stdout).toContain("flush-ran");
      expect(run.stdout.indexOf("FATAL")).toBeLessThan(run.stdout.indexOf("flush-ran"));
    });

    it("never exits 0 on a clean OpenClaw exit, so Kubernetes still records a failure", () => {
      const run = runExitWhenOpenClawDies({ childExit: "exit 0", flushExit: 0 });
      expect(run.status).toBe(1);
      expect(run.stdout).toContain("FATAL: OpenClaw gateway process exited (status=1)");
    });

    it("logs a failed flush and still exits with OpenClaw's status", () => {
      const run = runExitWhenOpenClawDies({ childExit: "exit 7", flushExit: 3 });
      expect(run.status).toBe(7);
      expect(run.stdout).toContain("prestop-flush failed (exit 3)");
    });
  });
});

const EXIT_WHEN_OPENCLAW_DIES_HARNESS = `
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const env = { ...process.env };
const deps = mod.createDefaultBootDeps({
  env,
  paths: { ...mod.createDefaultBootPaths(env), bundledRunner: env.TEST_FLUSH_RUNNER },
  log: (msg) => console.log("[entrypoint] " + msg),
});
const supervisor = mod.createProcessSupervisor(deps);
const child = deps.spawn.spawnBackground("/bin/sh", ["-c", env.TEST_CHILD_EXIT], { env });
supervisor.trackChild(child);
supervisor.setPrimaryOpenClaw(child);
const status = await mod.exitWhenOpenClawDies(deps, supervisor, child);
supervisor.dispose();
process.exit(status);
`;

function runExitWhenOpenClawDies(input: { childExit: string; flushExit: number }) {
  const dir = mkdtempSync(path.join(tmpdir(), "openclaw-exit-"));
  try {
    const flush = path.join(dir, "flush.sh");
    writeFileSync(flush, `#!/bin/sh\necho flush-ran\nexit ${input.flushExit}\n`, { mode: 0o755 });
    const result = runTsxEval(EXIT_WHEN_OPENCLAW_DIES_HARNESS, {
      ...process.env,
      TEST_FLUSH_RUNNER: flush,
      TEST_CHILD_EXIT: input.childExit,
    });
    return { status: result.status, stdout: result.stdout, stderr: result.stderr };
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

describe("gateway-supervisor/entrypoints/provisioner.ts — db-less local persistence loops", () => {
  it("keeps brokered GCS blob sync wired into the live gateway controller", () => {
    expect(fleetController).toMatch(/blobSyncAllWithOptions/);
    expect(fleetController).toMatch(/createBrokeredBlobStore/);
  });

  it("publishes durable-config runtime health to the broker in place of the retired status server", () => {
    expect(fleetController).toMatch(/createSystemConfigStatusPublisher/);
    expect(fleetController).toMatch(/refreshSystemConfigRuntimeHealth/);
    expect(fleetController).toMatch(/recordSystemConfigStatus/);
  });
});

describe("per-user control identity — pod token stays out of the OpenClaw process", () => {
  const supervisor = readFileSync(
    path.join(repoRoot, "gateway-supervisor/entrypoints/surge-openclaw-supervisor.ts"),
    "utf8",
  );

  it("exports the in-pod relay credential under its own name before OpenClaw starts", () => {
    expect(envAndClass).toContain("deps.env.OCTOGEE_POD_RELAY_TOKEN = deps.env.OPENCLAW_GATEWAY_TOKEN");
    expect(bootIndex.indexOf("configureRuntimeEnv")).toBeLessThan(
      bootIndex.indexOf("startOpenClawRuntime"),
    );
  });

  it("spawns the user OpenClaw process through the identity-aware environment filter", () => {
    expect(supervisor).toMatch(/env:\s*openClawProcessEnv\(\)/);
    expect(supervisor).toMatch(/OPENCLAW_GATEWAY_TOKEN: podToken, \.\.\.rest/);
  });

  it("threads the control identity to both gateway containers from one chart value", () => {
    expect(gatewayDeployment).toMatch(/\$controlIdentity := ternary/);
    expect(gatewayDeployment.match(/name:\s*OPENCLAW_CONTROL_IDENTITY/g)).toHaveLength(2);
    expect(gatewayValues).toMatch(/controlIdentity:\s*shared-operator/);
  });
});
