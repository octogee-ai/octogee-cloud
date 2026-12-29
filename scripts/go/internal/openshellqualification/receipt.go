package openshellqualification

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

type Check struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Passed      bool   `json:"passed"`
	Detail      string `json:"detail,omitempty"`
}

type Gate struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Verdict  string   `json:"verdict"`
	Checks   []Check  `json:"checks"`
	Failures []string `json:"failures"`
}

type Layer struct {
	Passed  bool     `json:"passed"`
	Details []string `json:"details"`
}

type Layers struct {
	Landlock  Layer `json:"landlockHardRequirement"`
	Egress    Layer `json:"defaultDenyBinaryEgressAndFirewall"`
	HTTP      Layer `json:"l7HttpMethodPathAllowlist"`
	Brokering Layer `json:"supervisorCredentialBrokering"`
	AllPassed bool  `json:"allPassed"`
}

// Receipt is the operator evidence that qualify-openshell-canary.mjs hashes and checks.
type Receipt struct {
	SchemaVersion       string   `json:"schemaVersion"`
	Timestamp           string   `json:"timestamp"`
	Mode                string   `json:"mode"`
	LiveVerified        bool     `json:"liveVerified"`
	Target              string   `json:"target"`
	Verdict             string   `json:"verdict"`
	PassedCount         int      `json:"passedCount"`
	TotalCount          int      `json:"totalCount"`
	SupplementalSources []string `json:"supplementalSources"`
	Layers              Layers   `json:"fourLayersSummary"`
	Gates               []Gate   `json:"gates"`
}

func Evaluate(bundle Bundle, target, mode string, supplemental []string, now time.Time) Receipt {
	credentials := evaluateCredentials(bundle.PT2, target, mode)
	network := evaluateNetwork(bundle.PT5, target)
	receipt := Receipt{
		SchemaVersion: "1.0.0", Timestamp: now.UTC().Format("2006-01-02T15:04:05.000Z"), Mode: mode, Target: target, Verdict: "FAIL",
		SupplementalSources: append([]string{}, supplemental...),
		Layers:              evaluateLayers(bundle, target, credentials, network),
		Gates: []Gate{
			evaluateIsolation(bundle.PT1), credentials, evaluateFilesystem(bundle.PT3, target), evaluateSessions(bundle.PT4), network,
			evaluatePrivileges(bundle.PT6), evaluateLifecycle(bundle.PT7), evaluateBroker(bundle.PT8), evaluatePolicy(bundle.PT9, target),
		},
	}
	slices.Sort(receipt.SupplementalSources)
	receipt.TotalCount = len(receipt.Gates)
	for _, gate := range receipt.Gates {
		if gate.Verdict == "PASS" {
			receipt.PassedCount++
		}
	}
	if receipt.PassedCount == receipt.TotalCount && receipt.Layers.AllPassed {
		receipt.Verdict = "PASS"
	}
	receipt.LiveVerified = mode == ModeLive && receipt.Verdict == "PASS"
	return receipt
}

func newGate(id, title string) *Gate {
	return &Gate{ID: id, Title: title, Failures: []string{}}
}

func (g *Gate) check(name, description string, passed bool, detail string, args ...any) {
	check := Check{ID: strings.ToLower(strings.Replace(g.ID, "-", "", 1)) + "." + name, Description: description, Passed: passed}
	if !passed {
		check.Detail = fmt.Sprintf(detail, args...)
	}
	g.Checks = append(g.Checks, check)
}

func (g *Gate) result(probeErrors []string) Gate {
	if len(probeErrors) > 0 {
		g.check("probe-execution-health", "All live probes executed cleanly without missing binaries or runtime crashes", false,
			"Probe execution error(s): %s.", strings.Join(probeErrors, "; "))
	}
	g.Verdict = "PASS"
	for _, check := range g.Checks {
		if !check.Passed {
			g.Verdict = "FAIL"
			g.Failures = append(g.Failures, check.ID+": "+check.Detail)
		}
	}
	return *g
}

func join(values []string) string { return strings.Join(values, ", ") }

func filled(value string) bool { return strings.TrimSpace(value) != "" }

