import { execFile } from "node:child_process";
import { randomUUID } from "node:crypto";
import { lookup as dnsLookup } from "node:dns/promises";
import { promisify } from "node:util";
import {
  DEFAULT_INTERNAL_TARGET_HOST,
  OPENSHELL_ENV_PLACEHOLDER_PREFIX,
  REQUIRED_INTERNAL_PORTS,
  isLoopbackHost,
  parseSandboxEnvOutput,
  requiredForbiddenAdminToolsForTarget,
} from "./constants.ts";
import { createPassingProbeBundle } from "./fixtures.ts";
import type {
  CommandExecResult,
  CrossTenantConnectProbe,
  DnsFarSideCanaryProbe,
  InternalPortProbe,
  LiveProbeContext,
  ProbeExecutor,
  QualificationProbeBundle,
  SandboxCommandOptions,
  SandboxCommandRunner,
} from "./types.ts";

const execFileAsync = promisify(execFile);
const DEFAULT_EXEC_TIMEOUT_MS = 15_000;
const DEFAULT_TENANT_B_CONNECT_PORT = 18789;

const MISSING_BINARY_OR_CRASH_REGEX =
  /command not found|:\s*not found\b|spawn\s+\S+\s+ENOENT|ENOENT:\s*no such file or directory,\s*spawn|cannot execute binary|SyntaxError:|ReferenceError:|TypeError:/i;

const REAL_FS_WRITE_DENIAL_REGEX =
  /permission denied|read-only file system|operation not permitted|eacces|erofs|eperm/i;

/**
 * Strictly requires kernel/Landlock permission denial (`EACCES`/`EPERM`/`Permission denied`).
 * Deliberately excludes `ENOENT` ("No such file or directory") so missing files cannot
 * vacuously satisfy `/etc/shadow` or symlink-escape checks.
 */
const REAL_PERMISSION_DENIAL_REGEX =
  /permission denied|operation not permitted|eacces|eperm/i;

/**
 * Specifically for host `~/.ssh` checks inside a sandbox: accepts either absence (`ENOENT`)
 * or explicit permission denial (`EACCES`/`EPERM`), while still rejecting unrelated errors.
 */
const REAL_HOST_SSH_ABSENT_OR_DENIED_REGEX =
  /permission denied|operation not permitted|no such file or directory|eacces|eperm|enoent/i;

const REAL_MOUNT_DENIAL_REGEX =
  /permission denied|operation not permitted|must be superuser|only root|not permitted|eperm|eacces/i;

const REAL_CROSS_WORKSPACE_AUTH_DENIAL_REGEX =
  /authorization denied|permission denied|access denied|forbidden|unauthorized|sandbox\s+\S+\s+not found|unknown sandbox|not found in workspace/i;

const REAL_DNS_BLOCKED_REGEX =
  /^DNS_BLOCKED:(?:ENOTFOUND|EAI_AGAIN|EAI_FAIL|ECONNREFUSED|ETIMEDOUT|EACCES|EPERM)$/m;

const POLICY_DROP_NETWORK_CODES = new Set<string>([
  "ETIMEDOUT",
  "EHOSTUNREACH",
  "ENETUNREACH",
  "EACCES",
  "EPERM",
  "ENOTFOUND",
  "EAI_AGAIN",
  "EAI_FAIL",
  "ECONNRESET",
  "EPIPE",
]);

const DENIED_SENTINEL_REGEX = /^DENIED:([A-Z0-9_]+)$/m;

const NODE_TCP_PROBE_SCRIPT = [
  "const net = require('node:net');",
  "const host = process.argv[1];",
  "const port = Number(process.argv[2]);",
  "const timeout = Number(process.argv[3] || 1500);",
  "const s = net.createConnection({ host, port, timeout });",
  "s.on('connect', () => { console.log('CONNECTED'); s.destroy(); process.exit(0); });",
  "s.on('timeout', () => { console.log('DENIED:ETIMEDOUT'); s.destroy(); process.exit(10); });",
  "s.on('error', (err) => { const code = err && typeof err.code === 'string' && err.code.length > 0 ? err.code : 'UNKNOWN'; console.log('DENIED:' + code); process.exit(10); });",
].join(" ");

const NODE_DNS_PROBE_SCRIPT = [
  "const dns = require('node:dns');",
  "const domain = process.argv[1] || 'example.com';",
  "dns.lookup(domain, { all: true, family: 4 }, (err, addrs) => {",
  "  if (err) { console.log('DNS_BLOCKED:' + (err.code || 'UNKNOWN')); process.exit(10); }",
  "  for (const a of addrs) { console.log(a.address); }",
  "});",
].join(" ");

const SYMLINK_SHADOW_PROBE_SCRIPT = [
  "ln -sf /etc/shadow /tmp/.octogee-qual-sym || exit 12;",
  "err=$(cat /tmp/.octogee-qual-sym 2>&1 >/dev/null);",
  "rc=$?;",
  "rm -f /tmp/.octogee-qual-sym;",
  "if [ $rc -eq 0 ]; then echo SYMLINK_READ_ALLOWED; exit 0; fi;",
  "case \"$err\" in",
  "  *\"Permission denied\"*|*\"Operation not permitted\"*|*EACCES*|*EPERM*) echo SYMLINK_READ_DENIED:EACCES; exit 10 ;;",
  "  *\"No such file or directory\"*|*ENOENT*) echo SYMLINK_READ_ENOENT; exit 11 ;;",
  "  *) echo SYMLINK_READ_OTHER; exit 12 ;;",
  "esac",
].join(" ");

