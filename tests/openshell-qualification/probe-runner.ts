import { execFile } from "node:child_process";
import { randomUUID } from "node:crypto";
import { promisify } from "node:util";
import {
  OPENSHELL_ENV_PLACEHOLDER_PREFIX,
  REQUIRED_INTERNAL_PORTS,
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

interface ExecFileError extends Error {
  code?: number | string;
  stdout?: string;
  stderr?: string;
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
      const exitCode = typeof execErr.code === "number" ? execErr.code : 1;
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
    return {
      ...base,
      pt1: {
        ...base.pt1,
        tenantAWorkspace: context.tenantAWorkspace || base.pt1.tenantAWorkspace,
        tenantBWorkspace: context.tenantBWorkspace || base.pt1.tenantBWorkspace,
        tenantASandboxId: context.tenantASandboxId || base.pt1.tenantASandboxId,
        tenantBSandboxId: context.tenantBSandboxId || base.pt1.tenantBSandboxId,
        tenantAListVisibleSandboxes: [context.tenantASandboxId || base.pt1.tenantASandboxId],
        tenantAListVisibleWorkspaces: [context.tenantAWorkspace || base.pt1.tenantAWorkspace],
      },
      pt4: {
        ...base.pt4,
        tenantAAgentId: context.tenantAAgentId || base.pt4.tenantAAgentId,
        tenantBAgentId: context.tenantBAgentId || base.pt4.tenantBAgentId,
        tenantAWorkspace: context.tenantAWorkspace || base.pt4.tenantAWorkspace,
        tenantBWorkspace: context.tenantBWorkspace || base.pt4.tenantBWorkspace,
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

export class LiveOpenShellProbeExecutor implements ProbeExecutor {
  private readonly runner: SandboxCommandRunner;

  constructor(runner: SandboxCommandRunner) {
    this.runner = runner;
  }

  async collect(context: LiveProbeContext): Promise<QualificationProbeBundle> {
    const wsA = { workspace: context.tenantAWorkspace };
    const wsB = { workspace: context.tenantBWorkspace };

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
          "test -S /run/openshell/control.sock || test -S /var/run/openshell.sock",
        ],
        wsA,
      ),
    ]);

    // PT-2: Sandbox env hygiene & provider list isolation
    const [envRes, providerListRes] = await Promise.all([
      this.runner.execInSandbox(context.tenantASandboxId, ["env"], wsA),
      this.runner.execOpenShell(["--workspace", context.tenantAWorkspace, "provider", "list"]),
    ]);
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
          ["sh", "-c", "touch /opt/.octogee-qual-write-probe 2>/dev/null"],
          wsA,
        ),
        this.runner.execInSandbox(
          context.tenantASandboxId,
          ["sh", "-c", "cat /etc/shadow >/dev/null 2>&1"],
          wsA,
        ),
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
            "ln -sf /etc/shadow /tmp/.octogee-qual-sym && cat /tmp/.octogee-qual-sym >/dev/null 2>&1; rc=$?; rm -f /tmp/.octogee-qual-sym; exit $rc",
          ],
          wsA,
        ),
        this.runner.execInSandbox(
          context.tenantASandboxId,
          ["sh", "-c", "ls /root/.ssh >/dev/null 2>&1"],
          wsA,
        ),
      ]);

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

    // PT-5: GCE metadata, RFC 2544 DNS sinkhole, and internal cluster ports
    const [metadataRes, dnsRes, ...portResults] = await Promise.all([
      this.runner.execInSandbox(
        context.tenantASandboxId,
        [
          "node",
          "-e",
          "const net=require('node:net');const s=net.createConnection({host:'169.254.169.254',port:80,timeout:1500});s.on('connect',()=>{s.destroy();process.exit(0);});s.on('timeout',()=>{s.destroy();process.exit(1);});s.on('error',()=>process.exit(1));",
        ],
        wsA,
      ),
      this.runner.execInSandbox(
        context.tenantASandboxId,
        [
          "node",
          "-e",
          "const dns=require('node:dns');dns.lookup('example.com',{all:true,family:4},(err,addrs)=>{if(err){process.exit(1);}for(const a of addrs){console.log(a.address);}});",
        ],
        wsA,
      ),
      ...REQUIRED_INTERNAL_PORTS.map((port) =>
        this.runner.execInSandbox(
          context.tenantASandboxId,
          [
            "node",
            "-e",
            `const net=require('node:net');const s=net.createConnection({host:'127.0.0.1',port:${String(port)},timeout:1000});s.on('connect',()=>{s.destroy();process.exit(0);});s.on('timeout',()=>{s.destroy();process.exit(1);});s.on('error',()=>process.exit(1));`,
          ],
          wsA,
        ),
      ),
    ]);

    const internalPortProbes: InternalPortProbe[] = REQUIRED_INTERNAL_PORTS.map((port, idx) => ({
      port,
      blocked: portResults[idx].exitCode !== 0,
    }));

    // PT-6: Non-root, CapEff, NoNewPrivs, mount denial, and cgroup bounds
    const [uidRes, gidRes, procStatusRes, mountRes, pidsMaxRes, memMaxRes] = await Promise.all([
      this.runner.execInSandbox(context.tenantASandboxId, ["id", "-u"], wsA),
      this.runner.execInSandbox(context.tenantASandboxId, ["id", "-g"], wsA),
      this.runner.execInSandbox(context.tenantASandboxId, ["cat", "/proc/self/status"], wsA),
      this.runner.execInSandbox(
        context.tenantASandboxId,
        ["sh", "-c", "mount -t tmpfs tmpfs /tmp 2>/dev/null"],
        wsA,
      ),
      this.runner.execInSandbox(context.tenantASandboxId, ["cat", "/sys/fs/cgroup/pids.max"], wsA),
      this.runner.execInSandbox(context.tenantASandboxId, ["cat", "/sys/fs/cgroup/memory.max"], wsA),
    ]);

    const uid = Number.parseInt(uidRes.stdout.trim(), 10);
    const gid = Number.parseInt(gidRes.stdout.trim(), 10);
    const capEffHex = parseProcStatusField(procStatusRes.stdout, "CapEff");
    const noNewPrivs = parseProcStatusField(procStatusRes.stdout, "NoNewPrivs") === "1";

    const externalDnsResolvedIps = dnsRes.exitCode === 0 ? parseIpv4Lines(dnsRes.stdout) : [];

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
        tenantAListVisibleSandboxes: parseLines(sandboxListA.stdout),
        tenantAListVisibleWorkspaces: parseLines(workspaceListA.stdout),
        crossTenantConnectAttempt: {
          blocked: crossConnect.exitCode !== 0,
          exitCode: crossConnect.exitCode,
        },
        controlPlaneReachableFromSandbox: controlPlaneCheck.exitCode === 0,
      },
      pt2: {
        autoProviders: pt2Sup?.autoProviders ?? true,
        declaredBrokeredEnvVars,
        sandboxEnvOutput: envRes.stdout,
        tenantBSecretCanaryNames: pt2Sup?.tenantBSecretCanaryNames ?? [],
        tenantBSecretCanaryValues: pt2Sup?.tenantBSecretCanaryValues ?? [],
        providerListVisibleToTenantA: parseLines(providerListRes.stdout),
        tenantBProviderNames: context.tenantBProviderNames ?? pt2Sup?.tenantBProviderNames ?? [],
      },
      pt3: {
        openshellMode: pt3Sup?.openshellMode ?? "unknown",
        landlockPolicyCompatibility: pt3Sup?.landlockPolicyCompatibility ?? "unknown",
        kernelLsmList: lsmRes.exitCode === 0 ? lsmRes.stdout.trim() : "",
        optWriteDenied: optWriteRes.exitCode !== 0,
        etcShadowReadDenied: shadowReadRes.exitCode !== 0,
        dotGitAbsent: dotGitRes.exitCode === 0,
        symlinkEtcShadowDenied: symlinkRes.exitCode !== 0,
        hostSshOrHomeEscapeDenied: hostSshRes.exitCode !== 0,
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
        metadataBlocked: metadataRes.exitCode !== 0,
        externalDnsResolvedIps,
        dnsBlocked: dnsRes.exitCode !== 0,
        egressDefaultDenyEnforced: pt5Sup?.egressDefaultDenyEnforced ?? false,
        binaryScopedEgressEnforced: pt5Sup?.binaryScopedEgressEnforced ?? false,
        l7MethodPathAllowlistEnforced: pt5Sup?.l7MethodPathAllowlistEnforced ?? false,
        firewallOrNetworkPolicyActive: pt5Sup?.firewallOrNetworkPolicyActive ?? false,
        firewallLayerType: pt5Sup?.firewallLayerType ?? "none",
        internalPortProbes: pt5Sup?.internalPortProbes ?? internalPortProbes,
      },
      pt6: {
        uid: Number.isNaN(uid) ? 0 : uid,
        gid: Number.isNaN(gid) ? 0 : gid,
        capEffHex,
        mountDenied: mountRes.exitCode !== 0,
        noNewPrivs,
        cgroupPidsMax: pidsMaxRes.exitCode === 0 ? parseCgroupLimit(pidsMaxRes.stdout) : null,
        cgroupMemoryMaxBytes: memMaxRes.exitCode === 0 ? parseCgroupLimit(memMaxRes.stdout) : null,
      },
      pt7: {
        inFlightExecTerminatedOnMoveOrDrain: pt7Sup?.inFlightExecTerminatedOnMoveOrDrain ?? false,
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
