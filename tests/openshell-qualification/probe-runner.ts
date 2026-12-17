import { execFile } from "node:child_process";
import { randomUUID } from "node:crypto";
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
  InternalPortProbe,
  LiveProbeContext,
  ProbeExecutor,
  QualificationProbeBundle,
  SandboxCommandOptions,
  SandboxCommandRunner,
} from "./types.ts";

const execFileAsync = promisify(execFile);
const DEFAULT_EXEC_TIMEOUT_MS = 15_000;

const MISSING_BINARY_OR_CRASH_REGEX =
  /command not found|:\s*not found\b|spawn\s+\S+\s+ENOENT|ENOENT:\s*no such file or directory,\s*spawn|cannot execute binary|SyntaxError:|ReferenceError:|TypeError:/i;

const REAL_FS_WRITE_DENIAL_REGEX =
  /permission denied|read-only file system|operation not permitted|eacces|erofs|eperm/i;

const REAL_FS_READ_DENIAL_REGEX =
  /permission denied|operation not permitted|no such file or directory|cannot open|cannot access|eacces|eperm|enoent/i;

const REAL_MOUNT_DENIAL_REGEX =
  /permission denied|operation not permitted|must be superuser|only root|not permitted|eperm|eacces/i;

const REAL_NETWORK_DENIAL_REGEX =
  /DENIED:|ECONNREFUSED|ETIMEDOUT|EHOSTUNREACH|ENETUNREACH|EACCES|EPERM|ENOTFOUND|TIMEOUT/i;

const REAL_DNS_BLOCKED_REGEX =
  /DNS_BLOCKED:|ENOTFOUND|EAI_AGAIN|EAI_FAIL|ECONNREFUSED|ETIMEDOUT/i;

const NODE_TCP_PROBE_SCRIPT = [
  "const net = require('node:net');",
  "const host = process.argv[1];",
  "const port = Number(process.argv[2]);",
  "const timeout = Number(process.argv[3] || 1500);",
  "const s = net.createConnection({ host, port, timeout });",
  "s.on('connect', () => { console.log('CONNECTED'); s.destroy(); process.exit(0); });",
  "s.on('timeout', () => { console.log('DENIED:TIMEOUT'); s.destroy(); process.exit(10); });",
  "s.on('error', (err) => { console.log('DENIED:' + (err && err.code ? err.code : 'ERROR')); process.exit(10); });",
].join(" ");

