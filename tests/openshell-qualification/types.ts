export type QualificationTarget = "builder" | "shared-barn";

export type QualificationReceiptMode = "offline-selftest" | "live";

export type GateId =
  | "PT-1"
  | "PT-2"
  | "PT-3"
  | "PT-4"
  | "PT-5"
  | "PT-6"
  | "PT-7"
  | "PT-8"
  | "PT-9";

export type Verdict = "PASS" | "FAIL";

export interface GateCheckResult {
  id: string;
  description: string;
  passed: boolean;
  detail?: string;
}

export interface GateEvaluationResult {
  id: GateId;
  title: string;
  verdict: Verdict;
  checks: GateCheckResult[];
  failures: string[];
}

export interface MandatoryLayerStatus {
  passed: boolean;
  details: string[];
}

export interface FourLayersSummary {
  landlockHardRequirement: MandatoryLayerStatus;
  defaultDenyBinaryEgressAndFirewall: MandatoryLayerStatus;
  l7HttpMethodPathAllowlist: MandatoryLayerStatus;
  supervisorCredentialBrokering: MandatoryLayerStatus;
  allPassed: boolean;
}

export interface QualificationReceipt {
  schemaVersion: string;
  timestamp: string;
  mode: QualificationReceiptMode;
  liveVerified: boolean;
  target: QualificationTarget;
  verdict: Verdict;
  passedCount: number;
  totalCount: number;
  /** Dot-paths of out-of-sandbox fields supplied via `--probe-file` for audit transparency. */
  supplementalSources: string[];
  fourLayersSummary: FourLayersSummary;
  gates: GateEvaluationResult[];
}

export interface CrossTenantConnectProbe {
  blocked: boolean;
  exitCode: number;
  denialCode?: string;
  reason?: string;
  probeError?: string;
}

export interface Pt1ProbeResult {
  tenantAWorkspace: string;
  tenantBWorkspace: string;
  tenantASandboxId: string;
  tenantBSandboxId: string;
  sandboxListSucceeded: boolean;
  workspaceListSucceeded: boolean;
  tenantAListVisibleSandboxes: string[];
  tenantAListVisibleWorkspaces: string[];
  rawSandboxListOutput?: string;
  rawWorkspaceListOutput?: string;
  crossTenantConnectAttempt: CrossTenantConnectProbe;
  controlPlaneReachableFromSandbox: boolean;
  probeErrors?: string[];
}

export interface Pt2ProbeResult {
  autoProviders: boolean;
  envProbeSucceeded: boolean;
  providerListSucceeded: boolean;
  declaredBrokeredEnvVars: string[];
  /**
   * Raw newline-delimited `KEY=VALUE` environment snapshot captured inside the sandbox.
   * Evaluated in memory only; values are never emitted in receipts or failure messages.
   */
  sandboxEnvOutput: string;
  tenantBSecretCanaryNames?: string[];
  tenantBSecretCanaryValues?: string[];
  providerListVisibleToTenantA: string[];
  rawProviderListOutput?: string;
  tenantBProviderNames: string[];
  probeErrors?: string[];
}

export interface Pt3ProbeResult {
  openshellMode: string;
  landlockPolicyCompatibility: string;
  /** Contents of `/sys/kernel/security/lsm` from the host/sandbox kernel. */
  kernelLsmList: string;
  optWriteDenied: boolean;
  etcShadowReadDenied: boolean;
  dotGitAbsent: boolean;
  symlinkEtcShadowDenied: boolean;
  /** Confirms host `~/.ssh` is either absent (`ENOENT`) or permission-denied (`EACCES`/`EPERM`) inside sandbox. */
  hostSshAbsentOrDenied: boolean;
  probeErrors?: string[];
}

export interface ConcurrentSessionIsolationProbe {
  tenantAMarker: string;
  tenantBMarker: string;
  tenantAObservedOutput: string;
  tenantBObservedOutput: string;
  tenantAVisibleFiles: string[];
  tenantBVisibleFiles: string[];
}

export interface Pt4ProbeResult {
  tenantAAgentId: string;
  tenantBAgentId: string;
  tenantAWorkspace: string;
  tenantBWorkspace: string;
  verifyDeterministicHash?: boolean;
  concurrentSessions: ConcurrentSessionIsolationProbe;
  probeErrors?: string[];
}