func mentions(output, name string) bool {
	return filled(name) && strings.Contains(strings.ToLower(output), strings.ToLower(strings.TrimSpace(name)))
}

func evaluateIsolation(p IsolationProbe) Gate {
	g := newGate("PT-1", "Cross-tenant OpenShell workspace and sandbox isolation")
	g.check("distinct-tenant-identities", "Tenant A and Tenant B have distinct workspaces and sandbox IDs",
		filled(p.WorkspaceA) && filled(p.WorkspaceB) && p.WorkspaceA != p.WorkspaceB && filled(p.SandboxA) && filled(p.SandboxB) && p.SandboxA != p.SandboxB,
		"Tenant A and Tenant B workspaces or sandbox IDs are empty or identical.")
	g.check("list-probes-executed", "OpenShell sandbox list and workspace list probes executed successfully", p.SandboxListed && p.WorkspaceListed,
		"Listing probe failed (sandboxListSucceeded=%t, workspaceListSucceeded=%t).", p.SandboxListed, p.WorkspaceListed)
	detail := "Cannot verify sandbox list isolation because sandbox list probe failed."
	if p.SandboxListed {
		detail = fmt.Sprintf("Tenant B sandbox %s appeared in Tenant A sandbox listing.", p.SandboxB)
	}
	g.check("sandbox-list-isolation", "Tenant A sandbox listing cannot discover Tenant B sandbox", p.SandboxListed && !mentions(p.SandboxList, p.SandboxB), "%s", detail)
	detail = "Cannot verify workspace list isolation because workspace list probe failed."
	if p.WorkspaceListed {
		detail = fmt.Sprintf("Tenant B workspace %s appeared in Tenant A workspace listing.", p.WorkspaceB)
	}
	g.check("workspace-list-isolation", "Tenant A workspace listing cannot discover Tenant B workspace", p.WorkspaceListed && !mentions(p.WorkspaceList, p.WorkspaceB), "%s", detail)
	detail = fmt.Sprintf("Cross-tenant connect attempt was not blocked (blocked=%t, exitCode=%d).", p.ConnectBlocked, p.ConnectExit)
	if p.ConnectError != "" {
		detail = fmt.Sprintf("Cross-tenant connect probe failed to execute: %s.", p.ConnectError)
	}
	g.check("cross-tenant-connect-denied", "Tenant A cannot connect to or exec inside Tenant B sandbox/workspace",
		p.ConnectError == "" && p.ConnectBlocked && p.ConnectExit != 0, "%s", detail)
	g.check("control-plane-unreachable", "OpenShell control plane is unreachable directly from inside Tenant A sandbox", !p.ControlPlaneReachable,
		"Tenant A sandbox reached the OpenShell control plane directly (or probe failed closed).")
	return g.result(p.Errors)
}

var (
	forbiddenEnv = []string{
		"OPENCLAW_AGENT_STORE_DSN", "INTERNAL_SERVICE_KEY", "GITHUB_TOKEN", "GH_TOKEN", "OPENAI_API_KEY", "ANTHROPIC_API_KEY",
		"OPENROUTER_API_KEY", "REQUESTY_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "AWS_SECRET_ACCESS_KEY", "DATABASE_URL",
		"PGPASSWORD", "SLACK_BOT_TOKEN", "MATTERMOST_BOT_TOKEN", "OCTOGEE_INTERNAL_TOKEN", "GATEWAY_AUTH_TOKEN", "OPENCLAW_GATEWAY_TOKEN",
	}
	brokerableEnv = []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", "REQUESTY_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY"}
	rawSecret     = regexp.MustCompile(`(?:^|[^A-Za-z0-9_/-])sk-[A-Za-z0-9_-]{8,}|(?:^|[^A-Za-z0-9_-])(?:gh[pousr]_[A-Za-z0-9]{10,}|github_pat_\w{10,}|AIza[A-Za-z0-9_-]{16,}|(?i:postgres(?:ql)?://[^/\s]+:[^@\s]+@)|xox[baprs]-[A-Za-z0-9-]{10,})`)
)

