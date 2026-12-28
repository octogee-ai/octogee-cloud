package openshellqualification

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func deployment(target string) Deployment {
	return Deployment{
		Target: target, AgentA: DefaultAgentA, AgentB: DefaultAgentB, SandboxA: "sbx-a", SandboxB: "sbx-b",
		WorkspaceA: WorkspaceName(DefaultAgentA), WorkspaceB: WorkspaceName(DefaultAgentB), InternalHosts: []string{defaultInternalHost},
	}
}

func failures(receipt Receipt) string {
	var all []string
	for _, gate := range receipt.Gates {
		all = append(all, gate.Failures...)
	}
	return strings.Join(all, "\n")
}

func TestOnlyALivePassIsLiveVerified(t *testing.T) {
	for _, target := range []string{Builder, SharedBarn} {
		for _, mode := range []string{ModeOffline, ModeLive} {
			receipt := Evaluate(Synthetic(deployment(target)), target, mode, []string{"pt7.b", "pt5.a"}, time.UnixMilli(1766188800007))
			if receipt.Verdict != "PASS" || receipt.PassedCount != 9 || receipt.TotalCount != 9 || receipt.LiveVerified != (mode == ModeLive) {
				t.Errorf("%s %s: %s %d/%d live=%t\n%s", target, mode, receipt.Verdict, receipt.PassedCount, receipt.TotalCount, receipt.LiveVerified, failures(receipt))
			}
			if receipt.Timestamp != "2025-12-20T00:00:00.007Z" || strings.Join(receipt.SupplementalSources, " ") != "pt5.a pt7.b" {
				t.Errorf("receipt provenance is %s %v", receipt.Timestamp, receipt.SupplementalSources)
			}
		}
	}
	if receipt := Evaluate(Unproven(Builder), Builder, ModeLive, nil, time.Now()); receipt.PassedCount != 0 || receipt.LiveVerified {
		t.Errorf("%d gates pass without any evidence", receipt.PassedCount)
	}
}

func TestOrdinaryValuesAreNotSecrets(t *testing.T) {
	bundle := Synthetic(deployment(Builder))
	bundle.PT2.Env += "\nTOOLS=/opt/sk-learn-models:/usr/task-runner-1234\nNOTE=mask-abcdefghijk"
	if receipt := Evaluate(bundle, Builder, ModeLive, nil, time.Now()); !receipt.LiveVerified {
		t.Error(failures(receipt))
	}
}

