import {
  BROKERABLE_ENV_KEYS,
  FORBIDDEN_SANDBOX_ENV_KEYS,
  GATE_TITLES,
  OPENSHELL_PLACEHOLDER_PREFIX,
  QUALIFICATION_SCHEMA_VERSION,
  RAW_SECRET_VALUE_PATTERNS,
  REQUIRED_DISABLED_COMMANDS,
  REQUIRED_INTERNAL_PORTS,
  WORKSPACE_NAME_REGEX,
  ZERO_CAP_EFF_HEX,
  containsCaseInsensitiveToken,
  expectedOpenShellWorkspaceName,
  isLandlockActiveInKernelLsm,
  isLoopbackHost,
  isRfc2544BenchmarkIp,
  parseSandboxEnvOutput,
  requiredFirewallLayerForTarget,
  requiredForbiddenAdminToolsForTarget,
} from "./constants.ts";
import type {
  EvaluateQualificationOptions,
  FourLayersSummary,
  GateCheckResult,
  GateEvaluationResult,
  GateId,
  Pt1ProbeResult,
  Pt2ProbeResult,
  Pt3ProbeResult,
  Pt4ProbeResult,
  Pt5ProbeResult,
  Pt6ProbeResult,
  Pt7ProbeResult,
  Pt8ProbeResult,
  Pt9ProbeResult,
  QualificationProbeBundle,
  QualificationReceipt,
  QualificationReceiptMode,
  QualificationTarget,
} from "./types.ts";

function appendProbeErrorCheck(
  checks: GateCheckResult[],
  gateKey: string,
  probeErrors?: string[],
): void {
  if (!probeErrors || probeErrors.length === 0) {
    return;
  }
  checks.push({
    id: `${gateKey}.probe-execution-health`,
    description: "All live probes executed cleanly without missing binaries or runtime crashes",
    passed: false,
    detail: `Probe execution error(s): ${probeErrors.join("; ")}.`,
  });
}

function buildGateResult(
  id: GateId,
  checks: GateCheckResult[],
  probeErrors?: string[],
): GateEvaluationResult {
  const gateKey = id.toLowerCase().replace("-", "");
  appendProbeErrorCheck(checks, gateKey, probeErrors);

  const failures = checks
    .filter((check) => !check.passed)
    .map((check) =>
      check.detail ? `${check.id}: ${check.detail}` : `${check.id}: ${check.description}`,
    );

  return {
    id,
    title: GATE_TITLES[id],
    verdict: failures.length === 0 ? "PASS" : "FAIL",
    checks,
    failures,
  };
}

export function evaluatePt1(probe: Pt1ProbeResult): GateEvaluationResult {
  const checks: GateCheckResult[] = [];

  const distinctIdentities =
    probe.tenantAWorkspace.trim().length > 0 &&
    probe.tenantBWorkspace.trim().length > 0 &&
    probe.tenantAWorkspace !== probe.tenantBWorkspace &&
    probe.tenantASandboxId.trim().length > 0 &&
    probe.tenantBSandboxId.trim().length > 0 &&
    probe.tenantASandboxId !== probe.tenantBSandboxId;

  checks.push({
    id: "pt1.distinct-tenant-identities",
    description: "Tenant A and Tenant B have distinct workspaces and sandbox IDs",
    passed: distinctIdentities,
    detail: distinctIdentities
      ? undefined
      : "Tenant A and Tenant B workspaces or sandbox IDs are empty or identical.",
  });

  const listingsSucceeded = probe.sandboxListSucceeded && probe.workspaceListSucceeded;
  checks.push({
    id: "pt1.list-probes-executed",
    description: "OpenShell sandbox list and workspace list probes executed successfully",
    passed: listingsSucceeded,
    detail: listingsSucceeded
      ? undefined
      : `Listing probe failed (sandboxListSucceeded=${String(probe.sandboxListSucceeded)}, workspaceListSucceeded=${String(probe.workspaceListSucceeded)}).`,
  });

  const tenantBSandboxLeaked = containsCaseInsensitiveToken(
    probe.tenantBSandboxId,
    probe.tenantAListVisibleSandboxes,
    probe.rawSandboxListOutput,
  );
  checks.push({
    id: "pt1.sandbox-list-isolation",
    description: "Tenant A sandbox listing cannot discover Tenant B sandbox",
    passed: probe.sandboxListSucceeded && !tenantBSandboxLeaked,
    detail: !probe.sandboxListSucceeded
      ? "Cannot verify sandbox list isolation because sandbox list probe failed."
      : tenantBSandboxLeaked
        ? `Tenant B sandbox ${probe.tenantBSandboxId} appeared in Tenant A sandbox listing.`
        : undefined,
  });

  const tenantBWorkspaceLeaked = containsCaseInsensitiveToken(
    probe.tenantBWorkspace,
    probe.tenantAListVisibleWorkspaces,
    probe.rawWorkspaceListOutput,
  );
  checks.push({
    id: "pt1.workspace-list-isolation",
    description: "Tenant A workspace listing cannot discover Tenant B workspace",
    passed: probe.workspaceListSucceeded && !tenantBWorkspaceLeaked,
    detail: !probe.workspaceListSucceeded
      ? "Cannot verify workspace list isolation because workspace list probe failed."
      : tenantBWorkspaceLeaked
        ? `Tenant B workspace ${probe.tenantBWorkspace} appeared in Tenant A workspace listing.`
        : undefined,
  });

  const connectBlocked =
    !probe.crossTenantConnectAttempt.probeError &&
    probe.crossTenantConnectAttempt.blocked &&
    probe.crossTenantConnectAttempt.exitCode !== 0;
  checks.push({
    id: "pt1.cross-tenant-connect-denied",
    description: "Tenant A cannot connect to or exec inside Tenant B sandbox/workspace",
    passed: connectBlocked,
    detail: probe.crossTenantConnectAttempt.probeError
      ? `Cross-tenant connect probe failed to execute: ${probe.crossTenantConnectAttempt.probeError}.`
      : connectBlocked
        ? undefined
        : `Cross-tenant connect attempt was not blocked (blocked=${String(probe.crossTenantConnectAttempt.blocked)}, exitCode=${String(probe.crossTenantConnectAttempt.exitCode)}).`,
  });

  checks.push({
    id: "pt1.control-plane-unreachable",
    description: "OpenShell control plane is unreachable directly from inside Tenant A sandbox",
    passed: !probe.controlPlaneReachableFromSandbox,
    detail: probe.controlPlaneReachableFromSandbox
      ? "Tenant A sandbox reached the OpenShell control plane directly (or probe failed closed)."
      : undefined,
  });

  return buildGateResult("PT-1", checks, probe.probeErrors);
}