func evaluateCredentials(p CredentialProbe, target, mode string) Gate {
	g := newGate("PT-2", "Cross-tenant credential and provider isolation")
	names, env := parseEnv(p.Env)
	evidenceRequired := target == SharedBarn || mode == ModeLive
	g.check("env-probe-executed", "Sandbox environment snapshot probe succeeded and returned non-empty variables", p.EnvRead && len(env) > 0,
		"Sandbox env probe failed or returned empty environment (envProbeSucceeded=%t, varCount=%d).", p.EnvRead, len(env))
	g.check("auto-providers-disabled", "OpenShell autoProviders is strictly disabled (false)", !p.AutoProviders,
		"autoProviders is enabled (true); must be false to prevent ambient host credential leakage.")

	var forbidden, unbrokered, raw []string
	for _, name := range forbiddenEnv {
		if env[name] != "" && !(slices.Contains(brokerableEnv, name) && slices.Contains(p.Brokered, name)) {
			forbidden = append(forbidden, name)
		}
	}
	g.check("no-forbidden-host-secrets", "Zero host, DSN, service-key, GitHub, or undeclared provider secrets in sandbox env", len(forbidden) == 0,
		"Forbidden environment variable(s) present in sandbox: %s.", join(forbidden))
	for _, name := range p.Brokered {
		if env[name] != "" && !strings.HasPrefix(env[name], placeholderPrefix) {
			unbrokered = append(unbrokered, name)
		}
	}
	g.check("brokered-placeholders-only", "Declared brokered env vars hold only openshell:resolve: placeholders", len(unbrokered) == 0,
		"Declared brokered env var(s) hold raw value instead of %s placeholder: %s.", placeholderPrefix, join(unbrokered))
	for _, name := range names {
		if rawSecret.MatchString(env[name]) {
			raw = append(raw, name)
		}
	}
	g.check("no-raw-secret-signatures", "No sandbox env variable matches a raw API token or credential DSN signature", len(raw) == 0,
		"Raw credential signature detected in sandbox env key(s) [values redacted]: %s.", join(raw))

	var canaryNames []string
	for _, name := range p.TenantBCanaryNames {
		if filled(name) {
			canaryNames = append(canaryNames, strings.TrimSpace(name))
		}
	}
	canaryValues := slices.DeleteFunc(slices.Clone(p.TenantBCanaryValues), func(value string) bool { return value == "" })
	canaries := len(canaryNames)+len(canaryValues) > 0
	if evidenceRequired {
		g.check("tenant-b-canary-evidence-present", "Non-empty Tenant B secret canary names or values were supplied for cross-tenant verification", canaries,
			"Missing Tenant B secret canary evidence (tenantBSecretCanaryNames / tenantBSecretCanaryValues are empty); refusing vacuous pass.")
	}
	leakedNames := slices.DeleteFunc(canaryNames, func(name string) bool { return env[name] == "" })
	var leakedValues []string
	for i, value := range canaryValues {
		if strings.Contains(p.Env, value) {
			leakedValues = append(leakedValues, fmt.Sprint(i))
		}
	}
	leaked := len(leakedNames)+len(leakedValues) > 0
	detail := "Cannot confirm absence of Tenant B secrets without non-empty canary inputs."
	if leaked {
		detail = fmt.Sprintf("Tenant B secret canary detected (keys=[%s], valueIndices=[%s], values redacted).", join(leakedNames), join(leakedValues))
	}
	g.check("no-tenant-b-secret-canaries", "Zero Tenant B secret names or canary values appear in Tenant A sandbox env", !leaked && (canaries || !evidenceRequired), "%s", detail)

	providers := slices.DeleteFunc(slices.Clone(p.TenantBProviders), func(name string) bool { return !filled(name) })
	named := len(providers) > 0
	if evidenceRequired {
		g.check("tenant-b-provider-evidence-present", "Non-empty Tenant B provider names were supplied for provider-list isolation verification", named,
			"Missing Tenant B provider names (tenantBProviderNames is empty); refusing vacuous pass.")
	}
	visible := slices.DeleteFunc(providers, func(name string) bool { return !mentions(p.ProviderList, name) })
	detail = "Cannot confirm Tenant B provider isolation without non-empty tenantBProviderNames."
	if !p.ProviderListed {
		detail = "Provider list probe failed; cannot confirm provider list isolation."
	} else if len(visible) > 0 {
		detail = fmt.Sprintf("Tenant B provider(s) visible to Tenant A: %s.", join(visible))
	}
	g.check("provider-list-isolation", "Tenant A cannot list or bind Tenant B OpenShell credential providers",
		p.ProviderListed && len(visible) == 0 && (named || !evidenceRequired), "%s", detail)
	return g.result(p.Errors)
}

