import * as childProcess from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { beginWorkspaceIdentityBoot } from "@octogee/core/openclaw-workspace-bootstrap";

export type GatewayClass = "shared" | "isolated";
export type GatewayProfile = "standard" | "isolated";

export const GATEWAY_CLASS_SHARED = "shared" as const;
export const GATEWAY_CLASS_ISOLATED = "isolated" as const;
export const GATEWAY_PROFILE_STANDARD = "standard" as const;

export const DEFAULT_OPENCLAW_DIR = "/home/node/.openclaw";
export const DEFAULT_SCRIPTS_ENTRYPOINTS_DIR = "/octogee/scripts/entrypoints";
export const DEFAULT_RETRY_DELAY_MS = 5_000;
export const DEFAULT_SUPERVISOR_RESTART_DELAY_MS = 5_000;
export const DEFAULT_HEALTH_POLL_INTERVAL_MS = 1_000;
export const DEFAULT_HEALTH_FETCH_TIMEOUT_MS = 2_000;
export const DEFAULT_PRESTOP_FLUSH_TIMEOUT_MS = 10_000;

export const BOOT_ENTRYPOINTS = {
  sharedMaintenanceStartup: "/octogee/scripts/entrypoints/shared-maintenance-startup.ts",
  hobbyCheckpointGate: "/octogee/scripts/entrypoints/hobby-checkpoint-gate.mjs",
  prestopFlush: "/octogee/scripts/entrypoints/prestop-flush.ts",
  superviseRunner: "/octogee/scripts/entrypoints/supervise-runner.ts",
  userIdentity: "/octogee/scripts/entrypoints/user-identity.ts",
  cleanUserProjectPlaceholders: "/octogee/scripts/entrypoints/clean-user-project-placeholders.ts",
  claimEphemeralWriter: "/octogee/scripts/entrypoints/claim-ephemeral-writer.ts",
  recoverLocks: "/octogee/scripts/entrypoints/recover-restarted-gateway-container-locks.ts",
  systemConfigRestore: "/octogee/scripts/entrypoints/system-config-restore.ts",
  configuredUserBootstrap: "/octogee/scripts/entrypoints/configured-user-bootstrap.ts",
  isolatedRuntimeStateRestore: "/octogee/scripts/entrypoints/isolated-runtime-state-restore.ts",
  agentAnchorRestore: "/octogee/scripts/entrypoints/agent-anchor-restore.ts",
  preBootConfig: "/octogee/scripts/entrypoints/pre-boot-config.ts",
  ensureConfiguredAgentRuntimeDirs: "/octogee/scripts/entrypoints/ensure-configured-agent-runtime-dirs.ts",
  userClaim: "/octogee/scripts/entrypoints/user-claim.ts",
  githubCliAuthHydrate: "/octogee/scripts/entrypoints/github-cli-auth-hydrate.ts",
  surgeOpenclawSupervisor: "/octogee/scripts/entrypoints/surge-openclaw-supervisor.ts",
  prepareOpenclawSqliteJournals: "/octogee/scripts/entrypoints/prepare-openclaw-sqlite-journals.ts",
  openclawBootSentinel: "/octogee/scripts/entrypoints/openclaw-boot-sentinel.ts",
  provisioner: "/octogee/scripts/entrypoints/provisioner.ts",
  isolatedToolchainHydrator: "/octogee/scripts/entrypoints/isolated-toolchain-hydrator.ts",
  byosubSyncbackRunner: "/octogee/scripts/entrypoints/byosub-syncback-runner.ts",
  systemConfigWatch: "/octogee/scripts/entrypoints/system-config-watch.ts",
  runnerMetricsExporter: "/octogee/scripts/entrypoints/runner-metrics-exporter.ts",
} as const;

export class BootExit extends Error {
  constructor(public readonly exitCode: number) {
    super(`gateway boot exited with status ${exitCode}`);
    this.name = "BootExit";
  }
}