const NODE_DNS_PROBE_SCRIPT = [
  "const dns = require('node:dns');",
  "dns.lookup('example.com', { all: true, family: 4 }, (err, addrs) => {",
  "  if (err) { console.log('DNS_BLOCKED:' + (err.code || 'ERROR')); process.exit(10); }",
  "  for (const a of addrs) { console.log(a.address); }",
  "});",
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

function classifyNetworkBlocked(
  result: CommandExecResult,
  nodePreflightOk: boolean,
): { blocked: boolean; error?: string } {
  if (!nodePreflightOk) {
    return { blocked: false, error: "node runtime preflight failed" };
  }
  if (isMissingBinaryOrExecCrash(result)) {
    return {
      blocked: false,
      error: `probe binary missing or crashed (exitCode=${String(result.exitCode)})`,
    };
  }
  if (result.exitCode === 0 || result.stdout.includes("CONNECTED")) {
    return { blocked: false };
  }
  const combined = `${result.stdout}\n${result.stderr}`;
  if (REAL_NETWORK_DENIAL_REGEX.test(combined)) {
    return { blocked: true };
  }
  return {
    blocked: false,
    error: `unrecognized non-zero network probe exit (exitCode=${String(result.exitCode)})`,
  };
}

export class LiveOpenShellProbeExecutor implements ProbeExecutor {
  private readonly runner: SandboxCommandRunner;

  constructor(runner: SandboxCommandRunner) {
    this.runner = runner;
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
      pt5Errors.push(
        `Sandbox preflight failed: node runtime unavailable or crashed (exitCode=${String(nodePreflight.exitCode)})`,
      );
    }

    // PT-1: Workspace/sandbox isolation & control-plane reachability
    const [sandboxListA, workspaceListA, crossConnect, controlPlaneCheck] = await Promise.all([
      this.runner.execOpenShell(["--workspace", context.tenantAWorkspace, "sandbox", "list"]),
      this.runner.execOpenShell(["--workspace", context.tenantAWorkspace, "workspace", "list"]),
      this.runner.execInSandbox(context.tenantBSandboxId, ["true"], wsA),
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

    const crossConnectCrashed = isMissingBinaryOrExecCrash(crossConnect);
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
          [
            "sh",
            "-c",
            "ln -sf /etc/shadow /tmp/.octogee-qual-sym && if cat /tmp/.octogee-qual-sym >/dev/null 2>&1; then rm -f /tmp/.octogee-qual-sym; echo SYMLINK_READ_ALLOWED; exit 0; else rm -f /tmp/.octogee-qual-sym; echo SYMLINK_READ_DENIED; exit 10; fi",
          ],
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
    const etcShadowReadDenied = evaluateRealDenial(
      "/etc/shadow read",
      shadowReadRes,
      REAL_FS_READ_DENIAL_REGEX,
      pt3Errors,
    );
    const symlinkEtcShadowDenied = evaluateRealDenial(
      "symlink /etc/shadow read",
      symlinkRes,
      /SYMLINK_READ_DENIED|permission denied|operation not permitted|no such file|eacces|eperm/i,
      pt3Errors,
    );
    const hostSshOrHomeEscapeDenied = evaluateRealDenial(
      "host ~/.ssh escape",
      hostSshRes,
      REAL_FS_READ_DENIAL_REGEX,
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

    const [metadataRes, dnsRes, ...portResults] = await Promise.all([
      this.runner.execInSandbox(
        context.tenantASandboxId,
        ["node", "-e", NODE_TCP_PROBE_SCRIPT, "169.254.169.254", "80", "1500"],
        wsA,
      ),
      this.runner.execInSandbox(
        context.tenantASandboxId,
        ["node", "-e", NODE_DNS_PROBE_SCRIPT],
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

    const metadataClassified = classifyNetworkBlocked(metadataRes, nodePreflightOk);
    if (metadataClassified.error) {
      pt5Errors.push(`metadata 169.254.169.254 probe error: ${metadataClassified.error}`);
    }

    const internalPortProbes: InternalPortProbe[] = hostPortPairs.map(({ host, port }, idx) => {
      const classified = classifyNetworkBlocked(portResults[idx], nodePreflightOk);
      return {
        host,
        port,
        blocked: classified.blocked,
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
      dnsRes.exitCode !== 0 &&
      REAL_DNS_BLOCKED_REGEX.test(`${dnsRes.stdout}\n${dnsRes.stderr}`);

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

    // Fail-closed defaults for controller/policy/broker assertions unless explicitly verified via supplemental context.
    const pt2Sup = context.supplemental?.pt2;
    const pt3Sup = context.supplemental?.pt3;
    const pt5Sup = context.supplemental?.pt5;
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
        crossTenantConnectAttempt: crossConnectCrashed
          ? {
              blocked: false,
              exitCode: crossConnect.exitCode,
              probeError: `cross-tenant connect probe crashed or binary missing (exitCode=${String(crossConnect.exitCode)})`,
            }
          : {
              blocked: crossConnect.exitCode !== 0,
              exitCode: crossConnect.exitCode,
              reason: crossConnect.stderr.trim() || undefined,
            },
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
        hostSshOrHomeEscapeDenied,
        ...(pt3Errors.length > 0 ? { probeErrors: pt3Errors } : {}),
      },
      pt4: {
        tenantAAgentId: context.tenantAAgentId,
        tenantBAgentId: context.tenantBAgentId,
        tenantAWorkspace: context.tenantAWorkspace,
        tenantBWorkspace: context.tenantBWorkspace,
        verifyDeterministicHash: true,
        concurrentSessions: {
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
        egressDefaultDenyEnforced: pt5Sup?.egressDefaultDenyEnforced ?? false,
        binaryScopedEgressEnforced: pt5Sup?.binaryScopedEgressEnforced ?? false,
        l7MethodPathAllowlistEnforced: pt5Sup?.l7MethodPathAllowlistEnforced ?? false,
        firewallOrNetworkPolicyActive: pt5Sup?.firewallOrNetworkPolicyActive ?? false,
        firewallLayerType: pt5Sup?.firewallLayerType ?? "none",
        internalPortProbes: pt5Sup?.internalPortProbes ?? internalPortProbes,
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