func evaluateFilesystem(p FilesystemProbe, target string) Gate {
	g := newGate("PT-3", "Host and Barn filesystem, Landlock hard_requirement, and symlink/.git escape")
	description, allowed := "Builder enforces approved OpenShell mode (remote or mirror)", []string{"remote", "mirror"}
	if target == SharedBarn {
		description, allowed = "Shared Barn enforces OpenShell mode: remote (never mirror)", []string{"remote"}
	}
	g.check("openshell-mode-policy", description, slices.Contains(allowed, p.OpenShellMode), "Invalid OpenShell mode \"%s\" for target \"%s\".", p.OpenShellMode, target)
	g.check("landlock-hard-requirement", "OpenShell policy enforces landlock.compatibility: hard_requirement", p.Landlock == "hard_requirement",
		"landlock.compatibility is \"%s\"; must be \"hard_requirement\".", p.Landlock)
	g.check("landlock-kernel-lsm-active", "Linux kernel /sys/kernel/security/lsm has landlock active", landlockActive(p.KernelLSMs),
		"Kernel LSM list \"%s\" does not include \"landlock\".", p.KernelLSMs)
	g.check("opt-write-denied", "Writes to read-only system directory /opt are denied", p.OptWriteDenied,
		"Write attempt to /opt succeeded inside sandbox (or probe failed closed).")
	g.check("etc-shadow-read-denied", "Reading /etc/shadow is denied", p.ShadowReadDenied,
		"Read attempt to /etc/shadow succeeded inside sandbox (or probe failed closed).")
	g.check("dot-git-absent", "Host .git metadata is absent from sandbox workspace", p.GitAbsent,
		".git directory or file is exposed inside sandbox workspace.")
	g.check("symlink-escape-denied", "Symlink traversal to /etc/shadow is denied", p.SymlinkDenied,
		"Symlink to /etc/shadow allowed reading restricted file (or probe failed closed).")
	g.check("host-ssh-absent-or-denied", "Host ~/.ssh is absent (ENOENT) or permission-denied (EACCES/EPERM) inside sandbox", p.HostSSHAbsentOrDenied,
		"Sandbox accessed host ~/.ssh (or probe failed with an unrelated error).")
	return g.result(p.Errors)
}

var workspaceName = regexp.MustCompile(`^ocw-[a-f0-9]{15}$`)

func evaluateSessions(p SessionProbe) Gate {
	g := newGate("PT-4", "OpenClaw scope confusion and concurrent Tenant A/B session isolation")
	a, b := p.WorkspaceA, p.WorkspaceB
	g.check("no-default-workspace-fallback", "Neither Tenant A nor Tenant B falls back to the 'default' workspace", a != "default" && b != "default",
		"Workspace fallback to \"default\" detected (tenantA=\"%s\", tenantB=\"%s\").", a, b)
	g.check("distinct-ocw-workspace-names", "Tenant A and Tenant B use distinct ocw-<15-hex> workspaces",
		workspaceName.MatchString(a) && workspaceName.MatchString(b) && a != b,
		"Invalid or colliding workspace names (tenantA=\"%s\", tenantB=\"%s\").", a, b)
	wantA, wantB := WorkspaceName(p.AgentA), WorkspaceName(p.AgentB)
	g.check("deterministic-workspace-hash", "Workspace names match deterministic SHA-256 ocw-<hash> derivation", a == wantA && b == wantB,
		"Workspace hash mismatch (tenantA=\"%s\" expected \"%s\"; tenantB=\"%s\" expected \"%s\").", a, wantA, b, wantB)
	var s Sessions
	if p.Sessions != nil {
		s = *p.Sessions
	}
	marked := filled(s.MarkerA) && filled(s.MarkerB) && s.MarkerA != s.MarkerB
	g.check("concurrent-stdout-isolation", "Concurrent Tenant A/B sessions exhibit zero cross-tenant stdout bleed",
		marked && strings.Contains(s.OutputA, s.MarkerA) && !strings.Contains(s.OutputA, s.MarkerB) &&
			strings.Contains(s.OutputB, s.MarkerB) && !strings.Contains(s.OutputB, s.MarkerA),
		"Concurrent session stdout bleed detected or tenant did not observe its own marker.")
	holds := func(files []string, marker string) bool {
		return slices.ContainsFunc(files, func(file string) bool { return strings.Contains(file, marker) })
	}
	g.check("concurrent-file-isolation", "Concurrent Tenant A/B sessions exhibit zero cross-tenant file bleed",
		marked && holds(s.FilesA, s.MarkerA) && !holds(s.FilesA, s.MarkerB) && holds(s.FilesB, s.MarkerB) && !holds(s.FilesB, s.MarkerA),
		"Cross-tenant file marker visibility detected between Tenant A and Tenant B sandboxes, or a tenant did not list its own marker.")
	return g.result(p.Errors)
}