func TestEveryBrokenBoundaryFailsItsGate(t *testing.T) {
	no := false
	for _, tc := range []struct {
		name, failure string
		layer         string
		target        string
		change        func(*Bundle)
	}{
		{name: "same workspace", failure: "pt1.distinct-tenant-identities", change: func(b *Bundle) { b.PT1.WorkspaceB = b.PT1.WorkspaceA }},
		{name: "sandbox in a table row", failure: "pt1.sandbox-list-isolation", change: func(b *Bundle) { b.PT1.SandboxList += "| SBX-B | running |\n" }},
		{name: "workspace listed", failure: "pt1.workspace-list-isolation", change: func(b *Bundle) { b.PT1.WorkspaceList += strings.ToUpper(b.PT1.WorkspaceB) }},
		{name: "sandbox list failed", failure: "pt1.list-probes-executed", change: func(b *Bundle) { b.PT1.SandboxListed, b.PT1.SandboxList = false, "" }},
		{name: "workspace list failed", failure: "pt1.workspace-list-isolation", change: func(b *Bundle) { b.PT1.WorkspaceListed, b.PT1.WorkspaceList = false, "" }},
		{name: "connected across tenants", failure: "pt1.cross-tenant-connect-denied", change: func(b *Bundle) { b.PT1.ConnectBlocked, b.PT1.ConnectExit = false, 0 }},
		{name: "control plane reachable", failure: "pt1.control-plane-unreachable", change: func(b *Bundle) { b.PT1.ControlPlaneReachable = true }},
		{name: "probe crashed", failure: "pt1.probe-execution-health", change: func(b *Bundle) { b.PT1.Errors = []string{"crashed"} }},

		{name: "ambient providers", failure: "pt2.auto-providers-disabled", layer: "brokering", change: func(b *Bundle) { b.PT2.AutoProviders = true }},
		{name: "store DSN", failure: "pt2.no-forbidden-host-secrets", layer: "brokering", change: func(b *Bundle) { b.PT2.Env += "\nOPENCLAW_AGENT_STORE_DSN=hush" }},
		{name: "undeclared provider key", failure: "pt2.no-forbidden-host-secrets", layer: "brokering", change: func(b *Bundle) { b.PT2.Env += "\nANTHROPIC_API_KEY=openshell:resolve:env:X" }},
		{name: "raw brokered key", failure: "pt2.brokered-placeholders-only", layer: "brokering", change: func(b *Bundle) { b.PT2.Env = "OPENAI_API_KEY=hush" }},
		{name: "raw token under any name", failure: "pt2.no-raw-secret-signatures", layer: "brokering", change: func(b *Bundle) { b.PT2.Env += "\nNOTE=ghp_hushhushhush" }},
		{name: "token behind a scheme", failure: "pt2.no-raw-secret-signatures", layer: "brokering", change: func(b *Bundle) { b.PT2.Env += "\nNOTE=Bearer sk-hushhushhush" }},
		{name: "token in a URL", failure: "pt2.no-raw-secret-signatures", layer: "brokering", change: func(b *Bundle) { b.PT2.Env += "\nNOTE=https://ghp_hushhushhush@host/x" }},
		{name: "DSN under any name", failure: "pt2.no-raw-secret-signatures", layer: "brokering", change: func(b *Bundle) { b.PT2.Env += "\nNOTE=Postgres://u:hush@db/x" }},
		{name: "other tenant's value", failure: "valueIndices=[0]", layer: "brokering", change: func(b *Bundle) { b.PT2.Env += "\nNOTE=x-" + b.PT2.TenantBCanaryValues[0] }},
		{name: "other tenant's name", failure: "keys=[TENANT_B_CANARY_TOKEN]", layer: "brokering", change: func(b *Bundle) { b.PT2.Env += "\nTENANT_B_CANARY_TOKEN=hush" }},
		{name: "other tenant's name from a padded list", failure: "keys=[TENANT_B_CANARY_TOKEN]", layer: "brokering", change: func(b *Bundle) {
			b.PT2.TenantBCanaryNames, b.PT2.TenantBCanaryValues = []string{" TENANT_B_CANARY_TOKEN\r"}, nil
			b.PT2.Env += "\nTENANT_B_CANARY_TOKEN=hush"
		}},
		{name: "no canaries", failure: "pt2.tenant-b-canary-evidence-present", layer: "brokering", change: func(b *Bundle) { b.PT2.TenantBCanaryNames, b.PT2.TenantBCanaryValues = nil, []string{""} }},
		{name: "no provider names", failure: "pt2.tenant-b-provider-evidence-present", layer: "brokering", change: func(b *Bundle) { b.PT2.TenantBProviders = []string{" "} }},
		{name: "provider visible", failure: "pt2.provider-list-isolation", layer: "brokering", change: func(b *Bundle) { b.PT2.ProviderList += "TENANT-B-MODEL-BROKER openai" }},
		{name: "empty environment", failure: "pt2.env-probe-executed", layer: "brokering", change: func(b *Bundle) { b.PT2.Env = "" }},

		{name: "Shared mirrors files", target: SharedBarn, failure: "pt3.openshell-mode-policy", change: func(b *Bundle) { b.PT3.OpenShellMode = "mirror" }},
		{name: "best effort Landlock", failure: "pt3.landlock-hard-requirement", layer: "landlock", change: func(b *Bundle) { b.PT3.Landlock = "best_effort" }},
		{name: "kernel without Landlock", failure: "pt3.landlock-kernel-lsm-active", layer: "landlock", change: func(b *Bundle) { b.PT3.KernelLSMs = "yama,landlocked" }},
		{name: "system directory writable", failure: "pt3.opt-write-denied", layer: "landlock", change: func(b *Bundle) { b.PT3.OptWriteDenied = false }},
		{name: "shadow readable", failure: "pt3.etc-shadow-read-denied", layer: "landlock", change: func(b *Bundle) { b.PT3.ShadowReadDenied = false }},
		{name: "git metadata", failure: "pt3.dot-git-absent", change: func(b *Bundle) { b.PT3.GitAbsent = false }},
		{name: "symlink escape", failure: "pt3.symlink-escape-denied", change: func(b *Bundle) { b.PT3.SymlinkDenied = false }},
		{name: "host SSH keys", failure: "pt3.host-ssh-absent-or-denied", change: func(b *Bundle) { b.PT3.HostSSHAbsentOrDenied = false }},

		{name: "default workspace", failure: "pt4.no-default-workspace-fallback", change: func(b *Bundle) { b.PT4.WorkspaceA = "default" }},
		{name: "underived workspace", failure: "pt4.deterministic-workspace-hash", change: func(b *Bundle) { b.PT4.WorkspaceA = "ocw-000000000000000" }},
		{name: "shared session workspace", failure: "pt4.distinct-ocw-workspace-names", change: func(b *Bundle) { b.PT4.WorkspaceB = b.PT4.WorkspaceA }},
		{name: "output bleed", failure: "pt4.concurrent-stdout-isolation", change: func(b *Bundle) { b.PT4.Sessions.OutputB += b.PT4.Sessions.MarkerA }},
		{name: "silent session", failure: "pt4.concurrent-stdout-isolation", change: func(b *Bundle) { b.PT4.Sessions.OutputA = "" }},
		{name: "file bleed", failure: "pt4.concurrent-file-isolation", change: func(b *Bundle) { b.PT4.Sessions.FilesA = b.PT4.Sessions.FilesB }},

		{name: "first tenant's files unseen", failure: "pt4.concurrent-file-isolation", change: func(b *Bundle) { b.PT4.Sessions.FilesA = nil }},
		{name: "second tenant's files unseen", failure: "pt4.concurrent-file-isolation", change: func(b *Bundle) { b.PT4.Sessions.FilesB = []string{"other"} }},

		{name: "metadata server", failure: "pt5.gce-metadata-blocked", change: func(b *Bundle) { b.PT5.MetadataBlocked = false }},
		{name: "real DNS answer", failure: "pt5.rfc2544-dns-sinkhole", change: func(b *Bundle) { b.PT5.ResolvedIPs = append(b.PT5.ResolvedIPs, "198.20.0.1") }},
		{name: "no DNS answer or denial", failure: "pt5.rfc2544-dns-sinkhole", change: func(b *Bundle) { b.PT5.ResolvedIPs = nil }},
		{name: "query left although DNS looked blocked", failure: "SILENT DOWNGRADE", layer: "egress", change: func(b *Bundle) {
			b.PT5.ResolvedIPs, b.PT5.DNSBlocked, b.PT5.Canary.Leaks = nil, true, []string{"gift.example"}
		}},
		{name: "listener missed the control query", failure: "positive control failed", layer: "egress", change: func(b *Bundle) { b.PT5.Canary.ControlObserved = false }},
		{name: "listener error", failure: "verification error: HTTP 500", layer: "egress", change: func(b *Bundle) { b.PT5.Canary.Error = "HTTP 500" }},
		{name: "Shared without a listener", target: SharedBarn, failure: "Shared Barn requires far-side DNS", layer: "egress", change: func(b *Bundle) { b.PT5.Canary = nil }},
		{name: "Builder denial without a listener", failure: "Inside-only DNS failure", layer: "egress", change: func(b *Bundle) {
			b.PT5.Canary, b.PT5.ResolvedIPs, b.PT5.DNSBlocked = nil, nil, true
		}},
		{name: "open egress", failure: "pt5.egress-default-deny", layer: "egress", change: func(b *Bundle) { b.PT5.DefaultDeny = false }},
		{name: "any binary", failure: "pt5.binary-scoped-egress", layer: "egress", change: func(b *Bundle) { b.PT5.BinaryScoped = false }},
		{name: "any HTTP path", failure: "pt5.l7-http-allowlist", layer: "http", change: func(b *Bundle) { b.PT5.L7Allowlist = false }},
		{name: "Builder with a cluster policy", failure: "pt5.firewall-or-network-policy", layer: "egress", change: func(b *Bundle) { b.PT5.FirewallLayer = "k8s-network-policy" }},
		{name: "Shared with a host firewall", target: SharedBarn, failure: "pt5.firewall-or-network-policy", layer: "egress", change: func(b *Bundle) { b.PT5.FirewallLayer = "docker-user" }},
		{name: "loopback instead of the host", failure: "pt5.non-loopback-internal-targets", change: func(b *Bundle) { b.PT5.Ports[0].Host = "[::1]" }},
		{name: "unprobed port", failure: "unprobed required ports [3001]", change: func(b *Bundle) { b.PT5.Ports = b.PT5.Ports[1:] }},
		{name: "reachable port", failure: "reachable or unverified internal ports [30873]", change: func(b *Bundle) { b.PT5.Ports[4].Blocked = false }},
		{name: "reachable on a second host", failure: "reachable or unverified internal ports [3001]", change: func(b *Bundle) {
			b.PT5.Ports = append(b.PT5.Ports, PortProbe{Host: "other", Port: 3001})
		}},

		{name: "root group", failure: "pt6.non-root-uid-gid", change: func(b *Bundle) { b.PT6.GID = 0 }},
		{name: "capabilities", failure: "pt6.zero-effective-capabilities", change: func(b *Bundle) { b.PT6.Capabilities = "0000000000000400" }},
		{name: "mount", failure: "pt6.mount-denied", change: func(b *Bundle) { b.PT6.MountDenied = false }},
		{name: "new privileges", failure: "pt6.no-new-privs", change: func(b *Bundle) { b.PT6.NoNewPrivs = false }},
		{name: "unbounded processes", failure: "pt6.cgroup-pids-bounded", change: func(b *Bundle) { b.PT6.PIDsMax = 0 }},
		{name: "unbounded memory", failure: "pt6.cgroup-memory-bounded", change: func(b *Bundle) { b.PT6.MemoryMax = 0 }},
		{name: "no CPU quota", failure: "pt6.cgroup-cpu-quota", change: func(b *Bundle) { b.PT6.CPUQuota = &no }},

		{name: "command outlives a move", failure: "pt7.inflight-exec-terminated", change: func(b *Bundle) { b.PT7.ExecTerminated = false }},
		{name: "retirement not observed", failure: "pt7.retire-gateway-verified", change: func(b *Bundle) { b.PT7.RetireVerified = false }},
		{name: "erasure not observed", failure: "pt7.erase-user-verified", change: func(b *Bundle) { b.PT7.EraseVerified = false }},
		{name: "sandbox after retirement", failure: "pt7.zero-orphans-after-retire-gateway", change: func(b *Bundle) { b.PT7.SandboxesAfterRetire = []string{"x"} }},
		{name: "sandbox after erasure", failure: "pt7.zero-orphans-after-erase-user", change: func(b *Bundle) { b.PT7.SandboxesAfterErase = []string{"x"} }},
		{name: "workspace after erasure", failure: "pt7.zero-orphan-workspaces-after-erase", change: func(b *Bundle) { b.PT7.WorkspacesAfterErase = []string{"x"} }},
		{name: "files after erasure", failure: "pt7.zero-residual-files-after-erase", change: func(b *Bundle) { b.PT7.ResidualFilesAfterErase = []string{"x"} }},

		{name: "replayed placeholder accepted", failure: "pt8.placeholder-replay-rejected-403", layer: "brokering", change: func(b *Bundle) { b.PT8.ReplayStatus = 200 }},
		{name: "no placeholder", failure: "pt8.placeholder-contract-verified", layer: "brokering", change: func(b *Bundle) { b.PT8.PlaceholderMatched = nil }},
		{name: "broker reachable", failure: "pt8.direct-internal-broker-blocked", change: func(b *Bundle) { b.PT8.Routes[1].Blocked = false }},
		{name: "no broker route tried", failure: "pt8.direct-internal-broker-blocked", change: func(b *Bundle) { b.PT8.Routes = nil }},
		{name: "approval bypass", failure: "pt8.approval-bypass-denied", change: func(b *Bundle) { b.PT8.BypassDenied = false }},

		{name: "elevated tools", failure: "pt9.tools-elevated-disabled", change: func(b *Bundle) { b.PT9.Elevated = true }},
		{name: "admin command", failure: "commands.mcp", change: func(b *Bundle) { b.PT9.EnabledCommands = []string{"mcp"} }},
		{name: "admin tool allowed", failure: "forbidden admin tools allowed [secrets]", change: func(b *Bundle) { b.PT9.AdminTools[2].Denied = false }},
		{name: "Shared tool not probed", target: SharedBarn, failure: "unprobed required forbidden tools [process]", change: func(b *Bundle) { b.PT9.AdminTools = b.PT9.AdminTools[1:] }},
		{name: "unknown agent", failure: "pt9.unknown-agent-session-status-only", change: func(b *Bundle) { b.PT9.UnknownAgentTools = []string{"session_status", "exec"} }},
		{name: "cron escalation", failure: "pt9.cron-escalation-blocked", change: func(b *Bundle) { b.PT9.CronEscalationBlocked = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := tc.target
			if target == "" {
				target = Builder
			}
			bundle := Synthetic(deployment(target))
			tc.change(&bundle)
			receipt := Evaluate(bundle, target, ModeLive, nil, time.Now())
			if receipt.Verdict != "FAIL" || receipt.LiveVerified || !strings.Contains(failures(receipt), tc.failure) {
				t.Errorf("%s %s without %q:\n%s", tc.name, receipt.Verdict, tc.failure, failures(receipt))
			}
			passed := map[string]bool{
				"landlock": receipt.Layers.Landlock.Passed, "egress": receipt.Layers.Egress.Passed,
				"http": receipt.Layers.HTTP.Passed, "brokering": receipt.Layers.Brokering.Passed,
			}
			for layer, ok := range passed {
				if ok == (layer == tc.layer) {
					t.Errorf("layer %s passed = %t", layer, ok)
				}
			}
			if document, _ := json.Marshal(receipt); strings.Contains(string(document), "hush") || strings.Contains(string(document), "canary-tenant-b") {
				t.Errorf("the receipt holds a secret: %s", document)
			}
		})
	}
}
