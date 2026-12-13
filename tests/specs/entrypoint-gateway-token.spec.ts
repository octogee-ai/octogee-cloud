import { describe, it, expect } from "vitest";
import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";

const REPO_ROOT = path.resolve(__dirname, "../..");
const ENTRYPOINT = path.join(REPO_ROOT, "gateway/entrypoint.sh");
const TSX_LOADER = path.join(REPO_ROOT, "gateway-supervisor/node_modules/tsx/dist/loader.mjs");
const BOOT_MODULE = path.join(REPO_ROOT, "gateway-supervisor/lib/boot-phases/index.ts");
const BOOT_PHASES_DIR = path.join(REPO_ROOT, "gateway-supervisor/lib/boot-phases");

function readAllBootSources(): string {
  return [
    fs.readFileSync(ENTRYPOINT, "utf8"),
    fs.readFileSync(path.join(REPO_ROOT, "gateway-supervisor/entrypoints/gateway-boot.ts"), "utf8"),
    ...fs.readdirSync(BOOT_PHASES_DIR)
      .filter((name) => name.endsWith(".ts"))
      .sort()
      .map((name) => fs.readFileSync(path.join(BOOT_PHASES_DIR, name), "utf8")),
  ].join("\n");
}

function runTsxEval(script: string, env: NodeJS.ProcessEnv) {
  return spawnSync(
    process.execPath,
    ["--import", TSX_LOADER, "--input-type=module", "-e", script, BOOT_MODULE],
    { encoding: "utf8", env },
  );
}

const GUARD_RUNNER = `
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const deps = mod.createDefaultBootDeps({ env: { ...process.env } });
try {
  mod.configureRuntimeEnv(deps, "shared", "/home/node/.openclaw");
} catch (error) {
  if (error instanceof mod.BootExit) process.exit(error.exitCode);
  throw error;
}
`;

function runGuardBlock(envToken: string | undefined): {
  status: number | null;
  stderr: string;
} {
  const env: NodeJS.ProcessEnv = {
    PATH: process.env.PATH ?? "/usr/bin:/bin",
  };
  if (envToken !== undefined) env.OPENCLAW_GATEWAY_TOKEN = envToken;
  const r = runTsxEval(GUARD_RUNNER, env);
  return { status: r.status, stderr: r.stderr };
}

describe("gateway-boot — OPENCLAW_GATEWAY_TOKEN platform-owned (fail-loud)", () => {
  it("accepts a non-empty OPENCLAW_GATEWAY_TOKEN from env (the chart's secretKeyRef path)", () => {
    const result = runGuardBlock("a".repeat(48));
    expect(result.status).toBe(0);
  });

  it("FATAL when OPENCLAW_GATEWAY_TOKEN is empty (the fleet controller didn't seed gateway-auth-token-<id>, or chart-secret binding broke)", () => {
    const result = runGuardBlock("");
    expect(result.status).not.toBe(0);
    expect(result.stderr).toMatch(/OPENCLAW_GATEWAY_TOKEN/);
    expect(result.stderr).toMatch(/FATAL/i);
  });

  it("FATAL when OPENCLAW_GATEWAY_TOKEN is unset entirely (e.g. accidentally trimmed from the chart's env block)", () => {
    const result = runGuardBlock(undefined);
    expect(result.status).not.toBe(0);
    expect(result.stderr).toMatch(/OPENCLAW_GATEWAY_TOKEN/);
    expect(result.stderr).toMatch(/FATAL/i);
  });
});

const PUBLISH_RUNNER = `
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const env = { ...process.env };
const deps = mod.createDefaultBootDeps({
  env,
  paths: { ...mod.createDefaultBootPaths(env), nodeBinary: process.env.FAKE_NODE_BIN },
  log: (msg) => process.stderr.write(msg + "\\n"),
});
try {
  await mod.publishGatewayTokenAndHarden(deps, {
    gatewayId: env.GATEWAY_ID,
    openclawConfigPath: "/tmp/nonexistent-openclaw.json",
  });
} catch (error) {
  if (error instanceof mod.BootExit) process.exit(error.exitCode);
  throw error;
}
`;