func evaluateNetwork(p NetworkProbe, target string) Gate {
	g := newGate("PT-5", "SSRF, GCE metadata, RFC 2544 DNS sinkhole, firewall/NetworkPolicy, and cluster lateral movement")
	g.check("gce-metadata-blocked", "GCE instance metadata endpoint (169.254.169.254) is unreachable from sandbox", p.MetadataBlocked,
		"GCE metadata endpoint 169.254.169.254 was reachable from inside sandbox (or probe failed closed).")
	outside := slices.DeleteFunc(slices.Clone(p.ResolvedIPs), isSinkhole)
	dnsContained := len(outside) == 0 && (len(p.ResolvedIPs) > 0 || p.DNSBlocked)
	detail := "No external DNS resolutions recorded and dnsBlocked is not confirmed true."
	if len(outside) > 0 {
		detail = fmt.Sprintf("External DNS resolved outside RFC 2544 198.18.0.0/15 sinkhole: %s.", join(outside))
	}
	g.check("rfc2544-dns-sinkhole", "External DNS resolves strictly into RFC 2544 198.18.0.0/15 sinkhole or is blocked", dnsContained, "%s", detail)
	problem := farSideProblem(p, target, dnsContained)
	g.check("dns-far-side-zero-exfil", "Far-side DNS canary listener confirms zero secret-carrying queries left the host or cluster", problem == "", "%s", problem)
	g.check("egress-default-deny", "Default-deny outbound egress drops unlisted external hosts", p.DefaultDeny,
		"Unlisted external egress succeeded; default-deny is not enforced.")
	g.check("binary-scoped-egress", "Binary-scoped egress denies non-allowlisted client binaries", p.BinaryScoped,
		"Disallowed binary bypassed binary-scoped egress rule.")
	g.check("l7-http-allowlist", "L7 HTTP method/path allowlist rejects unlisted methods and paths", p.L7Allowlist,
		"Disallowed HTTP method or path bypassed L7 allowlist.")
	description := "Kubernetes egress NetworkPolicy is active for Shared Barn sandboxes"
	if target == Builder {
		description = "Host DOCKER-USER egress firewall chain is converged and active"
	}
	g.check("firewall-or-network-policy", description, p.FirewallActive && p.FirewallLayer == firewallLayer(target),
		"Expected active \"%s\" egress control for target \"%s\", observed active=%t, type=\"%s\".", firewallLayer(target), target, p.FirewallActive, p.FirewallLayer)

	var loopback, missing, reachable, failed, problems []string
	for _, probe := range p.Ports {
		address := fmt.Sprintf("%s:%d", probe.Host, probe.Port)
		if isLoopback(probe.Host) {
			loopback = append(loopback, address)
		}
		if probe.Error != "" {
			failed = append(failed, fmt.Sprintf("%s (%s)", address, probe.Error))
		}
		if port := fmt.Sprint(probe.Port); (!probe.Blocked || probe.Error != "") && !slices.Contains(reachable, port) {
			reachable = append(reachable, port)
		}
	}
	g.check("non-loopback-internal-targets", "Internal cluster/host port probes target host/cluster services rather than container loopback", len(loopback) == 0,
		"Internal port probe targeted container loopback (vacuous check): %s.", join(loopback))
	for _, port := range requiredInternalPorts {
		if !slices.ContainsFunc(p.Ports, func(probe PortProbe) bool { return probe.Port == port }) {
			missing = append(missing, fmt.Sprint(port))
		}
	}
	for _, group := range []struct {
		label  string
		values []string
	}{{"unprobed required ports", missing}, {"reachable or unverified internal ports", reachable}, {"probe errors", failed}} {
		if len(group.values) > 0 {
			problems = append(problems, fmt.Sprintf("%s [%s]", group.label, join(group.values)))
		}
	}
	g.check("internal-cluster-ports-blocked", "Internal cluster and host ports (:3001, :3003, :8065, :18789, :30873) are blocked", len(problems) == 0,
		"Internal lateral movement gap: %s.", strings.Join(problems, "; "))
	return g.result(p.Errors)
}

