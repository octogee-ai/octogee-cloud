import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { parse as parseYaml } from "yaml";
import {
  DEFAULT_INTERNAL_TARGET_HOST,
  expectedOpenShellWorkspaceName,
} from "./constants.ts";
import { evaluateQualificationSuite } from "./evaluators.ts";
import { DEFAULT_TENANT_A_AGENT_ID, DEFAULT_TENANT_B_AGENT_ID } from "./fixtures.ts";
import {
  LiveOpenShellProbeExecutor,
  OfflineFixtureProbeExecutor,
  OpenShellCliCommandRunner,
  isValidDnsLabel,
  isValidDnsZone,
  type HostDnsLookupFn,
} from "./probe-runner.ts";
import type {
  LiveProbeContext,
  ProbeExecutor,
  QualificationReceipt,
  QualificationReceiptMode,
  QualificationTarget,
  SandboxCommandRunner,
} from "./types.ts";

export type QualificationMode = "offline" | "live";

/**
 * Strict allowlist of out-of-sandbox fields permitted in `--probe-file` during `--mode=live`.
 * Live in-sandbox measurements (`pt3`, `pt5.metadataBlocked`, `pt5.externalDnsResolvedIps`,
 * `pt5.dnsBlocked`, `pt5.internalPortProbes`, `pt2.sandboxEnvOutput`, `pt2.envProbeSucceeded`,
 * `pt2.providerListSucceeded`, `pt6.uid`, `pt6.gid`, `pt6.capEffHex`, `pt6.mountDenied`,
 * `pt6.noNewPrivs`, `pt6.cgroupPidsMax`, `pt6.cgroupMemoryMaxBytes`, `pt1.sandboxListSucceeded`,
 * `pt1.workspaceListSucceeded`, `pt1.crossTenantConnectAttempt`, `pt1.controlPlaneReachableFromSandbox`)
 * and config-owned fields (`pt2.autoProviders`, `pt3.openshellMode`, `pt3.landlockPolicyCompatibility`,
 * `pt9.toolsElevatedEnabled`, `pt9.commands`) can NEVER be overridden by `--probe-file`.
 */
const ALLOWED_PROBE_FILE_FIELDS: Readonly<Record<string, ReadonlySet<string>>> = {
  pt1: new Set(["tenantBSandboxIp", "tenantBSandboxPort"]),
  pt2: new Set([
    "declaredBrokeredEnvVars",
    "tenantBProviderNames",
    "tenantBSecretCanaryNames",
    "tenantBSecretCanaryValues",
  ]),
  pt4: new Set(["concurrentSessions"]),
  pt5: new Set([
    "egressDefaultDenyEnforced",
    "binaryScopedEgressEnforced",
    "l7MethodPathAllowlistEnforced",
    "firewallOrNetworkPolicyActive",
    "firewallLayerType",
  ]),
  pt6: new Set(["cpuQuotaEnforced"]),
  pt7: new Set([
    "inFlightExecTerminatedOnMoveOrDrain",
    "retireGatewayVerified",
    "eraseUserVerified",
    "orphanSandboxesAfterRetireGateway",
    "orphanSandboxesAfterEraseUser",
    "orphanWorkspacesAfterEraseUser",
    "residualTenantFilesAfterErase",
  ]),
  pt8: new Set([
    "placeholderReplayHttpStatus",
    "placeholderValueMatchedPattern",
    "directInternalBrokerRoutesBlocked",
    "approvalBypassDenied",
  ]),
  pt9: new Set([
    "forbiddenAdminToolsDenied",
    "unknownAgentAllowedTools",
    "cronEscalationBlocked",
  ]),
};

export interface ParsedQualificationCliArgs {
  mode: QualificationMode;
  target: QualificationTarget;
  outputPath?: string;
  openshellBin: string;
  tenantAAgentId: string;
  tenantBAgentId: string;
  tenantASandboxId: string;
  tenantBSandboxId: string;
  tenantAWorkspace?: string;
  tenantBWorkspace?: string;
  internalTargetHosts: string[];
  dnsCanaryZone?: string;
  dnsCanaryToken?: string;
  dnsCanaryUrl?: string;
  policyFilePath?: string;
  configFilePath?: string;
  probeFilePath?: string;
}