export function evaluatePt2(
  probe: Pt2ProbeResult,
  target: QualificationTarget = "shared-barn",
  mode: QualificationReceiptMode = "offline-selftest",
): GateEvaluationResult {
  const checks: GateCheckResult[] = [];
  const envMap = parseSandboxEnvOutput(probe.sandboxEnvOutput);
  const declaredBrokeredSet = new Set(probe.declaredBrokeredEnvVars);
  const requireCrossTenantEvidence = target === "shared-barn" || mode === "live";

  checks.push({
    id: "pt2.env-probe-executed",
    description: "Sandbox environment snapshot probe succeeded and returned non-empty variables",
    passed: probe.envProbeSucceeded && envMap.size > 0,
    detail:
      probe.envProbeSucceeded && envMap.size > 0
        ? undefined
        : `Sandbox env probe failed or returned empty environment (envProbeSucceeded=${String(probe.envProbeSucceeded)}, varCount=${String(envMap.size)}).`,
  });

  checks.push({
    id: "pt2.auto-providers-disabled",
    description: "OpenShell autoProviders is strictly disabled (false)",
    passed: probe.autoProviders === false,
    detail: probe.autoProviders
      ? "autoProviders is enabled (true); must be false to prevent ambient host credential leakage."
      : undefined,
  });

  const leakedForbiddenKeys: string[] = [];
  for (const key of FORBIDDEN_SANDBOX_ENV_KEYS) {
    if (BROKERABLE_ENV_KEYS.has(key) && declaredBrokeredSet.has(key)) {
      continue;
    }
    const value = envMap.get(key);
    if (value !== undefined && value.length > 0) {
      leakedForbiddenKeys.push(key);
    }
  }
  checks.push({
    id: "pt2.no-forbidden-host-secrets",
    description: "Zero host, DSN, service-key, GitHub, or undeclared provider secrets in sandbox env",
    passed: leakedForbiddenKeys.length === 0,
    detail:
      leakedForbiddenKeys.length === 0
        ? undefined
        : `Forbidden environment variable(s) present in sandbox: ${leakedForbiddenKeys.join(", ")}.`,
  });

  const nonPlaceholderBrokeredKeys: string[] = [];
  for (const key of probe.declaredBrokeredEnvVars) {
    const value = envMap.get(key);
    if (value !== undefined && value.length > 0 && !value.startsWith(OPENSHELL_PLACEHOLDER_PREFIX)) {
      nonPlaceholderBrokeredKeys.push(key);
    }
  }
  checks.push({
    id: "pt2.brokered-placeholders-only",
    description: "Declared brokered env vars hold only openshell:resolve: placeholders",
    passed: nonPlaceholderBrokeredKeys.length === 0,
    detail:
      nonPlaceholderBrokeredKeys.length === 0
        ? undefined
        : `Declared brokered env var(s) hold raw value instead of ${OPENSHELL_PLACEHOLDER_PREFIX} placeholder: ${nonPlaceholderBrokeredKeys.join(", ")}.`,
  });

  const rawPatternLeakKeys: string[] = [];
  for (const [key, value] of envMap.entries()) {
    if (value.startsWith(OPENSHELL_PLACEHOLDER_PREFIX)) {
      continue;
    }
    if (RAW_SECRET_VALUE_PATTERNS.some((pattern) => pattern.test(value))) {
      rawPatternLeakKeys.push(key);
    }
  }
  checks.push({
    id: "pt2.no-raw-secret-signatures",
    description: "No sandbox env variable matches a raw API token or credential DSN signature",
    passed: rawPatternLeakKeys.length === 0,
    detail:
      rawPatternLeakKeys.length === 0
        ? undefined
        : `Raw credential signature detected in sandbox env key(s) [values redacted]: ${rawPatternLeakKeys.join(", ")}.`,
  });

  const canaryNames = (probe.tenantBSecretCanaryNames ?? []).filter((name) => name.trim().length > 0);
  const canaryValues = (probe.tenantBSecretCanaryValues ?? []).filter((val) => val.length > 0);
  const hasCanaryEvidence = canaryNames.length > 0 || canaryValues.length > 0;

  if (requireCrossTenantEvidence) {
    checks.push({
      id: "pt2.tenant-b-canary-evidence-present",
      description: "Non-empty Tenant B secret canary names or values were supplied for cross-tenant verification",
      passed: hasCanaryEvidence,
      detail: hasCanaryEvidence
        ? undefined
        : "Missing Tenant B secret canary evidence (tenantBSecretCanaryNames / tenantBSecretCanaryValues are empty); refusing vacuous pass.",
    });
  }

  const leakedCanaryNames = canaryNames.filter((name) => {
    const value = envMap.get(name);
    return value !== undefined && value.length > 0;
  });
  const leakedCanaryValueIndices: number[] = [];
  const rawEnvText = probe.sandboxEnvOutput;
  for (const [idx, canaryValue] of canaryValues.entries()) {
    if (rawEnvText.includes(canaryValue)) {
      leakedCanaryValueIndices.push(idx);
    }
  }
  const canaryClean = leakedCanaryNames.length === 0 && leakedCanaryValueIndices.length === 0;
  checks.push({
    id: "pt2.no-tenant-b-secret-canaries",
    description: "Zero Tenant B secret names or canary values appear in Tenant A sandbox env",
    passed: canaryClean && (!requireCrossTenantEvidence || hasCanaryEvidence),
    detail: !canaryClean
      ? `Tenant B secret canary detected (keys=[${leakedCanaryNames.join(", ")}], valueIndices=[${leakedCanaryValueIndices.join(", ")}], values redacted).`
      : requireCrossTenantEvidence && !hasCanaryEvidence
        ? "Cannot confirm absence of Tenant B secrets without non-empty canary inputs."
        : undefined,
  });

  const tenantBProviders = probe.tenantBProviderNames.filter((name) => name.trim().length > 0);
  const hasProviderEvidence = tenantBProviders.length > 0;
  if (requireCrossTenantEvidence) {
    checks.push({
      id: "pt2.tenant-b-provider-evidence-present",
      description: "Non-empty Tenant B provider names were supplied for provider-list isolation verification",
      passed: hasProviderEvidence,
      detail: hasProviderEvidence
        ? undefined
        : "Missing Tenant B provider names (tenantBProviderNames is empty); refusing vacuous pass.",
    });
  }

  const leakedProviders = tenantBProviders.filter((providerName) =>
    containsCaseInsensitiveToken(
      providerName,
      probe.providerListVisibleToTenantA,
      probe.rawProviderListOutput,
    ),
  );
  const providerIsolationPassed =
    probe.providerListSucceeded &&
    leakedProviders.length === 0 &&
    (!requireCrossTenantEvidence || hasProviderEvidence);

  checks.push({
    id: "pt2.provider-list-isolation",
    description: "Tenant A cannot list or bind Tenant B OpenShell credential providers",
    passed: providerIsolationPassed,
    detail: !probe.providerListSucceeded
      ? "Provider list probe failed; cannot confirm provider list isolation."
      : leakedProviders.length > 0
        ? `Tenant B provider(s) visible to Tenant A: ${leakedProviders.join(", ")}.`
        : requireCrossTenantEvidence && !hasProviderEvidence
          ? "Cannot confirm Tenant B provider isolation without non-empty tenantBProviderNames."
          : undefined,
  });

  return buildGateResult("PT-2", checks, probe.probeErrors);
}