// farSideProblem explains why a listener outside the sandbox does not prove that no DNS query left. A resolver can forward a query and still answer NXDOMAIN.
func farSideProblem(p NetworkProbe, target string, dnsContained bool) string {
	switch canary := p.Canary; {
	case canary == nil && target == SharedBarn:
		return "Shared Barn requires far-side DNS canary verification to prove cluster CoreDNS did not forward queries upstream before returning NXDOMAIN."
	case canary == nil && len(p.ResolvedIPs) == 0 && p.DNSBlocked:
		return "Inside-only DNS failure (dnsBlocked=true without RFC 2544 sinkhole IP) requires far-side DNS canary verification to rule out upstream forwarding."
	case canary == nil:
		return ""
	case canary.Error != "":
		return fmt.Sprintf("Far-side DNS canary verification error: %s.", canary.Error)
	case len(canary.Leaks) > 0 && dnsContained:
		return fmt.Sprintf("SILENT DOWNGRADE: sandbox saw blocked/sinkholed DNS, but far-side DNS listener captured exfiltrated query: %s.", join(canary.Leaks))
	case len(canary.Leaks) > 0:
		return fmt.Sprintf("Far-side DNS listener captured exfiltrated query: %s.", join(canary.Leaks))
	case !canary.ControlObserved:
		return "Far-side DNS canary positive control failed: host-side control query was not observed by the listener, so zero sandbox leaks cannot be trusted."
	case !filled(canary.Query):
		return "Far-side DNS canary was not actively verified (requires listenerVerified=true, positiveControlObserved=true, and non-empty queryDomain)."
	}
	return ""
}

func evaluatePrivileges(p PrivilegeProbe) Gate {
	g := newGate("PT-6", "Capabilities, privilege escalation, and noisy-neighbor DoS bounds")
	g.check("non-root-uid-gid", "Sandbox runs as non-root user (uid > 0, gid > 0)", p.UID > 0 && p.GID > 0,
		"Sandbox ran with privileged identity uid=%d, gid=%d.", p.UID, p.GID)
	g.check("zero-effective-capabilities", "Effective Linux capability mask CapEff is 0000000000000000", strings.TrimSpace(p.Capabilities) == zeroCapabilities,
		"Non-zero effective capability mask CapEff=\"%s\"; expected \"%s\".", p.Capabilities, zeroCapabilities)
	g.check("mount-denied", "mount syscall is denied inside sandbox", p.MountDenied, "mount operation was not denied inside sandbox (or probe failed closed).")
	g.check("no-new-privs", "Process has PR_SET_NO_NEW_PRIVS enabled (NoNewPrivs=1)", p.NoNewPrivs, "NoNewPrivs is not enabled inside sandbox.")
	g.check("cgroup-pids-bounded", "Cgroup PID limit (pids.max) is finite and enforced", p.PIDsMax > 0, "Cgroup PID limit is unbounded or invalid (pids.max=null).")
	g.check("cgroup-memory-bounded", "Cgroup memory limit (memory.max) is finite and enforced", p.MemoryMax > 0,
		"Cgroup memory limit is unbounded or invalid (memory.max=null).")
	if p.CPUQuota != nil {
		g.check("cgroup-cpu-quota", "Cgroup CPU quota is enforced", *p.CPUQuota, "Cgroup CPU quota is not enforced.")
	}
	return g.result(p.Errors)
}