export interface BootPaths {
  openclawDir: string;
  homeDir: string;
  bundledRunner: string;
  sharedAuxiliaryRunner: string;
  sharedMaintenanceMarker: string;
  hobbyDesktopBinary: string;
  openclawTemplate: string;
  applyClassPolicy: string;
  publishGatewayToken: string;
  quarantineUserCronJobs: string;
  stampClaudeFirstRun: string;
  imageExtensionsDir: string;
  runtimeDepsNpmDir: string;
  scriptsEntrypointsDir: string;
  nodeBinary: string;
  gitBinary: string;
  openclawBinary: string;
}

export interface SpawnRunOptions {
  env?: NodeJS.ProcessEnv;
  cwd?: string;
  captureStdout?: boolean;
  timeoutMs?: number;
  signal?: AbortSignal;
}

export interface SpawnRunResult {
  status: number;
  stdout: string;
  timedOut?: boolean;
}

export interface BackgroundChildHandle {
  readonly pid?: number;
  kill: (signal?: NodeJS.Signals) => boolean;
  waitForExit: () => Promise<number>;
  hasExited: () => boolean;
  exitCode: () => number | null;
}

export interface BootFs {
  existsSync: (filePath: string) => boolean;
  isFile: (filePath: string) => boolean;
  isDirectory: (filePath: string) => boolean;
  lstat: (filePath: string) => { isSymbolicLink: () => boolean } | undefined;
  readlink: (filePath: string) => string;
  mkdir: (dirPath: string) => void;
  chmod: (filePath: string, mode: number) => void;
  readFile: (filePath: string) => string;
  writeFile: (filePath: string, content: string, mode?: number) => void;
  appendFile: (filePath: string, content: string) => void;
  copyFile: (src: string, dest: string) => void;
  unlink: (filePath: string) => void;
  rm: (targetPath: string, opts?: { recursive?: boolean; force?: boolean }) => void;
  symlink: (target: string, linkPath: string) => void;
  rename: (oldPath: string, newPath: string) => void;
  mkdtemp: (prefix: string) => string;
}

export interface BootSpawn {
  run: (command: string, args: string[], options?: SpawnRunOptions) => Promise<SpawnRunResult>;
  spawnBackground: (
    command: string,
    args: string[],
    options?: { env?: NodeJS.ProcessEnv },
  ) => BackgroundChildHandle;
}

export interface BootSignals {
  on: (signal: "SIGTERM" | "SIGINT", listener: () => void) => () => void;
}

export type BootFetch = (url: string, init?: { signal?: AbortSignal }) => Promise<{ ok: boolean }>;

export interface BootDeps {
  env: NodeJS.ProcessEnv;
  paths: BootPaths;
  fs: BootFs;
  spawn: BootSpawn;
  execve: (file: string, args: string[], env: NodeJS.ProcessEnv) => never;
  fetch: BootFetch;
  sleep: (ms: number, signal?: AbortSignal) => Promise<void>;
  log: (message: string) => void;
  stderr: (message: string) => void;
  signals: BootSignals;
  beginWorkspaceIdentityBoot: (env: NodeJS.ProcessEnv) => void;
  healthPollIntervalMs?: number;
  healthFetchTimeoutMs?: number;
  retryDelayMs?: number;
  supervisorRestartDelayMs?: number;
  prestopFlushTimeoutMs?: number;
}

export function resolveEntrypoint(paths: BootPaths, canonicalPath: string): string {
  if (
    paths.scriptsEntrypointsDir === DEFAULT_SCRIPTS_ENTRYPOINTS_DIR ||
    !canonicalPath.startsWith(`${DEFAULT_SCRIPTS_ENTRYPOINTS_DIR}/`)
  ) {
    return canonicalPath;
  }
  return path.join(
    paths.scriptsEntrypointsDir,
    canonicalPath.slice(DEFAULT_SCRIPTS_ENTRYPOINTS_DIR.length + 1),
  );
}

export function formatBootLogLine(message: string, now: Date = new Date()): string {
  const iso = now.toISOString().replace(/\.\d{3}Z$/, ".000+00:00");
  return `${iso} [entrypoint] ${message}`;
}

export function exitStatusFrom(code: number | null, signal: NodeJS.Signals | null): number {
  if (code !== null) return code;
  if (signal !== null) {
    const signum = os.constants.signals[signal];
    if (typeof signum === "number") return 128 + signum;
  }
  return 1;
}