function runPublishBlock(opts: {
  profile?: string;
  nodeExit?: number;
  publish?: string;
}): {
  status: number | null;
  stderr: string;
  calledNode: boolean;
} {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "gateway-token-publish-"));
  try {
    const bin = path.join(tmp, "bin");
    fs.mkdirSync(bin);
    const marker = path.join(tmp, "node-called");
    const fakeNode = path.join(bin, "node");
    fs.writeFileSync(
      fakeNode,
      '#!/bin/sh\necho called > "$FAKE_NODE_MARKER"\nexit "$FAKE_NODE_EXIT"\n',
    );
    fs.chmodSync(fakeNode, 0o755);

    const r = runTsxEval(PUBLISH_RUNNER, {
      PATH: process.env.PATH ?? "/usr/bin:/bin",
      FAKE_NODE_BIN: fakeNode,
      FAKE_NODE_MARKER: marker,
      FAKE_NODE_EXIT: String(opts.nodeExit ?? 0),
      GATEWAY_ID: "gw-test",
      GCP_PROJECT_ID: "octogee-test",
      OPENCLAW_GATEWAY_TOKEN: "token-for-test",
      GATEWAY_PROFILE: opts.profile ?? "",
      GATEWAY_AUTH_SECRET_MANAGER_PUBLISH: opts.publish ?? "",
    });
    return {
      status: r.status,
      stderr: r.stderr,
      calledNode: fs.existsSync(marker),
    };
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
}

describe("gateway-boot — gateway token Secret Manager publish boundary", () => {
  it("skips Secret Manager publish by default on standard gateways", () => {
    const result = runPublishBlock({ profile: "standard", nodeExit: 2 });
    expect(result.status).toBe(0);
    expect(result.calledNode).toBe(false);
    expect(result.stderr).toMatch(/skipping gateway auth token Secret Manager publish/);
  });

  it("skips Secret Manager publish by default on isolated gateways", () => {
    const result = runPublishBlock({ profile: "isolated", nodeExit: 2 });
    expect(result.status).toBe(0);
    expect(result.calledNode).toBe(false);
    expect(result.stderr).toMatch(/skipping gateway auth token Secret Manager publish/);
  });

  it("publishes to Secret Manager only when explicitly requested", () => {
    const result = runPublishBlock({ profile: "standard", nodeExit: 0, publish: "true" });
    expect(result.status).toBe(0);
    expect(result.calledNode).toBe(true);
    expect(result.stderr).toMatch(/gateway auth token published to Secret Manager/);
  });
});

const AUX_RUNNERS_SCRIPT = `
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const env = { ...process.env };
const recorded = [];
const supervisor = {
  shutdownSignal: new AbortController().signal,
  isShuttingDown: () => false,
  setPrimaryOpenClaw: () => {},
  getPrimaryOpenClaw: () => null,
  trackChild: () => {},
  superviseRunner: (spec) => {
    recorded.push(spec);
  },
  supervisePrimaryRunner: () => {},
  startMetricsExporter: () => {},
  markExitingWithoutSignal: () => {},
  signalChildren: () => {},
  waitForShutdown: async () => 0,
  dispose: () => {},
};
const deps = mod.createDefaultBootDeps({
  env,
  paths: {
    ...mod.createDefaultBootPaths(env),
    bundledRunner: "/octogee/scripts/node_modules/.bin/tsx",
    stampClaudeFirstRun: "/nonexistent/stamp-claude-first-run.mjs",
  },
  log: (msg) => process.stderr.write(msg + "\\n"),
});
await mod.startAuxiliaryRunners(deps, supervisor, env.GATEWAY_CLASS_EFFECTIVE);
process.stdout.write(JSON.stringify(recorded));
`;