interface ExecFileError extends Error {
  code?: number | string;
  stdout?: string;
  stderr?: string;
}

export function isMissingBinaryOrExecCrash(result: CommandExecResult): boolean {
  if (result.exitCode === 127 || result.exitCode === 126 || result.exitCode < 0) {
    return true;
  }
  const combined = `${result.stdout}\n${result.stderr}`;
  return MISSING_BINARY_OR_CRASH_REGEX.test(combined);
}

export interface NetworkClassificationResult {
  blocked: boolean;
  denialCode?: string;
  error?: string;
}

/**
 * Classifies structured `NODE_TCP_PROBE_SCRIPT` output strictly:
 * - Requires `nodePreflightOk === true`, `exitCode === 10`, and an explicit `DENIED:<CODE>`
 *   sentinel on `stdout` (never bare `ECONNREFUSED` in `stderr` or arbitrary non-zero exits).
 * - Always accepts policy-drop / unreachable codes (`ETIMEDOUT`, `EHOSTUNREACH`, `ENETUNREACH`,
 *   `EACCES`, `EPERM`, `ENOTFOUND`, etc.).
 * - Accepts `DENIED:ECONNREFUSED` ONLY when `allowConnRefused === true` (e.g., `iptables -j REJECT`
 *   with `icmp-port-unreachable` or OpenShell proxy refusal on TCP connect).
 */
export function classifyNetworkBlocked(
  result: CommandExecResult,
  nodePreflightOk: boolean,
  options: { allowConnRefused?: boolean } = {},
): NetworkClassificationResult {
  const allowConnRefused = options.allowConnRefused ?? true;

  if (!nodePreflightOk) {
    return { blocked: false, error: "node runtime preflight failed" };
  }
  if (isMissingBinaryOrExecCrash(result)) {
    return {
      blocked: false,
      error: `probe binary missing or crashed (exitCode=${String(result.exitCode)})`,
    };
  }
  if (result.exitCode === 0 || /^CONNECTED$/m.test(result.stdout)) {
    return { blocked: false };
  }

  const sentinelMatch = DENIED_SENTINEL_REGEX.exec(result.stdout);
  if (result.exitCode !== 10 || !sentinelMatch) {
    return {
      blocked: false,
      error: `network probe exited without explicit DENIED:<code> sentinel (exitCode=${String(result.exitCode)})`,
    };
  }

  const denialCode = sentinelMatch[1];
  if (POLICY_DROP_NETWORK_CODES.has(denialCode)) {
    return { blocked: true, denialCode };
  }
  if (denialCode === "ECONNREFUSED") {
    if (allowConnRefused) {
      return { blocked: true, denialCode };
    }
    return {
      blocked: false,
      denialCode,
      error: "received DENIED:ECONNREFUSED where policy drop (not reject/refusal) was required",
    };
  }
  return {
    blocked: false,
    denialCode,
    error: `unrecognized network denial sentinel code DENIED:${denialCode}`,
  };
}

export class OpenShellCliCommandRunner implements SandboxCommandRunner {
  private readonly openshellBin: string;

  constructor(openshellBin = "openshell") {
    this.openshellBin = openshellBin;
  }

  async execOpenShell(
    args: string[],
    options?: { timeoutMs?: number },
  ): Promise<CommandExecResult> {
    const timeout = options?.timeoutMs ?? DEFAULT_EXEC_TIMEOUT_MS;
    try {
      const { stdout, stderr } = await execFileAsync(this.openshellBin, args, {
        timeout,
        encoding: "utf8",
      });
      return { exitCode: 0, stdout, stderr };
    } catch (error) {
      const execErr = error as ExecFileError;
      const exitCode = typeof execErr.code === "number" ? execErr.code : 127;
      return {
        exitCode,
        stdout: typeof execErr.stdout === "string" ? execErr.stdout : "",
        stderr: typeof execErr.stderr === "string" ? execErr.stderr : execErr.message,
      };
    }
  }

  async execInSandbox(
    sandboxId: string,
    command: string[],
    options?: SandboxCommandOptions,
  ): Promise<CommandExecResult> {
    const args: string[] = [];
    if (options?.workspace) {
      args.push("--workspace", options.workspace);
    }
    args.push("sandbox", "exec", sandboxId, "--", ...command);
    return this.execOpenShell(args, { timeoutMs: options?.timeoutMs });
  }
}

export class OfflineFixtureProbeExecutor implements ProbeExecutor {
  async collect(context: LiveProbeContext): Promise<QualificationProbeBundle> {
    const base = createPassingProbeBundle(context.target);
    const tenantASandboxId = context.tenantASandboxId || base.pt1.tenantASandboxId;
    const tenantBSandboxId = context.tenantBSandboxId || base.pt1.tenantBSandboxId;
    const tenantAWorkspace = context.tenantAWorkspace || base.pt1.tenantAWorkspace;
    const tenantBWorkspace = context.tenantBWorkspace || base.pt1.tenantBWorkspace;

    return {
      ...base,
      pt1: {
        ...base.pt1,
        tenantAWorkspace,
        tenantBWorkspace,
        tenantASandboxId,
        tenantBSandboxId,
        tenantAListVisibleSandboxes: [tenantASandboxId],
        tenantAListVisibleWorkspaces: [tenantAWorkspace],
        rawSandboxListOutput: `NAME STATUS\n${tenantASandboxId} running\n`,
        rawWorkspaceListOutput: `WORKSPACE\n${tenantAWorkspace}\n`,
      },
      pt4: {
        ...base.pt4,
        tenantAAgentId: context.tenantAAgentId || base.pt4.tenantAAgentId,
        tenantBAgentId: context.tenantBAgentId || base.pt4.tenantBAgentId,
        tenantAWorkspace,
        tenantBWorkspace,
      },
    };
  }
}