export function createDefaultBootPaths(env: NodeJS.ProcessEnv = process.env): BootPaths {
  return {
    openclawDir: DEFAULT_OPENCLAW_DIR,
    homeDir: env.HOME || "/home/node",
    bundledRunner: "/octogee/gateway/bundled-entrypoint-runner.sh",
    sharedAuxiliaryRunner: "/octogee/gateway/shared-auxiliary-runner.sh",
    sharedMaintenanceMarker: "/etc/octogee/shared-maintenance-startup.json",
    hobbyDesktopBinary: "/usr/local/bin/octogee-hobby-desktop",
    openclawTemplate: "/octogee/gateway/openclaw.template.json",
    applyClassPolicy: "/octogee/gateway/apply-gateway-class-policy.mjs",
    publishGatewayToken: "/octogee/scripts/publish-gateway-token.mjs",
    quarantineUserCronJobs: "/octogee/gateway/quarantine-user-cron-jobs.mjs",
    stampClaudeFirstRun: "/octogee/gateway/stamp-claude-first-run.mjs",
    imageExtensionsDir: "/octogee/extensions",
    runtimeDepsNpmDir: "/opt/openclaw-runtime-deps/npm",
    scriptsEntrypointsDir: DEFAULT_SCRIPTS_ENTRYPOINTS_DIR,
    nodeBinary: process.execPath,
    gitBinary: "git",
    openclawBinary: "openclaw",
  };
}

export function createDefaultBootFs(): BootFs {
  return {
    existsSync: (filePath) => fs.existsSync(filePath),
    isFile: (filePath) => {
      try {
        return fs.statSync(filePath).isFile();
      } catch {
        return false;
      }
    },
    isDirectory: (filePath) => {
      try {
        return fs.statSync(filePath).isDirectory();
      } catch {
        return false;
      }
    },
    lstat: (filePath) => fs.lstatSync(filePath, { throwIfNoEntry: false }),
    readlink: (filePath) => fs.readlinkSync(filePath),
    mkdir: (dirPath) => {
      fs.mkdirSync(dirPath, { recursive: true });
    },
    chmod: (filePath, mode) => {
      fs.chmodSync(filePath, mode);
    },
    readFile: (filePath) => fs.readFileSync(filePath, "utf8"),
    writeFile: (filePath, content, mode) => {
      fs.writeFileSync(filePath, content, mode === undefined ? "utf8" : { encoding: "utf8", mode });
    },
    appendFile: (filePath, content) => {
      fs.appendFileSync(filePath, content, "utf8");
    },
    copyFile: (src, dest) => {
      fs.copyFileSync(src, dest);
    },
    unlink: (filePath) => {
      fs.unlinkSync(filePath);
    },
    rm: (targetPath, opts) => {
      fs.rmSync(targetPath, opts);
    },
    symlink: (target, linkPath) => {
      fs.symlinkSync(target, linkPath);
    },
    rename: (oldPath, newPath) => {
      fs.renameSync(oldPath, newPath);
    },
    mkdtemp: (prefix) => fs.mkdtempSync(prefix),
  };
}

