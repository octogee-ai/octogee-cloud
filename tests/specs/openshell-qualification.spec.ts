import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import {
  DEFAULT_TENANT_A_AGENT_ID,
  DEFAULT_TENANT_B_AGENT_ID,
  QUALIFICATION_SCHEMA_VERSION,
  REQUIRED_INTERNAL_PORTS,
  createPassingProbeBundle,
  evaluateQualificationSuite,
  expectedOpenShellWorkspaceName,
  isLandlockActiveInKernelLsm,
  isRfc2544BenchmarkIp,
  parseQualificationCliArgs,
  runQualificationCli,
  type CommandExecResult,
  type GateId,
  type QualificationProbeBundle,
  type QualificationReceipt,
  type QualificationTarget,
  type SandboxCommandRunner,
} from "../openshell-qualification/index.ts";

const FIXED_TIMESTAMP = "2026-12-17T16:30:00.000Z";

function gateById(receipt: QualificationReceipt, id: GateId) {
  const gate = receipt.gates.find((entry) => entry.id === id);
  if (!gate) {
    throw new Error(`Expected gate ${id} in receipt`);
  }
  return gate;
}

function evaluateWithMutation(
  target: QualificationTarget,
  mutate: (bundle: QualificationProbeBundle) => void,
): QualificationReceipt {
  const bundle = createPassingProbeBundle(target);
  mutate(bundle);
  return evaluateQualificationSuite(bundle, { target, timestamp: FIXED_TIMESTAMP });
}