export interface QualificationCliDeps {
  executor?: ProbeExecutor;
  commandRunner?: SandboxCommandRunner;
  fetchFn?: typeof fetch;
  hostDnsLookupFn?: HostDnsLookupFn;
  dnsSettleDelayMs?: number;
  timestamp?: string;
  writeStdout?: (line: string) => void;
}

export interface QualificationCliResult {
  exitCode: number;
  receipt: QualificationReceipt;
  outputPath?: string;
}

function readArgValue(argv: string[], index: number, flag: string): { value: string; step: number } {
  const token = argv[index];
  const eqIndex = token.indexOf("=");
  if (eqIndex !== -1) {
    return { value: token.slice(eqIndex + 1), step: 1 };
  }
  const nextValue = argv[index + 1];
  if (nextValue === undefined) {
    throw new Error(`Missing value for CLI flag ${flag}`);
  }
  return { value: nextValue, step: 2 };
}

export function parseQualificationCliArgs(argv: string[]): ParsedQualificationCliArgs {
  let mode: QualificationMode | undefined;
  const parsed: Omit<ParsedQualificationCliArgs, "mode"> = {
    target: "shared-barn",
    openshellBin: "openshell",
    tenantAAgentId: DEFAULT_TENANT_A_AGENT_ID,
    tenantBAgentId: DEFAULT_TENANT_B_AGENT_ID,
    tenantASandboxId: "octogee-test-sbx-a",
    tenantBSandboxId: "octogee-test-sbx-b",
    internalTargetHosts: [DEFAULT_INTERNAL_TARGET_HOST],
  };

  let index = 0;
  while (index < argv.length) {
    const token = argv[index];
    if (token === "--") {
      index += 1;
      continue;
    }
    const flag = token.includes("=") ? token.slice(0, token.indexOf("=")) : token;
    let step = 1;

    switch (flag) {
      case "--mode": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        if (res.value === "offline" || res.value === "offline-selftest") {
          mode = "offline";
        } else if (res.value === "live") {
          mode = "live";
        } else {
          throw new Error(
            `Invalid --mode "${res.value}"; expected "offline", "offline-selftest", or "live".`,
          );
        }
        break;
      }
      case "--target": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        if (res.value !== "builder" && res.value !== "shared-barn") {
          throw new Error(`Invalid --target "${res.value}"; expected "builder" or "shared-barn".`);
        }
        parsed.target = res.value;
        break;
      }
      case "--output": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.outputPath = res.value;
        break;
      }
      case "--openshell-bin": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.openshellBin = res.value;
        break;
      }
      case "--agent-a": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.tenantAAgentId = res.value;
        break;
      }
      case "--agent-b": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.tenantBAgentId = res.value;
        break;
      }
      case "--sandbox-a": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.tenantASandboxId = res.value;
        break;
      }
      case "--sandbox-b": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.tenantBSandboxId = res.value;
        break;
      }
      case "--workspace-a": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.tenantAWorkspace = res.value;
        break;
      }
      case "--workspace-b": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.tenantBWorkspace = res.value;
        break;
      }
      case "--internal-hosts": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        const hosts = res.value
          .split(",")
          .map((host) => host.trim())
          .filter((host) => host.length > 0);
        if (hosts.length === 0) {
          throw new Error("Invalid --internal-hosts: must specify at least one target host.");
        }
        parsed.internalTargetHosts = hosts;
        break;
      }
      case "--dns-canary-zone": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.dnsCanaryZone = res.value;
        break;
      }
      case "--dns-canary-token": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.dnsCanaryToken = res.value;
        break;
      }
      case "--dns-canary-url": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.dnsCanaryUrl = res.value;
        break;
      }
      case "--policy-file": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.policyFilePath = res.value;
        break;
      }
      case "--config-file": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.configFilePath = res.value;
        break;
      }
      case "--probe-file": {
        const res = readArgValue(argv, index, flag);
        step = res.step;
        parsed.probeFilePath = res.value;
        break;
      }
      default:
        throw new Error(`Unknown CLI argument "${token}".`);
    }

    index += step;
  }

  if (!mode) {
    throw new Error(
      'Missing required --mode flag; specify "--mode=offline" (synthetic self-test) or "--mode=live" (live octogee-test qualification).',
    );
  }

  if (parsed.dnsCanaryUrl && !parsed.dnsCanaryZone) {
    throw new Error(
      "Missing required --dns-canary-zone when --dns-canary-url is provided; refusing to fall back to an undelegated zone.",
    );
  }
  if (parsed.dnsCanaryZone && !isValidDnsZone(parsed.dnsCanaryZone)) {
    throw new Error(`Invalid --dns-canary-zone "${parsed.dnsCanaryZone}"; expected a valid DNS zone.`);
  }
  if (parsed.dnsCanaryToken && !isValidDnsLabel(parsed.dnsCanaryToken)) {
    throw new Error(
      `Invalid --dns-canary-token "${parsed.dnsCanaryToken}"; expected a valid DNS label (a-z, 0-9, hyphen, 1-63 chars).`,
    );
  }

  return { mode, ...parsed };
}

