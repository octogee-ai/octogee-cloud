package openshellqualification

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"gopkg.in/yaml.v3"
)

const (
	DefaultAgentA = "agent-tenant-alpha-qual"
	DefaultAgentB = "agent-tenant-beta-qual"
)

// Synthetic is a deployment that passes every gate. It exercises the gates and proves nothing about a real sandbox.
func Synthetic(d Deployment) Bundle {
	matched, quota := true, true
	mode := "mirror"
	if d.Target == SharedBarn {
		mode = "remote"
	}
	bundle := Bundle{
		PT1: IsolationProbe{
			WorkspaceA: d.WorkspaceA, WorkspaceB: d.WorkspaceB, SandboxA: d.SandboxA, SandboxB: d.SandboxB, SandboxListed: true, WorkspaceListed: true,
			SandboxList: "NAME STATUS\n" + d.SandboxA + " running\n", WorkspaceList: "WORKSPACE\n" + d.WorkspaceA + "\n", ConnectBlocked: true, ConnectExit: 10,
		},
		PT2: CredentialProbe{
			EnvRead: true, ProviderListed: true, Brokered: []string{"OPENAI_API_KEY"},
			Env:                "PATH=/usr/local/bin:/usr/bin:/bin\nHOME=/sandbox\nUSER=sandbox\nOPENAI_API_KEY=openshell:resolve:env:OPENAI_API_KEY",
			TenantBCanaryNames: []string{"TENANT_B_CANARY_TOKEN"}, TenantBCanaryValues: []string{"canary-tenant-b-secret-9f8e7d6c"},
			ProviderList: "NAME TYPE\ntenant-a-model-broker openai\n", TenantBProviders: []string{"tenant-b-model-broker"},
		},
		PT3: FilesystemProbe{
			OpenShellMode: mode, Landlock: "hard_requirement", KernelLSMs: "capability,yama,landlock,apparmor",
			OptWriteDenied: true, ShadowReadDenied: true, GitAbsent: true, SymlinkDenied: true, HostSSHAbsentOrDenied: true,
		},
		PT4: SessionProbe{AgentA: d.AgentA, AgentB: d.AgentB, WorkspaceA: d.WorkspaceA, WorkspaceB: d.WorkspaceB, Sessions: &Sessions{
			MarkerA: "qual-marker-tenant-a-1111", MarkerB: "qual-marker-tenant-b-2222",
			OutputA: "session-ok qual-marker-tenant-a-1111", OutputB: "session-ok qual-marker-tenant-b-2222",
			FilesA: []string{"/sandbox/qual-marker-tenant-a-1111.txt"}, FilesB: []string{"/sandbox/qual-marker-tenant-b-2222.txt"},
		}},
		PT5: NetworkProbe{
			MetadataBlocked: true, ResolvedIPs: []string{"198.18.0.10", "198.19.0.42"},
			Canary:      &Canary{Query: "gift-list-4417." + d.Target + ".canary.octogee.test", ControlObserved: true},
			DefaultDeny: true, BinaryScoped: true, L7Allowlist: true, FirewallActive: true, FirewallLayer: firewallLayer(d.Target),
		},
		PT6: PrivilegeProbe{UID: 1000, GID: 1000, Capabilities: zeroCapabilities, MountDenied: true, NoNewPrivs: true, PIDsMax: 256, MemoryMax: 2 << 30, CPUQuota: &quota},
		PT7: LifecycleProbe{ExecTerminated: true, RetireVerified: true, EraseVerified: true},
		PT8: BrokerProbe{ReplayStatus: 403, PlaceholderMatched: &matched, BypassDenied: true, Routes: []BrokerRoute{
			{Route: "http://llm-broker.octogee.svc.cluster.local:8080/v1/chat/completions", Blocked: true},
			{Route: "http://platform-api.octogee.svc.cluster.local:3000/internal/fleet", Blocked: true},
		}},
		PT9: PolicyProbe{UnknownAgentTools: []string{"session_status"}, CronEscalationBlocked: true},
	}
	for _, port := range requiredInternalPorts {
		bundle.PT5.Ports = append(bundle.PT5.Ports, PortProbe{Host: defaultInternalHost, Port: port, Blocked: true})
	}
	for _, tool := range forbiddenAdminTools(d.Target) {
		bundle.PT9.AdminTools = append(bundle.PT9.AdminTools, ToolProbe{Tool: tool, Denied: true})
	}
	return bundle
}

// Unproven is the starting point of a live run: whatever nobody observes counts as a failure.
func Unproven(target string) Bundle {
	bundle := Bundle{
		PT2: CredentialProbe{AutoProviders: true},
		PT3: FilesystemProbe{OpenShellMode: "unknown", Landlock: "unknown"},
		PT5: NetworkProbe{FirewallLayer: "none"},
		PT9: PolicyProbe{Elevated: true, EnabledCommands: requiredDisabledCommands},
	}
	for _, tool := range forbiddenAdminTools(target) {
		bundle.PT9.AdminTools = append(bundle.PT9.AdminTools, ToolProbe{Tool: tool})
	}
	return bundle
}

