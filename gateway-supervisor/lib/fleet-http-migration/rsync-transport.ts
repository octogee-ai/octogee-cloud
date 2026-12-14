import { RSYNC_DAEMON_SYMLINK_POLICY } from "../rsync-staged-symlinks.js";
import { log as provisionerLog } from "@octogee/core/config";
import type { LogContext } from "@octogee/shared/server/service-logger";
import type { Request, Response } from "express";
import { spawn, type ChildProcess } from "node:child_process";
import * as fs from "node:fs/promises";
import * as net from "node:net";
import * as path from "node:path";
import { MIGRATION_RSYNC_PORT_DEFAULT } from "@octogee/shared/types/fleet-controller";
import { openMigrationTlsEndpoint, reserveLoopbackPort, type MigrationTlsEndpoint } from "../migration-rsync-tls.js";
import { type MigrationHandlerDeps, validateRsyncCredential } from "./shared.js";

export const RSYNC_IMPORT_MODULE = "state";
const RSYNC_READY_TIMEOUT_MS = 5_000;
const RSYNC_DAEMON_STOP_TIMEOUT_MS = 5_000;
export const RSYNC_BIN = "/usr/bin/rsync";

function normalizeLocalAddress(value: unknown): string | null {
  if (typeof value !== "string" || value.length === 0) return null;
  const normalized = value.startsWith("::ffff:") ? value.slice("::ffff:".length) : value;
  if (normalized === "0.0.0.0" || normalized === "::") return null;
  return net.isIP(normalized) ? normalized : null;
}

export function requestLocalAddress(req: Request): string {
  const socket = (req as Request & {
    socket?: {
      localAddress?: string;
      address?: () => string | net.AddressInfo;
    };
  }).socket;
  const direct = normalizeLocalAddress(socket?.localAddress);
  if (direct) return direct;
  const address = socket?.address?.() as unknown;
  const fromAddress = typeof address === "object" && address && "address" in address
    ? normalizeLocalAddress(address.address)
    : normalizeLocalAddress(address);
  return fromAddress ?? "127.0.0.1";
}



export function rsyncPortFromDeps(deps: MigrationHandlerDeps): number {
  if (deps.migrationRsyncPort !== undefined) return deps.migrationRsyncPort;
  const fromEnv = Number.parseInt(process.env.MIGRATION_RSYNC_PORT ?? "", 10);
  return Number.isInteger(fromEnv) && fromEnv > 0 ? fromEnv : MIGRATION_RSYNC_PORT_DEFAULT;
}

async function waitForTcpPort(port: number): Promise<void> {
  const deadline = Date.now() + RSYNC_READY_TIMEOUT_MS;
  let lastErr: unknown;
  while (Date.now() < deadline) {
    try {
      await new Promise<void>((resolve, reject) => {
        const socket = net.connect({ host: "127.0.0.1", port });
        socket.once("connect", () => {
          socket.end();
          resolve();
        });
        socket.once("error", reject);
        socket.setTimeout(500, () => {
          socket.destroy(new Error(`rsync port ${port} connect timeout`));
        });
      });
      return;
    } catch (err) {
      lastErr = err;
      await new Promise<void>((resolve) => setTimeout(resolve, 100));
    }
  }
  throw lastErr instanceof Error ? lastErr : new Error(`rsync port ${port} did not become ready`);
}

function rsyncDaemonExited(child: ReturnType<typeof spawn>): boolean {
  return child.exitCode !== null || child.signalCode !== null;
}

async function signalRsyncDaemonAndWait(
  child: ReturnType<typeof spawn>,
  signal: NodeJS.Signals,
): Promise<boolean> {
  if (rsyncDaemonExited(child)) return true;
  return new Promise<boolean>((resolve, reject) => {
    let timeout: NodeJS.Timeout | null = null;
    const cleanup = (): void => {
      child.removeListener("exit", onExit);
      child.removeListener("error", onError);
      if (timeout) clearTimeout(timeout);
    };
    const onExit = (): void => {
      cleanup();
      resolve(true);
    };
    const onError = (err: Error): void => {
      cleanup();
      reject(err);
    };
    child.once("exit", onExit);
    child.once("error", onError);
    if (rsyncDaemonExited(child)) {
      onExit();
      return;
    }
    timeout = setTimeout(() => {
      cleanup();
      resolve(false);
    }, RSYNC_DAEMON_STOP_TIMEOUT_MS);
    try {
      if (child.kill(signal)) return;
      if (rsyncDaemonExited(child)) {
        onExit();
        return;
      }
    } catch (err) {
      if (rsyncDaemonExited(child)) {
        onExit();
        return;
      }
      cleanup();
      reject(err);
      return;
    }
    cleanup();
    reject(new Error(`rsync daemon did not accept ${signal}`));
  });
}

export async function stopRsyncDaemon(child: ReturnType<typeof spawn>): Promise<void> {
  if (await signalRsyncDaemonAndWait(child, "SIGTERM")) return;
  if (await signalRsyncDaemonAndWait(child, "SIGKILL")) return;
  throw new Error("rsync daemon did not exit after SIGTERM and SIGKILL");
}

interface CheckedSpawnOptions {
  env?: NodeJS.ProcessEnv;
  timeoutMs?: number;
  signal?: AbortSignal;
  label: string;
}

function checkedChildCloseError(code: number | null, signal: NodeJS.Signals | null, label: string, output: string): Error | undefined {
  if (signal != null) return new Error(`${label} terminated by ${signal}: ${output}`);
  return code === 0 ? undefined : new Error(`${label} failed (code=${code ?? 1}): ${output}`);
}