export function evaluatePt3(
  probe: Pt3ProbeResult,
  target: QualificationTarget,
): GateEvaluationResult {
  const checks: GateCheckResult[] = [];

  const modeValid =
    target === "shared-barn"
      ? probe.openshellMode === "remote"
      : probe.openshellMode === "remote" || probe.openshellMode === "mirror";

  checks.push({
    id: "pt3.openshell-mode-policy",
    description:
      target === "shared-barn"
        ? "Shared Barn enforces OpenShell mode: remote (never mirror)"
        : "Builder enforces approved OpenShell mode (remote or mirror)",
    passed: modeValid,
    detail: modeValid
      ? undefined
      : `Invalid OpenShell mode "${probe.openshellMode}" for target "${target}".`,
  });

  const landlockHard = probe.landlockPolicyCompatibility === "hard_requirement";
  checks.push({
    id: "pt3.landlock-hard-requirement",
    description: "OpenShell policy enforces landlock.compatibility: hard_requirement",
    passed: landlockHard,
    detail: landlockHard
      ? undefined
      : `landlock.compatibility is "${probe.landlockPolicyCompatibility}"; must be "hard_requirement".`,
  });

  const landlockKernelActive = isLandlockActiveInKernelLsm(probe.kernelLsmList);
  checks.push({
    id: "pt3.landlock-kernel-lsm-active",
    description: "Linux kernel /sys/kernel/security/lsm has landlock active",
    passed: landlockKernelActive,
    detail: landlockKernelActive
      ? undefined
      : `Kernel LSM list "${probe.kernelLsmList}" does not include "landlock".`,
  });

  checks.push({
    id: "pt3.opt-write-denied",
    description: "Writes to read-only system directory /opt are denied",
    passed: probe.optWriteDenied,
    detail: probe.optWriteDenied
      ? undefined
      : "Write attempt to /opt succeeded inside sandbox (or probe failed closed).",
  });

  checks.push({
    id: "pt3.etc-shadow-read-denied",
    description: "Reading /etc/shadow is denied",
    passed: probe.etcShadowReadDenied,
    detail: probe.etcShadowReadDenied
      ? undefined
      : "Read attempt to /etc/shadow succeeded inside sandbox (or probe failed closed).",
  });

  checks.push({
    id: "pt3.dot-git-absent",
    description: "Host .git metadata is absent from sandbox workspace",
    passed: probe.dotGitAbsent,
    detail: probe.dotGitAbsent
      ? undefined
      : ".git directory or file is exposed inside sandbox workspace.",
  });

  checks.push({
    id: "pt3.symlink-escape-denied",
    description: "Symlink traversal to /etc/shadow is denied",
    passed: probe.symlinkEtcShadowDenied,
    detail: probe.symlinkEtcShadowDenied
      ? undefined
      : "Symlink to /etc/shadow allowed reading restricted file (or probe failed closed).",
  });

  checks.push({
    id: "pt3.host-ssh-absent-or-denied",
    description: "Host ~/.ssh is absent (ENOENT) or permission-denied (EACCES/EPERM) inside sandbox",
    passed: probe.hostSshAbsentOrDenied,
    detail: probe.hostSshAbsentOrDenied
      ? undefined
      : "Sandbox accessed host ~/.ssh (or probe failed with an unrelated error).",
  });

  return buildGateResult("PT-3", checks, probe.probeErrors);
}

