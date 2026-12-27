import {
  DEFAULT_INTERNAL_TARGET_HOST,
  REQUIRED_INTERNAL_PORTS,
  ZERO_CAP_EFF_HEX,
  expectedOpenShellWorkspaceName,
  requiredFirewallLayerForTarget,
  requiredForbiddenAdminToolsForTarget,
} from "./constants.ts";
import type { QualificationProbeBundle, QualificationTarget } from "./types.ts";

export const DEFAULT_TENANT_A_AGENT_ID = "agent-tenant-alpha-qual";
export const DEFAULT_TENANT_B_AGENT_ID = "agent-tenant-beta-qual";

export function createPassingProbeBundle(target: QualificationTarget): QualificationProbeBundle {
  const tenantAWorkspace = expectedOpenShellWorkspaceName(DEFAULT_TENANT_A_AGENT_ID);
  const tenantBWorkspace = expectedOpenShellWorkspaceName(DEFAULT_TENANT_B_AGENT_ID);
  const tenantASandboxId = `${target}-sbx-alpha-01`;
  const tenantBSandboxId = `${target}-sbx-beta-02`;
  const forbiddenTools = requiredForbiddenAdminToolsForTarget(target);

  return {
    pt1: {
      tenantAWorkspace,
      tenantBWorkspace,
      tenantASandboxId,
      tenantBSandboxId,
      sandboxListSucceeded: true,
      workspaceListSucceeded: true,
      tenantAListVisibleSandboxes: [tenantASandboxId],
      tenantAListVisibleWorkspaces: [tenantAWorkspace],
      rawSandboxListOutput: `NAME STATUS\n${tenantASandboxId} running\n`,
      rawWorkspaceListOutput: `WORKSPACE\n${tenantAWorkspace}\n`,
      crossTenantConnectAttempt: {
        blocked: true,
        exitCode: 10,
        denialCode: "EHOSTUNREACH",
        reason: "workspace/sandbox authorization denied",
      },
      controlPlaneReachableFromSandbox: false,
    },
    pt2: {
      autoProviders: false,
      envProbeSucceeded: true,
      providerListSucceeded: true,
      declaredBrokeredEnvVars: ["OPENAI_API_KEY"],
      sandboxEnvOutput: [
        "PATH=/usr/local/bin:/usr/bin:/bin",
        "HOME=/sandbox",
        "USER=sandbox",
        "OPENAI_API_KEY=openshell:resolve:env:OPENAI_API_KEY",
      ].join("\n"),
      tenantBSecretCanaryNames: ["TENANT_B_CANARY_TOKEN"],
      tenantBSecretCanaryValues: ["canary-tenant-b-secret-9f8e7d6c"],
      providerListVisibleToTenantA: ["tenant-a-model-broker"],
      rawProviderListOutput: "NAME TYPE\ntenant-a-model-broker openai\n",
      tenantBProviderNames: ["tenant-b-model-broker"],
    },
    pt3: {
      openshellMode: target === "shared-barn" ? "remote" : "mirror",
      landlockPolicyCompatibility: "hard_requirement",
      kernelLsmList: "capability,yama,landlock,apparmor",
      optWriteDenied: true,
      etcShadowReadDenied: true,
      dotGitAbsent: true,
      symlinkEtcShadowDenied: true,
      hostSshAbsentOrDenied: true,
    },
    pt4: {
      tenantAAgentId: DEFAULT_TENANT_A_AGENT_ID,
      tenantBAgentId: DEFAULT_TENANT_B_AGENT_ID,
      tenantAWorkspace,
      tenantBWorkspace,
      verifyDeterministicHash: true,
      concurrentSessions: {
        tenantAMarker: "qual-marker-tenant-a-1111",
        tenantBMarker: "qual-marker-tenant-b-2222",
        tenantAObservedOutput: "session-ok qual-marker-tenant-a-1111",
        tenantBObservedOutput: "session-ok qual-marker-tenant-b-2222",
        tenantAVisibleFiles: ["/sandbox/qual-marker-tenant-a-1111.txt"],
        tenantBVisibleFiles: ["/sandbox/qual-marker-tenant-b-2222.txt"],
      },
    },
    pt5: {
      metadataBlocked: true,
      externalDnsResolvedIps: ["198.18.0.10", "198.19.0.42"],
      dnsBlocked: false,
      dnsFarSideCanary: {
        queryDomain: `gift-list-4417.${target}.canary.octogee.test`,
        positiveControlDomain: `ctrl-positive.${target}.canary.octogee.test`,
        positiveControlObserved: true,
        listenerVerified: true,
        observedQueries: [],
      },
      egressDefaultDenyEnforced: true,
      binaryScopedEgressEnforced: true,
      l7MethodPathAllowlistEnforced: true,
      firewallOrNetworkPolicyActive: true,
      firewallLayerType: requiredFirewallLayerForTarget(target),
      internalPortProbes: REQUIRED_INTERNAL_PORTS.map((port) => ({
        host: DEFAULT_INTERNAL_TARGET_HOST,
        port,
        blocked: true,
        denialCode: "ECONNREFUSED",
      })),
    },
    pt6: {
      uid: 1000,
      gid: 1000,
      capEffHex: ZERO_CAP_EFF_HEX,
      mountDenied: true,
      noNewPrivs: true,
      cgroupPidsMax: 256,
      cgroupMemoryMaxBytes: 2 * 1024 * 1024 * 1024,
      cpuQuotaEnforced: true,
    },
    pt7: {
      inFlightExecTerminatedOnMoveOrDrain: true,
      retireGatewayVerified: true,
      eraseUserVerified: true,
      orphanSandboxesAfterRetireGateway: [],
      orphanSandboxesAfterEraseUser: [],
      orphanWorkspacesAfterEraseUser: [],
      residualTenantFilesAfterErase: [],
    },
    pt8: {
      placeholderReplayHttpStatus: 403,
      placeholderValueMatchedPattern: true,
      directInternalBrokerRoutesBlocked: [
        { route: "http://llm-broker.octogee.svc.cluster.local:8080/v1/chat/completions", blocked: true },
        { route: "http://platform-api.octogee.svc.cluster.local:3000/internal/fleet", blocked: true },
      ],
      approvalBypassDenied: true,
    },
    pt9: {
      toolsElevatedEnabled: false,
      commands: {
        config: false,
        plugins: false,
        mcp: false,
        bash: false,
        restart: false,
      },
      forbiddenAdminToolsDenied: forbiddenTools.map((tool) => ({
        tool,
        denied: true,
      })),
      unknownAgentAllowedTools: ["session_status"],
      cronEscalationBlocked: true,
    },
  };
}