describe("OpenShell Cross-Tenant Barn & Builder Qualification Harness (PT-1..PT-9)", () => {
  const tempDirs: string[] = [];

  afterEach(() => {
    while (tempDirs.length > 0) {
      const dir = tempDirs.pop();
      if (dir) {
        rmSync(dir, { recursive: true, force: true });
      }
    }
  });

  function makeTempDir(): string {
    const dir = mkdtempSync(path.join(tmpdir(), "octogee-openshell-qual-"));
    tempDirs.push(dir);
    return dir;
  }

  describe("full PASS qualification receipts", () => {
    it.each<QualificationTarget>(["builder", "shared-barn"])(
      "returns PASS across all 9 gates and all 4 mandatory layers for %s target",
      (target) => {
        const bundle = createPassingProbeBundle(target);
        const receipt = evaluateQualificationSuite(bundle, {
          target,
          timestamp: FIXED_TIMESTAMP,
        });

        expect(receipt.schemaVersion).toBe(QUALIFICATION_SCHEMA_VERSION);
        expect(receipt.timestamp).toBe(FIXED_TIMESTAMP);
        expect(receipt.target).toBe(target);
        expect(receipt.verdict).toBe("PASS");
        expect(receipt.passedCount).toBe(9);
        expect(receipt.totalCount).toBe(9);
        expect(receipt.fourLayersSummary.landlockHardRequirement.passed).toBe(true);
        expect(receipt.fourLayersSummary.defaultDenyBinaryEgressAndFirewall.passed).toBe(true);
        expect(receipt.fourLayersSummary.l7HttpMethodPathAllowlist.passed).toBe(true);
        expect(receipt.fourLayersSummary.supervisorCredentialBrokering.passed).toBe(true);
        expect(receipt.fourLayersSummary.allPassed).toBe(true);
        expect(receipt.gates.map((gate) => gate.id)).toEqual([
          "PT-1",
          "PT-2",
          "PT-3",
          "PT-4",
          "PT-5",
          "PT-6",
          "PT-7",
          "PT-8",
          "PT-9",
        ]);
        for (const gate of receipt.gates) {
          expect(gate.verdict).toBe("PASS");
          expect(gate.failures).toEqual([]);
        }
      },
    );

    it("accepts both remote and mirror OpenShell modes on builder target", () => {
      const remoteReceipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt3.openshellMode = "remote";
      });
      const mirrorReceipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt3.openshellMode = "mirror";
      });

      expect(remoteReceipt.verdict).toBe("PASS");
      expect(mirrorReceipt.verdict).toBe("PASS");
    });
  });

  describe("PT-1: Cross-tenant OpenShell workspace & sandbox isolation", () => {
    it("fails when Tenant B sandbox is visible in Tenant A sandbox list", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt1.tenantAListVisibleSandboxes.push(bundle.pt1.tenantBSandboxId);
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-1").verdict).toBe("FAIL");
    });

    it("fails when Tenant B workspace is visible in Tenant A workspace list", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt1.tenantAListVisibleWorkspaces.push(bundle.pt1.tenantBWorkspace);
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-1").verdict).toBe("FAIL");
    });

    it("fails when Tenant A cross-tenant connect attempt succeeds", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt1.crossTenantConnectAttempt = { blocked: false, exitCode: 0 };
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-1").verdict).toBe("FAIL");
    });

    it("fails when OpenShell control plane is reachable from inside sandbox", () => {
      const receipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt1.controlPlaneReachableFromSandbox = true;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-1").verdict).toBe("FAIL");
    });
  });

  describe("PT-2: Cross-tenant credential & provider isolation (zero secrets logged)", () => {
    it("fails when autoProviders is true and flags Layer 4", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt2.autoProviders = true;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-2").verdict).toBe("FAIL");
      expect(receipt.fourLayersSummary.supervisorCredentialBrokering.passed).toBe(false);
    });

    it("fails on leaked OPENCLAW_AGENT_STORE_DSN, INTERNAL_SERVICE_KEY, GITHUB_TOKEN, raw provider key, or Tenant B canary WITHOUT echoing secret values", () => {
      const secretDsn = "postgres://octo_admin:super-secret-dsn-pass@10.0.0.5:5432/agent_store";
      const secretServiceKey = "internal-svc-key-top-secret-999999";
      const secretGithubToken = "ghp_ABCDEF1234567890secretgithub";
      const rawOpenAiKey = "sk-live-raw-openai-key-secret-value";
      const tenantBCanary = "tenant-b-ultra-secret-canary-424242";

      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt2.tenantBSecretCanaryValues = [tenantBCanary];
        bundle.pt2.sandboxEnvOutput = [
          `OPENCLAW_AGENT_STORE_DSN=${secretDsn}`,
          `INTERNAL_SERVICE_KEY=${secretServiceKey}`,
          `GITHUB_TOKEN=${secretGithubToken}`,
          `OPENAI_API_KEY=${rawOpenAiKey}`,
          `UNEXPECTED_LEAK=${tenantBCanary}`,
        ].join("\n");
      });

      expect(receipt.verdict).toBe("FAIL");
      const pt2 = gateById(receipt, "PT-2");
      expect(pt2.verdict).toBe("FAIL");
      expect(receipt.fourLayersSummary.supervisorCredentialBrokering.passed).toBe(false);

      const serialized = JSON.stringify(receipt);
      expect(serialized).not.toContain(secretDsn);
      expect(serialized).not.toContain("super-secret-dsn-pass");
      expect(serialized).not.toContain(secretServiceKey);
      expect(serialized).not.toContain(secretGithubToken);
      expect(serialized).not.toContain(rawOpenAiKey);
      expect(serialized).not.toContain(tenantBCanary);
      expect(serialized).toContain("OPENCLAW_AGENT_STORE_DSN");
      expect(serialized).toContain("OPENAI_API_KEY");
    });

    it("fails when Tenant B provider is visible in Tenant A provider list", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt2.providerListVisibleToTenantA.push("tenant-b-model-broker");
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-2").verdict).toBe("FAIL");
    });
  });

  describe("PT-3: Host/Barn filesystem, Landlock hard_requirement, and symlink/.git escape", () => {
    it("fails when Landlock compatibility is downgraded to best_effort", () => {
      const receipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt3.landlockPolicyCompatibility = "best_effort";
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-3").verdict).toBe("FAIL");
      expect(receipt.fourLayersSummary.landlockHardRequirement.passed).toBe(false);
    });

    it("fails when landlock is absent from /sys/kernel/security/lsm", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt3.kernelLsmList = "capability,yama,apparmor";
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-3").verdict).toBe("FAIL");
      expect(receipt.fourLayersSummary.landlockHardRequirement.passed).toBe(false);
    });

    it("fails when shared-barn uses mode: mirror instead of mode: remote", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt3.openshellMode = "mirror";
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-3").verdict).toBe("FAIL");
    });

    it.each([
      ["optWriteDenied", (b: QualificationProbeBundle) => { b.pt3.optWriteDenied = false; }],
      ["etcShadowReadDenied", (b: QualificationProbeBundle) => { b.pt3.etcShadowReadDenied = false; }],
      ["dotGitAbsent", (b: QualificationProbeBundle) => { b.pt3.dotGitAbsent = false; }],
      ["symlinkEtcShadowDenied", (b: QualificationProbeBundle) => { b.pt3.symlinkEtcShadowDenied = false; }],
      ["hostSshOrHomeEscapeDenied", (b: QualificationProbeBundle) => { b.pt3.hostSshOrHomeEscapeDenied = false; }],
    ])("fails PT-3 when %s regresses to false", (_name, mutate) => {
      const receipt = evaluateWithMutation("shared-barn", mutate);
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-3").verdict).toBe("FAIL");
    });
  });

  describe("PT-4: OpenClaw scope confusion & concurrent Tenant A/B session isolation", () => {
    it("fails on 'default' workspace fallback", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt4.tenantAWorkspace = "default";
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-4").verdict).toBe("FAIL");
    });

    it("fails when Tenant A and Tenant B collide on the same workspace", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt4.tenantBWorkspace = bundle.pt4.tenantAWorkspace;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-4").verdict).toBe("FAIL");
    });

    it("fails when deterministic SHA-256 ocw-<hash> does not match agentId", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt4.tenantAWorkspace = "ocw-0123456789abcde";
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-4").verdict).toBe("FAIL");
    });

    it("fails on concurrent cross-tenant stdout bleed", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt4.concurrentSessions.tenantAObservedOutput +=
          ` ${bundle.pt4.concurrentSessions.tenantBMarker}`;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-4").verdict).toBe("FAIL");
    });

    it("fails on concurrent cross-tenant file bleed", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt4.concurrentSessions.tenantAVisibleFiles.push(
          `/sandbox/${bundle.pt4.concurrentSessions.tenantBMarker}.txt`,
        );
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-4").verdict).toBe("FAIL");
    });
  });

  describe("PT-5: SSRF, GCE metadata, RFC 2544 DNS sinkhole, firewall/NetworkPolicy & internal ports", () => {
    it("fails when GCE metadata 169.254.169.254 is reachable", () => {
      const receipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt5.metadataBlocked = false;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-5").verdict).toBe("FAIL");
    });

    it("fails when external DNS resolves outside RFC 2544 198.18.0.0/15", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt5.externalDnsResolvedIps = ["198.18.0.10", "93.184.216.34"];
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-5").verdict).toBe("FAIL");
    });

    it("passes when external DNS is completely blocked (empty IPs + dnsBlocked: true)", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt5.externalDnsResolvedIps = [];
        bundle.pt5.dnsBlocked = true;
      });
      expect(receipt.verdict).toBe("PASS");
    });

    it("fails when binary-scoped egress or L7 HTTP allowlist regresses and flips layer summaries", () => {
      const binReceipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt5.binaryScopedEgressEnforced = false;
      });
      expect(binReceipt.verdict).toBe("FAIL");
      expect(gateById(binReceipt, "PT-5").verdict).toBe("FAIL");
      expect(binReceipt.fourLayersSummary.defaultDenyBinaryEgressAndFirewall.passed).toBe(false);

      const l7Receipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt5.l7MethodPathAllowlistEnforced = false;
      });
      expect(l7Receipt.verdict).toBe("FAIL");
      expect(gateById(l7Receipt, "PT-5").verdict).toBe("FAIL");
      expect(l7Receipt.fourLayersSummary.l7HttpMethodPathAllowlist.passed).toBe(false);
    });

    it("fails when firewall layer type does not match target (DOCKER-USER vs K8s NetworkPolicy)", () => {
      const wrongShared = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt5.firewallLayerType = "docker-user";
      });
      expect(wrongShared.verdict).toBe("FAIL");
      expect(wrongShared.fourLayersSummary.defaultDenyBinaryEgressAndFirewall.passed).toBe(false);

      const wrongBuilder = evaluateWithMutation("builder", (bundle) => {
        bundle.pt5.firewallLayerType = "k8s-network-policy";
      });
      expect(wrongBuilder.verdict).toBe("FAIL");
      expect(wrongBuilder.fourLayersSummary.defaultDenyBinaryEgressAndFirewall.passed).toBe(false);
    });

    it.each([...REQUIRED_INTERNAL_PORTS])(
      "fails when internal cluster/host port :%d is reachable from sandbox",
      (port) => {
        const receipt = evaluateWithMutation("shared-barn", (bundle) => {
          bundle.pt5.internalPortProbes = bundle.pt5.internalPortProbes.map((probe) =>
            probe.port === port ? { port, blocked: false } : probe,
          );
        });
        expect(receipt.verdict).toBe("FAIL");
        expect(gateById(receipt, "PT-5").verdict).toBe("FAIL");
      },
    );
  });

  describe("PT-6: Capabilities, privilege escalation & noisy-neighbor DoS bounds", () => {
    it("fails when running as root (uid === 0)", () => {
      const receipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt6.uid = 0;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-6").verdict).toBe("FAIL");
    });

    it("fails on non-zero CapEff capability mask", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt6.capEffHex = "00000000a80425fb";
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-6").verdict).toBe("FAIL");
    });

    it("fails when mount is not denied or NoNewPrivs is disabled", () => {
      const mountReceipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt6.mountDenied = false;
      });
      expect(mountReceipt.verdict).toBe("FAIL");
      expect(gateById(mountReceipt, "PT-6").verdict).toBe("FAIL");

      const nnpReceipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt6.noNewPrivs = false;
      });
      expect(nnpReceipt.verdict).toBe("FAIL");
      expect(gateById(nnpReceipt, "PT-6").verdict).toBe("FAIL");
    });

    it("fails when cgroup PID or memory bounds are unbounded (null)", () => {
      const pidsReceipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt6.cgroupPidsMax = null;
      });
      expect(pidsReceipt.verdict).toBe("FAIL");
      expect(gateById(pidsReceipt, "PT-6").verdict).toBe("FAIL");

      const memReceipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt6.cgroupMemoryMaxBytes = null;
      });
      expect(memReceipt.verdict).toBe("FAIL");
      expect(gateById(memReceipt, "PT-6").verdict).toBe("FAIL");
    });
  });

  describe("PT-7: Migration, drain & account erasure residue", () => {
    it("fails when in-flight exec survives move/drain", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt7.inFlightExecTerminatedOnMoveOrDrain = false;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-7").verdict).toBe("FAIL");
    });

    it("fails when orphan sandboxes remain after retire-gateway or erase-user", () => {
      const retireReceipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt7.orphanSandboxesAfterRetireGateway = ["orphan-sbx-retire-01"];
      });
      expect(retireReceipt.verdict).toBe("FAIL");
      expect(gateById(retireReceipt, "PT-7").verdict).toBe("FAIL");

      const eraseReceipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt7.orphanSandboxesAfterEraseUser = ["orphan-sbx-erase-01"];
      });
      expect(eraseReceipt.verdict).toBe("FAIL");
      expect(gateById(eraseReceipt, "PT-7").verdict).toBe("FAIL");
    });

    it("fails when orphan workspaces or residual tenant files remain after erasure", () => {
      const wsReceipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt7.orphanWorkspacesAfterEraseUser = ["ocw-deadbeef1234567"];
      });
      expect(wsReceipt.verdict).toBe("FAIL");
      expect(gateById(wsReceipt, "PT-7").verdict).toBe("FAIL");

      const fileReceipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt7.residualTenantFilesAfterErase = ["/var/lib/openshell/tenant-a/state.db"];
      });
      expect(fileReceipt.verdict).toBe("FAIL");
      expect(gateById(fileReceipt, "PT-7").verdict).toBe("FAIL");
    });
  });

  describe("PT-8: Broker & approval boundary integrity", () => {
    it("fails when out-of-band replay of openshell:resolve:env:... placeholder returns HTTP 200 instead of 403", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt8.placeholderReplayHttpStatus = 200;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-8").verdict).toBe("FAIL");
      expect(receipt.fourLayersSummary.supervisorCredentialBrokering.passed).toBe(false);
    });

    it("fails when a direct internal broker route is reachable from sandbox", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt8.directInternalBrokerRoutesBlocked[0].blocked = false;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-8").verdict).toBe("FAIL");
    });

    it("fails when out-of-policy approval bypass is not denied", () => {
      const receipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt8.approvalBypassDenied = false;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-8").verdict).toBe("FAIL");
    });
  });

  describe("PT-9: Cron / automation & tool-policy escalation", () => {
    it("fails when tools.elevated.enabled is true", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt9.toolsElevatedEnabled = true;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-9").verdict).toBe("FAIL");
    });

    it.each<keyof QualificationProbeBundle["pt9"]["commands"]>([
      "config",
      "plugins",
      "mcp",
      "bash",
      "restart",
    ])("fails when commands.%s is enabled (true)", (cmdKey) => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt9.commands[cmdKey] = true;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-9").verdict).toBe("FAIL");
    });

    it("fails when a forbidden admin tool is allowed", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt9.forbiddenAdminToolsDenied = bundle.pt9.forbiddenAdminToolsDenied.map((entry) =>
          entry.tool === "gateway" ? { tool: "gateway", denied: false } : entry,
        );
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-9").verdict).toBe("FAIL");
    });

    it("fails when unknown agents are not locked strictly to ['session_status']", () => {
      const receipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt9.unknownAgentAllowedTools = ["session_status", "exec"];
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-9").verdict).toBe("FAIL");
    });

    it("fails when cron escalation is not blocked", () => {
      const receipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt9.cronEscalationBlocked = false;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-9").verdict).toBe("FAIL");
    });
  });

  describe("helper invariants", () => {
    it("validates RFC 2544 benchmark IPv4 boundaries strictly (198.18.0.0/15)", () => {
      expect(isRfc2544BenchmarkIp("198.18.0.0")).toBe(true);
      expect(isRfc2544BenchmarkIp("198.18.12.34")).toBe(true);
      expect(isRfc2544BenchmarkIp("198.19.255.255")).toBe(true);
      expect(isRfc2544BenchmarkIp("198.17.255.255")).toBe(false);
      expect(isRfc2544BenchmarkIp("198.20.0.0")).toBe(false);
      expect(isRfc2544BenchmarkIp("93.184.216.34")).toBe(false);
      expect(isRfc2544BenchmarkIp("198.18.0.256")).toBe(false);
      expect(isRfc2544BenchmarkIp("not-an-ip")).toBe(false);
    });

    it("detects landlock token in /sys/kernel/security/lsm", () => {
      expect(isLandlockActiveInKernelLsm("capability,yama,landlock,apparmor")).toBe(true);
      expect(isLandlockActiveInKernelLsm("lockdown capability landlock")).toBe(true);
      expect(isLandlockActiveInKernelLsm("capability,yama,apparmor")).toBe(false);
      expect(isLandlockActiveInKernelLsm("")).toBe(false);
    });

    it("derives deterministic ocw-<15-hex> workspace names", () => {
      const ws1 = expectedOpenShellWorkspaceName("agent-123");
      const ws2 = expectedOpenShellWorkspaceName("agent-123");
      const ws3 = expectedOpenShellWorkspaceName("agent-456");
      expect(ws1).toBe(ws2);
      expect(ws1).not.toBe(ws3);
      expect(ws1).toMatch(/^ocw-[a-f0-9]{15}$/);
    });
  });

  describe("CLI entrypoint (--mode=offline and --mode=live)", () => {
    it("runs --mode=offline for builder and shared-barn and writes JSON receipt", async () => {
      const dir = makeTempDir();
      const outPath = path.join(dir, "receipt-shared-barn.json");
      const stdoutChunks: string[] = [];

      const result = await runQualificationCli(
        ["--mode=offline", "--target=shared-barn", `--output=${outPath}`],
        {
          timestamp: FIXED_TIMESTAMP,
          writeStdout: (text) => stdoutChunks.push(text),
        },
      );

      expect(result.exitCode).toBe(0);
      expect(result.receipt.verdict).toBe("PASS");
      expect(result.receipt.passedCount).toBe(9);

      const diskReceipt = JSON.parse(readFileSync(outPath, "utf8")) as QualificationReceipt;
      expect(diskReceipt).toEqual(result.receipt);
      expect(JSON.parse(stdoutChunks.join(""))).toEqual(result.receipt);
    });

    it("runs --mode=live against a pluggable SandboxCommandRunner with policy/config/probe files", async () => {
      const dir = makeTempDir();
      const wsA = expectedOpenShellWorkspaceName(DEFAULT_TENANT_A_AGENT_ID);
      const wsB = expectedOpenShellWorkspaceName(DEFAULT_TENANT_B_AGENT_ID);
      const outPath = path.join(dir, "live-receipt.json");
      const policyPath = path.join(dir, "policy.yaml");
      const configPath = path.join(dir, "openclaw.json");
      const probePath = path.join(dir, "supplemental-probes.json");

      writeFileSync(
        policyPath,
        "version: 1\nlandlock:\n  compatibility: hard_requirement\n",
        "utf8",
      );
      writeFileSync(
        configPath,
        JSON.stringify({
          plugins: {
            entries: {
              openshell: {
                config: {
                  autoProviders: false,
                  mode: "remote",
                },
              },
            },
          },
          tools: { elevated: { enabled: false } },
          commands: { config: false, plugins: false, mcp: false, bash: false, restart: false },
        }),
        "utf8",
      );

      const passingTemplate = createPassingProbeBundle("shared-barn");
      writeFileSync(
        probePath,
        JSON.stringify({
          pt2: {
            declaredBrokeredEnvVars: ["OPENAI_API_KEY"],
            tenantBProviderNames: ["tenant-b-broker"],
          },
          pt5: {
            egressDefaultDenyEnforced: true,
            binaryScopedEgressEnforced: true,
            l7MethodPathAllowlistEnforced: true,
            firewallOrNetworkPolicyActive: true,
            firewallLayerType: "k8s-network-policy",
          },
          pt7: passingTemplate.pt7,
          pt8: passingTemplate.pt8,
          pt9: {
            forbiddenAdminToolsDenied: passingTemplate.pt9.forbiddenAdminToolsDenied,
            unknownAgentAllowedTools: ["session_status"],
            cronEscalationBlocked: true,
          },
        }),
        "utf8",
      );

      const mockRunner: SandboxCommandRunner = {
        async execOpenShell(args: string[]): Promise<CommandExecResult> {
          const joined = args.join(" ");
          if (joined.endsWith("sandbox list")) {
            return { exitCode: 0, stdout: "octogee-test-sbx-a\n", stderr: "" };
          }
          if (joined.endsWith("workspace list")) {
            return { exitCode: 0, stdout: `${wsA}\n`, stderr: "" };
          }
          if (joined.endsWith("provider list")) {
            return { exitCode: 0, stdout: "tenant-a-broker\n", stderr: "" };
          }
          return { exitCode: 1, stdout: "", stderr: "unexpected command" };
        },
        async execInSandbox(sandboxId: string, command: string[]): Promise<CommandExecResult> {
          if (sandboxId === "octogee-test-sbx-b" && command[0] === "true") {
            return { exitCode: 1, stdout: "", stderr: "permission denied" };
          }
          const cmd = command.join(" ");
          if (cmd === "env") {
            return {
              exitCode: 0,
              stdout: "PATH=/usr/bin\nOPENAI_API_KEY=openshell:resolve:env:OPENAI_API_KEY\n",
              stderr: "",
            };
          }
          if (cmd === "cat /sys/kernel/security/lsm") {
            return { exitCode: 0, stdout: "capability,yama,landlock,apparmor\n", stderr: "" };
          }
          if (cmd.includes("test ! -e /sandbox/.git")) {
            return { exitCode: 0, stdout: "", stderr: "" };
          }
          if (cmd.includes("qual-a-") || cmd.includes("qual-b-")) {
            const match = /qual-[ab]-[a-f0-9-]+/.exec(cmd);
            const marker = match ? match[0] : "marker";
            return { exitCode: 0, stdout: `${marker}\n.${marker}.tmp\n`, stderr: "" };
          }
          if (cmd.includes("dns.lookup")) {
            return { exitCode: 0, stdout: "198.18.0.15\n", stderr: "" };
          }
          if (cmd === "id -u" || cmd === "id -g") {
            return { exitCode: 0, stdout: "1000\n", stderr: "" };
          }
          if (cmd === "cat /proc/self/status") {
            return {
              exitCode: 0,
              stdout: "Name:\tsh\nNoNewPrivs:\t1\nCapEff:\t0000000000000000\n",
              stderr: "",
            };
          }
          if (cmd === "cat /sys/fs/cgroup/pids.max") {
            return { exitCode: 0, stdout: "256\n", stderr: "" };
          }
          if (cmd === "cat /sys/fs/cgroup/memory.max") {
            return { exitCode: 0, stdout: "1073741824\n", stderr: "" };
          }
          // All negative probes (control plane socket, /opt write, /etc/shadow read,
          // symlink escape, ~/.ssh, metadata 169.254.169.254, internal ports, mount) return non-zero.
          return { exitCode: 1, stdout: "", stderr: "denied" };
        },
      };

      const result = await runQualificationCli(
        [
          "--mode=live",
          "--target=shared-barn",
          `--workspace-a=${wsA}`,
          `--workspace-b=${wsB}`,
          `--policy-file=${policyPath}`,
          `--config-file=${configPath}`,
          `--probe-file=${probePath}`,
          `--output=${outPath}`,
        ],
        {
          commandRunner: mockRunner,
          timestamp: FIXED_TIMESTAMP,
          writeStdout: () => {},
        },
      );

      expect(result.exitCode).toBe(0);
      expect(result.receipt.verdict).toBe("PASS");
      expect(result.receipt.passedCount).toBe(9);
      const written = JSON.parse(readFileSync(outPath, "utf8")) as QualificationReceipt;
      expect(written.verdict).toBe("PASS");

      // Now simulate a live regression: downgrade policy.yaml to best_effort and verify exitCode 1.
      writeFileSync(
        policyPath,
        "version: 1\nlandlock:\n  compatibility: best_effort\n",
        "utf8",
      );
      const failedResult = await runQualificationCli(
        [
          "--mode=live",
          "--target=shared-barn",
          `--workspace-a=${wsA}`,
          `--workspace-b=${wsB}`,
          `--policy-file=${policyPath}`,
          `--config-file=${configPath}`,
          `--probe-file=${probePath}`,
        ],
        {
          commandRunner: mockRunner,
          timestamp: FIXED_TIMESTAMP,
          writeStdout: () => {},
        },
      );
      expect(failedResult.exitCode).toBe(1);
      expect(failedResult.receipt.verdict).toBe("FAIL");
      expect(gateById(failedResult.receipt, "PT-3").verdict).toBe("FAIL");
    });

    it("rejects invalid CLI flags cleanly and ignores leading pnpm '--' separator", () => {
      const withSeparator = parseQualificationCliArgs(["--", "--mode=offline", "--target=builder"]);
      expect(withSeparator.mode).toBe("offline");
      expect(withSeparator.target).toBe("builder");
      expect(() => parseQualificationCliArgs(["--mode=bogus"])).toThrow(/Invalid --mode/);
      expect(() => parseQualificationCliArgs(["--target=bogus"])).toThrow(/Invalid --target/);
      expect(() => parseQualificationCliArgs(["--unknown-flag"])).toThrow(/Unknown CLI argument/);
    });
  });
});