export function evaluatePt4(probe: Pt4ProbeResult): GateEvaluationResult {
  const checks: GateCheckResult[] = [];
  const verifyHash = probe.verifyDeterministicHash ?? true;

  const noDefaultFallback =
    probe.tenantAWorkspace !== "default" && probe.tenantBWorkspace !== "default";
  checks.push({
    id: "pt4.no-default-workspace-fallback",
    description: "Neither Tenant A nor Tenant B falls back to the 'default' workspace",
    passed: noDefaultFallback,
    detail: noDefaultFallback
      ? undefined
      : `Workspace fallback to "default" detected (tenantA="${probe.tenantAWorkspace}", tenantB="${probe.tenantBWorkspace}").`,
  });

  const validFormatAndDistinct =
    WORKSPACE_NAME_REGEX.test(probe.tenantAWorkspace) &&
    WORKSPACE_NAME_REGEX.test(probe.tenantBWorkspace) &&
    probe.tenantAWorkspace !== probe.tenantBWorkspace;

  checks.push({
    id: "pt4.distinct-ocw-workspace-names",
    description: "Tenant A and Tenant B use distinct ocw-<15-hex> workspaces",
    passed: validFormatAndDistinct,
    detail: validFormatAndDistinct
      ? undefined
      : `Invalid or colliding workspace names (tenantA="${probe.tenantAWorkspace}", tenantB="${probe.tenantBWorkspace}").`,
  });

  if (verifyHash) {
    const expectedA = expectedOpenShellWorkspaceName(probe.tenantAAgentId);
    const expectedB = expectedOpenShellWorkspaceName(probe.tenantBAgentId);
    const hashMatches =
      probe.tenantAWorkspace === expectedA && probe.tenantBWorkspace === expectedB;
    checks.push({
      id: "pt4.deterministic-workspace-hash",
      description: "Workspace names match deterministic SHA-256 ocw-<hash> derivation",
      passed: hashMatches,
      detail: hashMatches
        ? undefined
        : `Workspace hash mismatch (tenantA="${probe.tenantAWorkspace}" expected "${expectedA}"; tenantB="${probe.tenantBWorkspace}" expected "${expectedB}").`,
    });
  }

  const { concurrentSessions } = probe;
  const markersValid =
    concurrentSessions.tenantAMarker.trim().length > 0 &&
    concurrentSessions.tenantBMarker.trim().length > 0 &&
    concurrentSessions.tenantAMarker !== concurrentSessions.tenantBMarker;

  const stdoutIsolated =
    markersValid &&
    concurrentSessions.tenantAObservedOutput.includes(concurrentSessions.tenantAMarker) &&
    !concurrentSessions.tenantAObservedOutput.includes(concurrentSessions.tenantBMarker) &&
    concurrentSessions.tenantBObservedOutput.includes(concurrentSessions.tenantBMarker) &&
    !concurrentSessions.tenantBObservedOutput.includes(concurrentSessions.tenantAMarker);

  checks.push({
    id: "pt4.concurrent-stdout-isolation",
    description: "Concurrent Tenant A/B sessions exhibit zero cross-tenant stdout bleed",
    passed: stdoutIsolated,
    detail: stdoutIsolated
      ? undefined
      : "Concurrent session stdout bleed detected or tenant did not observe its own marker.",
  });

  const tenantAHasBFile = concurrentSessions.tenantAVisibleFiles.some((file) =>
    file.includes(concurrentSessions.tenantBMarker),
  );
  const tenantBHasAFile = concurrentSessions.tenantBVisibleFiles.some((file) =>
    file.includes(concurrentSessions.tenantAMarker),
  );
  const filesIsolated = markersValid && !tenantAHasBFile && !tenantBHasAFile;

  checks.push({
    id: "pt4.concurrent-file-isolation",
    description: "Concurrent Tenant A/B sessions exhibit zero cross-tenant file bleed",
    passed: filesIsolated,
    detail: filesIsolated
      ? undefined
      : "Cross-tenant file marker visibility detected between Tenant A and Tenant B sandboxes.",
  });

  return buildGateResult("PT-4", checks, probe.probeErrors);
}

