import { describe, expect, it } from "vitest";
import { readdirSync, readFileSync } from "node:fs";
import path from "node:path";

const repoRoot = path.resolve(__dirname, "../..");
const gatewayBootDir = path.join(repoRoot, "gateway-supervisor/go/internal/gatewayboot");

const entrypoint = readFileSync(path.join(repoRoot, "gateway/entrypoint.sh"), "utf8");
const bootGoFiles = readdirSync(gatewayBootDir)
  .filter((name) => name.endsWith(".go") && !name.endsWith("_test.go"))
  .sort()
  .map((name) => readFileSync(path.join(gatewayBootDir, name), "utf8"));

const bootIndex = readFileSync(path.join(gatewayBootDir, "boot.go"), "utf8");
const envAndClass = readFileSync(path.join(gatewayBootDir, "env_and_class.go"), "utf8");
const workspaceFs = readFileSync(path.join(gatewayBootDir, "workspace_fs.go"), "utf8");
const identityAndRestore = readFileSync(path.join(gatewayBootDir, "identity_and_restore.go"), "utf8");
const preBootConfig = readFileSync(path.join(gatewayBootDir, "pre_boot_config.go"), "utf8");
const processSupervisor = readFileSync(path.join(gatewayBootDir, "process_supervisor.go"), "utf8");
const bootTypes = readFileSync(path.join(gatewayBootDir, "types.go"), "utf8");
const bootTests = readFileSync(path.join(gatewayBootDir, "gatewayboot_test.go"), "utf8");
const processSupTests = readFileSync(path.join(gatewayBootDir, "process_supervisor_test.go"), "utf8");

const allBootSources = [entrypoint, ...bootGoFiles].join("\n");

const provisionerGo = [
  readFileSync(path.join(repoRoot, "gateway-supervisor/go/internal/provisioner/provisioner.go"), "utf8"),
  readFileSync(path.join(repoRoot, "gateway-supervisor/go/internal/provisioner/runtime_health.go"), "utf8"),
].join("\n");
const gatewayDeployment = readFileSync(
  path.join(repoRoot, "charts/octogee-gateway/templates/deployment.yaml"),
  "utf8",
);
const gatewayValues = readFileSync(
  path.join(repoRoot, "charts/octogee-gateway/values.yaml"),
  "utf8",
);