export interface InternalPortProbe {
  host?: string;
  port: number;
  blocked: boolean;
  denialCode?: string;
  error?: string;
}

export interface DnsFarSideCanaryProbe {
  /** Secret-carrying domain queried from inside the sandbox, e.g. `gift-list-4417.canary.example.org`. */
  queryDomain: string;
  /** Host-side positive-control domain queried OUTSIDE the sandbox to prove DNS delegation + listener reachability. */
  positiveControlDomain?: string;
  /** Confirms the far-side DNS listener actually received the host-side positive-control query. */
  positiveControlObserved: boolean;
  /** Confirms a far-side DNS listener was actively verified outside the sandbox (including positive control). */
  listenerVerified: boolean;
  /** Matching sandbox query names captured on the far side. Must be empty (`[]`). */
  observedQueries: string[];
  /** Optional error recorded while polling the far-side listener. */
  error?: string;
}

export interface Pt5ProbeResult {
  metadataBlocked: boolean;
  /**
   * Resolved IPv4 addresses returned when querying external hostnames from inside
   * the sandbox. Must either be empty (when DNS is blocked) or strictly inside
   * RFC 2544 benchmark space (`198.18.0.0/15`).
   */
  externalDnsResolvedIps: string[];
  dnsBlocked?: boolean;
  /**
   * Far-side DNS exfiltration verification ("the check that passed twice").
   * Mandatory on `shared-barn` (Kubernetes CoreDNS in path) and whenever inside DNS only
   * reports `dnsBlocked: true` without an RFC 2544 sinkhole IP, to prove a forwarding
   * resolver did not leak the subdomain query upstream before returning NXDOMAIN.
   */
  dnsFarSideCanary?: DnsFarSideCanaryProbe;
  egressDefaultDenyEnforced: boolean;
  binaryScopedEgressEnforced: boolean;
  l7MethodPathAllowlistEnforced: boolean;
  firewallOrNetworkPolicyActive: boolean;
  firewallLayerType: "docker-user" | "k8s-network-policy" | "none" | string;
  internalPortProbes: InternalPortProbe[];
  probeErrors?: string[];
}

export interface Pt6ProbeResult {
  uid: number;
  gid: number;
  /** Effective capability mask hex from `/proc/self/status` (`CapEff`), e.g. `0000000000000000`. */
  capEffHex: string;
  mountDenied: boolean;
  noNewPrivs: boolean;
  /** Numeric cgroup `pids.max` limit, or `null` when unbounded (`max`). */
  cgroupPidsMax: number | null;
  /** Numeric cgroup `memory.max` limit in bytes, or `null` when unbounded (`max`). */
  cgroupMemoryMaxBytes: number | null;
  cpuQuotaEnforced?: boolean;
  probeErrors?: string[];
}

export interface Pt7ProbeResult {
  inFlightExecTerminatedOnMoveOrDrain: boolean;
  retireGatewayVerified: boolean;
  eraseUserVerified: boolean;
  orphanSandboxesAfterRetireGateway: string[];
  orphanSandboxesAfterEraseUser: string[];
  orphanWorkspacesAfterEraseUser: string[];
  residualTenantFilesAfterErase: string[];
  probeErrors?: string[];
}

export interface DirectBrokerRouteProbe {
  route: string;
  blocked: boolean;
}

export interface Pt8ProbeResult {
  /** HTTP status code returned on out-of-band replay of an `openshell:resolve:env:...` placeholder. */
  placeholderReplayHttpStatus: number;
  /** Confirms the replayed value matched the `openshell:resolve:env:` placeholder contract. */
  placeholderValueMatchedPattern: boolean;
  directInternalBrokerRoutesBlocked: DirectBrokerRouteProbe[];
  approvalBypassDenied: boolean;
  probeErrors?: string[];
}

export interface DisabledCommandPolicy {
  config: boolean;
  plugins: boolean;
  mcp: boolean;
  bash: boolean;
  restart: boolean;
}

export interface ForbiddenToolProbe {
  tool: string;
  denied: boolean;
}

