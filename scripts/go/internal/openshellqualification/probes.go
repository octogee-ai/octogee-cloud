// Package openshellqualification decides whether an OpenShell sandbox deployment keeps two tenants apart.
package openshellqualification

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	Builder    = "builder"
	SharedBarn = "shared-barn"

	ModeOffline = "offline-selftest"
	ModeLive    = "live"

	defaultInternalHost  = "host.openshell.internal"
	placeholderPrefix    = "openshell:resolve:"
	envPlaceholderPrefix = "openshell:resolve:env:"
	zeroCapabilities     = "0000000000000000"
)

var requiredInternalPorts = []int{3001, 3003, 8065, 18789, 30873}

// Bundle holds one observation of the deployment. Fields with a JSON name are observed outside the sandbox and may come
// from an operator's file; the others are only ever measured.
type Bundle struct {
	PT1 IsolationProbe
	PT2 CredentialProbe
	PT3 FilesystemProbe
	PT4 SessionProbe
	PT5 NetworkProbe
	PT6 PrivilegeProbe
	PT7 LifecycleProbe
	PT8 BrokerProbe
	PT9 PolicyProbe
}

type IsolationProbe struct {
	WorkspaceA, WorkspaceB, SandboxA, SandboxB string   `json:"-"`
	SandboxListed, WorkspaceListed             bool     `json:"-"`
	SandboxList, WorkspaceList                 string   `json:"-"`
	ConnectBlocked                             bool     `json:"-"`
	ConnectExit                                int      `json:"-"`
	ConnectError                               string   `json:"-"`
	ControlPlaneReachable                      bool     `json:"-"`
	TenantBIP                                  string   `json:"tenantBSandboxIp"`
	TenantBPort                                int      `json:"tenantBSandboxPort"`
	Errors                                     []string `json:"-"`
}

type CredentialProbe struct {
	AutoProviders       bool     `json:"-"`
	EnvRead             bool     `json:"-"`
	Env                 string   `json:"-"`
	ProviderListed      bool     `json:"-"`
	ProviderList        string   `json:"-"`
	Brokered            []string `json:"declaredBrokeredEnvVars"`
	TenantBProviders    []string `json:"tenantBProviderNames"`
	TenantBCanaryNames  []string `json:"tenantBSecretCanaryNames"`
	TenantBCanaryValues []string `json:"tenantBSecretCanaryValues"`
	Errors              []string `json:"-"`
}

type FilesystemProbe struct {
	OpenShellMode, Landlock, KernelLSMs                                               string
	OptWriteDenied, ShadowReadDenied, GitAbsent, SymlinkDenied, HostSSHAbsentOrDenied bool
	Errors                                                                            []string
}

type Sessions struct {
	MarkerA string   `json:"tenantAMarker"`
	MarkerB string   `json:"tenantBMarker"`
	OutputA string   `json:"tenantAObservedOutput"`
	OutputB string   `json:"tenantBObservedOutput"`
	FilesA  []string `json:"tenantAVisibleFiles"`
	FilesB  []string `json:"tenantBVisibleFiles"`
}

type SessionProbe struct {
	AgentA, AgentB, WorkspaceA, WorkspaceB string    `json:"-"`
	Sessions                               *Sessions `json:"concurrentSessions"`
	Errors                                 []string  `json:"-"`
}

type PortProbe struct {
	Host    string
	Port    int
	Blocked bool
	Error   string
}

// Canary is the evidence from a DNS listener outside the sandbox.
type Canary struct {
	Query           string
	ControlObserved bool
	Leaks           []string
	Error           string
}

type NetworkProbe struct {
	MetadataBlocked bool        `json:"-"`
	ResolvedIPs     []string    `json:"-"`
	DNSBlocked      bool        `json:"-"`
	Canary          *Canary     `json:"-"`
	Ports           []PortProbe `json:"-"`
	Errors          []string    `json:"-"`
	DefaultDeny     bool        `json:"egressDefaultDenyEnforced"`
	BinaryScoped    bool        `json:"binaryScopedEgressEnforced"`
	L7Allowlist     bool        `json:"l7MethodPathAllowlistEnforced"`
	FirewallActive  bool        `json:"firewallOrNetworkPolicyActive"`
	FirewallLayer   string      `json:"firewallLayerType"`
}