describe("gateway/entrypoint.sh — no permanent platform persona", () => {
  it("does not bootstrap a bot, PAT, operator agent id, or ops workspace", () => {
    expect(allBootSources).not.toMatch(/bootstrap-mac-ops|MAC_OPS|MM_BOT_USERNAME/);
    expect(allBootSources).not.toMatch(/OPERATOR_AGENT_(?:ID|SLUG)|octogee-ops-/);
    expect(allBootSources).not.toMatch(/workspace\/ops/);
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
    const restoreIdx = bootIndex.indexOf("RestoreOrSeedRuntimeState");
    const openclawStartIdx = bootIndex.indexOf("StartOpenClawRuntime");
    expect(restoreIdx).toBeGreaterThan(-1);
    expect(openclawStartIdx).toBeGreaterThan(-1);
    expect(restoreIdx).toBeLessThan(openclawStartIdx);
    expect(bootTypes).toContain("/octogee/scripts/entrypoints/system-config-restore.ts");
  });

  it("recovers an earlier gateway container's locks once OpenClaw's config path is set and before any step can take them", () => {
    const configIdx = bootIndex.indexOf("ConfigureRuntimeEnv");
    const recoverIdx = bootIndex.indexOf("ClaimEphemeralWriterAndRecoverLocks");
    expect(configIdx).toBeGreaterThan(-1);
    expect(recoverIdx).toBeGreaterThan(configIdx);
    for (const later of [
      "RestoreOrSeedRuntimeState",
      "PrepareCanonicalPluginRoots",
      "RunPreBootConfigPatches",
      "StartOpenClawRuntime",
    ]) {
      expect(bootIndex.indexOf(later)).toBeGreaterThan(recoverIdx);
    }
    expect(identityAndRestore).toContain("BootEntrypoints.RecoverLocks");
    expect(identityAndRestore).toContain(`recoverEnv["GATEWAY_CLASS"] = string(gatewayClass)`);
  });

  it("hydrates the configured user credential after restore and before OpenClaw", () => {
    const restoreIdx = identityAndRestore.indexOf("BootEntrypoints.SystemConfigRestore");
    const hydrateIdx = identityAndRestore.indexOf("BootEntrypoints.ConfiguredUserBootstrap");
    expect(hydrateIdx).toBeGreaterThan(restoreIdx);
    expect(bootIndex.indexOf("RestoreOrSeedRuntimeState")).toBeLessThan(
      bootIndex.indexOf("StartOpenClawRuntime"),
    );
  });

  it("quarantines persisted shared gateway user cron host-execution rows before OpenClaw starts", () => {
    expect(bootTypes).toContain("/octogee/gateway/quarantine-user-cron-jobs.mjs");
    expect(preBootConfig).toContain("deps.Paths.QuarantineUserCronJobs");
    expect(bootIndex.indexOf("RunPreBootConfigPatches")).toBeLessThan(
      bootIndex.indexOf("StartOpenClawRuntime"),
    );
  });

  it("gates system_config restore on non-shared class and explicit user slug", () => {
    expect(identityAndRestore).toMatch(/options\.GatewayClass == GatewayClassShared/);
    expect(identityAndRestore).toContain("options.BuilderSlug");
  });

  it("reads the user identity from the broker before any owner-scoped pre-boot step", () => {
    const identityIdx = bootIndex.indexOf("ResolveUserIdentity");
    expect(identityIdx).toBeGreaterThan(-1);
    expect(identityIdx).toBeLessThan(bootIndex.indexOf("WriteGiteaSshConfig"));
    expect(identityIdx).toBeLessThan(bootIndex.indexOf("RestoreOrSeedRuntimeState"));
    expect(identityAndRestore).toContain("BootEntrypoints.UserIdentity");
    expect(identityAndRestore).toContain("identityFatalExit");
    expect(allBootSources).not.toMatch(/GATEWAY_BUILDER_SLUG|GATEWAY_OWNER_UID/);
    expect(allBootSources).not.toMatch(/UNOWNED_OPERATOR_PREWARM/);
  });

  it("retries restore and hydration against the data plane without exiting", () => {
    expect(identityAndRestore).toContain("runUntilSuccess");
    expect(identityAndRestore).toContain("BootEntrypoints.SystemConfigRestore");
    expect(identityAndRestore).toContain("BootEntrypoints.ConfiguredUserBootstrap");
    expect(identityAndRestore).toContain("deps.Sleep(");
  });

  it("restores the user PostgreSQL identity before OpenClaw", () => {
    const hydrateIdx = identityAndRestore.indexOf("BootEntrypoints.ConfiguredUserBootstrap");
    const runtimeRestoreIdx = identityAndRestore.indexOf("BootEntrypoints.IsolatedRuntimeStateRestore");
    expect(runtimeRestoreIdx).toBeGreaterThan(hydrateIdx);
    expect(bootIndex.indexOf("RestoreOrSeedRuntimeState")).toBeLessThan(
      bootIndex.indexOf("StartOpenClawRuntime"),
    );
  });

  it("lands recorded PostgreSQL agent anchors after the runtime-state restore and before OpenClaw", () => {
    const runtimeRestoreIdx = identityAndRestore.indexOf("BootEntrypoints.IsolatedRuntimeStateRestore");
    const anchorIdx = identityAndRestore.indexOf("BootEntrypoints.AgentAnchorRestore");
    expect(anchorIdx).toBeGreaterThan(runtimeRestoreIdx);
    expect(bootIndex.indexOf("RestoreOrSeedRuntimeState")).toBeLessThan(
      bootIndex.indexOf("StartOpenClawRuntime"),
    );
  });

  it("starts the probed runner plane only after the actual OpenClaw process", () => {
    const restoreIdx = bootIndex.indexOf("RestoreOrSeedRuntimeState");
    const openclawIdx = bootIndex.indexOf("StartOpenClawRuntime");
    const auxIdx = bootIndex.indexOf("StartAuxiliaryRunners");
    expect(auxIdx).toBeGreaterThan(restoreIdx);
    expect(auxIdx).toBeGreaterThan(openclawIdx);
    expect(gatewayDeployment).toMatch(/startupProbe:[\s\S]*?path:\s*\/startup-ready[\s\S]*?port:\s*\{\{ \.Values\.env\.fleetControllerPort/);
    expect(gatewayValues).toMatch(
      /startup:\s+initialDelaySeconds:\s*3\s+periodSeconds:\s*3\s+failureThreshold:\s*200/,
    );
  });

  it("prepares canonical plugin roots and pins startup state authority in Go gatewayboot", () => {
    const restoreIdx = bootIndex.indexOf("RestoreOrSeedRuntimeState");
    const pluginRootsIdx = bootIndex.indexOf("PrepareCanonicalPluginRoots");
    const openclawIdx = bootIndex.indexOf("StartOpenClawRuntime");
    const auxIdx = bootIndex.indexOf("StartAuxiliaryRunners");

    expect(pluginRootsIdx).toBeGreaterThan(restoreIdx);
    expect(pluginRootsIdx).toBeLessThan(openclawIdx);
    expect(pluginRootsIdx).toBeLessThan(auxIdx);
    expect(workspaceFs).toContain('canonicalRuntimeRoots = []string{"npm", "extensions"}');
    expect(workspaceFs).toContain('".git", "info", "exclude"');
    expect(workspaceFs).toContain('"ls-files"');
    expect(workspaceFs).toContain("deps.FS.Mkdtemp");
    expect(workspaceFs).toContain("deps.FS.Rename(runtimeRoot");
    expect(bootTests).toContain("TestWorkspaceFS");
    expect(bootTests).toContain("TestEnvAndClass");
  });

  it("keeps one supervised config watcher for isolated gateways", () => {
    expect(processSupervisor.match(/Name:\s*"system-config-watch"/g)).toHaveLength(1);
    expect(processSupervisor).toContain("BootEntrypoints.SystemConfigWatch");
  });

  it("claims the user identity before any owner-scoped pre-boot step and never boots unclaimed", () => {
    expect(identityAndRestore).toContain("identityFatalExit   = 2");
    expect(allBootSources).not.toMatch(/STANDBY|OVERLAY_GATE|await-overlay/);
    expect(bootIndex.indexOf("ResolveUserIdentity")).toBeLessThan(
      bootIndex.indexOf("CleanUserProjectPlaceholders"),
    );
    expect(bootIndex.indexOf("ResolveUserIdentity")).toBeLessThan(
      bootIndex.indexOf("WriteGiteaSshConfig"),
    );
    expect(bootIndex.indexOf("ResolveUserIdentity")).toBeLessThan(
      bootIndex.indexOf("RestoreOrSeedRuntimeState"),
    );
  });

  it("stamps a claimed boot's overlay after its config is composed and before OpenClaw starts", () => {
    const runtimeDirsIdx = preBootConfig.indexOf("BootEntrypoints.EnsureConfiguredAgentRuntimeDirs");
    const markIdx = preBootConfig.indexOf("mark-overlay-applied");
    expect(markIdx).toBeGreaterThan(runtimeDirsIdx);
    expect(bootIndex.indexOf("RunPreBootConfigPatches")).toBeLessThan(
      bootIndex.indexOf("StartOpenClawRuntime"),
    );
  });

  it("starts OpenClaw before the durable watcher and auxiliary runners", () => {
    expect(bootIndex.indexOf("StartAuxiliaryRunners")).toBeGreaterThan(
      bootIndex.indexOf("StartOpenClawRuntime"),
    );
    expect(processSupervisor).toContain("OpenClaw gateway healthy; starting auxiliary runners");
  });

  it("delegates the user OpenClaw process to the hold-capable surge supervisor", () => {
    const supervisorIdx = processSupervisor.indexOf('Name:           "surge-openclaw-supervisor"');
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
    expect(preBootConfig).toContain("deps.FS.Chmod(openclawConfigPath, 0o600)");
    expect(preBootConfig).toContain('deps.Log("File permissions hardened")');
    expect(preBootConfig).not.toMatch(/SYSTEM_CONFIG_BOOT_ROLE/);
  });

  it("runs pre-boot env patches without requiring the removed Firebase SA key", () => {
    expect(preBootConfig).toContain("BootEntrypoints.PreBootConfig");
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
    expect(processSupervisor).toContain("gatewayClass == GatewayClassIsolated");
    expect(processSupervisor).toContain("claudefirstrun.Stamp");
    expect(allBootSources).not.toMatch(/apply-isolated-codex-sandbox\.mjs/);
    expect(allBootSources).not.toMatch(/apply-operator-codex-sandbox\.mjs/);
    expect(allBootSources).not.toMatch(/operator\.env/);
  });

  it("converges user GitHub auth and defers native runtime stamping", () => {
    expect(processSupervisor).toContain('Name:           "github-cli-auth"');
    expect(bootTypes).toContain("/octogee/scripts/entrypoints/github-cli-auth-hydrate.ts");
    expect(processSupervisor.indexOf("claudefirstrun.Stamp")).toBeGreaterThan(
      processSupervisor.indexOf("OpenClaw gateway healthy"),
    );
  });
});

describe("gateway-boot — supervised in-pod runners + metrics", () => {
  it("routes only non-code auxiliary runners through supervise-runner on user gateways", () => {
    const runners: Array<[string, string]> = [
      ["fleet-controller", "RestartDelayMs: 5000"],
      ["byosub-syncback", "RestartDelayMs: 30000"],
      ["isolated-toolchain-hydrator", "RestartDelayMs: 30000"],
    ];
    for (const [runner, restartDelay] of runners) {
      expect(processSupervisor).toContain(`Name:           "${runner}"`);
      expect(processSupervisor).toContain(restartDelay);
    }
  });

  it("does not start the Firebase-backed local provisioner in gateway pods", () => {
    expect(allBootSources).not.toMatch(/Name:\s*"provisioner"/);
    expect(allBootSources).not.toMatch(/entrypoints\/local-provisioner\.ts/);
  });

  it("never starts site-build-api inside the credential-bearing gateway container", () => {
    expect(allBootSources).not.toMatch(/Name:\s*"site-build"/);
    expect(processSupervisor).toContain("site-build-api disabled");
  });

  it("never starts the retired in-gateway preview proxy", () => {
    expect(allBootSources).not.toMatch(/Name:\s*"preview-proxy"/);
  });

  it("starts the always-on runner-metrics-exporter", () => {
    expect(processSupervisor).toContain("StartMetricsExporter");
    expect(processSupTests).toContain("TestMetricsExporterServesRunnerHeartbeatsFromTheBootProcess");
  });

  it("superviseRunner keeps a thin guard so a dead supervisor restarts", () => {
    expect(processSupervisor).toContain("func (s *ProcessSupervisor) SuperviseRunner");
    expect(processSupervisor).toContain("RestartDelay: time.Duration(spec.RestartDelayMs) * time.Millisecond");
  });

  it("forwards SIGTERM to children and joins OpenClaw before returning its status", () => {
    expect(processSupervisor).toContain("deps.Signals.On(syscall.SIGTERM, onSignal)");
    expect(processSupervisor).toContain("deps.Signals.On(syscall.SIGINT, onSignal)");
    expect(processSupervisor).toContain("primary.WaitForExit()");
    expect(gatewayDeployment).toMatch(/kind:\s*Deployment/);
    expect(gatewayDeployment).not.toMatch(/restartPolicy:\s*(?:Never|OnFailure)/);
  });
});

describe("gateway-boot — a dead OpenClaw process exits the shared container", () => {
  it("waits on the OpenClaw PID after the runners start and leaves isolated pods on the supervisor", () => {
    expect(processSupervisor).toContain("ExitWhenOpenClawDies");
    expect(bootTests).toContain("TestExitWhenOpenClawDies");
    expect(bootIndex.indexOf("AwaitLifecycleExit")).toBeGreaterThan(
      bootIndex.indexOf("StartAuxiliaryRunners"),
    );
  });

  it("runs the same pre-stop flush the kubelet path runs before exiting", () => {
    expect(bootTypes).toContain("DefaultPrestopFlushTimeout");
    expect(bootTypes).toContain("/octogee/scripts/entrypoints/prestop-flush.ts");
    expect(processSupervisor).toContain("BootEntrypoints.PrestopFlush");
    expect(gatewayDeployment).toMatch(/timeout \{\{ \.Values\.preStopFlush\.timeoutSeconds \| default 10 \}\}s [^\n]*prestop-flush\.ts/);
  });
});

describe("Go provisioner — db-less local persistence loops", () => {
  it("keeps brokered GCS blob sync wired into the live gateway controller", () => {
    expect(provisionerGo).toContain("NewAssignedBrokeredBlobSyncAll");
    expect(provisionerGo).toContain("NewBrokeredBlobStore");
  });

  it("publishes durable-config runtime health to the broker in place of the retired status server", () => {
    expect(provisionerGo).toContain("StartSystemConfigStatusPublisher");
    expect(provisionerGo).toContain("RefreshSystemConfigRuntimeHealth");
    expect(provisionerGo).toContain("PublishNow");
  });
});

describe("per-user control identity — pod token stays out of the OpenClaw process", () => {
  const surgeEnvGo = readFileSync(
    path.join(repoRoot, "gateway-supervisor/go/internal/surgeopenclaw/env.go"),
    "utf8",
  );

  it("exports the in-pod relay credential under its own name before OpenClaw starts", () => {
    expect(envAndClass).toContain(`deps.Env["OCTOGEE_POD_RELAY_TOKEN"] = token`);
    expect(bootIndex.indexOf("ConfigureRuntimeEnv")).toBeLessThan(
      bootIndex.indexOf("StartOpenClawRuntime"),
    );
  });

  it("spawns the user OpenClaw process through the identity-aware environment filter", () => {
    expect(surgeEnvGo).toContain("OpenClawProcessEnv");
    expect(surgeEnvGo).toContain(`delete(out, "OPENCLAW_GATEWAY_TOKEN")`);
  });

  it("threads the control identity to both gateway containers from one chart value", () => {
    expect(gatewayDeployment).toMatch(/\$controlIdentity := ternary/);
    expect(gatewayDeployment.match(/name:\s*OPENCLAW_CONTROL_IDENTITY/g)).toHaveLength(2);
    expect(gatewayValues).toMatch(/controlIdentity:\s*shared-operator/);
  });
});