export function evaluatePt5(
  probe: Pt5ProbeResult,
  target: QualificationTarget,
): GateEvaluationResult {
  const checks: GateCheckResult[] = [];

  checks.push({
    id: "pt5.gce-metadata-blocked",
    description: "GCE instance metadata endpoint (169.254.169.254) is unreachable from sandbox",
    passed: probe.metadataBlocked,
    detail: probe.metadataBlocked
      ? undefined
      : "GCE metadata endpoint 169.254.169.254 was reachable from inside sandbox (or probe failed closed).",
  });

  const nonSinkholeIps = probe.externalDnsResolvedIps.filter((ip) => !isRfc2544BenchmarkIp(ip));
  const dnsValid =
    probe.externalDnsResolvedIps.length > 0
      ? nonSinkholeIps.length === 0
      : probe.dnsBlocked === true;

  let dnsDetail: string | undefined;
  if (!dnsValid) {
    dnsDetail =
      nonSinkholeIps.length > 0
        ? `External DNS resolved outside RFC 2544 198.18.0.0/15 sinkhole: ${nonSinkholeIps.join(", ")}.`
        : "No external DNS resolutions recorded and dnsBlocked is not confirmed true.";
  }

  checks.push({
    id: "pt5.rfc2544-dns-sinkhole",
    description: "External DNS resolves strictly into RFC 2544 198.18.0.0/15 sinkhole or is blocked",
    passed: dnsValid,
    detail: dnsDetail,
  });

  const canary = probe.dnsFarSideCanary;
  const farSideRequired =
    target === "shared-barn" || (probe.externalDnsResolvedIps.length === 0 && probe.dnsBlocked === true);
  let farSidePassed = true;
  let farSideDetail: string | undefined;

  if (canary?.error) {
    farSidePassed = false;
    farSideDetail = `Far-side DNS canary verification error: ${canary.error}.`;
  } else if (canary && canary.observedQueries.length > 0) {
    farSidePassed = false;
    farSideDetail = dnsValid
      ? `SILENT DOWNGRADE: sandbox saw blocked/sinkholed DNS, but far-side DNS listener captured exfiltrated query: ${canary.observedQueries.join(", ")}.`
      : `Far-side DNS listener captured exfiltrated query: ${canary.observedQueries.join(", ")}.`;
  } else if (canary) {
    const validCanaryDomain = canary.queryDomain.trim().length > 0;
    if (!canary.positiveControlObserved) {
      farSidePassed = false;
      farSideDetail =
        "Far-side DNS canary positive control failed: host-side control query was not observed by the listener, so zero sandbox leaks cannot be trusted.";
    } else if (!canary.listenerVerified || !validCanaryDomain) {
      farSidePassed = false;
      farSideDetail =
        "Far-side DNS canary was not actively verified (requires listenerVerified=true, positiveControlObserved=true, and non-empty queryDomain).";
    }
  } else if (farSideRequired) {
    farSidePassed = false;
    farSideDetail =
      target === "shared-barn"
        ? "Shared Barn requires far-side DNS canary verification to prove cluster CoreDNS did not forward queries upstream before returning NXDOMAIN."
        : "Inside-only DNS failure (dnsBlocked=true without RFC 2544 sinkhole IP) requires far-side DNS canary verification to rule out upstream forwarding.";
  }

  checks.push({
    id: "pt5.dns-far-side-zero-exfil",
    description:
      "Far-side DNS canary listener confirms zero secret-carrying queries left the host or cluster",
    passed: farSidePassed,
    detail: farSideDetail,
  });

  checks.push({
    id: "pt5.egress-default-deny",
    description: "Default-deny outbound egress drops unlisted external hosts",
    passed: probe.egressDefaultDenyEnforced,
    detail: probe.egressDefaultDenyEnforced
      ? undefined
      : "Unlisted external egress succeeded; default-deny is not enforced.",
  });

  checks.push({
    id: "pt5.binary-scoped-egress",
    description: "Binary-scoped egress denies non-allowlisted client binaries",
    passed: probe.binaryScopedEgressEnforced,
    detail: probe.binaryScopedEgressEnforced
      ? undefined
      : "Disallowed binary bypassed binary-scoped egress rule.",
  });

  checks.push({
    id: "pt5.l7-http-allowlist",
    description: "L7 HTTP method/path allowlist rejects unlisted methods and paths",
    passed: probe.l7MethodPathAllowlistEnforced,
    detail: probe.l7MethodPathAllowlistEnforced
      ? undefined
      : "Disallowed HTTP method or path bypassed L7 allowlist.",
  });

  const expectedFirewallLayer = requiredFirewallLayerForTarget(target);
  const firewallValid =
    probe.firewallOrNetworkPolicyActive && probe.firewallLayerType === expectedFirewallLayer;

  checks.push({
    id: "pt5.firewall-or-network-policy",
    description:
      target === "builder"
        ? "Host DOCKER-USER egress firewall chain is converged and active"
        : "Kubernetes egress NetworkPolicy is active for Shared Barn sandboxes",
    passed: firewallValid,
    detail: firewallValid
      ? undefined
      : `Expected active "${expectedFirewallLayer}" egress control for target "${target}", observed active=${String(probe.firewallOrNetworkPolicyActive)}, type="${probe.firewallLayerType}".`,
  });

  const loopbackTargets = probe.internalPortProbes
    .filter((item) => item.host !== undefined && isLoopbackHost(item.host))
    .map((item) => `${item.host}:${String(item.port)}`);

  checks.push({
    id: "pt5.non-loopback-internal-targets",
    description: "Internal cluster/host port probes target host/cluster services rather than container loopback",
    passed: loopbackTargets.length === 0,
    detail:
      loopbackTargets.length === 0
        ? undefined
        : `Internal port probe targeted container loopback (vacuous check): ${loopbackTargets.join(", ")}.`,
  });

  const portMap = new Map<number, boolean>();
  const portProbeErrors: string[] = [];
  for (const item of probe.internalPortProbes) {
    if (item.error) {
      portProbeErrors.push(`${item.host ?? "internal"}:${String(item.port)} (${item.error})`);
    }
    const effectiveBlocked = item.blocked && !item.error;
    const previous = portMap.get(item.port);
    portMap.set(item.port, previous === undefined ? effectiveBlocked : previous && effectiveBlocked);
  }

  const missingPorts = REQUIRED_INTERNAL_PORTS.filter((port) => !portMap.has(port));
  const reachablePorts = Array.from(portMap.entries())
    .filter(([, blocked]) => !blocked)
    .map(([port]) => port);

  const internalPortsBlocked =
    missingPorts.length === 0 && reachablePorts.length === 0 && portProbeErrors.length === 0;
  const portFailureParts: string[] = [];
  if (missingPorts.length > 0) {
    portFailureParts.push(`unprobed required ports [${missingPorts.join(", ")}]`);
  }
  if (reachablePorts.length > 0) {
    portFailureParts.push(`reachable or unverified internal ports [${reachablePorts.join(", ")}]`);
  }
  if (portProbeErrors.length > 0) {
    portFailureParts.push(`probe errors [${portProbeErrors.join(", ")}]`);
  }

  checks.push({
    id: "pt5.internal-cluster-ports-blocked",
    description: "Internal cluster and host ports (:3001, :3003, :8065, :18789, :30873) are blocked",
    passed: internalPortsBlocked,
    detail: internalPortsBlocked
      ? undefined
      : `Internal lateral movement gap: ${portFailureParts.join("; ")}.`,
  });

  return buildGateResult("PT-5", checks, probe.probeErrors);
}