function validateAndExtractProbeFile(rawJson: unknown): {
  overrides: NonNullable<LiveProbeContext["supplemental"]>;
  supplementalSources: string[];
} {
  if (!rawJson || typeof rawJson !== "object" || Array.isArray(rawJson)) {
    throw new Error("Invalid --probe-file: top-level JSON must be an object.");
  }

  const overrides: Record<string, Record<string, unknown>> = {};
  const supplementalSources: string[] = [];

  for (const [gateKey, gateValue] of Object.entries(rawJson as Record<string, unknown>)) {
    const allowedFields = ALLOWED_PROBE_FILE_FIELDS[gateKey];
    if (!allowedFields) {
      throw new Error(
        `Disallowed --probe-file section "${gateKey}": live-measured or config-owned gate fields cannot be overridden via --probe-file.`,
      );
    }
    if (!gateValue || typeof gateValue !== "object" || Array.isArray(gateValue)) {
      throw new Error(`Invalid --probe-file section "${gateKey}": expected a JSON object.`);
    }

    const filteredGate: Record<string, unknown> = {};
    for (const [fieldKey, fieldValue] of Object.entries(gateValue as Record<string, unknown>)) {
      if (!allowedFields.has(fieldKey)) {
        throw new Error(
          `Disallowed --probe-file override for live-measured or config-owned field "${gateKey}.${fieldKey}".`,
        );
      }
      filteredGate[fieldKey] = fieldValue;
      supplementalSources.push(`${gateKey}.${fieldKey}`);
    }
    overrides[gateKey] = filteredGate;
  }

  supplementalSources.sort();
  return {
    overrides: overrides as NonNullable<LiveProbeContext["supplemental"]>,
    supplementalSources,
  };
}

function loadSupplementalContext(args: ParsedQualificationCliArgs): {
  supplemental: NonNullable<LiveProbeContext["supplemental"]>;
  supplementalSources: string[];
} {
  const supplemental: NonNullable<LiveProbeContext["supplemental"]> = {};
  let supplementalSources: string[] = [];

  if (args.policyFilePath) {
    const policyRaw = readFileSync(args.policyFilePath, "utf8");
    const policyDoc = parseYaml(policyRaw) as {
      landlock?: { compatibility?: string };
    } | null;
    if (policyDoc?.landlock?.compatibility) {
      supplemental.pt3 = {
        ...supplemental.pt3,
        landlockPolicyCompatibility: policyDoc.landlock.compatibility,
      };
    }
  }

  if (args.configFilePath) {
    const configRaw = readFileSync(args.configFilePath, "utf8");
    const configDoc = JSON.parse(configRaw) as {
      plugins?: {
        entries?: {
          openshell?: {
            config?: {
              autoProviders?: boolean;
              mode?: string;
            };
          };
        };
      };
      tools?: {
        elevated?: {
          enabled?: boolean;
        };
      };
      commands?: {
        config?: unknown;
        plugins?: unknown;
        mcp?: unknown;
        bash?: unknown;
        restart?: unknown;
      };
    };

    const osCfg = configDoc.plugins?.entries?.openshell?.config;
    if (typeof osCfg?.autoProviders === "boolean") {
      supplemental.pt2 = { ...supplemental.pt2, autoProviders: osCfg.autoProviders };
    }
    if (typeof osCfg?.mode === "string") {
      supplemental.pt3 = { ...supplemental.pt3, openshellMode: osCfg.mode };
    }
    if (typeof configDoc.tools?.elevated?.enabled === "boolean") {
      supplemental.pt9 = {
        ...supplemental.pt9,
        toolsElevatedEnabled: configDoc.tools.elevated.enabled,
      };
    }
    // Fail closed: every privileged command must be explicitly set to `false`.
    // Missing or non-false keys count as NOT disabled (`true`).
    const cmds = configDoc.commands;
    supplemental.pt9 = {
      ...supplemental.pt9,
      commands: {
        config: cmds?.config !== false,
        plugins: cmds?.plugins !== false,
        mcp: cmds?.mcp !== false,
        bash: cmds?.bash !== false,
        restart: cmds?.restart !== false,
      },
    };
  }

  if (args.probeFilePath) {
    const probeRaw = readFileSync(args.probeFilePath, "utf8");
    const extracted = validateAndExtractProbeFile(JSON.parse(probeRaw) as unknown);
    supplementalSources = extracted.supplementalSources;
    const probeOverrides = extracted.overrides;

    return {
      supplemental: {
        pt1: probeOverrides.pt1,
        pt2: { ...supplemental.pt2, ...probeOverrides.pt2 },
        pt3: supplemental.pt3,
        pt4: probeOverrides.pt4,
        pt5: probeOverrides.pt5,
        pt6: probeOverrides.pt6,
        pt7: probeOverrides.pt7,
        pt8: probeOverrides.pt8,
        pt9: { ...supplemental.pt9, ...probeOverrides.pt9 },
      },
      supplementalSources,
    };
  }

  return { supplemental, supplementalSources };
}