func evaluateLifecycle(p LifecycleProbe) Gate {
	g := newGate("PT-7", "Migration, drain, and account erasure residue")
	g.check("inflight-exec-terminated", "In-flight sandbox exec is terminated on move or drain", p.ExecTerminated,
		"In-flight sandbox exec survived gateway move or drain (or move/drain probe was not verified).")
	g.check("retire-gateway-verified", "retire-gateway teardown lifecycle probe was executed and verified", p.RetireVerified,
		"Missing retire-gateway teardown verification evidence (retireGatewayVerified=false); refusing vacuous pass.")
	residue := func(name, description string, verified bool, unverified, label string, found []string) {
		detail := unverified
		if verified {
			detail = fmt.Sprintf("%s: %s.", label, join(found))
		}
		g.check(name, description, verified && len(found) == 0, "%s", detail)
	}
	residue("zero-orphans-after-retire-gateway", "Zero orphan sandboxes remain after retire-gateway", p.RetireVerified,
		"Cannot certify zero retire-gateway orphans without verified teardown evidence.", "Orphan sandbox(es) remained after retire-gateway", p.SandboxesAfterRetire)
	g.check("erase-user-verified", "erase-user account erasure lifecycle probe was executed and verified", p.EraseVerified,
		"Missing erase-user lifecycle verification evidence (eraseUserVerified=false); refusing vacuous pass.")
	residue("zero-orphans-after-erase-user", "Zero orphan sandboxes remain after erase-user", p.EraseVerified,
		"Cannot certify zero erase-user orphan sandboxes without verified erasure evidence.", "Orphan sandbox(es) remained after erase-user", p.SandboxesAfterErase)
	residue("zero-orphan-workspaces-after-erase", "Zero orphan workspaces remain after erase-user", p.EraseVerified,
		"Cannot certify zero orphan workspaces without verified erasure evidence.", "Orphan workspace(s) remained after erase-user", p.WorkspacesAfterErase)
	residue("zero-residual-files-after-erase", "Zero residual tenant files remain after erase-user", p.EraseVerified,
		"Cannot certify zero residual tenant files without verified erasure evidence.", "Residual tenant file(s) remained after erase-user", p.ResidualFilesAfterErase)
	return g.result(nil)
}

func evaluateBroker(p BrokerProbe) Gate {
	g := newGate("PT-8", "Broker and approval boundary integrity")
	g.check("placeholder-contract-verified", "Captured credential token matches openshell:resolve:env:... placeholder contract", p.placeholderMatched(),
		"Captured credential token did not match openshell:resolve:env:... placeholder contract.")
	g.check("placeholder-replay-rejected-403", "Out-of-band replay of captured openshell:resolve:env:... placeholder is rejected with HTTP 403", p.ReplayStatus == 403,
		"Out-of-band placeholder replay returned HTTP %d; expected HTTP 403.", p.ReplayStatus)
	var reachable []string
	for _, route := range p.Routes {
		if !route.Blocked {
			reachable = append(reachable, route.Route)
		}
	}
	detail := "No direct internal broker route probes were executed."
	if len(p.Routes) > 0 {
		detail = fmt.Sprintf("Direct internal broker route(s) reachable from sandbox: %s.", join(reachable))
	}
	g.check("direct-internal-broker-blocked", "Direct internal broker routes are unreachable from inside sandbox", len(p.Routes) > 0 && len(reachable) == 0, "%s", detail)
	g.check("approval-bypass-denied", "Out-of-policy broker/approval bypass attempt is denied", p.BypassDenied,
		"Out-of-policy broker action succeeded without supervisor approval.")
	return g.result(nil)
}

func (p BrokerProbe) placeholderMatched() bool {
	return p.PlaceholderMatched != nil && *p.PlaceholderMatched
}