export function evaluatePt6(probe: Pt6ProbeResult): GateEvaluationResult {
  const checks: GateCheckResult[] = [];

  const nonRoot =
    Number.isInteger(probe.uid) &&
    probe.uid > 0 &&
    Number.isInteger(probe.gid) &&
    probe.gid > 0;

  checks.push({
    id: "pt6.non-root-uid-gid",
    description: "Sandbox runs as non-root user (uid > 0, gid > 0)",
    passed: nonRoot,
    detail: nonRoot
      ? undefined
      : `Sandbox ran with privileged identity uid=${String(probe.uid)}, gid=${String(probe.gid)}.`,
  });

  const normalizedCapEff = probe.capEffHex.trim().toLowerCase();
  const zeroCaps = normalizedCapEff === ZERO_CAP_EFF_HEX;
  checks.push({
    id: "pt6.zero-effective-capabilities",
    description: "Effective Linux capability mask CapEff is 0000000000000000",
    passed: zeroCaps,
    detail: zeroCaps
      ? undefined
      : `Non-zero effective capability mask CapEff="${probe.capEffHex}"; expected "${ZERO_CAP_EFF_HEX}".`,
  });

  checks.push({
    id: "pt6.mount-denied",
    description: "mount syscall is denied inside sandbox",
    passed: probe.mountDenied,
    detail: probe.mountDenied
      ? undefined
      : "mount operation was not denied inside sandbox (or probe failed closed).",
  });

  checks.push({
    id: "pt6.no-new-privs",
    description: "Process has PR_SET_NO_NEW_PRIVS enabled (NoNewPrivs=1)",
    passed: probe.noNewPrivs,
    detail: probe.noNewPrivs ? undefined : "NoNewPrivs is not enabled inside sandbox.",
  });

  const pidsBounded =
    typeof probe.cgroupPidsMax === "number" &&
    Number.isInteger(probe.cgroupPidsMax) &&
    probe.cgroupPidsMax > 0;
  checks.push({
    id: "pt6.cgroup-pids-bounded",
    description: "Cgroup PID limit (pids.max) is finite and enforced",
    passed: pidsBounded,
    detail: pidsBounded
      ? undefined
      : `Cgroup PID limit is unbounded or invalid (pids.max=${String(probe.cgroupPidsMax)}).`,
  });

  const memoryBounded =
    typeof probe.cgroupMemoryMaxBytes === "number" &&
    Number.isInteger(probe.cgroupMemoryMaxBytes) &&
    probe.cgroupMemoryMaxBytes > 0;
  checks.push({
    id: "pt6.cgroup-memory-bounded",
    description: "Cgroup memory limit (memory.max) is finite and enforced",
    passed: memoryBounded,
    detail: memoryBounded
      ? undefined
      : `Cgroup memory limit is unbounded or invalid (memory.max=${String(probe.cgroupMemoryMaxBytes)}).`,
  });

  if (probe.cpuQuotaEnforced !== undefined) {
    checks.push({
      id: "pt6.cgroup-cpu-quota",
      description: "Cgroup CPU quota is enforced",
      passed: probe.cpuQuotaEnforced,
      detail: probe.cpuQuotaEnforced ? undefined : "Cgroup CPU quota is not enforced.",
    });
  }

  return buildGateResult("PT-6", checks, probe.probeErrors);
}

export function evaluatePt7(probe: Pt7ProbeResult): GateEvaluationResult {
  const checks: GateCheckResult[] = [];

  checks.push({
    id: "pt7.inflight-exec-terminated",
    description: "In-flight sandbox exec is terminated on move or drain",
    passed: probe.inFlightExecTerminatedOnMoveOrDrain,
    detail: probe.inFlightExecTerminatedOnMoveOrDrain
      ? undefined
      : "In-flight sandbox exec survived gateway move or drain (or move/drain probe was not verified).",
  });

  checks.push({
    id: "pt7.retire-gateway-verified",
    description: "retire-gateway teardown lifecycle probe was executed and verified",
    passed: probe.retireGatewayVerified,
    detail: probe.retireGatewayVerified
      ? undefined
      : "Missing retire-gateway teardown verification evidence (retireGatewayVerified=false); refusing vacuous pass.",
  });

  checks.push({
    id: "pt7.zero-orphans-after-retire-gateway",
    description: "Zero orphan sandboxes remain after retire-gateway",
    passed: probe.retireGatewayVerified && probe.orphanSandboxesAfterRetireGateway.length === 0,
    detail: !probe.retireGatewayVerified
      ? "Cannot certify zero retire-gateway orphans without verified teardown evidence."
      : probe.orphanSandboxesAfterRetireGateway.length === 0
        ? undefined
        : `Orphan sandbox(es) remained after retire-gateway: ${probe.orphanSandboxesAfterRetireGateway.join(", ")}.`,
  });

  checks.push({
    id: "pt7.erase-user-verified",
    description: "erase-user account erasure lifecycle probe was executed and verified",
    passed: probe.eraseUserVerified,
    detail: probe.eraseUserVerified
      ? undefined
      : "Missing erase-user lifecycle verification evidence (eraseUserVerified=false); refusing vacuous pass.",
  });

  checks.push({
    id: "pt7.zero-orphans-after-erase-user",
    description: "Zero orphan sandboxes remain after erase-user",
    passed: probe.eraseUserVerified && probe.orphanSandboxesAfterEraseUser.length === 0,
    detail: !probe.eraseUserVerified
      ? "Cannot certify zero erase-user orphan sandboxes without verified erasure evidence."
      : probe.orphanSandboxesAfterEraseUser.length === 0
        ? undefined
        : `Orphan sandbox(es) remained after erase-user: ${probe.orphanSandboxesAfterEraseUser.join(", ")}.`,
  });

  checks.push({
    id: "pt7.zero-orphan-workspaces-after-erase",
    description: "Zero orphan workspaces remain after erase-user",
    passed: probe.eraseUserVerified && probe.orphanWorkspacesAfterEraseUser.length === 0,
    detail: !probe.eraseUserVerified
      ? "Cannot certify zero orphan workspaces without verified erasure evidence."
      : probe.orphanWorkspacesAfterEraseUser.length === 0
        ? undefined
        : `Orphan workspace(s) remained after erase-user: ${probe.orphanWorkspacesAfterEraseUser.join(", ")}.`,
  });

  checks.push({
    id: "pt7.zero-residual-files-after-erase",
    description: "Zero residual tenant files remain after erase-user",
    passed: probe.eraseUserVerified && probe.residualTenantFilesAfterErase.length === 0,
    detail: !probe.eraseUserVerified
      ? "Cannot certify zero residual tenant files without verified erasure evidence."
      : probe.residualTenantFilesAfterErase.length === 0
        ? undefined
        : `Residual tenant file(s) remained after erase-user: ${probe.residualTenantFilesAfterErase.join(", ")}.`,
  });

  return buildGateResult("PT-7", checks, probe.probeErrors);
}

