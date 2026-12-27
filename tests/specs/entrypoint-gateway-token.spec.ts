import { describe, it, expect } from "vitest";
import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";

const REPO_ROOT = path.resolve(__dirname, "../..");
const ENTRYPOINT = path.join(REPO_ROOT, "gateway/entrypoint.sh");
const BOOT_GO_DIR = path.join(REPO_ROOT, "gateway-supervisor/go/internal/gatewayboot");
const envAndClass = fs.readFileSync(path.join(BOOT_GO_DIR, "env_and_class.go"), "utf8");
const preBootConfig = fs.readFileSync(path.join(BOOT_GO_DIR, "pre_boot_config.go"), "utf8");
const workspaceFs = fs.readFileSync(path.join(BOOT_GO_DIR, "workspace_fs.go"), "utf8");
const processSupervisor = fs.readFileSync(path.join(BOOT_GO_DIR, "process_supervisor.go"), "utf8");
const gatewayBootTests = fs.readFileSync(path.join(BOOT_GO_DIR, "gatewayboot_test.go"), "utf8");

function readAllBootSources(): string {
  return [
    fs.readFileSync(ENTRYPOINT, "utf8"),
    ...fs.readdirSync(BOOT_GO_DIR)
      .filter((name) => name.endsWith(".go") && !name.endsWith("_test.go"))
      .sort()
      .map((name) => fs.readFileSync(path.join(BOOT_GO_DIR, name), "utf8")),
  ].join("\n");
}

describe("gateway-boot — OPENCLAW_GATEWAY_TOKEN and Secret Manager boundaries", () => {
  it("enforces non-empty OPENCLAW_GATEWAY_TOKEN and opt-in gateway token publish in Go", () => {
    expect(envAndClass).toContain("ConfigureRuntimeEnv");
    expect(envAndClass).toContain("FATAL: OPENCLAW_GATEWAY_TOKEN is empty or unset.");
    expect(preBootConfig).toContain("PublishGatewayTokenAndHarden");
    expect(preBootConfig).toContain("GATEWAY_AUTH_SECRET_MANAGER_PUBLISH");
    expect(preBootConfig).toContain("publishgatewaytoken.Publish");
    expect(gatewayBootTests).toContain("TestEnvAndClass");
    expect(gatewayBootTests).toContain("TestPublishGatewayTokenAndHarden");
  });

  it("enforces in-pod runner boundaries between isolated and shared gateways", () => {
    const processSupTests = fs.readFileSync(path.join(BOOT_GO_DIR, "process_supervisor_test.go"), "utf8");
    expect(processSupervisor).toContain(`"fleet-controller"`);
    expect(processSupervisor).toContain(`"byosub-syncback"`);
    expect(processSupervisor).toContain(`"system-config-watch"`);
    expect(processSupervisor).toContain(`"isolated-toolchain-hydrator"`);
    expect(processSupervisor).toContain("site-build-api disabled");
    expect(processSupTests).toContain("TestAuxiliaryRunnersStartByClass");
  });

  it("starts compiled Shared auxiliary scripts directly with bounded thread pools", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "shared-auxiliary-runner-"));
    try {
      const binDir = path.join(tmp, "bin");
      fs.mkdirSync(binDir);
      const fakeNode = path.join(binDir, "node");
      fs.writeFileSync(fakeNode, '#!/bin/sh\nprintf "%s\\n" "$NODE_OPTIONS" "$UV_THREADPOOL_SIZE" "$GOMAXPROCS" "$@"\n', { mode: 0o700 });
      const wrapper = path.resolve(path.dirname(ENTRYPOINT), "shared-auxiliary-runner.sh");
      const result = spawnSync("/bin/sh", [wrapper, "/octogee/scripts/entrypoints/provisioner.ts", "two words"], {
        encoding: "utf8",
        env: {
          PATH: `${binDir}:/usr/bin:/bin`,
          OCTOGEE_SUPERVISOR_BIN: "/nonexistent/octogee-supervisor",
          NODE_OPTIONS: "--no-deprecation --max-old-space-size=5632",
          UV_THREADPOOL_SIZE: "4",
        },
      });
      expect(result.status, result.stderr).toBe(0);
      expect(result.stdout.trim().split("\n")).toEqual([
        "--no-deprecation --max-old-space-size=5632 --v8-pool-size=1",
        "1",
        "1",
        "/octogee/scripts/shared-runners/provisioner.mjs",
        "two words",
      ]);

      const supervisorBin = path.join(binDir, "octogee-supervisor");
      fs.writeFileSync(
        supervisorBin,
        '#!/bin/sh\nif [ "$1" = "--supports" ]; then exit 0; fi\nprintf "go:%s\\n" "$*"\n',
        { mode: 0o700 },
      );
      const goResult = spawnSync("/bin/sh", [wrapper, "/octogee/scripts/entrypoints/provisioner.ts", "two words"], {
        encoding: "utf8",
        env: { PATH: `${binDir}:/usr/bin:/bin`, OCTOGEE_SUPERVISOR_BIN: supervisorBin },
      });
      expect(goResult.status, goResult.stderr).toBe(0);
      expect(goResult.stdout.trim()).toBe("go:provisioner two words");
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("dispatches supported entrypoints directly via octogee-supervisor without tsx", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "bundled-entrypoint-runner-"));
    try {
      const binDir = path.join(tmp, "bin");
      const scriptsRoot = path.join(tmp, "scripts");
      fs.mkdirSync(binDir, { recursive: true });
      fs.mkdirSync(path.join(scriptsRoot, "entrypoints"), { recursive: true });
      fs.mkdirSync(path.join(scriptsRoot, "bundled-entrypoints"), { recursive: true });
      fs.mkdirSync(path.join(scriptsRoot, "shared-runners"), { recursive: true });
      fs.writeFileSync(path.join(binDir, "node"), '#!/bin/sh\nprintf "node:%s\\n" "$*"\n', { mode: 0o700 });
      fs.writeFileSync(path.join(scriptsRoot, "bundled-entrypoints/pre-boot-config.mjs"), "");
      fs.writeFileSync(path.join(scriptsRoot, "shared-runners/provisioner.mjs"), "");
      fs.writeFileSync(path.join(scriptsRoot, "entrypoints/custom-shim.ts"), '#!/bin/sh\nprintf "shim:%s\\n" "$*"\n', { mode: 0o700 });
      const wrapper = path.resolve(path.dirname(ENTRYPOINT), "bundled-entrypoint-runner.sh");
      const run = (target: string, ...extra: string[]) => spawnSync("/bin/sh", [wrapper, target, ...extra], {
        encoding: "utf8",
        env: { PATH: `${binDir}:/usr/bin:/bin`, OCTOGEE_SUPERVISOR_BIN: "/nonexistent/octogee-supervisor" },
      });

      const preboot = run(`${scriptsRoot}/entrypoints/pre-boot-config.ts`, "--flag");
      expect(preboot.status, preboot.stderr).toBe(0);
      expect(preboot.stdout.trim()).toBe(`node:${scriptsRoot}/bundled-entrypoints/pre-boot-config.mjs --flag`);

      const runner = run(`${scriptsRoot}/entrypoints/provisioner.ts`, "arg1");
      expect(runner.status, runner.stderr).toBe(0);
      expect(runner.stdout.trim()).toBe(`node:${scriptsRoot}/shared-runners/provisioner.mjs arg1`);

      const shim = run(`${scriptsRoot}/entrypoints/custom-shim.ts`, "x");
      expect(shim.status, shim.stderr).toBe(0);
      expect(shim.stdout.trim()).toBe("shim:x");

      const supervisorBin = path.join(binDir, "octogee-supervisor");
      fs.writeFileSync(
        supervisorBin,
        '#!/bin/sh\nif [ "$1" = "--supports" ]; then\n  case "$2" in supervise-runner|runner-metrics-exporter) exit 0 ;; *) exit 1 ;; esac\nfi\nprintf "go:%s\\n" "$*"\n',
        { mode: 0o700 },
      );
      const runWithGo = (target: string, ...extra: string[]) => spawnSync("/bin/sh", [wrapper, target, ...extra], {
        encoding: "utf8",
        env: { PATH: `${binDir}:/usr/bin:/bin`, OCTOGEE_SUPERVISOR_BIN: supervisorBin },
      });

      const goSupported = runWithGo(`${scriptsRoot}/entrypoints/supervise-runner.ts`, "provisioner", "cmd");
      expect(goSupported.status, goSupported.stderr).toBe(0);
      expect(goSupported.stdout.trim()).toBe("go:supervise-runner provisioner cmd");

      const goFallback = runWithGo(`${scriptsRoot}/entrypoints/pre-boot-config.ts`, "--flag");
      expect(goFallback.status, goFallback.stderr).toBe(0);
      expect(goFallback.stdout.trim()).toBe(`node:${scriptsRoot}/bundled-entrypoints/pre-boot-config.mjs --flag`);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});