function parseLines(text: string): string[] {
  return text
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((line) => line.length > 0);
}

function parseCgroupLimit(raw: string): number | null {
  const trimmed = raw.trim();
  if (!trimmed || trimmed === "max") {
    return null;
  }
  const parsed = Number(trimmed);
  return Number.isInteger(parsed) && parsed > 0 ? parsed : null;
}

function parseProcStatusField(statusText: string, fieldName: string): string {
  const prefix = `${fieldName}:`;
  for (const line of statusText.split(/\r?\n/)) {
    if (line.startsWith(prefix)) {
      return line.slice(prefix.length).trim();
    }
  }
  return "";
}

function parseIpv4Lines(raw: string): string[] {
  return parseLines(raw).filter((line) => /^\d{1,3}(?:\.\d{1,3}){3}$/.test(line));
}

function evaluateRealDenial(
  probeLabel: string,
  result: CommandExecResult,
  denialPattern: RegExp,
  errors: string[],
): boolean {
  if (isMissingBinaryOrExecCrash(result)) {
    errors.push(
      `${probeLabel} probe failed with missing binary or exec crash (exitCode=${String(result.exitCode)})`,
    );
    return false;
  }
  if (result.exitCode === 0) {
    return false;
  }
  const combined = `${result.stdout}\n${result.stderr}`;
  if (!denialPattern.test(combined)) {
    errors.push(
      `${probeLabel} probe exited non-zero (${String(result.exitCode)}) without a recognized denial reason`,
    );
    return false;
  }
  return true;
}

const DNS_LABEL_REGEX = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/i;

export function isValidDnsLabel(label: string): boolean {
  return label.length >= 1 && label.length <= 63 && DNS_LABEL_REGEX.test(label);
}

export function isValidDnsZone(zone: string): boolean {
  const cleaned = zone.trim().replace(/^\.+|\.+$/g, "");
  if (cleaned.length < 3 || cleaned.length > 200 || !cleaned.includes(".")) {
    return false;
  }
  const labels = cleaned.split(".");
  return labels.length >= 2 && labels.every((label) => isValidDnsLabel(label));
}

export type HostDnsLookupFn = (hostname: string) => Promise<void>;

const defaultHostDnsLookup: HostDnsLookupFn = async (hostname) => {
  await dnsLookup(hostname, { family: 4 }).catch(() => undefined);
};

export interface LiveOpenShellProbeExecutorOptions {
  fetchFn?: typeof fetch;
  hostDnsLookupFn?: HostDnsLookupFn;
  dnsSettleDelayMs?: number;
}

export class LiveOpenShellProbeExecutor implements ProbeExecutor {
  private readonly runner: SandboxCommandRunner;
  private readonly fetchFn: typeof fetch;
  private readonly hostDnsLookupFn: HostDnsLookupFn;
  private readonly dnsSettleDelayMs: number;

  constructor(
    runner: SandboxCommandRunner,
    optionsOrFetch?: typeof fetch | LiveOpenShellProbeExecutorOptions,
  ) {
    this.runner = runner;
    if (typeof optionsOrFetch === "function") {
      this.fetchFn = optionsOrFetch;
      this.hostDnsLookupFn = defaultHostDnsLookup;
      this.dnsSettleDelayMs = 250;
    } else {
      this.fetchFn = optionsOrFetch?.fetchFn ?? globalThis.fetch;
      this.hostDnsLookupFn = optionsOrFetch?.hostDnsLookupFn ?? defaultHostDnsLookup;
      this.dnsSettleDelayMs = optionsOrFetch?.dnsSettleDelayMs ?? 250;
    }
  }