export async function runSpawnChecked(command: string, args: string[], opts: CheckedSpawnOptions): Promise<void> {
  opts.signal?.throwIfAborted();
  const child = spawn(command, args, { env: opts.env, stdio: ["ignore", "pipe", "pipe"] });
  await waitForCheckedChildClose(child, opts);
}

function waitForCheckedChildClose(child: ChildProcess, opts: CheckedSpawnOptions): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    let stdout = "", stderr = "";
    let settled = false;
    let pendingFailure: { error: unknown } | undefined;
    let timeout: NodeJS.Timeout | undefined;
    let escalation: NodeJS.Timeout | undefined;
    const settle = (error?: unknown): void => {
      if (settled) return;
      settled = true;
      clearTimeout(timeout); clearTimeout(escalation);
      opts.signal?.removeEventListener("abort", abort);
      if (error !== undefined) reject(error);
      else resolve();
    };
    const signalChild = (signal: NodeJS.Signals) => {
      if (settled) return;
      try { child.kill(signal); }
      catch (error) { provisionerLog(`[migration-rsync] ${opts.label} ${signal} failed: ${String(error)}`); }
    };
    const stop = (error: unknown) => {
      if (settled || pendingFailure) return;
      pendingFailure = { error };
      escalation = setTimeout(() => signalChild("SIGKILL"), RSYNC_DAEMON_STOP_TIMEOUT_MS);
      signalChild("SIGTERM");
    };
    const abort = () => stop(opts.signal?.reason ?? new Error(`${opts.label} cancelled`));
    child.stdout?.on("data", (chunk) => { stdout += chunk.toString(); });
    child.stderr?.on("data", (chunk) => { stderr += chunk.toString(); });
    child.on("error", (error) => {
      if (child.pid === undefined) settle(error);
      else stop(error);
    });
    child.on("close", (code, signal) => settle(pendingFailure
      ? pendingFailure.error
      : checkedChildCloseError(code, signal, opts.label, stderr.trim() || stdout.trim())));
    opts.signal?.addEventListener("abort", abort, { once: true });
    if (opts.signal?.aborted) abort();
    if (opts.timeoutMs) timeout = setTimeout(() => stop(new Error(`${opts.label} timed out after ${opts.timeoutMs}ms`)), opts.timeoutMs);
  });
}

export async function writeRsyncDaemonConfig(params: {
  dir: string;
  stageDir: string;
  transferUser: string;
  transferKey: string;
}): Promise<{ configPath: string; secretsPath: string }> {
  const secretsPath = path.join(params.dir, "rsyncd.secrets");
  await fs.writeFile(secretsPath, `${params.transferUser}:${params.transferKey}\n`, {
    encoding: "utf-8",
    mode: 0o600,
  });
  const configPath = path.join(params.dir, "rsyncd.conf");
  const pidPath = path.join(params.dir, "rsyncd.pid");
  const lockPath = path.join(params.dir, "rsyncd.lock");
  await fs.writeFile(
    configPath,
    [
      "use chroot = no",
      RSYNC_DAEMON_SYMLINK_POLICY,
      "address = 127.0.0.1",
      "max connections = 1",
      "log file = /dev/stdout",
      `pid file = ${pidPath}`,
      `lock file = ${lockPath}`,
      `[${RSYNC_IMPORT_MODULE}]`,
      `  path = ${params.stageDir}`,
      "  read only = false",
      "  write only = true",
      "  list = false",
      `  auth users = ${params.transferUser}`,
      `  secrets file = ${secretsPath}`,
      "  hosts allow = 127.0.0.1",
      "",
    ].join("\n"),
    "utf-8",
  );
  return { configPath, secretsPath };
}

export function validateRsyncTransferCredentials(
  body: { transferUser?: unknown; transferKey?: unknown },
  res: Response,
): { transferUser: string; transferKey: string } | null {
  const transferUser = validateRsyncCredential(body.transferUser, "transferUser", res);
  if (!transferUser) return null;
  const transferKey = validateRsyncCredential(body.transferKey, "transferKey", res);
  if (!transferKey) return null;
  return { transferUser, transferKey };
}

export async function startRsyncTransport(input: {
  deps: MigrationHandlerDeps;
  tmpDir: string;
  configPath: string;
  publicPort: number;
  sourcePodIp?: string;
  log: (msg: string, fields?: LogContext) => void;
}): Promise<{ child: ReturnType<typeof spawn>; transport: MigrationTlsEndpoint; publicPort: number }> {
  const { deps } = input;
  const daemonPort = await (deps.reserveLoopbackPort ?? reserveLoopbackPort)();
  const child = spawn(
    RSYNC_BIN,
    ["--daemon", "--no-detach", `--config=${input.configPath}`, `--port=${daemonPort}`],
    { stdio: ["ignore", "ignore", "ignore"] },
  );
  try {
    await (deps.waitForRsyncReady ?? waitForTcpPort)(daemonPort);
    const transport = await (deps.openMigrationTlsEndpoint ?? openMigrationTlsEndpoint)({
      dir: input.tmpDir,
      publicPort: input.publicPort,
      upstreamPort: daemonPort,
      sourceIp: input.sourcePodIp,
      log: input.log,
    });
    return { child, transport, publicPort: transport.publicPort ?? input.publicPort };
  } catch (error) {
    await stopRsyncDaemon(child).catch(() => undefined);
    await fs.rm(input.tmpDir, { recursive: true, force: true }).catch(() => undefined);
    throw error;
  }
}