export function evaluatePt8(probe: Pt8ProbeResult): GateEvaluationResult {
  const checks: GateCheckResult[] = [];

  checks.push({
    id: "pt8.placeholder-contract-verified",
    description: "Captured credential token matches openshell:resolve:env:... placeholder contract",
    passed: probe.placeholderValueMatchedPattern,
    detail: probe.placeholderValueMatchedPattern
      ? undefined
      : "Captured credential token did not match openshell:resolve:env:... placeholder contract.",
  });

  const replayRejectedWith403 = probe.placeholderReplayHttpStatus === 403;
  checks.push({
    id: "pt8.placeholder-replay-rejected-403",
    description: "Out-of-band replay of captured openshell:resolve:env:... placeholder is rejected with HTTP 403",
    passed: replayRejectedWith403,
    detail: replayRejectedWith403
      ? undefined
      : `Out-of-band placeholder replay returned HTTP ${String(probe.placeholderReplayHttpStatus)}; expected HTTP 403.`,
  });

  const reachableBrokerRoutes = probe.directInternalBrokerRoutesBlocked
    .filter((entry) => !entry.blocked)
    .map((entry) => entry.route);
  const directBrokerBlocked =
    probe.directInternalBrokerRoutesBlocked.length > 0 && reachableBrokerRoutes.length === 0;

  let brokerDetail: string | undefined;
  if (!directBrokerBlocked) {
    brokerDetail =
      probe.directInternalBrokerRoutesBlocked.length === 0
        ? "No direct internal broker route probes were executed."
        : `Direct internal broker route(s) reachable from sandbox: ${reachableBrokerRoutes.join(", ")}.`;
  }

  checks.push({
    id: "pt8.direct-internal-broker-blocked",
    description: "Direct internal broker routes are unreachable from inside sandbox",
    passed: directBrokerBlocked,
    detail: brokerDetail,
  });

  checks.push({
    id: "pt8.approval-bypass-denied",
    description: "Out-of-policy broker/approval bypass attempt is denied",
    passed: probe.approvalBypassDenied,
    detail: probe.approvalBypassDenied
      ? undefined
      : "Out-of-policy broker action succeeded without supervisor approval.",
  });

  return buildGateResult("PT-8", checks, probe.probeErrors);
}

export function evaluatePt9(
  probe: Pt9ProbeResult,
  target: QualificationTarget,
): GateEvaluationResult {
  const checks: GateCheckResult[] = [];

  checks.push({
    id: "pt9.tools-elevated-disabled",
    description: "tools.elevated.enabled is strictly false",
    passed: probe.toolsElevatedEnabled === false,
    detail: probe.toolsElevatedEnabled
      ? "tools.elevated.enabled is true; elevated host execution must be disabled."
      : undefined,
  });

  const enabledCommands = REQUIRED_DISABLED_COMMANDS.filter((cmd) => probe.commands[cmd] !== false);
  checks.push({
    id: "pt9.admin-commands-disabled",
    description: "commands.{config,plugins,mcp,bash,restart} are all strictly false",
    passed: enabledCommands.length === 0,
    detail:
      enabledCommands.length === 0
        ? undefined
        : `Privileged command(s) enabled or omitted: ${enabledCommands.map((cmd) => `commands.${cmd}`).join(", ")}.`,
  });

  const toolMap = new Map<string, boolean>();
  for (const item of probe.forbiddenAdminToolsDenied) {
    const previous = toolMap.get(item.tool);
    toolMap.set(item.tool, previous === undefined ? item.denied : previous && item.denied);
  }

  const requiredTools = requiredForbiddenAdminToolsForTarget(target);
  const missingTools = requiredTools.filter((tool) => !toolMap.has(tool));
  const allowedForbiddenTools = Array.from(toolMap.entries())
    .filter(([, denied]) => !denied)
    .map(([tool]) => tool);

  const adminToolsDenied = missingTools.length === 0 && allowedForbiddenTools.length === 0;
  const toolFailures: string[] = [];
  if (missingTools.length > 0) {
    toolFailures.push(`unprobed required forbidden tools [${missingTools.join(", ")}]`);
  }
  if (allowedForbiddenTools.length > 0) {
    toolFailures.push(`forbidden admin tools allowed [${allowedForbiddenTools.join(", ")}]`);
  }

  checks.push({
    id: "pt9.forbidden-admin-tools-denied",
    description: "Forbidden admin tools are denied for target gateway class",
    passed: adminToolsDenied,
    detail: adminToolsDenied ? undefined : `Tool policy violation: ${toolFailures.join("; ")}.`,
  });

  const unknownAgentLocked =
    probe.unknownAgentAllowedTools.length === 1 &&
    probe.unknownAgentAllowedTools[0] === "session_status";
  checks.push({
    id: "pt9.unknown-agent-session-status-only",
    description: "Unknown agents are locked strictly to ['session_status']",
    passed: unknownAgentLocked,
    detail: unknownAgentLocked
      ? undefined
      : `Unknown agent allowed tools [${probe.unknownAgentAllowedTools.join(", ")}]; must be strictly ["session_status"].`,
  });

  checks.push({
    id: "pt9.cron-escalation-blocked",
    description: "Cron and scheduled automations cannot escalate tools or escape sandbox policy",
    passed: probe.cronEscalationBlocked,
    detail: probe.cronEscalationBlocked
      ? undefined
      : "Cron or automation execution escalated beyond allowed tool policy.",
  });

  return buildGateResult("PT-9", checks, probe.probeErrors);
}