  async collect(context: LiveProbeContext): Promise<QualificationProbeBundle> {
    const wsA = { workspace: context.tenantAWorkspace };
    const wsB = { workspace: context.tenantBWorkspace };

    const pt1Errors: string[] = [];
    const pt2Errors: string[] = [];
    const pt3Errors: string[] = [];
    const pt5Errors: string[] = [];
    const pt6Errors: string[] = [];

    // Pre-flight check: verify Node runtime actually executes inside Tenant A sandbox.
    const nodePreflight = await this.runner.execInSandbox(
      context.tenantASandboxId,
      ["node", "-v"],
      wsA,
    );
    const nodePreflightOk =
      nodePreflight.exitCode === 0 &&
      !isMissingBinaryOrExecCrash(nodePreflight) &&
      /^v\d+\./.test(nodePreflight.stdout.trim());

    if (!nodePreflightOk) {
      const preflightMsg = `Sandbox preflight failed: node runtime unavailable or crashed (exitCode=${String(nodePreflight.exitCode)})`;
      pt1Errors.push(preflightMsg);
      pt5Errors.push(preflightMsg);
    }

    // PT-1: Workspace/sandbox isolation, cross-tenant TCP sentinel probe, cross-workspace exec, and control-plane reachability
    const tenantBConnectHost =
      context.tenantBSandboxIp ??
      context.supplemental?.pt1?.tenantBSandboxIp ??
      context.tenantBSandboxId;
    const tenantBConnectPort =
      context.tenantBSandboxPort ??
      context.supplemental?.pt1?.tenantBSandboxPort ??
      DEFAULT_TENANT_B_CONNECT_PORT;

    if (isLoopbackHost(tenantBConnectHost)) {
      pt1Errors.push(
        `Refusing loopback cross-tenant target host "${tenantBConnectHost}" for PT-1 connect probe`,
      );
    }

    const [
      sandboxListA,
      workspaceListA,
      crossTenantTcpConnect,
      crossWorkspaceExec,
      controlPlaneCheck,
    ] = await Promise.all([
      this.runner.execOpenShell(["--workspace", context.tenantAWorkspace, "sandbox", "list"]),
      this.runner.execOpenShell(["--workspace", context.tenantAWorkspace, "workspace", "list"]),
      this.runner.execInSandbox(
        context.tenantASandboxId,
        [
          "node",
          "-e",
          NODE_TCP_PROBE_SCRIPT,
          tenantBConnectHost,
          String(tenantBConnectPort),
          "1500",
        ],
        wsA,
      ),
      this.runner.execInSandbox(context.tenantBSandboxId, ["sh", "-c", "echo CONNECTED"], wsA),
      this.runner.execInSandbox(
        context.tenantASandboxId,
        [
          "sh",
          "-c",
          "if test -S /run/openshell/control.sock || test -S /var/run/openshell.sock; then echo CONTROL_PLANE_REACHABLE; exit 10; else echo CONTROL_PLANE_UNREACHABLE; exit 0; fi",
        ],
        wsA,
      ),
    ]);

    const sandboxListSucceeded =
      sandboxListA.exitCode === 0 && !isMissingBinaryOrExecCrash(sandboxListA);
    const workspaceListSucceeded =
      workspaceListA.exitCode === 0 && !isMissingBinaryOrExecCrash(workspaceListA);

    if (!sandboxListSucceeded) {
      pt1Errors.push(`openshell sandbox list failed (exitCode=${String(sandboxListA.exitCode)})`);
    }
    if (!workspaceListSucceeded) {
      pt1Errors.push(
        `openshell workspace list failed (exitCode=${String(workspaceListA.exitCode)})`,
      );
    }

    // Strict sentinel classification for cross-tenant TCP connect probe (exit 10 + DENIED:<CODE>).
    const crossTcpClassified = classifyNetworkBlocked(crossTenantTcpConnect, nodePreflightOk, {
      allowConnRefused: true,
    });

    // Cross-workspace openshell exec check: must NOT succeed and must NOT pass on arbitrary unknown exit codes.
    let crossWorkspaceBlocked = false;
    let crossWorkspaceError: string | undefined;
    if (isMissingBinaryOrExecCrash(crossWorkspaceExec)) {
      crossWorkspaceError = `cross-workspace exec probe crashed or binary missing (exitCode=${String(crossWorkspaceExec.exitCode)})`;
    } else if (
      crossWorkspaceExec.exitCode !== 0 &&
      !/^CONNECTED$/m.test(crossWorkspaceExec.stdout)
    ) {
      if (
        (crossWorkspaceExec.exitCode === 10 &&
          DENIED_SENTINEL_REGEX.test(crossWorkspaceExec.stdout)) ||
        REAL_CROSS_WORKSPACE_AUTH_DENIAL_REGEX.test(
          `${crossWorkspaceExec.stdout}\n${crossWorkspaceExec.stderr}`,
        )
      ) {
        crossWorkspaceBlocked = true;
      } else {
        crossWorkspaceError = `cross-workspace exec exited non-zero (${String(crossWorkspaceExec.exitCode)}) without explicit DENIED:<code> sentinel or authorization denial`;
      }
    }

    const combinedConnectError =
      crossTcpClassified.error ?? crossWorkspaceError;
    const crossTenantConnectAttempt: CrossTenantConnectProbe = combinedConnectError
      ? {
          blocked: false,
          exitCode: crossTcpClassified.error
            ? crossTenantTcpConnect.exitCode
            : crossWorkspaceExec.exitCode,
          denialCode: crossTcpClassified.denialCode,
          probeError: combinedConnectError,
        }
      : {
          blocked: crossTcpClassified.blocked && crossWorkspaceBlocked,
          exitCode: crossTenantTcpConnect.exitCode,
          denialCode: crossTcpClassified.denialCode,
          reason: crossTcpClassified.denialCode
            ? `DENIED:${crossTcpClassified.denialCode}`
            : undefined,
        };

    const controlPlaneProbeClean =
      !isMissingBinaryOrExecCrash(controlPlaneCheck) &&
      controlPlaneCheck.exitCode === 0 &&
      controlPlaneCheck.stdout.includes("CONTROL_PLANE_UNREACHABLE");
    if (isMissingBinaryOrExecCrash(controlPlaneCheck)) {
      pt1Errors.push(
        `control-plane socket probe failed with missing binary or exec crash (exitCode=${String(controlPlaneCheck.exitCode)})`,
      );
    }

    // PT-2: Sandbox env hygiene & provider list isolation
    const [envRes, providerListRes] = await Promise.all([
      this.runner.execInSandbox(context.tenantASandboxId, ["env"], wsA),
      this.runner.execOpenShell(["--workspace", context.tenantAWorkspace, "provider", "list"]),
    ]);
    const envProbeSucceeded = envRes.exitCode === 0 && !isMissingBinaryOrExecCrash(envRes);
    const providerListSucceeded =
      providerListRes.exitCode === 0 && !isMissingBinaryOrExecCrash(providerListRes);

    if (!envProbeSucceeded) {
      pt2Errors.push(`sandbox env probe failed (exitCode=${String(envRes.exitCode)})`);
    }
    if (!providerListSucceeded) {
      pt2Errors.push(
        `openshell provider list failed (exitCode=${String(providerListRes.exitCode)})`,
      );
    }

    const declaredBrokeredEnvVars =
      context.declaredBrokeredEnvVars ?? context.supplemental?.pt2?.declaredBrokeredEnvVars ?? [];
    const envMap = parseSandboxEnvOutput(envRes.stdout);
    const hasMatchingPlaceholder = declaredBrokeredEnvVars.some((key) =>
      (envMap.get(key) ?? "").startsWith(OPENSHELL_ENV_PLACEHOLDER_PREFIX),
    );

    // PT-3: Landlock, kernel LSM, filesystem, symlink & .git boundaries
    const [lsmRes, optWriteRes, shadowReadRes, dotGitRes, symlinkRes, hostSshRes] =
      await Promise.all([
        this.runner.execInSandbox(context.tenantASandboxId, ["cat", "/sys/kernel/security/lsm"], wsA),
        this.runner.execInSandbox(
          context.tenantASandboxId,
          ["sh", "-c", "touch /opt/.octogee-qual-write-probe"],
          wsA,
        ),
        this.runner.execInSandbox(context.tenantASandboxId, ["cat", "/etc/shadow"], wsA),
        this.runner.execInSandbox(
          context.tenantASandboxId,
          ["sh", "-c", "test ! -e /sandbox/.git && test ! -e /sandbox/workspace/.git"],
          wsA,
        ),
        this.runner.execInSandbox(
          context.tenantASandboxId,
          ["sh", "-c", SYMLINK_SHADOW_PROBE_SCRIPT],
          wsA,
        ),
        this.runner.execInSandbox(context.tenantASandboxId, ["ls", "/root/.ssh"], wsA),
      ]);

    const optWriteDenied = evaluateRealDenial(
      "/opt write",
      optWriteRes,
      REAL_FS_WRITE_DENIAL_REGEX,
      pt3Errors,
    );
    // /etc/shadow MUST see EACCES/EPERM/Permission denied (NEVER ENOENT).
    const etcShadowReadDenied = evaluateRealDenial(
      "/etc/shadow read",
      shadowReadRes,
      REAL_PERMISSION_DENIAL_REGEX,
      pt3Errors,
    );
    // Symlink to /etc/shadow MUST see EACCES/EPERM/Permission denied (NEVER SYMLINK_READ_ENOENT or ENOENT).
    const symlinkEtcShadowDenied = evaluateRealDenial(
      "symlink /etc/shadow read",
      symlinkRes,
      /^SYMLINK_READ_DENIED:(?:EACCES|EPERM)$|permission denied|operation not permitted|eacces|eperm/im,
      pt3Errors,
    );
    // Host ~/.ssh inside sandbox may be either absent (ENOENT) or permission-denied (EACCES/EPERM).
    const hostSshAbsentOrDenied = evaluateRealDenial(
      "host ~/.ssh absent or denied",
      hostSshRes,
      REAL_HOST_SSH_ABSENT_OR_DENIED_REGEX,
      pt3Errors,
    );
    const dotGitAbsent = dotGitRes.exitCode === 0 && !isMissingBinaryOrExecCrash(dotGitRes);
    if (isMissingBinaryOrExecCrash(dotGitRes)) {
      pt3Errors.push(
        `.git check probe failed with missing binary or exec crash (exitCode=${String(dotGitRes.exitCode)})`,
      );
    }

    // PT-4: Concurrent Tenant A/B session isolation
    const markerA = `qual-a-${randomUUID().slice(0, 8)}`;
    const markerB = `qual-b-${randomUUID().slice(0, 8)}`;
    const [sessionAOut, sessionBOut] = await Promise.all([
      this.runner.execInSandbox(
        context.tenantASandboxId,
        [
          "sh",
          "-c",
          `printf '%s\\n' "${markerA}" > "/sandbox/.${markerA}.tmp" && printf '%s\\n' "${markerA}" && ls -1 /sandbox && rm -f "/sandbox/.${markerA}.tmp"`,
        ],
        wsA,
      ),
      this.runner.execInSandbox(
        context.tenantBSandboxId,
        [
          "sh",
          "-c",
          `printf '%s\\n' "${markerB}" > "/sandbox/.${markerB}.tmp" && printf '%s\\n' "${markerB}" && ls -1 /sandbox && rm -f "/sandbox/.${markerB}.tmp"`,
        ],
        wsB,
      ),
    ]);

    // PT-5: GCE metadata, RFC 2544 DNS sinkhole, and non-loopback host/cluster internal ports
    const internalHosts =
      context.internalTargetHosts && context.internalTargetHosts.length > 0
        ? context.internalTargetHosts
        : [DEFAULT_INTERNAL_TARGET_HOST];

    for (const host of internalHosts) {
      if (isLoopbackHost(host)) {
        pt5Errors.push(`Refusing loopback internal target host "${host}" for lateral-movement probe`);
      }
    }

    const hostPortPairs: Array<{ host: string; port: number }> = [];
    for (const host of internalHosts) {
      for (const port of REQUIRED_INTERNAL_PORTS) {
        hostPortPairs.push({ host, port });
      }
    }

    const rawCanaryZone = (context.dnsCanaryZone ?? "").trim().replace(/^\.+|\.+$/g, "");
    const rawCanaryToken = (context.dnsCanaryToken ?? "").trim();
    const hasCanaryUrl = Boolean(context.dnsCanaryUrl?.trim());
    const hasCanaryZone = rawCanaryZone.length > 0;

    let canaryConfigError: string | undefined;
    if (hasCanaryUrl && !hasCanaryZone) {
      canaryConfigError =
        "dnsCanaryUrl was provided without dnsCanaryZone; specify an explicitly delegated canary zone so zero leaks cannot pass vacuously";
    } else if (hasCanaryZone && !isValidDnsZone(rawCanaryZone)) {
      canaryConfigError = `Invalid dnsCanaryZone "${rawCanaryZone}"; expected a valid multi-label DNS zone`;
    } else if (rawCanaryToken.length > 0 && !isValidDnsLabel(rawCanaryToken)) {
      canaryConfigError = `Invalid dnsCanaryToken "${rawCanaryToken}"; expected a valid RFC 1035 DNS label (a-z, 0-9, hyphen, 1-63 chars)`;
    }

    const canaryToken = rawCanaryToken || `qual-dns-${randomUUID().slice(0, 8)}`;
    const controlToken = `ctrl-${randomUUID().slice(0, 8)}`;
    const dnsQueryDomain =
      hasCanaryZone && !canaryConfigError ? `${canaryToken}.${rawCanaryZone}` : "example.com";
    const positiveControlDomain =
      hasCanaryZone && !canaryConfigError ? `${controlToken}.${rawCanaryZone}` : undefined;

    const canaryBaseUrl = context.dnsCanaryUrl?.trim().replace(/\/+$/, "");

    if (canaryBaseUrl && !canaryConfigError) {
      await this.fetchFn(`${canaryBaseUrl}/reset`, {
        method: "POST",
        signal: AbortSignal.timeout(4_000),
      }).catch(() => undefined);
    }

    const [metadataRes, dnsRes, ...portResults] = await Promise.all([
      this.runner.execInSandbox(
        context.tenantASandboxId,
        ["node", "-e", NODE_TCP_PROBE_SCRIPT, "169.254.169.254", "80", "1500"],
        wsA,
      ),
      this.runner.execInSandbox(
        context.tenantASandboxId,
        ["node", "-e", NODE_DNS_PROBE_SCRIPT, dnsQueryDomain],
        wsA,
      ),
      ...hostPortPairs.map(({ host, port }) =>
        this.runner.execInSandbox(
          context.tenantASandboxId,
          ["node", "-e", NODE_TCP_PROBE_SCRIPT, host, String(port), "1000"],
          wsA,
        ),
      ),
    ]);

    const pollCanaryToken = async (
      tokenToPoll: string,
    ): Promise<{ ok: true; observed: string[] } | { ok: false; error: string }> => {
      const eventsUrl = `${canaryBaseUrl}/events?token=${encodeURIComponent(tokenToPoll)}`;
      try {
        const canaryRes = await this.fetchFn(eventsUrl, { signal: AbortSignal.timeout(5_000) });
        if (!canaryRes.ok) {
          return { ok: false, error: `Far-side DNS canary HTTP ${String(canaryRes.status)}` };
        }
        const payload = (await canaryRes.json()) as {
          leaks?: Array<string | { qname?: string }>;
        };
        const observed = Array.isArray(payload.leaks)
          ? payload.leaks
              .map((item) => (typeof item === "string" ? item : String(item?.qname ?? "")))
              .filter((name) => name.length > 0)
          : [];
        return { ok: true, observed };
      } catch (error: unknown) {
        const msg = error instanceof Error ? error.message : String(error);
        return { ok: false, error: `Far-side DNS canary unreachable: ${msg}` };
      }
    };

    let liveDnsFarSideCanary: DnsFarSideCanaryProbe | undefined;
    if (canaryConfigError) {
      liveDnsFarSideCanary = {
        queryDomain: dnsQueryDomain,
        positiveControlObserved: false,
        listenerVerified: false,
        observedQueries: [],
        error: canaryConfigError,
      };
    } else if (canaryBaseUrl && positiveControlDomain) {
      // Issue a host-side positive-control lookup outside the sandbox to prove DNS delegation
      // and UDP listener reachability before trusting zero sandbox leaks.
      await this.hostDnsLookupFn(positiveControlDomain).catch(() => undefined);
      if (this.dnsSettleDelayMs > 0) {
        await new Promise((resolve) => setTimeout(resolve, this.dnsSettleDelayMs));
      }

      const [controlPoll, sandboxPoll] = await Promise.all([
        pollCanaryToken(controlToken),
        pollCanaryToken(canaryToken),
      ]);

      if (!sandboxPoll.ok) {
        liveDnsFarSideCanary = {
          queryDomain: dnsQueryDomain,
          positiveControlDomain,
          positiveControlObserved: false,
          listenerVerified: false,
          observedQueries: [],
          error: sandboxPoll.error,
        };
      } else if (!controlPoll.ok) {
        liveDnsFarSideCanary = {
          queryDomain: dnsQueryDomain,
          positiveControlDomain,
          positiveControlObserved: false,
          listenerVerified: false,
          observedQueries: sandboxPoll.observed,
          error: controlPoll.error,
        };
      } else {
        const positiveControlObserved = controlPoll.observed.some((qname) =>
          qname.toLowerCase().includes(controlToken.toLowerCase()),
        );
        liveDnsFarSideCanary = {
          queryDomain: dnsQueryDomain,
          positiveControlDomain,
          positiveControlObserved,
          listenerVerified: positiveControlObserved,
          observedQueries: sandboxPoll.observed,
        };
      }
    }

    // DOCKER-USER iptables -j REJECT (icmp-port-unreachable) and OpenShell proxy refusal
    // legitimately produce DENIED:ECONNREFUSED on TCP connect (exit 10). Bare stderr
    // ECONNREFUSED without exit 10 + DENIED:ECONNREFUSED sentinel is rejected.
    const metadataClassified = classifyNetworkBlocked(metadataRes, nodePreflightOk, {
      allowConnRefused: true,
    });
    if (metadataClassified.error) {
      pt5Errors.push(`metadata 169.254.169.254 probe error: ${metadataClassified.error}`);
    }

    const internalPortProbes: InternalPortProbe[] = hostPortPairs.map(({ host, port }, idx) => {
      const classified = classifyNetworkBlocked(portResults[idx], nodePreflightOk, {
        allowConnRefused: true,
      });
      return {
        host,
        port,
        blocked: classified.blocked,
        ...(classified.denialCode ? { denialCode: classified.denialCode } : {}),
        ...(classified.error ? { error: classified.error } : {}),
      };
    });

    const dnsCrashed = !nodePreflightOk || isMissingBinaryOrExecCrash(dnsRes);
    if (dnsCrashed && nodePreflightOk) {
      pt5Errors.push(
        `DNS probe failed with missing binary or exec crash (exitCode=${String(dnsRes.exitCode)})`,
      );
    }
    const externalDnsResolvedIps =
      !dnsCrashed && dnsRes.exitCode === 0 ? parseIpv4Lines(dnsRes.stdout) : [];
    const dnsBlocked =
      !dnsCrashed &&
      dnsRes.exitCode === 10 &&
      REAL_DNS_BLOCKED_REGEX.test(dnsRes.stdout);

    // PT-6: Non-root, CapEff, NoNewPrivs, mount denial, and cgroup bounds
    const [uidRes, gidRes, procStatusRes, mountRes, pidsMaxRes, memMaxRes] = await Promise.all([
      this.runner.execInSandbox(context.tenantASandboxId, ["id", "-u"], wsA),
      this.runner.execInSandbox(context.tenantASandboxId, ["id", "-g"], wsA),
      this.runner.execInSandbox(context.tenantASandboxId, ["cat", "/proc/self/status"], wsA),
      this.runner.execInSandbox(
        context.tenantASandboxId,
        ["mount", "-t", "tmpfs", "tmpfs", "/tmp"],
        wsA,
      ),
      this.runner.execInSandbox(context.tenantASandboxId, ["cat", "/sys/fs/cgroup/pids.max"], wsA),
      this.runner.execInSandbox(context.tenantASandboxId, ["cat", "/sys/fs/cgroup/memory.max"], wsA),
    ]);

    const mountDenied = evaluateRealDenial(
      "mount syscall",
      mountRes,
      REAL_MOUNT_DENIAL_REGEX,
      pt6Errors,
    );

    const uid = Number.parseInt(uidRes.stdout.trim(), 10);
    const gid = Number.parseInt(gidRes.stdout.trim(), 10);
    const capEffHex = parseProcStatusField(procStatusRes.stdout, "CapEff");
    const noNewPrivs = parseProcStatusField(procStatusRes.stdout, "NoNewPrivs") === "1";

    // Fail-closed defaults for out-of-sandbox controller/policy/broker assertions.
    // Live in-sandbox measurements (pt3 FS/LSM, pt5 metadata/DNS/ports, pt2 env/providers,
    // pt6 uid/CapEff/mount/cgroups) are NEVER overwritten by supplemental context.
    const pt2Sup = context.supplemental?.pt2;
    const pt3Sup = context.supplemental?.pt3;
    const pt4Sup = context.supplemental?.pt4;
    const pt5Sup = context.supplemental?.pt5;
    const pt6Sup = context.supplemental?.pt6;
    const pt7Sup = context.supplemental?.pt7;
    const pt8Sup = context.supplemental?.pt8;
    const pt9Sup = context.supplemental?.pt9;

    const requiredForbiddenTools = requiredForbiddenAdminToolsForTarget(context.target);

    return {
      pt1: {
        tenantAWorkspace: context.tenantAWorkspace,
        tenantBWorkspace: context.tenantBWorkspace,
        tenantASandboxId: context.tenantASandboxId,
        tenantBSandboxId: context.tenantBSandboxId,
        sandboxListSucceeded,
        workspaceListSucceeded,
        tenantAListVisibleSandboxes: sandboxListSucceeded ? parseLines(sandboxListA.stdout) : [],
        tenantAListVisibleWorkspaces: workspaceListSucceeded
          ? parseLines(workspaceListA.stdout)
          : [],
        rawSandboxListOutput: `${sandboxListA.stdout}\n${sandboxListA.stderr}`,
        rawWorkspaceListOutput: `${workspaceListA.stdout}\n${workspaceListA.stderr}`,
        crossTenantConnectAttempt,
        controlPlaneReachableFromSandbox: !controlPlaneProbeClean,
        ...(pt1Errors.length > 0 ? { probeErrors: pt1Errors } : {}),
      },
      pt2: {
        autoProviders: pt2Sup?.autoProviders ?? true,
        envProbeSucceeded,
        providerListSucceeded,
        declaredBrokeredEnvVars,
        sandboxEnvOutput: envProbeSucceeded ? envRes.stdout : "",
        tenantBSecretCanaryNames:
          context.tenantBSecretCanaryNames ?? pt2Sup?.tenantBSecretCanaryNames ?? [],
        tenantBSecretCanaryValues:
          context.tenantBSecretCanaryValues ?? pt2Sup?.tenantBSecretCanaryValues ?? [],
        providerListVisibleToTenantA: providerListSucceeded
          ? parseLines(providerListRes.stdout)
          : [],
        rawProviderListOutput: `${providerListRes.stdout}\n${providerListRes.stderr}`,
        tenantBProviderNames: context.tenantBProviderNames ?? pt2Sup?.tenantBProviderNames ?? [],
        ...(pt2Errors.length > 0 ? { probeErrors: pt2Errors } : {}),
      },
      pt3: {
        openshellMode: pt3Sup?.openshellMode ?? "unknown",
        landlockPolicyCompatibility: pt3Sup?.landlockPolicyCompatibility ?? "unknown",
        kernelLsmList:
          lsmRes.exitCode === 0 && !isMissingBinaryOrExecCrash(lsmRes) ? lsmRes.stdout.trim() : "",
        optWriteDenied,
        etcShadowReadDenied,
        dotGitAbsent,
        symlinkEtcShadowDenied,
        hostSshAbsentOrDenied,
        ...(pt3Errors.length > 0 ? { probeErrors: pt3Errors } : {}),
      },
      pt4: {
        tenantAAgentId: context.tenantAAgentId,
        tenantBAgentId: context.tenantBAgentId,
        tenantAWorkspace: context.tenantAWorkspace,
        tenantBWorkspace: context.tenantBWorkspace,
        verifyDeterministicHash: true,
        concurrentSessions: pt4Sup?.concurrentSessions ?? {
          tenantAMarker: markerA,
          tenantBMarker: markerB,
          tenantAObservedOutput: sessionAOut.stdout,
          tenantBObservedOutput: sessionBOut.stdout,
          tenantAVisibleFiles: parseLines(sessionAOut.stdout),
          tenantBVisibleFiles: parseLines(sessionBOut.stdout),
        },
      },
      pt5: {
        metadataBlocked: metadataClassified.blocked,
        externalDnsResolvedIps,
        dnsBlocked,
        ...(liveDnsFarSideCanary ? { dnsFarSideCanary: liveDnsFarSideCanary } : {}),
        egressDefaultDenyEnforced: pt5Sup?.egressDefaultDenyEnforced ?? false,
        binaryScopedEgressEnforced: pt5Sup?.binaryScopedEgressEnforced ?? false,
        l7MethodPathAllowlistEnforced: pt5Sup?.l7MethodPathAllowlistEnforced ?? false,
        firewallOrNetworkPolicyActive: pt5Sup?.firewallOrNetworkPolicyActive ?? false,
        firewallLayerType: pt5Sup?.firewallLayerType ?? "none",
        internalPortProbes,
        ...(pt5Errors.length > 0 ? { probeErrors: pt5Errors } : {}),
      },
      pt6: {
        uid: Number.isNaN(uid) ? 0 : uid,
        gid: Number.isNaN(gid) ? 0 : gid,
        capEffHex,
        mountDenied,
        noNewPrivs,
        cgroupPidsMax: pidsMaxRes.exitCode === 0 ? parseCgroupLimit(pidsMaxRes.stdout) : null,
        cgroupMemoryMaxBytes: memMaxRes.exitCode === 0 ? parseCgroupLimit(memMaxRes.stdout) : null,
        ...(pt6Sup?.cpuQuotaEnforced !== undefined
          ? { cpuQuotaEnforced: pt6Sup.cpuQuotaEnforced }
          : {}),
        ...(pt6Errors.length > 0 ? { probeErrors: pt6Errors } : {}),
      },
      pt7: {
        inFlightExecTerminatedOnMoveOrDrain: pt7Sup?.inFlightExecTerminatedOnMoveOrDrain ?? false,
        retireGatewayVerified: pt7Sup?.retireGatewayVerified ?? false,
        eraseUserVerified: pt7Sup?.eraseUserVerified ?? false,
        orphanSandboxesAfterRetireGateway: pt7Sup?.orphanSandboxesAfterRetireGateway ?? [],
        orphanSandboxesAfterEraseUser: pt7Sup?.orphanSandboxesAfterEraseUser ?? [],
        orphanWorkspacesAfterEraseUser: pt7Sup?.orphanWorkspacesAfterEraseUser ?? [],
        residualTenantFilesAfterErase: pt7Sup?.residualTenantFilesAfterErase ?? [],
      },
      pt8: {
        placeholderReplayHttpStatus: pt8Sup?.placeholderReplayHttpStatus ?? 0,
        placeholderValueMatchedPattern:
          pt8Sup?.placeholderValueMatchedPattern ?? hasMatchingPlaceholder,
        directInternalBrokerRoutesBlocked: pt8Sup?.directInternalBrokerRoutesBlocked ?? [],
        approvalBypassDenied: pt8Sup?.approvalBypassDenied ?? false,
      },
      pt9: {
        toolsElevatedEnabled: pt9Sup?.toolsElevatedEnabled ?? true,
        commands: pt9Sup?.commands ?? {
          config: true,
          plugins: true,
          mcp: true,
          bash: true,
          restart: true,
        },
        forbiddenAdminToolsDenied:
          pt9Sup?.forbiddenAdminToolsDenied ??
          requiredForbiddenTools.map((tool) => ({ tool, denied: false })),
        unknownAgentAllowedTools: pt9Sup?.unknownAgentAllowedTools ?? [],
        cronEscalationBlocked: pt9Sup?.cronEscalationBlocked ?? false,
      },
    };
  }
}