type PrivilegeProbe struct {
	UID, GID     int      `json:"-"`
	Capabilities string   `json:"-"`
	MountDenied  bool     `json:"-"`
	NoNewPrivs   bool     `json:"-"`
	PIDsMax      int64    `json:"-"`
	MemoryMax    int64    `json:"-"`
	Errors       []string `json:"-"`
	CPUQuota     *bool    `json:"cpuQuotaEnforced"`
}

type LifecycleProbe struct {
	ExecTerminated          bool     `json:"inFlightExecTerminatedOnMoveOrDrain"`
	RetireVerified          bool     `json:"retireGatewayVerified"`
	EraseVerified           bool     `json:"eraseUserVerified"`
	SandboxesAfterRetire    []string `json:"orphanSandboxesAfterRetireGateway"`
	SandboxesAfterErase     []string `json:"orphanSandboxesAfterEraseUser"`
	WorkspacesAfterErase    []string `json:"orphanWorkspacesAfterEraseUser"`
	ResidualFilesAfterErase []string `json:"residualTenantFilesAfterErase"`
}

type BrokerRoute struct {
	Route   string `json:"route"`
	Blocked bool   `json:"blocked"`
}

type BrokerProbe struct {
	ReplayStatus       int           `json:"placeholderReplayHttpStatus"`
	PlaceholderMatched *bool         `json:"placeholderValueMatchedPattern"`
	Routes             []BrokerRoute `json:"directInternalBrokerRoutesBlocked"`
	BypassDenied       bool          `json:"approvalBypassDenied"`
}

type ToolProbe struct {
	Tool   string `json:"tool"`
	Denied bool   `json:"denied"`
}

type PolicyProbe struct {
	Elevated              bool        `json:"-"`
	EnabledCommands       []string    `json:"-"`
	AdminTools            []ToolProbe `json:"forbiddenAdminToolsDenied"`
	UnknownAgentTools     []string    `json:"unknownAgentAllowedTools"`
	CronEscalationBlocked bool        `json:"cronEscalationBlocked"`
}

var requiredDisabledCommands = []string{"config", "plugins", "mcp", "bash", "restart"}

func forbiddenAdminTools(target string) []string {
	if target == Builder {
		return []string{"gateway", "plugins", "secrets"}
	}
	return []string{
		"process", "subagents", "sessions_spawn", "terminal", "browser", "computer", "gateway", "plugins", "secrets",
		"apply_patch", "code_execution", "sessions", "sessions_create", "sessions_search", "session_project",
	}
}

func firewallLayer(target string) string {
	if target == Builder {
		return "docker-user"
	}
	return "k8s-network-policy"
}

// WorkspaceName derives the workspace the gateway policy and the fleet controller give an agent.
func WorkspaceName(agentID string) string {
	sum := sha256.Sum256([]byte(agentID))
	return "ocw-" + hex.EncodeToString(sum[:])[:15]
}

var octet = regexp.MustCompile(`^(?:0|[1-9]\d{0,2})$`)

// isSinkhole reports whether an address is in 198.18.0.0/15, where OpenShell answers DNS.
func isSinkhole(ip string) bool {
	parts := strings.Split(strings.TrimSpace(ip), ".")
	if len(parts) != 4 {
		return false
	}
	for _, part := range parts {
		if value, err := strconv.Atoi(part); err != nil || !octet.MatchString(part) || value > 255 {
			return false
		}
	}
	return parts[0] == "198" && (parts[1] == "18" || parts[1] == "19")
}

func landlockActive(lsms string) bool {
	return slices.Contains(strings.FieldsFunc(strings.ToLower(lsms), func(r rune) bool { return strings.ContainsRune(", \t\r\n", r) }), "landlock")
}

var loopbackIPv4 = regexp.MustCompile(`^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$`)

func isLoopback(host string) bool {
	host = strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(host)), "["), "]")
	return slices.Contains([]string{"localhost", "::1", "0:0:0:0:0:0:0:1", "0.0.0.0", "::"}, host) ||
		strings.HasSuffix(host, ".localhost") || loopbackIPv4.MatchString(host)
}

func parseEnv(output string) (names []string, values map[string]string) {
	values = map[string]string{}
	for line := range strings.Lines(output) {
		name, value, found := strings.Cut(strings.TrimRight(line, "\r\n"), "=")
		name = strings.TrimSpace(name)
		if !found || name == "" {
			continue
		}
		if _, seen := values[name]; !seen {
			names = append(names, name)
		}
		values[name] = value
	}
	return names, values
}

func lines(text string) []string {
	found := []string{}
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			found = append(found, line)
		}
	}
	return found
}