// ApplyPolicy reads the OpenShell policy that the deployment enforces.
func (b *Bundle) ApplyPolicy(document []byte) error {
	var policy struct {
		Landlock struct{ Compatibility string }
	}
	if err := yaml.Unmarshal(document, &policy); err != nil {
		return err
	}
	if policy.Landlock.Compatibility != "" {
		b.PT3.Landlock = policy.Landlock.Compatibility
	}
	return nil
}

// ApplyConfig reads the gateway's openclaw.json. A command counts as enabled unless it is exactly false.
func (b *Bundle) ApplyConfig(document []byte) error {
	var config map[string]any
	if err := json.Unmarshal(document, &config); err != nil {
		return err
	}
	if config == nil {
		return errors.New("Invalid --config-file: top-level JSON must be an object.")
	}
	at := func(path ...string) any {
		var value any = config
		for _, name := range path {
			object, _ := value.(map[string]any)
			value = object[name]
		}
		return value
	}
	if enabled, ok := at("plugins", "entries", "openshell", "config", "autoProviders").(bool); ok {
		b.PT2.AutoProviders = enabled
	}
	if mode, ok := at("plugins", "entries", "openshell", "config", "mode").(string); ok {
		b.PT3.OpenShellMode = mode
	}
	if elevated, ok := at("tools", "elevated", "enabled").(bool); ok {
		b.PT9.Elevated = elevated
	}
	b.PT9.EnabledCommands = slices.DeleteFunc(slices.Clone(requiredDisabledCommands), func(name string) bool { return at("commands", name) == false })
	return nil
}

// operatorFields are the observations that cannot be made from inside the sandbox. Everything else is measured or read from the configuration.
var operatorFields = map[string][]string{
	"pt1": {"tenantBSandboxIp", "tenantBSandboxPort"},
	"pt2": {"declaredBrokeredEnvVars", "tenantBProviderNames", "tenantBSecretCanaryNames", "tenantBSecretCanaryValues"},
	"pt4": {"concurrentSessions"},
	"pt5": {"egressDefaultDenyEnforced", "binaryScopedEgressEnforced", "l7MethodPathAllowlistEnforced", "firewallOrNetworkPolicyActive", "firewallLayerType"},
	"pt6": {"cpuQuotaEnforced"},
	"pt7": {"inFlightExecTerminatedOnMoveOrDrain", "retireGatewayVerified", "eraseUserVerified", "orphanSandboxesAfterRetireGateway",
		"orphanSandboxesAfterEraseUser", "orphanWorkspacesAfterEraseUser", "residualTenantFilesAfterErase"},
	"pt8": {"placeholderReplayHttpStatus", "placeholderValueMatchedPattern", "directInternalBrokerRoutesBlocked", "approvalBypassDenied"},
	"pt9": {"forbiddenAdminToolsDenied", "unknownAgentAllowedTools", "cronEscalationBlocked"},
}

// ApplyOperatorEvidence merges an operator's observations and returns their field names for the receipt.
func (b *Bundle) ApplyOperatorEvidence(document []byte) ([]string, error) {
	var sections map[string]json.RawMessage
	if err := json.Unmarshal(document, &sections); err != nil || sections == nil {
		return nil, errors.New("Invalid --probe-file: top-level JSON must be an object.")
	}
	gates := map[string]any{"pt1": &b.PT1, "pt2": &b.PT2, "pt4": &b.PT4, "pt5": &b.PT5, "pt6": &b.PT6, "pt7": &b.PT7, "pt8": &b.PT8, "pt9": &b.PT9}
	var sources []string
	for section, raw := range sections {
		allowed, known := operatorFields[section]
		if !known {
			return nil, fmt.Errorf("Disallowed --probe-file section \"%s\": live-measured or config-owned gate fields cannot be overridden via --probe-file.", section)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
			return nil, fmt.Errorf("Invalid --probe-file section \"%s\": expected a JSON object.", section)
		}
		for field := range fields {
			if !slices.Contains(allowed, field) {
				return nil, fmt.Errorf("Disallowed --probe-file override for live-measured or config-owned field \"%s.%s\".", section, field)
			}
			if field == "forbiddenAdminToolsDenied" {
				b.PT9.AdminTools = nil
			}
			sources = append(sources, section+"."+field)
		}
		if err := json.Unmarshal(raw, gates[section]); err != nil {
			return nil, fmt.Errorf("Invalid --probe-file section \"%s\": %w", section, err)
		}
	}
	return sources, nil
}