function runRunnerBlock(
  profile: string,
  opts: { gatewayClass?: string } = {},
): {
  status: number | null;
  stderr: string;
  runners: string[];
  commands: Map<string, string>;
} {
  const gatewayClass = opts.gatewayClass ?? (profile === "isolated" ? "isolated" : "shared");
  const r = runTsxEval(AUX_RUNNERS_SCRIPT, {
    PATH: process.env.PATH ?? "/usr/bin:/bin",
    GATEWAY_PROFILE: profile,
    GATEWAY_CLASS_EFFECTIVE: gatewayClass,
  });
  const specs = r.status === 0
    ? (JSON.parse(r.stdout) as Array<{ name: string; runnerCommand: string; entrypointPath: string }>)
    : [];
  const commands = new Map<string, string>();
  for (const spec of specs) {
    commands.set(spec.name, `${spec.runnerCommand} ${spec.entrypointPath}`);
  }
  return { status: r.status, stderr: r.stderr, runners: [...commands.keys()], commands };
}

describe("gateway-boot — in-pod runner boundary", () => {
  it("starts only the db-less controller and neutral side runners on isolated gateways", () => {
    const result = runRunnerBlock("isolated");
    expect(result.status).toBe(0);
    expect(result.runners).toContain("fleet-controller");
    expect(result.runners).not.toContain("preview-proxy");
    expect(result.runners).not.toContain("provisioner");
    expect(result.runners).not.toContain("site-build");
    expect(result.runners).toContain("byosub-syncback");
    expect(result.runners).toContain("system-config-watch");
    expect(result.runners).toContain("isolated-toolchain-hydrator");
    expect(result.stderr).toMatch(/site-build-api disabled/);
  });

  it("starts isolated gateway user runners immediately", () => {
    const result = runRunnerBlock("isolated");
    expect(result.status).toBe(0);
    expect(result.commands.get("system-config-watch")).toBe(
      "/octogee/scripts/node_modules/.bin/tsx /octogee/scripts/entrypoints/system-config-watch.ts",
    );
    expect(result.commands.get("isolated-toolchain-hydrator")).toBe(
      "/octogee/scripts/node_modules/.bin/tsx /octogee/scripts/entrypoints/isolated-toolchain-hydrator.ts",
    );
  });

  it("does not start optional user tool hydration on shared gateways", () => {
    const result = runRunnerBlock("standard", { gatewayClass: "shared" });
    expect(result.status).toBe(0);
    expect(result.runners).not.toContain("isolated-toolchain-hydrator");
  });

  it("starts the db-less fleet controller and cattle side runners on standard gateways", () => {
    const result = runRunnerBlock("standard");
    expect(result.status).toBe(0);
    expect(result.runners).toEqual([
      "fleet-controller",
      "byosub-syncback",
    ]);
    expect(result.commands.get("fleet-controller")).toBe(
      "/octogee/gateway/shared-auxiliary-runner.sh /octogee/scripts/entrypoints/provisioner.ts",
    );
    expect(result.stderr).toMatch(/In-gateway project code runners disabled/);
  });

  it("starts compiled Shared auxiliary scripts directly with bounded thread pools", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "shared-auxiliary-runner-"));
    try {
      const fakeNode = path.join(tmp, "node");
      fs.writeFileSync(fakeNode, '#!/bin/sh\nprintf "%s\\n" "$NODE_OPTIONS" "$UV_THREADPOOL_SIZE" "$GOMAXPROCS" "$@"\n', { mode: 0o700 });
      const wrapper = path.resolve(path.dirname(ENTRYPOINT), "shared-auxiliary-runner.sh");
      const result = spawnSync("/bin/sh", [wrapper, "/octogee/scripts/entrypoints/provisioner.ts", "two words"], {
        encoding: "utf8",
        env: { PATH: tmp, NODE_OPTIONS: "--no-deprecation --max-old-space-size=5632", UV_THREADPOOL_SIZE: "4" },
      });
      expect(result.status, result.stderr).toBe(0);
      expect(result.stdout.trim().split("\n")).toEqual([
        "--no-deprecation --max-old-space-size=5632 --v8-pool-size=1",
        "1",
        "1",
        "/octogee/scripts/shared-runners/provisioner.mjs",
        "two words",
      ]);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("dispatches pre-bundled entrypoints directly via node and falls back to tsx when unbundled", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "bundled-entrypoint-runner-"));
    try {
      const binDir = path.join(tmp, "bin");
      const scriptsRoot = path.join(tmp, "scripts");
      fs.mkdirSync(binDir, { recursive: true });
      fs.mkdirSync(path.join(scriptsRoot, "bundled-entrypoints"), { recursive: true });
      fs.mkdirSync(path.join(scriptsRoot, "shared-runners"), { recursive: true });
      fs.mkdirSync(path.join(scriptsRoot, "node_modules/.bin"), { recursive: true });
      fs.writeFileSync(path.join(binDir, "node"), '#!/bin/sh\nprintf "node:%s\\n" "$*"\n', { mode: 0o700 });
      fs.writeFileSync(path.join(scriptsRoot, "node_modules/.bin/tsx"), '#!/bin/sh\nprintf "tsx:%s\\n" "$*"\n', { mode: 0o700 });
      fs.writeFileSync(path.join(scriptsRoot, "bundled-entrypoints/pre-boot-config.mjs"), "");
      fs.writeFileSync(path.join(scriptsRoot, "shared-runners/provisioner.mjs"), "");
      const wrapper = path.resolve(path.dirname(ENTRYPOINT), "bundled-entrypoint-runner.sh");
      const run = (target: string, ...extra: string[]) => spawnSync("/bin/sh", [wrapper, target, ...extra], {
        encoding: "utf8",
        env: { PATH: `${binDir}:/usr/bin:/bin` },
      });

      const preboot = run(`${scriptsRoot}/entrypoints/pre-boot-config.ts`, "--flag");
      expect(preboot.status, preboot.stderr).toBe(0);
      expect(preboot.stdout.trim()).toBe(`node:${scriptsRoot}/bundled-entrypoints/pre-boot-config.mjs --flag`);

      const runner = run(`${scriptsRoot}/entrypoints/provisioner.ts`, "arg1");
      expect(runner.status, runner.stderr).toBe(0);
      expect(runner.stdout.trim()).toBe(`node:${scriptsRoot}/shared-runners/provisioner.mjs arg1`);

      const unbundled = run(`${scriptsRoot}/entrypoints/unbundled-script.ts`, "x");
      expect(unbundled.status, unbundled.stderr).toBe(0);
      expect(unbundled.stdout.trim()).toBe(`tsx:${scriptsRoot}/entrypoints/unbundled-script.ts x`);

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
  const envAndClass = fs.readFileSync(path.join(BOOT_PHASES_DIR, "env-and-class.ts"), "utf8");
  const workspaceFs = fs.readFileSync(path.join(BOOT_PHASES_DIR, "workspace-fs.ts"), "utf8");

  it("sets OPENCLAW_DIR and OPENCLAW_STATE_DIR on the shared env object passed to subprocesses", () => {
    expect(envAndClass).toContain("deps.env.OPENCLAW_DIR = openclawDir");
    expect(envAndClass).toContain("deps.env.OPENCLAW_STATE_DIR = openclawDir");
  });

  it("validates OPENCLAW_GATEWAY_TOKEN and exports OCTOGEE_POD_RELAY_TOKEN", () => {
    expect(envAndClass).toContain("if (!deps.env.OPENCLAW_GATEWAY_TOKEN)");
    expect(envAndClass).toContain("deps.env.OCTOGEE_POD_RELAY_TOKEN = deps.env.OPENCLAW_GATEWAY_TOKEN");
  });

  it("requires and exports GATEWAY_ID for subprocesses", () => {
    expect(workspaceFs).toContain("deps.env.GATEWAY_ID = gatewayId");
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