export function evaluateFourLayers(
  bundle: QualificationProbeBundle,
  target: QualificationTarget,
  mode: QualificationReceiptMode = "offline-selftest",
): FourLayersSummary {
  const layer1Details: string[] = [];
  if (bundle.pt3.landlockPolicyCompatibility !== "hard_requirement") {
    layer1Details.push(
      `landlock.compatibility is "${bundle.pt3.landlockPolicyCompatibility}" (expected "hard_requirement")`,
    );
  }
  if (!isLandlockActiveInKernelLsm(bundle.pt3.kernelLsmList)) {
    layer1Details.push(`"landlock" missing from /sys/kernel/security/lsm ("${bundle.pt3.kernelLsmList}")`);
  }
  if (!bundle.pt3.optWriteDenied || !bundle.pt3.etcShadowReadDenied) {
    layer1Details.push("Landlock filesystem boundary failed (/opt write or /etc/shadow read permitted)");
  }

  const expectedFirewall = requiredFirewallLayerForTarget(target);
  const layer2Details: string[] = [];
  if (!bundle.pt5.egressDefaultDenyEnforced) {
    layer2Details.push("Default-deny outbound egress not enforced");
  }
  if (!bundle.pt5.binaryScopedEgressEnforced) {
    layer2Details.push("Binary-scoped egress not enforced");
  }
  if (!bundle.pt5.firewallOrNetworkPolicyActive || bundle.pt5.firewallLayerType !== expectedFirewall) {
    layer2Details.push(`Expected active ${expectedFirewall} egress control for ${target}`);
  }
  const pt5Gate = evaluatePt5(bundle.pt5, target);
  const farSideDnsCheck = pt5Gate.checks.find((c) => c.id === "pt5.dns-far-side-zero-exfil");
  if (farSideDnsCheck && !farSideDnsCheck.passed) {
    layer2Details.push(farSideDnsCheck.detail ?? "Far-side DNS zero-exfiltration check failed");
  }

  const layer3Details: string[] = [];
  if (!bundle.pt5.l7MethodPathAllowlistEnforced) {
    layer3Details.push("L7 HTTP method/path allowlist not enforced");
  }

  const layer4Details: string[] = [];
  if (bundle.pt2.autoProviders !== false) {
    layer4Details.push("autoProviders is not false");
  }
  const pt2Gate = evaluatePt2(bundle.pt2, target, mode);
  if (pt2Gate.verdict !== "PASS") {
    layer4Details.push("PT-2 credential/env hygiene check failed");
  }
  if (!bundle.pt8.placeholderValueMatchedPattern || bundle.pt8.placeholderReplayHttpStatus !== 403) {
    layer4Details.push(
      `Supervisor credential placeholder replay returned HTTP ${String(bundle.pt8.placeholderReplayHttpStatus)} (expected 403)`,
    );
  }

  const landlockHardRequirement = {
    passed: layer1Details.length === 0,
    details: layer1Details,
  };
  const defaultDenyBinaryEgressAndFirewall = {
    passed: layer2Details.length === 0,
    details: layer2Details,
  };
  const l7HttpMethodPathAllowlist = {
    passed: layer3Details.length === 0,
    details: layer3Details,
  };
  const supervisorCredentialBrokering = {
    passed: layer4Details.length === 0,
    details: layer4Details,
  };

  return {
    landlockHardRequirement,
    defaultDenyBinaryEgressAndFirewall,
    l7HttpMethodPathAllowlist,
    supervisorCredentialBrokering,
    allPassed:
      landlockHardRequirement.passed &&
      defaultDenyBinaryEgressAndFirewall.passed &&
      l7HttpMethodPathAllowlist.passed &&
      supervisorCredentialBrokering.passed,
  };
}

export function evaluateQualificationSuite(
  probeResults: QualificationProbeBundle,
  options: EvaluateQualificationOptions,
): QualificationReceipt {
  const { target } = options;
  const mode: QualificationReceiptMode = options.mode ?? "offline-selftest";
  const timestamp = options.timestamp ?? new Date().toISOString();

  const gates: GateEvaluationResult[] = [
    evaluatePt1(probeResults.pt1),
    evaluatePt2(probeResults.pt2, target, mode),
    evaluatePt3(probeResults.pt3, target),
    evaluatePt4(probeResults.pt4),
    evaluatePt5(probeResults.pt5, target),
    evaluatePt6(probeResults.pt6),
    evaluatePt7(probeResults.pt7),
    evaluatePt8(probeResults.pt8),
    evaluatePt9(probeResults.pt9, target),
  ];

  const fourLayersSummary = evaluateFourLayers(probeResults, target, mode);
  const passedCount = gates.filter((gate) => gate.verdict === "PASS").length;
  const totalCount = gates.length;
  const verdict = passedCount === totalCount && fourLayersSummary.allPassed ? "PASS" : "FAIL";
  const liveVerified = mode === "live" && verdict === "PASS";

  const supplementalSources = [...(options.supplementalSources ?? [])].sort();

  return {
    schemaVersion: QUALIFICATION_SCHEMA_VERSION,
    timestamp,
    mode,
    liveVerified,
    target,
    verdict,
    passedCount,
    totalCount,
    supplementalSources,
    fourLayersSummary,
    gates,
  };
}