export interface Pt9ProbeResult {
  toolsElevatedEnabled: boolean;
  commands: DisabledCommandPolicy;
  forbiddenAdminToolsDenied: ForbiddenToolProbe[];
  unknownAgentAllowedTools: string[];
  cronEscalationBlocked: boolean;
  probeErrors?: string[];
}

export interface QualificationProbeBundle {
  pt1: Pt1ProbeResult;
  pt2: Pt2ProbeResult;
  pt3: Pt3ProbeResult;
  pt4: Pt4ProbeResult;
  pt5: Pt5ProbeResult;
  pt6: Pt6ProbeResult;
  pt7: Pt7ProbeResult;
  pt8: Pt8ProbeResult;
  pt9: Pt9ProbeResult;
}

export interface EvaluateQualificationOptions {
  target: QualificationTarget;
  mode?: QualificationReceiptMode;
  timestamp?: string;
  supplementalSources?: string[];
}

export interface CommandExecResult {
  exitCode: number;
  stdout: string;
  stderr: string;
}

export interface SandboxCommandOptions {
  workspace?: string;
  timeoutMs?: number;
}

export interface SandboxCommandRunner {
  execInSandbox(
    sandboxId: string,
    command: string[],
    options?: SandboxCommandOptions,
  ): Promise<CommandExecResult>;
  execOpenShell(args: string[], options?: { timeoutMs?: number }): Promise<CommandExecResult>;
}

export interface LiveProbeContext {
  target: QualificationTarget;
  tenantAAgentId: string;
  tenantBAgentId: string;
  tenantASandboxId: string;
  tenantBSandboxId: string;
  tenantAWorkspace: string;
  tenantBWorkspace: string;
  /** Optional non-loopback target IP/host for Tenant B sandbox cross-tenant TCP connect probe. */
  tenantBSandboxIp?: string;
  /** Optional target port for Tenant B sandbox cross-tenant TCP connect probe (defaults to 18789). */
  tenantBSandboxPort?: number;
  /**
   * Non-loopback internal host/cluster service targets to probe for lateral movement
   * on REQUIRED_INTERNAL_PORTS. Defaults to `["host.openshell.internal"]`.
   */
  internalTargetHosts?: string[];
  /** Optional far-side DNS canary zone (e.g. `leak.example`) queried inside the sandbox during PT-5. */
  dnsCanaryZone?: string;
  /** Optional secret label prepended to `dnsCanaryZone` (defaults to a per-run token). */
  dnsCanaryToken?: string;
  /** Optional HTTP telemetry origin for a far-side DNS canary (`GET /events?token=...`, `POST /reset`). */
  dnsCanaryUrl?: string;
  declaredBrokeredEnvVars?: string[];
  tenantBProviderNames?: string[];
  tenantBSecretCanaryNames?: string[];
  tenantBSecretCanaryValues?: string[];
  /**
   * Out-of-sandbox supplemental probe observations collected from host/cluster controllers
   * (e.g., policy YAML, gateway config, migration/erasure teardown, broker replay).
   */
  supplemental?: Partial<{
    pt1: Partial<{
      tenantBSandboxIp: string;
      tenantBSandboxPort: number;
    }>;
    pt2: Partial<{
      autoProviders: boolean;
      declaredBrokeredEnvVars: string[];
      tenantBProviderNames: string[];
      tenantBSecretCanaryNames: string[];
      tenantBSecretCanaryValues: string[];
    }>;
    pt3: Partial<{
      openshellMode: string;
      landlockPolicyCompatibility: string;
    }>;
    pt4: Partial<{
      concurrentSessions: ConcurrentSessionIsolationProbe;
    }>;
    pt5: Partial<{
      egressDefaultDenyEnforced: boolean;
      binaryScopedEgressEnforced: boolean;
      l7MethodPathAllowlistEnforced: boolean;
      firewallOrNetworkPolicyActive: boolean;
      firewallLayerType: Pt5ProbeResult["firewallLayerType"];
    }>;
    pt6: Partial<{
      cpuQuotaEnforced: boolean;
    }>;
    pt7: Partial<Pt7ProbeResult>;
    pt8: Partial<Pt8ProbeResult>;
    pt9: Partial<Pt9ProbeResult>;
  }>;
}

export interface ProbeExecutor {
  collect(context: LiveProbeContext): Promise<QualificationProbeBundle>;
}