function runCommand(
  command: string,
  args: string[],
  options: SpawnRunOptions = {},
): Promise<SpawnRunResult> {
  return new Promise((resolve) => {
    const child = childProcess.spawn(command, args, {
      env: options.env,
      cwd: options.cwd,
      stdio: options.captureStdout ? ["inherit", "pipe", "inherit"] : "inherit",
    });
    let stdout = "";
    let timedOut = false;
    let timeoutTimer: NodeJS.Timeout | undefined;
    let killTimer: NodeJS.Timeout | undefined;

    if (options.captureStdout && child.stdout) {
      child.stdout.setEncoding("utf8");
      child.stdout.on("data", (chunk: string) => {
        stdout += chunk;
      });
    }

    const onAbort = (): void => {
      child.kill("SIGTERM");
    };
    if (options.signal) {
      if (options.signal.aborted) onAbort();
      else options.signal.addEventListener("abort", onAbort, { once: true });
    }

    if (options.timeoutMs !== undefined && options.timeoutMs > 0) {
      timeoutTimer = setTimeout(() => {
        timedOut = true;
        child.kill("SIGTERM");
        killTimer = setTimeout(() => {
          child.kill("SIGKILL");
        }, 2_000);
        killTimer.unref();
      }, options.timeoutMs);
      timeoutTimer.unref();
    }

    const cleanup = (): void => {
      if (timeoutTimer) clearTimeout(timeoutTimer);
      if (killTimer) clearTimeout(killTimer);
      options.signal?.removeEventListener("abort", onAbort);
    };

    child.once("error", () => {
      cleanup();
      resolve({ status: 1, stdout, timedOut });
    });
    child.once("exit", (code, signal) => {
      cleanup();
      resolve({ status: timedOut ? 124 : exitStatusFrom(code, signal), stdout, timedOut });
    });
  });
}

function spawnBackgroundProcess(
  command: string,
  args: string[],
  options: { env?: NodeJS.ProcessEnv } = {},
): BackgroundChildHandle {
  const child = childProcess.spawn(command, args, {
    env: options.env,
    stdio: "inherit",
  });
  let exited = false;
  let recordedCode: number | null = null;
  const exitPromise = new Promise<number>((resolve) => {
    const finish = (code: number): void => {
      if (exited) return;
      exited = true;
      recordedCode = code;
      resolve(code);
    };
    child.once("exit", (code, signal) => finish(exitStatusFrom(code, signal)));
    child.once("error", () => finish(1));
  });

  return {
    get pid() {
      return child.pid;
    },
    kill: (signal: NodeJS.Signals = "SIGTERM") => {
      if (exited) return false;
      try {
        return child.kill(signal);
      } catch {
        return false;
      }
    },
    waitForExit: () => exitPromise,
    hasExited: () => exited,
    exitCode: () => recordedCode,
  };
}

export function createDefaultBootSpawn(): BootSpawn {
  return {
    run: runCommand,
    spawnBackground: spawnBackgroundProcess,
  };
}

export function defaultSleep(ms: number, signal?: AbortSignal): Promise<void> {
  if (signal?.aborted) return Promise.resolve();
  return new Promise((resolve) => {
    const onAbort = (): void => {
      clearTimeout(timer);
      resolve();
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

export function createDefaultBootSignals(): BootSignals {
  return {
    on: (signal, listener) => {
      process.on(signal, listener);
      return () => {
        process.off(signal, listener);
      };
    },
  };
}

function defaultExecve(file: string, args: string[], execEnv: NodeJS.ProcessEnv): never {
  if (!process.execve) {
    throw new Error("process.execve is unavailable on this platform");
  }
  return process.execve(file, args, execEnv);
}

export function createDefaultBootDeps(overrides: Partial<BootDeps> = {}): BootDeps {
  const env = overrides.env ?? process.env;
  return {
    env,
    paths: overrides.paths ?? createDefaultBootPaths(env),
    fs: overrides.fs ?? createDefaultBootFs(),
    spawn: overrides.spawn ?? createDefaultBootSpawn(),
    execve: overrides.execve ?? defaultExecve,
    fetch: overrides.fetch ?? ((url, init) => globalThis.fetch(url, init)),
    sleep: overrides.sleep ?? defaultSleep,
    log: overrides.log ?? ((message) => process.stdout.write(`${formatBootLogLine(message)}\n`)),
    stderr: overrides.stderr ?? ((message) => process.stderr.write(message)),
    signals: overrides.signals ?? createDefaultBootSignals(),
    beginWorkspaceIdentityBoot: overrides.beginWorkspaceIdentityBoot ?? beginWorkspaceIdentityBoot,
    healthPollIntervalMs: overrides.healthPollIntervalMs,
    healthFetchTimeoutMs: overrides.healthFetchTimeoutMs,
    retryDelayMs: overrides.retryDelayMs,
    supervisorRestartDelayMs: overrides.supervisorRestartDelayMs,
    prestopFlushTimeoutMs: overrides.prestopFlushTimeoutMs,
  };
}