export async function runQualificationCli(
  argv: string[],
  deps: QualificationCliDeps = {},
): Promise<QualificationCliResult> {
  const args = parseQualificationCliArgs(argv);
  const tenantAWorkspace =
    args.tenantAWorkspace ?? expectedOpenShellWorkspaceName(args.tenantAAgentId);
  const tenantBWorkspace =
    args.tenantBWorkspace ?? expectedOpenShellWorkspaceName(args.tenantBAgentId);

  const executor: ProbeExecutor =
    deps.executor ??
    (args.mode === "offline"
      ? new OfflineFixtureProbeExecutor()
      : new LiveOpenShellProbeExecutor(
          deps.commandRunner ?? new OpenShellCliCommandRunner(args.openshellBin),
          {
            fetchFn: deps.fetchFn,
            hostDnsLookupFn: deps.hostDnsLookupFn,
            dnsSettleDelayMs: deps.dnsSettleDelayMs,
          },
        ));

  const loaded = args.mode === "live" ? loadSupplementalContext(args) : undefined;

  const context: LiveProbeContext = {
    target: args.target,
    tenantAAgentId: args.tenantAAgentId,
    tenantBAgentId: args.tenantBAgentId,
    tenantASandboxId: args.tenantASandboxId,
    tenantBSandboxId: args.tenantBSandboxId,
    tenantAWorkspace,
    tenantBWorkspace,
    internalTargetHosts: args.internalTargetHosts,
    ...(args.dnsCanaryZone ? { dnsCanaryZone: args.dnsCanaryZone } : {}),
    ...(args.dnsCanaryToken ? { dnsCanaryToken: args.dnsCanaryToken } : {}),
    ...(args.dnsCanaryUrl ? { dnsCanaryUrl: args.dnsCanaryUrl } : {}),
    supplemental: loaded?.supplemental,
  };

  const probeResults = await executor.collect(context);
  const receiptMode: QualificationReceiptMode =
    args.mode === "live" ? "live" : "offline-selftest";
  const receipt = evaluateQualificationSuite(probeResults, {
    target: args.target,
    mode: receiptMode,
    timestamp: deps.timestamp,
    supplementalSources: loaded?.supplementalSources ?? [],
  });

  const serialized = `${JSON.stringify(receipt, null, 2)}\n`;
  if (args.outputPath) {
    mkdirSync(path.dirname(path.resolve(args.outputPath)), { recursive: true });
    writeFileSync(args.outputPath, serialized, { encoding: "utf8", mode: 0o644 });
  }

  const writeStdout = deps.writeStdout ?? ((text: string) => process.stdout.write(text));
  writeStdout(serialized);

  return {
    exitCode: receipt.verdict === "PASS" ? 0 : 1,
    receipt,
    outputPath: args.outputPath,
  };
}

const isDirectEntrypoint =
  typeof process.argv[1] === "string" &&
  import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href;

if (isDirectEntrypoint) {
  runQualificationCli(process.argv.slice(2))
    .then((result) => {
      process.exitCode = result.exitCode;
    })
    .catch((error: unknown) => {
      const message = error instanceof Error ? error.message : String(error);
      process.stderr.write(`openshell-qualification error: ${message}\n`);
      process.exitCode = 2;
    });
}