describe("gateway-boot — env export contract (subprocess visibility)", () => {
  it("sets OPENCLAW_DIR and OPENCLAW_STATE_DIR on the shared env object passed to subprocesses", () => {
    expect(envAndClass).toContain(`deps.Env["OPENCLAW_DIR"] = openclawDir`);
    expect(envAndClass).toContain(`deps.Env["OPENCLAW_STATE_DIR"] = openclawDir`);
  });

  it("validates OPENCLAW_GATEWAY_TOKEN and exports OCTOGEE_POD_RELAY_TOKEN", () => {
    expect(envAndClass).toContain(`deps.Env["OPENCLAW_GATEWAY_TOKEN"]`);
    expect(envAndClass).toContain(`deps.Env["OCTOGEE_POD_RELAY_TOKEN"] = token`);
  });

  it("requires and exports GATEWAY_ID for subprocesses", () => {
    expect(workspaceFs).toContain(`deps.Env["GATEWAY_ID"] = gatewayID`);
  });
});

describe("gateway-boot — gateway token stays outside durable config", () => {
  it("does not patch OPENCLAW_GATEWAY_TOKEN into openclaw.json", () => {
    const allSources = readAllBootSources();
    expect(allSources).not.toMatch(/setdefault\("gateway"[\s\S]*\["token"\]/);
    expect(allSources).not.toMatch(/gateway\.auth\.token re-synced/);
  });
});

describe("gateway-boot — no per-user sourced secret seam", () => {
  it("does not source the retired operator.env file", () => {
    const allSources = readAllBootSources();
    expect(allSources).not.toMatch(/operator\.env/);
  });
});