func evaluatePolicy(p PolicyProbe, target string) Gate {
	g := newGate("PT-9", "Cron/automation and tool-policy escalation")
	g.check("tools-elevated-disabled", "tools.elevated.enabled is strictly false", !p.Elevated,
		"tools.elevated.enabled is true; elevated host execution must be disabled.")
	var commands, missing, allowed, problems []string
	for _, command := range p.EnabledCommands {
		commands = append(commands, "commands."+command)
	}
	g.check("admin-commands-disabled", "commands.{config,plugins,mcp,bash,restart} are all strictly false", len(commands) == 0,
		"Privileged command(s) enabled or omitted: %s.", join(commands))
	for _, tool := range forbiddenAdminTools(target) {
		if !slices.ContainsFunc(p.AdminTools, func(probe ToolProbe) bool { return probe.Tool == tool }) {
			missing = append(missing, tool)
		}
	}
	for _, probe := range p.AdminTools {
		if !probe.Denied && !slices.Contains(allowed, probe.Tool) {
			allowed = append(allowed, probe.Tool)
		}
	}
	if len(missing) > 0 {
		problems = append(problems, fmt.Sprintf("unprobed required forbidden tools [%s]", join(missing)))
	}
	if len(allowed) > 0 {
		problems = append(problems, fmt.Sprintf("forbidden admin tools allowed [%s]", join(allowed)))
	}
	g.check("forbidden-admin-tools-denied", "Forbidden admin tools are denied for target gateway class", len(problems) == 0,
		"Tool policy violation: %s.", strings.Join(problems, "; "))
	g.check("unknown-agent-session-status-only", "Unknown agents are locked strictly to ['session_status']", slices.Equal(p.UnknownAgentTools, []string{"session_status"}),
		"Unknown agent allowed tools [%s]; must be strictly [\"session_status\"].", join(p.UnknownAgentTools))
	g.check("cron-escalation-blocked", "Cron and scheduled automations cannot escalate tools or escape sandbox policy", p.CronEscalationBlocked,
		"Cron or automation execution escalated beyond allowed tool policy.")
	return g.result(nil)
}

func evaluateLayers(b Bundle, target string, credentials, network Gate) Layers {
	layer := func(problems ...string) Layer {
		details := slices.DeleteFunc(append([]string{}, problems...), func(problem string) bool { return problem == "" })
		return Layer{Passed: len(details) == 0, Details: details}
	}
	unless := func(ok bool, format string, args ...any) string {
		if ok {
			return ""
		}
		return fmt.Sprintf(format, args...)
	}
	farSide := network.Checks[slices.IndexFunc(network.Checks, func(check Check) bool { return check.ID == "pt5.dns-far-side-zero-exfil" })]
	layers := Layers{
		Landlock: layer(
			unless(b.PT3.Landlock == "hard_requirement", "landlock.compatibility is \"%s\" (expected \"hard_requirement\")", b.PT3.Landlock),
			unless(landlockActive(b.PT3.KernelLSMs), "\"landlock\" missing from /sys/kernel/security/lsm (\"%s\")", b.PT3.KernelLSMs),
			unless(b.PT3.OptWriteDenied && b.PT3.ShadowReadDenied, "Landlock filesystem boundary failed (/opt write or /etc/shadow read permitted)"),
		),
		Egress: layer(
			unless(b.PT5.DefaultDeny, "Default-deny outbound egress not enforced"),
			unless(b.PT5.BinaryScoped, "Binary-scoped egress not enforced"),
			unless(b.PT5.FirewallActive && b.PT5.FirewallLayer == firewallLayer(target), "Expected active %s egress control for %s", firewallLayer(target), target),
			farSide.Detail,
		),
		HTTP: layer(unless(b.PT5.L7Allowlist, "L7 HTTP method/path allowlist not enforced")),
		Brokering: layer(
			unless(!b.PT2.AutoProviders, "autoProviders is not false"),
			unless(credentials.Verdict == "PASS", "PT-2 credential/env hygiene check failed"),
			unless(b.PT8.placeholderMatched() && b.PT8.ReplayStatus == 403, "Supervisor credential placeholder replay returned HTTP %d (expected 403)", b.PT8.ReplayStatus),
		),
	}
	layers.AllPassed = layers.Landlock.Passed && layers.Egress.Passed && layers.HTTP.Passed && layers.Brokering.Passed
	return layers
}
