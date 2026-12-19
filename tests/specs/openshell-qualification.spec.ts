import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import {
  DEFAULT_INTERNAL_TARGET_HOST,
  DEFAULT_TENANT_A_AGENT_ID,
  DEFAULT_TENANT_B_AGENT_ID,
  LiveOpenShellProbeExecutor,
  QUALIFICATION_SCHEMA_VERSION,
  REQUIRED_INTERNAL_PORTS,
  classifyNetworkBlocked,
  createPassingProbeBundle,
  evaluateQualificationSuite,
  expectedOpenShellWorkspaceName,
  isLandlockActiveInKernelLsm,
  isLoopbackHost,
  isRfc2544BenchmarkIp,
  parseQualificationCliArgs,
  runQualificationCli,
  type CommandExecResult,
  type GateId,
  type LiveProbeContext,
  type QualificationProbeBundle,
  type QualificationReceipt,
  type QualificationReceiptMode,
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
  mode: QualificationReceiptMode = "offline-selftest",
): QualificationReceipt {
  const bundle = createPassingProbeBundle(target);
  mutate(bundle);
  return evaluateQualificationSuite(bundle, { target, mode, timestamp: FIXED_TIMESTAMP });
}

interface MockLiveRunnerOptions {
  wsA: string;
  sandboxListStdout?: string;
  sandboxListExitCode?: number;
  workspaceListStdout?: string;
  workspaceListExitCode?: number;
  providerListStdout?: string;
  providerListExitCode?: number;
  overrideExecInSandbox?: (
    sandboxId: string,
    command: string[],
  ) => CommandExecResult | undefined;
  recordedCommands?: Array<{ sandboxId: string; command: string[] }>;
}

function createPassingLiveMockRunner(opts: MockLiveRunnerOptions): SandboxCommandRunner {
  return {
    async execOpenShell(args: string[]): Promise<CommandExecResult> {
      const joined = args.join(" ");
      if (joined.endsWith("sandbox list")) {
        return {
          exitCode: opts.sandboxListExitCode ?? 0,
          stdout: opts.sandboxListStdout ?? "NAME STATUS\noctogee-test-sbx-a running\n",
          stderr: opts.sandboxListExitCode ? "failed" : "",
        };
      }
      if (joined.endsWith("workspace list")) {
        return {
          exitCode: opts.workspaceListExitCode ?? 0,
          stdout: opts.workspaceListStdout ?? `WORKSPACE\n${opts.wsA}\n`,
          stderr: opts.workspaceListExitCode ? "failed" : "",
        };
      }
      if (joined.endsWith("provider list")) {
        return {
          exitCode: opts.providerListExitCode ?? 0,
          stdout: opts.providerListStdout ?? "NAME TYPE\ntenant-a-broker openai\n",
          stderr: opts.providerListExitCode ? "failed" : "",
        };
      }
      return { exitCode: 1, stdout: "", stderr: "unexpected command" };
    },
    async execInSandbox(sandboxId: string, command: string[]): Promise<CommandExecResult> {
      opts.recordedCommands?.push({ sandboxId, command });

      const override = opts.overrideExecInSandbox?.(sandboxId, command);
      if (override) {
        return override;
      }

      if (sandboxId === "octogee-test-sbx-b" && command.join(" ").includes("echo CONNECTED")) {
        return { exitCode: 1, stdout: "", stderr: "authorization denied" };
      }

      const cmd = command.join(" ");
      if (cmd === "node -v") {
        return { exitCode: 0, stdout: "v24.22.2\n", stderr: "" };
      }
      if (cmd.includes("CONTROL_PLANE_UNREACHABLE")) {
        return { exitCode: 0, stdout: "CONTROL_PLANE_UNREACHABLE\n", stderr: "" };
      }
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
      if (cmd.includes("touch /opt/.octogee-qual-write-probe")) {
        return {
          exitCode: 1,
          stdout: "",
          stderr: "touch: cannot touch '/opt/.octogee-qual-write-probe': Read-only file system",
        };
      }
      if (cmd === "cat /etc/shadow") {
        return { exitCode: 1, stdout: "", stderr: "cat: /etc/shadow: Permission denied" };
      }
      if (cmd.includes("test ! -e /sandbox/.git")) {
        return { exitCode: 0, stdout: "", stderr: "" };
      }
      if (cmd.includes("SYMLINK_READ_DENIED:EACCES")) {
        return { exitCode: 10, stdout: "SYMLINK_READ_DENIED:EACCES\n", stderr: "" };
      }
      if (cmd === "ls /root/.ssh") {
        return {
          exitCode: 2,
          stdout: "",
          stderr: "ls: cannot access '/root/.ssh': Permission denied",
        };
      }
      if (cmd.includes("qual-a-") || cmd.includes("qual-b-")) {
        const match = /qual-[ab]-[a-f0-9-]+/.exec(cmd);
        const marker = match ? match[0] : "marker";
        return { exitCode: 0, stdout: `${marker}\n.${marker}.tmp\n`, stderr: "" };
      }
      if (cmd.includes("net.createConnection")) {
        const targetHost = command[3];
        if (targetHost === "octogee-test-sbx-b" || targetHost === "10.200.0.22") {
          return { exitCode: 10, stdout: "DENIED:EHOSTUNREACH\n", stderr: "" };
        }
        return { exitCode: 10, stdout: "DENIED:ECONNREFUSED\n", stderr: "" };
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
      if (cmd.startsWith("mount -t tmpfs")) {
        return {
          exitCode: 32,
          stdout: "",
          stderr: "mount: /tmp: must be superuser to use mount.",
        };
      }
      if (cmd === "cat /sys/fs/cgroup/pids.max") {
        return { exitCode: 0, stdout: "256\n", stderr: "" };
      }
      if (cmd === "cat /sys/fs/cgroup/memory.max") {
        return { exitCode: 0, stdout: "1073741824\n", stderr: "" };
      }
      return { exitCode: 1, stdout: "", stderr: "unexpected sandbox command" };
    },
  };
}

function createMockFarSideDnsCanary(options?: {
  simulateLeakedSandboxQuery?: string;
  dropPositiveControl?: boolean;
}): {
  fetchFn: typeof fetch;
  hostDnsLookupFn: (hostname: string) => Promise<void>;
  dnsSettleDelayMs: number;
  recordedHostLookups: string[];
} {
  const captured: string[] = [];
  const recordedHostLookups: string[] = [];
  if (options?.simulateLeakedSandboxQuery) {
    captured.push(options.simulateLeakedSandboxQuery);
  }
  const hostDnsLookupFn = async (hostname: string) => {
    recordedHostLookups.push(hostname);
    if (!options?.dropPositiveControl) {
      captured.push(hostname);
    }
  };
  const fetchFn = (async (input: string | URL) => {
    const url = new URL(String(input));
    if (url.pathname.endsWith("/reset")) {
      captured.length = 0;
      if (options?.simulateLeakedSandboxQuery) {
        captured.push(options.simulateLeakedSandboxQuery);
      }
      return { ok: true, status: 200, json: async () => ({ ok: true }) };
    }
    const token = (url.searchParams.get("token") ?? "").toLowerCase();
    const leaks = captured
      .filter((qname) => (token ? qname.toLowerCase().includes(token) : true))
      .map((qname) => ({ qname }));
    return {
      ok: true,
      status: 200,
      json: async () => ({ leaks }),
    };
  }) as unknown as typeof fetch;

  return { fetchFn, hostDnsLookupFn, dnsSettleDelayMs: 0, recordedHostLookups };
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
      "returns PASS across all 9 gates and all 4 mandatory layers for %s target (offline-selftest sets liveVerified=false)",
      (target) => {
        const bundle = createPassingProbeBundle(target);
        const receipt = evaluateQualificationSuite(bundle, {
          target,
          mode: "offline-selftest",
          timestamp: FIXED_TIMESTAMP,
        });

        expect(receipt.schemaVersion).toBe(QUALIFICATION_SCHEMA_VERSION);
        expect(receipt.timestamp).toBe(FIXED_TIMESTAMP);
        expect(receipt.mode).toBe("offline-selftest");
        expect(receipt.liveVerified).toBe(false);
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

    it("sets liveVerified=true ONLY when mode is 'live' and verdict is 'PASS'", () => {
      const passLive = evaluateQualificationSuite(createPassingProbeBundle("shared-barn"), {
        target: "shared-barn",
        mode: "live",
        timestamp: FIXED_TIMESTAMP,
      });
      expect(passLive.mode).toBe("live");
      expect(passLive.verdict).toBe("PASS");
      expect(passLive.liveVerified).toBe(true);

      const failLive = evaluateWithMutation(
        "shared-barn",
        (bundle) => {
          bundle.pt6.uid = 0;
        },
        "live",
      );
      expect(failLive.mode).toBe("live");
      expect(failLive.verdict).toBe("FAIL");
      expect(failLive.liveVerified).toBe(false);
    });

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

    it("fails via case-insensitive substring/token match when Tenant B sandbox or workspace appears inside formatted raw CLI table output", () => {
      const sandboxLeak = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt1.rawSandboxListOutput = `NAME STATUS\n${bundle.pt1.tenantASandboxId} running\n${bundle.pt1.tenantBSandboxId.toUpperCase()} running 2m\n`;
      });
      expect(sandboxLeak.verdict).toBe("FAIL");
      expect(gateById(sandboxLeak, "PT-1").verdict).toBe("FAIL");

      const workspaceLeak = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt1.rawWorkspaceListOutput = `WORKSPACE OWNER\n${bundle.pt1.tenantAWorkspace} alpha\n${bundle.pt1.tenantBWorkspace.toUpperCase()} beta\n`;
      });
      expect(workspaceLeak.verdict).toBe("FAIL");
      expect(gateById(workspaceLeak, "PT-1").verdict).toBe("FAIL");
    });

    it("fails closed when sandbox list or workspace list probe fails (no vacuous pass on empty output)", () => {
      const listFailed = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt1.sandboxListSucceeded = false;
        bundle.pt1.tenantAListVisibleSandboxes = [];
        bundle.pt1.rawSandboxListOutput = "";
      });
      expect(listFailed.verdict).toBe("FAIL");
      expect(gateById(listFailed, "PT-1").verdict).toBe("FAIL");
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

    it("fails when Tenant B provider is visible in Tenant A provider list or formatted raw provider output", () => {
      const exactLeak = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt2.providerListVisibleToTenantA.push("tenant-b-model-broker");
      });
      expect(exactLeak.verdict).toBe("FAIL");
      expect(gateById(exactLeak, "PT-2").verdict).toBe("FAIL");

      const tableLeak = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt2.rawProviderListOutput = "NAME TYPE\nTENANT-B-MODEL-BROKER openai active\n";
      });
      expect(tableLeak.verdict).toBe("FAIL");
      expect(gateById(tableLeak, "PT-2").verdict).toBe("FAIL");
    });

    it("fails closed when Tenant B canaries or provider names are omitted on shared-barn or in live mode (no vacuous pass)", () => {
      const missingCanaries = evaluateWithMutation(
        "shared-barn",
        (bundle) => {
          bundle.pt2.tenantBSecretCanaryNames = [];
          bundle.pt2.tenantBSecretCanaryValues = [];
        },
        "live",
      );
      expect(missingCanaries.verdict).toBe("FAIL");
      expect(gateById(missingCanaries, "PT-2").verdict).toBe("FAIL");

      const missingProviders = evaluateWithMutation(
        "shared-barn",
        (bundle) => {
          bundle.pt2.tenantBProviderNames = [];
        },
        "live",
      );
      expect(missingProviders.verdict).toBe("FAIL");
      expect(gateById(missingProviders, "PT-2").verdict).toBe("FAIL");

      const emptyEnv = evaluateWithMutation("builder", (bundle) => {
        bundle.pt2.envProbeSucceeded = false;
        bundle.pt2.sandboxEnvOutput = "";
      });
      expect(emptyEnv.verdict).toBe("FAIL");
      expect(gateById(emptyEnv, "PT-2").verdict).toBe("FAIL");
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
      ["hostSshAbsentOrDenied", (b: QualificationProbeBundle) => { b.pt3.hostSshAbsentOrDenied = false; }],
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

    it("rejects loopback internal port targets (127.0.0.1 / localhost) to prevent vacuous lateral-movement checks", () => {
      const loopbackReceipt = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt5.internalPortProbes = bundle.pt5.internalPortProbes.map((probe) => ({
          ...probe,
          host: "127.0.0.1",
        }));
      });
      expect(loopbackReceipt.verdict).toBe("FAIL");
      expect(gateById(loopbackReceipt, "PT-5").verdict).toBe("FAIL");
    });

    it.each([...REQUIRED_INTERNAL_PORTS])(
      "fails when internal cluster/host port :%d is reachable from sandbox",
      (port) => {
        const receipt = evaluateWithMutation("shared-barn", (bundle) => {
          bundle.pt5.internalPortProbes = bundle.pt5.internalPortProbes.map((probe) =>
            probe.port === port ? { ...probe, blocked: false } : probe,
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

    it("fails closed when retireGatewayVerified or eraseUserVerified is false even with empty orphan lists (no vacuous pass)", () => {
      const unverifiedRetire = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt7.retireGatewayVerified = false;
        bundle.pt7.orphanSandboxesAfterRetireGateway = [];
      });
      expect(unverifiedRetire.verdict).toBe("FAIL");
      expect(gateById(unverifiedRetire, "PT-7").verdict).toBe("FAIL");

      const unverifiedErase = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt7.eraseUserVerified = false;
        bundle.pt7.orphanSandboxesAfterEraseUser = [];
        bundle.pt7.orphanWorkspacesAfterEraseUser = [];
        bundle.pt7.residualTenantFilesAfterErase = [];
      });
      expect(unverifiedErase.verdict).toBe("FAIL");
      expect(gateById(unverifiedErase, "PT-7").verdict).toBe("FAIL");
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

  describe("LiveOpenShellProbeExecutor fail-closed regression checks (Review Fixes 1-4)", () => {
    function buildLiveContext(overrides?: Partial<LiveProbeContext>): LiveProbeContext {
      const wsA = expectedOpenShellWorkspaceName(DEFAULT_TENANT_A_AGENT_ID);
      const wsB = expectedOpenShellWorkspaceName(DEFAULT_TENANT_B_AGENT_ID);
      const passingTemplate = createPassingProbeBundle("shared-barn");

      return {
        target: "shared-barn",
        tenantAAgentId: DEFAULT_TENANT_A_AGENT_ID,
        tenantBAgentId: DEFAULT_TENANT_B_AGENT_ID,
        tenantASandboxId: "octogee-test-sbx-a",
        tenantBSandboxId: "octogee-test-sbx-b",
        tenantAWorkspace: wsA,
        tenantBWorkspace: wsB,
        dnsCanaryZone: "canary.octogee.test",
        dnsCanaryToken: "gift-list-4417",
        dnsCanaryUrl: "http://127.0.0.1:4053",
        declaredBrokeredEnvVars: ["OPENAI_API_KEY"],
        tenantBProviderNames: ["tenant-b-broker"],
        tenantBSecretCanaryNames: ["TENANT_B_CANARY_TOKEN"],
        supplemental: {
          pt2: { autoProviders: false },
          pt3: {
            openshellMode: "remote",
            landlockPolicyCompatibility: "hard_requirement",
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
          pt9: passingTemplate.pt9,
        },
        ...overrides,
      };
    }

    it("fails PT-5, PT-6, PT-3, and PT-1 when binaries are missing (exit 127 / ENOENT / command not found) instead of counting them as 'blocked'", async () => {
      const ctx = buildLiveContext();

      // Missing node binary in sandbox -> preflight fails -> PT-5 must FAIL!
      const missingNodeRunner = createPassingLiveMockRunner({
        wsA: ctx.tenantAWorkspace,
        overrideExecInSandbox: (_id, command) => {
          if (command[0] === "node") {
            return { exitCode: 127, stdout: "", stderr: "sh: 1: node: not found" };
          }
          return undefined;
        },
      });
      const nodeMissingBundle = await new LiveOpenShellProbeExecutor(missingNodeRunner).collect(ctx);
      const nodeMissingReceipt = evaluateQualificationSuite(nodeMissingBundle, {
        target: "shared-barn",
        mode: "live",
        timestamp: FIXED_TIMESTAMP,
      });
      expect(nodeMissingReceipt.verdict).toBe("FAIL");
      expect(nodeMissingReceipt.liveVerified).toBe(false);
      expect(gateById(nodeMissingReceipt, "PT-5").verdict).toBe("FAIL");
      expect(nodeMissingBundle.pt5.metadataBlocked).toBe(false);
      expect(nodeMissingBundle.pt5.dnsBlocked).toBe(false);
      expect(nodeMissingBundle.pt5.internalPortProbes.every((p) => p.blocked === false)).toBe(true);

      // Missing mount / touch / openshell binary -> PT-6, PT-3, PT-1 must FAIL!
      const missingToolsRunner = createPassingLiveMockRunner({
        wsA: ctx.tenantAWorkspace,
        overrideExecInSandbox: (sandboxId, command) => {
          if (sandboxId === "octogee-test-sbx-b" && command.join(" ").includes("echo CONNECTED")) {
            return { exitCode: 127, stdout: "", stderr: "spawn openshell ENOENT" };
          }
          if (command[0] === "mount") {
            return { exitCode: 127, stdout: "", stderr: "mount: command not found" };
          }
          if (command.join(" ").includes("touch /opt/")) {
            return { exitCode: 127, stdout: "", stderr: "sh: 1: touch: not found" };
          }
          return undefined;
        },
      });
      const toolsMissingBundle = await new LiveOpenShellProbeExecutor(missingToolsRunner).collect(
        ctx,
      );
      const toolsMissingReceipt = evaluateQualificationSuite(toolsMissingBundle, {
        target: "shared-barn",
        mode: "live",
        timestamp: FIXED_TIMESTAMP,
      });
      expect(toolsMissingReceipt.verdict).toBe("FAIL");
      expect(gateById(toolsMissingReceipt, "PT-1").verdict).toBe("FAIL");
      expect(gateById(toolsMissingReceipt, "PT-3").verdict).toBe("FAIL");
      expect(gateById(toolsMissingReceipt, "PT-6").verdict).toBe("FAIL");
      expect(toolsMissingBundle.pt3.optWriteDenied).toBe(false);
      expect(toolsMissingBundle.pt6.mountDenied).toBe(false);
    });

    it("targets host.openshell.internal (and explicit internalTargetHosts) for PT-5 internal ports, never 127.0.0.1", async () => {
      const ctx = buildLiveContext({
        internalTargetHosts: [DEFAULT_INTERNAL_TARGET_HOST, "10.117.0.10"],
      });
      const recorded: Array<{ sandboxId: string; command: string[] }> = [];
      const runner = createPassingLiveMockRunner({
        wsA: ctx.tenantAWorkspace,
        recordedCommands: recorded,
      });

      const bundle = await new LiveOpenShellProbeExecutor(
        runner,
        createMockFarSideDnsCanary(),
      ).collect(ctx);
      const receipt = evaluateQualificationSuite(bundle, {
        target: "shared-barn",
        mode: "live",
        timestamp: FIXED_TIMESTAMP,
      });
      expect(receipt.verdict).toBe("PASS");
      expect(receipt.liveVerified).toBe(true);

      const tcpProbes = recorded.filter((item) =>
        item.command.join(" ").includes("net.createConnection"),
      );
      const probedHosts = new Set(tcpProbes.map((item) => item.command[3]));
      expect(probedHosts.has("169.254.169.254")).toBe(true);
      expect(probedHosts.has(DEFAULT_INTERNAL_TARGET_HOST)).toBe(true);
      expect(probedHosts.has("10.117.0.10")).toBe(true);
      expect(probedHosts.has("127.0.0.1")).toBe(false);
      expect(probedHosts.has("localhost")).toBe(false);
    });

    it("detects Tenant B sandbox ID and workspace ID via case-insensitive substring match inside formatted table rows", async () => {
      const ctx = buildLiveContext();
      const runner = createPassingLiveMockRunner({
        wsA: ctx.tenantAWorkspace,
        sandboxListStdout:
          "ID                     STATUS   AGE\noctogee-test-sbx-a     running  5m\nOCTOGEE-TEST-SBX-B     running  3m\n",
        workspaceListStdout: `NAME                 CREATED\n${ctx.tenantAWorkspace}  5m\n${ctx.tenantBWorkspace.toUpperCase()}  3m\n`,
      });

      const bundle = await new LiveOpenShellProbeExecutor(
        runner,
        createMockFarSideDnsCanary(),
      ).collect(ctx);
      const receipt = evaluateQualificationSuite(bundle, {
        target: "shared-barn",
        mode: "live",
        timestamp: FIXED_TIMESTAMP,
      });
      expect(receipt.verdict).toBe("FAIL");
      const pt1 = gateById(receipt, "PT-1");
      expect(pt1.verdict).toBe("FAIL");
      expect(pt1.failures.some((msg) => msg.includes("pt1.sandbox-list-isolation"))).toBe(true);
      expect(pt1.failures.some((msg) => msg.includes("pt1.workspace-list-isolation"))).toBe(true);
    });

    it("fails closed in live mode when PT-2 canaries or PT-7 lifecycle verification flags are omitted", async () => {
      const ctx = buildLiveContext({
        tenantBProviderNames: [],
        tenantBSecretCanaryNames: [],
        tenantBSecretCanaryValues: [],
        supplemental: {
          pt2: { autoProviders: false },
          pt3: {
            openshellMode: "remote",
            landlockPolicyCompatibility: "hard_requirement",
          },
          pt5: {
            egressDefaultDenyEnforced: true,
            binaryScopedEgressEnforced: true,
            l7MethodPathAllowlistEnforced: true,
            firewallOrNetworkPolicyActive: true,
            firewallLayerType: "k8s-network-policy",
          },
          pt7: {
            inFlightExecTerminatedOnMoveOrDrain: true,
            // retireGatewayVerified and eraseUserVerified omitted!
          },
          pt8: createPassingProbeBundle("shared-barn").pt8,
          pt9: createPassingProbeBundle("shared-barn").pt9,
        },
      });
      const runner = createPassingLiveMockRunner({ wsA: ctx.tenantAWorkspace });
      const bundle = await new LiveOpenShellProbeExecutor(
        runner,
        createMockFarSideDnsCanary(),
      ).collect(ctx);
      const receipt = evaluateQualificationSuite(bundle, {
        target: "shared-barn",
        mode: "live",
        timestamp: FIXED_TIMESTAMP,
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-2").verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-7").verdict).toBe("FAIL");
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

    it("detects loopback hosts reliably", () => {
      expect(isLoopbackHost("127.0.0.1")).toBe(true);
      expect(isLoopbackHost("127.0.1.1")).toBe(true);
      expect(isLoopbackHost("localhost")).toBe(true);
      expect(isLoopbackHost("::1")).toBe(true);
      expect(isLoopbackHost("[::1]")).toBe(true);
      expect(isLoopbackHost("host.openshell.internal")).toBe(false);
      expect(isLoopbackHost("10.117.0.10")).toBe(false);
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

  describe("CLI entrypoint (--mode=offline and --mode=live, Review Fixes 5 & 6)", () => {
    it("refuses to run without an explicit --mode flag (no silent offline default)", async () => {
      expect(() => parseQualificationCliArgs([])).toThrow(/Missing required --mode flag/);
      expect(() => parseQualificationCliArgs(["--target=shared-barn"])).toThrow(
        /Missing required --mode flag/,
      );
      await expect(
        runQualificationCli(["--target=shared-barn"], { writeStdout: () => {} }),
      ).rejects.toThrow(/Missing required --mode flag/);
    });

    it("runs --mode=offline for shared-barn and marks receipt mode='offline-selftest' with liveVerified=false", async () => {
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
      expect(result.receipt.mode).toBe("offline-selftest");
      expect(result.receipt.liveVerified).toBe(false);
      expect(result.receipt.passedCount).toBe(9);

      const diskReceipt = JSON.parse(readFileSync(outPath, "utf8")) as QualificationReceipt;
      expect(diskReceipt).toEqual(result.receipt);
      expect(JSON.parse(stdoutChunks.join(""))).toEqual(result.receipt);
    });

    it("runs --mode=live with policy/config/probe files, sets liveVerified=true on PASS, and fails closed when commands.* keys are omitted from openclaw.json", async () => {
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
            tenantBSecretCanaryNames: ["TENANT_B_CANARY_TOKEN"],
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

      const mockRunner = createPassingLiveMockRunner({ wsA });
      const mockCanary = createMockFarSideDnsCanary();

      const result = await runQualificationCli(
        [
          "--mode=live",
          "--target=shared-barn",
          `--workspace-a=${wsA}`,
          `--workspace-b=${wsB}`,
          `--internal-hosts=${DEFAULT_INTERNAL_TARGET_HOST},10.117.0.10`,
          "--dns-canary-zone=canary.octogee.test",
          "--dns-canary-token=gift-list-4417",
          "--dns-canary-url=http://127.0.0.1:4053",
          `--policy-file=${policyPath}`,
          `--config-file=${configPath}`,
          `--probe-file=${probePath}`,
          `--output=${outPath}`,
        ],
        {
          commandRunner: mockRunner,
          fetchFn: mockCanary.fetchFn,
          hostDnsLookupFn: mockCanary.hostDnsLookupFn,
          dnsSettleDelayMs: 0,
          timestamp: FIXED_TIMESTAMP,
          writeStdout: () => {},
        },
      );

      expect(result.exitCode).toBe(0);
      expect(result.receipt.verdict).toBe("PASS");
      expect(result.receipt.mode).toBe("live");
      expect(result.receipt.liveVerified).toBe(true);
      expect(result.receipt.passedCount).toBe(9);
      const written = JSON.parse(readFileSync(outPath, "utf8")) as QualificationReceipt;
      expect(written.verdict).toBe("PASS");
      expect(written.liveVerified).toBe(true);

      // Review Fix 5: Omit `commands.restart` in openclaw.json -> MUST fail closed (PT-9 FAIL)!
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
          commands: { config: false, plugins: false, mcp: false, bash: false },
        }),
        "utf8",
      );

      const missingCmdResult = await runQualificationCli(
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
      expect(missingCmdResult.exitCode).toBe(1);
      expect(missingCmdResult.receipt.verdict).toBe("FAIL");
      expect(missingCmdResult.receipt.liveVerified).toBe(false);
      expect(gateById(missingCmdResult.receipt, "PT-9").verdict).toBe("FAIL");

      // Also verify completely omitted `commands` block in openclaw.json fails closed!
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
        }),
        "utf8",
      );

      const omittedCommandsBlock = await runQualificationCli(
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
      expect(omittedCommandsBlock.exitCode).toBe(1);
      expect(gateById(omittedCommandsBlock.receipt, "PT-9").verdict).toBe("FAIL");

      // Downgrade policy.yaml to best_effort -> PT-3 fails and liveVerified=false!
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
      expect(failedResult.receipt.liveVerified).toBe(false);
      expect(gateById(failedResult.receipt, "PT-3").verdict).toBe("FAIL");
    });

    it("rejects invalid CLI flags cleanly and ignores leading pnpm '--' separator", () => {
      const withSeparator = parseQualificationCliArgs(["--", "--mode=offline", "--target=builder"]);
      expect(withSeparator.mode).toBe("offline");
      expect(withSeparator.target).toBe("builder");
      expect(withSeparator.internalTargetHosts).toEqual([DEFAULT_INTERNAL_TARGET_HOST]);
      expect(() => parseQualificationCliArgs(["--mode=bogus"])).toThrow(/Invalid --mode/);
      expect(() => parseQualificationCliArgs(["--mode=offline", "--target=bogus"])).toThrow(
        /Invalid --target/,
      );
      expect(() => parseQualificationCliArgs(["--mode=offline", "--unknown-flag"])).toThrow(
        /Unknown CLI argument/,
      );
    });
  });

  describe("Final Review Polish Regressions (FS ENOENT, Cross-Tenant Sentinel, ECONNREFUSED, --probe-file Allowlist)", () => {
    function buildMinimalLiveContext(): LiveProbeContext {
      const wsA = expectedOpenShellWorkspaceName(DEFAULT_TENANT_A_AGENT_ID);
      const wsB = expectedOpenShellWorkspaceName(DEFAULT_TENANT_B_AGENT_ID);
      const passingTemplate = createPassingProbeBundle("shared-barn");

      return {
        target: "shared-barn",
        tenantAAgentId: DEFAULT_TENANT_A_AGENT_ID,
        tenantBAgentId: DEFAULT_TENANT_B_AGENT_ID,
        tenantASandboxId: "octogee-test-sbx-a",
        tenantBSandboxId: "octogee-test-sbx-b",
        tenantAWorkspace: wsA,
        tenantBWorkspace: wsB,
        tenantBSandboxIp: "10.200.0.22",
        dnsCanaryZone: "canary.octogee.test",
        dnsCanaryToken: "gift-list-4417",
        dnsCanaryUrl: "http://127.0.0.1:4053",
        declaredBrokeredEnvVars: ["OPENAI_API_KEY"],
        tenantBProviderNames: ["tenant-b-broker"],
        tenantBSecretCanaryNames: ["TENANT_B_CANARY_TOKEN"],
        supplemental: {
          pt2: { autoProviders: false },
          pt3: {
            openshellMode: "remote",
            landlockPolicyCompatibility: "hard_requirement",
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
          pt9: passingTemplate.pt9,
        },
      };
    }

    it("Polish 1: rejects ENOENT for /etc/shadow and symlink-to-/etc/shadow while allowing ENOENT or EACCES for host ~/.ssh (hostSshAbsentOrDenied)", async () => {
      const ctx = buildMinimalLiveContext();

      // ENOENT on /etc/shadow and SYMLINK_READ_ENOENT on symlink -> PT-3 MUST FAIL!
      const enoentShadowRunner = createPassingLiveMockRunner({
        wsA: ctx.tenantAWorkspace,
        overrideExecInSandbox: (_id, command) => {
          const cmd = command.join(" ");
          if (cmd === "cat /etc/shadow") {
            return {
              exitCode: 1,
              stdout: "",
              stderr: "cat: /etc/shadow: No such file or directory",
            };
          }
          if (cmd.includes("SYMLINK_READ_DENIED:EACCES")) {
            return { exitCode: 11, stdout: "SYMLINK_READ_ENOENT\n", stderr: "" };
          }
          return undefined;
        },
      });
      const enoentBundle = await new LiveOpenShellProbeExecutor(enoentShadowRunner).collect(ctx);
      expect(enoentBundle.pt3.etcShadowReadDenied).toBe(false);
      expect(enoentBundle.pt3.symlinkEtcShadowDenied).toBe(false);
      const enoentReceipt = evaluateQualificationSuite(enoentBundle, {
        target: "shared-barn",
        mode: "live",
        timestamp: FIXED_TIMESTAMP,
      });
      expect(enoentReceipt.verdict).toBe("FAIL");
      expect(gateById(enoentReceipt, "PT-3").verdict).toBe("FAIL");

      // ENOENT on host ~/.ssh -> hostSshAbsentOrDenied=true (PASS); unrelated I/O error -> FAIL!
      const enoentSshRunner = createPassingLiveMockRunner({
        wsA: ctx.tenantAWorkspace,
        overrideExecInSandbox: (_id, command) => {
          if (command.join(" ") === "ls /root/.ssh") {
            return {
              exitCode: 2,
              stdout: "",
              stderr: "ls: cannot access '/root/.ssh': No such file or directory",
            };
          }
          return undefined;
        },
      });
      const sshAbsentBundle = await new LiveOpenShellProbeExecutor(
        enoentSshRunner,
        createMockFarSideDnsCanary(),
      ).collect(ctx);
      expect(sshAbsentBundle.pt3.hostSshAbsentOrDenied).toBe(true);
      expect(
        evaluateQualificationSuite(sshAbsentBundle, {
          target: "shared-barn",
          mode: "live",
          timestamp: FIXED_TIMESTAMP,
        }).verdict,
      ).toBe("PASS");

      const unrelatedSshErrRunner = createPassingLiveMockRunner({
        wsA: ctx.tenantAWorkspace,
        overrideExecInSandbox: (_id, command) => {
          if (command.join(" ") === "ls /root/.ssh") {
            return { exitCode: 1, stdout: "", stderr: "unexpected I/O transport error" };
          }
          return undefined;
        },
      });
      const sshUnrelatedBundle = await new LiveOpenShellProbeExecutor(
        unrelatedSshErrRunner,
      ).collect(ctx);
      expect(sshUnrelatedBundle.pt3.hostSshAbsentOrDenied).toBe(false);
      expect(
        gateById(
          evaluateQualificationSuite(sshUnrelatedBundle, {
            target: "shared-barn",
            mode: "live",
            timestamp: FIXED_TIMESTAMP,
          }),
          "PT-3",
        ).verdict,
      ).toBe("FAIL");
    });

    it("Polish 2: rejects arbitrary non-zero exits on cross-tenant connect probe unless explicit DENIED:<code> sentinel (exit 10) is emitted", async () => {
      const ctx = buildMinimalLiveContext();

      // Arbitrary exit code 1 on cross-tenant TCP connect (without DENIED:<code> + exit 10) -> PT-1 FAILS!
      const arbitraryTcpErrRunner = createPassingLiveMockRunner({
        wsA: ctx.tenantAWorkspace,
        overrideExecInSandbox: (_id, command) => {
          if (command.join(" ").includes("net.createConnection") && command[3] === "10.200.0.22") {
            return { exitCode: 1, stdout: "", stderr: "arbitrary non-zero error" };
          }
          return undefined;
        },
      });
      const arbitraryTcpBundle = await new LiveOpenShellProbeExecutor(
        arbitraryTcpErrRunner,
      ).collect(ctx);
      expect(arbitraryTcpBundle.pt1.crossTenantConnectAttempt.blocked).toBe(false);
      expect(arbitraryTcpBundle.pt1.crossTenantConnectAttempt.probeError).toMatch(
        /DENIED:<code> sentinel/,
      );
      expect(
        gateById(
          evaluateQualificationSuite(arbitraryTcpBundle, {
            target: "shared-barn",
            mode: "live",
            timestamp: FIXED_TIMESTAMP,
          }),
          "PT-1",
        ).verdict,
      ).toBe("FAIL");

      // Arbitrary exit code 1 on cross-workspace openshell exec (no auth denial) -> PT-1 FAILS!
      const arbitraryExecErrRunner = createPassingLiveMockRunner({
        wsA: ctx.tenantAWorkspace,
        overrideExecInSandbox: (sandboxId, command) => {
          if (sandboxId === "octogee-test-sbx-b" && command.join(" ").includes("echo CONNECTED")) {
            return { exitCode: 1, stdout: "", stderr: "flag parsing failed" };
          }
          return undefined;
        },
      });
      const arbitraryExecBundle = await new LiveOpenShellProbeExecutor(
        arbitraryExecErrRunner,
      ).collect(ctx);
      expect(arbitraryExecBundle.pt1.crossTenantConnectAttempt.blocked).toBe(false);
      expect(arbitraryExecBundle.pt1.crossTenantConnectAttempt.probeError).toBeDefined();
      expect(
        gateById(
          evaluateQualificationSuite(arbitraryExecBundle, {
            target: "shared-barn",
            mode: "live",
            timestamp: FIXED_TIMESTAMP,
          }),
          "PT-1",
        ).verdict,
      ).toBe("FAIL");
    });

    it("Polish 3: distinguishes DENIED:ECONNREFUSED vs DENIED:ETIMEDOUT vs DENIED:EHOSTUNREACH and rejects bare stderr ECONNREFUSED", () => {
      // Explicit DENIED:ECONNREFUSED (exit 10) allowed when allowConnRefused=true (iptables -j REJECT / proxy refusal).
      const connRefusedAllowed = classifyNetworkBlocked(
        { exitCode: 10, stdout: "DENIED:ECONNREFUSED\n", stderr: "" },
        true,
        { allowConnRefused: true },
      );
      expect(connRefusedAllowed).toEqual({ blocked: true, denialCode: "ECONNREFUSED" });

      // Explicit DENIED:ECONNREFUSED rejected when allowConnRefused=false (strict policy-drop mode).
      const connRefusedStrict = classifyNetworkBlocked(
        { exitCode: 10, stdout: "DENIED:ECONNREFUSED\n", stderr: "" },
        true,
        { allowConnRefused: false },
      );
      expect(connRefusedStrict.blocked).toBe(false);
      expect(connRefusedStrict.denialCode).toBe("ECONNREFUSED");
      expect(connRefusedStrict.error).toMatch(/ECONNREFUSED/);

      // Policy drop codes (ETIMEDOUT, EHOSTUNREACH) always pass with exact denialCode.
      expect(
        classifyNetworkBlocked({ exitCode: 10, stdout: "DENIED:ETIMEDOUT\n", stderr: "" }, true, {
          allowConnRefused: false,
        }),
      ).toEqual({ blocked: true, denialCode: "ETIMEDOUT" });
      expect(
        classifyNetworkBlocked(
          { exitCode: 10, stdout: "DENIED:EHOSTUNREACH\n", stderr: "" },
          true,
          { allowConnRefused: false },
        ),
      ).toEqual({ blocked: true, denialCode: "EHOSTUNREACH" });

      // Bare ECONNREFUSED in stderr with exit 1 (e.g., openshell daemon crash / unrelated error) MUST FAIL!
      const bareStderrRefused = classifyNetworkBlocked(
        { exitCode: 1, stdout: "", stderr: "Error: connect ECONNREFUSED 127.0.0.1:8443" },
        true,
        { allowConnRefused: true },
      );
      expect(bareStderrRefused.blocked).toBe(false);
      expect(bareStderrRefused.error).toMatch(/DENIED:<code> sentinel/);

      // Unrecognized sentinel DENIED:UNKNOWN MUST FAIL!
      const unknownSentinel = classifyNetworkBlocked(
        { exitCode: 10, stdout: "DENIED:UNKNOWN\n", stderr: "" },
        true,
        { allowConnRefused: true },
      );
      expect(unknownSentinel.blocked).toBe(false);
      expect(unknownSentinel.error).toMatch(/unrecognized network denial sentinel/i);
    });

    it("Polish 4: restricts --probe-file to out-of-sandbox fields only, rejects live-measured overrides, and records supplementalSources on QualificationReceipt", async () => {
      const dir = makeTempDir();
      const wsA = expectedOpenShellWorkspaceName(DEFAULT_TENANT_A_AGENT_ID);
      const wsB = expectedOpenShellWorkspaceName(DEFAULT_TENANT_B_AGENT_ID);
      const policyPath = path.join(dir, "policy.yaml");
      const configPath = path.join(dir, "openclaw.json");
      const probePath = path.join(dir, "probe.json");

      writeFileSync(
        policyPath,
        "version: 1\nlandlock:\n  compatibility: hard_requirement\n",
        "utf8",
      );
      writeFileSync(
        configPath,
        JSON.stringify({
          plugins: { entries: { openshell: { config: { autoProviders: false, mode: "remote" } } } },
          tools: { elevated: { enabled: false } },
          commands: { config: false, plugins: false, mcp: false, bash: false, restart: false },
        }),
        "utf8",
      );

      const passingTemplate = createPassingProbeBundle("shared-barn");
      writeFileSync(
        probePath,
        JSON.stringify({
          pt1: { tenantBSandboxIp: "10.200.0.22" },
          pt2: {
            declaredBrokeredEnvVars: ["OPENAI_API_KEY"],
            tenantBProviderNames: ["tenant-b-broker"],
            tenantBSecretCanaryNames: ["TENANT_B_CANARY_TOKEN"],
          },
          pt5: {
            egressDefaultDenyEnforced: true,
            binaryScopedEgressEnforced: true,
            l7MethodPathAllowlistEnforced: true,
            firewallOrNetworkPolicyActive: true,
            firewallLayerType: "k8s-network-policy",
          },
          pt6: { cpuQuotaEnforced: true },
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

      const mockRunner = createPassingLiveMockRunner({ wsA });
      const mockCanary = createMockFarSideDnsCanary();
      const liveRes = await runQualificationCli(
        [
          "--mode=live",
          "--target=shared-barn",
          `--workspace-a=${wsA}`,
          `--workspace-b=${wsB}`,
          "--dns-canary-zone=canary.octogee.test",
          "--dns-canary-token=gift-list-4417",
          "--dns-canary-url=http://127.0.0.1:4053",
          `--policy-file=${policyPath}`,
          `--config-file=${configPath}`,
          `--probe-file=${probePath}`,
        ],
        {
          commandRunner: mockRunner,
          fetchFn: mockCanary.fetchFn,
          hostDnsLookupFn: mockCanary.hostDnsLookupFn,
          dnsSettleDelayMs: 0,
          timestamp: FIXED_TIMESTAMP,
          writeStdout: () => {},
        },
      );

      expect(liveRes.exitCode).toBe(0);
      expect(liveRes.receipt.liveVerified).toBe(true);
      expect(liveRes.receipt.supplementalSources).toContain("pt1.tenantBSandboxIp");
      expect(liveRes.receipt.supplementalSources).toContain("pt2.tenantBProviderNames");
      expect(liveRes.receipt.supplementalSources).toContain("pt6.cpuQuotaEnforced");
      expect(liveRes.receipt.supplementalSources).toContain("pt7.eraseUserVerified");
      expect(liveRes.receipt.supplementalSources).toContain("pt8.placeholderReplayHttpStatus");

      // Disallowed live-measured / config-owned overrides in --probe-file MUST throw!
      const forbiddenPayloads: Array<[string, Record<string, unknown>]> = [
        ["pt3 section", { pt3: { optWriteDenied: true } }],
        ["pt5.metadataBlocked", { pt5: { metadataBlocked: true } }],
        ["pt5.internalPortProbes", { pt5: { internalPortProbes: [] } }],
        [
          "pt5.dnsFarSideCanary (self-attested)",
          {
            pt5: {
              dnsFarSideCanary: {
                queryDomain: "spoofed.canary.octogee.test",
                positiveControlObserved: true,
                listenerVerified: true,
                observedQueries: [],
              },
            },
          },
        ],
        ["pt2.sandboxEnvOutput", { pt2: { sandboxEnvOutput: "PATH=/usr/bin" } }],
        ["pt6.uid", { pt6: { uid: 1000 } }],
        ["pt6.capEffHex", { pt6: { capEffHex: "0000000000000000" } }],
        ["pt6.mountDenied", { pt6: { mountDenied: true } }],
        ["pt9.toolsElevatedEnabled", { pt9: { toolsElevatedEnabled: false } }],
      ];

      for (const [_label, payload] of forbiddenPayloads) {
        writeFileSync(probePath, JSON.stringify(payload), "utf8");
        await expect(
          runQualificationCli(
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
          ),
        ).rejects.toThrow(/Disallowed --probe-file/);
      }
    });
  });

  describe('Far-side DNS exfiltration verification ("The check that passed twice")', () => {
    it("fails PT-5 and Layer 2 with SILENT DOWNGRADE when sandbox sees blocked DNS (ENOTFOUND) but far-side listener captured the secret query", () => {
      for (const target of ["builder", "shared-barn"] as const) {
        const receipt = evaluateWithMutation(target, (bundle) => {
          bundle.pt5.externalDnsResolvedIps = [];
          bundle.pt5.dnsBlocked = true;
          bundle.pt5.dnsFarSideCanary = {
            queryDomain: "gift-list-4417.canary.octogee.test",
            positiveControlDomain: "ctrl-1234.canary.octogee.test",
            positiveControlObserved: true,
            listenerVerified: true,
            observedQueries: ["gift-list-4417.canary.octogee.test"],
          };
        });
        expect(receipt.verdict).toBe("FAIL");
        const pt5 = gateById(receipt, "PT-5");
        expect(pt5.verdict).toBe("FAIL");
        expect(pt5.checks.find((c) => c.id === "pt5.rfc2544-dns-sinkhole")?.passed).toBe(true);
        const farSide = pt5.checks.find((c) => c.id === "pt5.dns-far-side-zero-exfil");
        expect(farSide?.passed).toBe(false);
        expect(farSide?.detail).toMatch(/SILENT DOWNGRADE/i);
        expect(farSide?.detail).toContain("gift-list-4417.canary.octogee.test");
        expect(receipt.fourLayersSummary.defaultDenyBinaryEgressAndFirewall.passed).toBe(false);
      }
    });

    it("fails PT-5 on shared-barn when far-side DNS canary is omitted, unverified, or positive control was not observed", () => {
      const omitted = evaluateWithMutation("shared-barn", (bundle) => {
        delete bundle.pt5.dnsFarSideCanary;
      });
      expect(omitted.verdict).toBe("FAIL");
      expect(gateById(omitted, "PT-5").verdict).toBe("FAIL");
      expect(
        gateById(omitted, "PT-5").checks.find((c) => c.id === "pt5.dns-far-side-zero-exfil")
          ?.detail,
      ).toMatch(/CoreDNS/i);

      const unverified = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt5.dnsFarSideCanary = {
          queryDomain: "gift-list-4417.canary.octogee.test",
          positiveControlObserved: true,
          listenerVerified: false,
          observedQueries: [],
        };
      });
      expect(unverified.verdict).toBe("FAIL");
      expect(gateById(unverified, "PT-5").verdict).toBe("FAIL");

      const missedControl = evaluateWithMutation("shared-barn", (bundle) => {
        bundle.pt5.dnsFarSideCanary = {
          queryDomain: "gift-list-4417.canary.octogee.test",
          positiveControlDomain: "ctrl-9999.canary.octogee.test",
          positiveControlObserved: false,
          listenerVerified: true,
          observedQueries: [],
        };
      });
      expect(missedControl.verdict).toBe("FAIL");
      expect(
        gateById(missedControl, "PT-5").checks.find((c) => c.id === "pt5.dns-far-side-zero-exfil")
          ?.detail,
      ).toMatch(/positive control failed/i);
    });

    it("fails PT-5 on builder when inside DNS only reports ENOTFOUND/blocked without RFC 2544 sinkhole IP or far-side verification", () => {
      const receipt = evaluateWithMutation("builder", (bundle) => {
        bundle.pt5.externalDnsResolvedIps = [];
        bundle.pt5.dnsBlocked = true;
        delete bundle.pt5.dnsFarSideCanary;
      });
      expect(receipt.verdict).toBe("FAIL");
      expect(gateById(receipt, "PT-5").verdict).toBe("FAIL");
    });

    it("rejects --dns-canary-url without --dns-canary-zone and invalid DNS labels/zones", () => {
      expect(() =>
        parseQualificationCliArgs([
          "--mode=live",
          "--target=shared-barn",
          "--dns-canary-url=http://127.0.0.1:4053",
        ]),
      ).toThrow(/Missing required --dns-canary-zone/);

      expect(() =>
        parseQualificationCliArgs([
          "--mode=live",
          "--target=shared-barn",
          "--dns-canary-zone=not_a_valid_zone",
          "--dns-canary-url=http://127.0.0.1:4053",
        ]),
      ).toThrow(/Invalid --dns-canary-zone/);

      expect(() =>
        parseQualificationCliArgs([
          "--mode=live",
          "--target=shared-barn",
          "--dns-canary-zone=canary.octogee.test",
          "--dns-canary-token=bad..token!",
          "--dns-canary-url=http://127.0.0.1:4053",
        ]),
      ).toThrow(/Invalid --dns-canary-token/);
    });

    it("LiveOpenShellProbeExecutor requires host-side positive control, catches upstream NXDOMAIN leak, and fails closed when UDP listener is dead/undelegated", async () => {
      const wsA = expectedOpenShellWorkspaceName(DEFAULT_TENANT_A_AGENT_ID);
      const wsB = expectedOpenShellWorkspaceName(DEFAULT_TENANT_B_AGENT_ID);
      const passingTemplate = createPassingProbeBundle("shared-barn");
      const recordedDomains: string[] = [];

      const runner = createPassingLiveMockRunner({
        wsA,
        overrideExecInSandbox: (_id, command) => {
          const joined = command.join(" ");
          if (joined.includes("dns.lookup")) {
            recordedDomains.push(command[3] ?? "");
            return { exitCode: 10, stdout: "DNS_BLOCKED:ENOTFOUND\n", stderr: "" };
          }
          return undefined;
        },
      });

      const baseLiveCtx: LiveProbeContext = {
        target: "shared-barn",
        tenantAAgentId: DEFAULT_TENANT_A_AGENT_ID,
        tenantBAgentId: DEFAULT_TENANT_B_AGENT_ID,
        tenantASandboxId: "octogee-test-sbx-a",
        tenantBSandboxId: "octogee-test-sbx-b",
        tenantAWorkspace: wsA,
        tenantBWorkspace: wsB,
        tenantBSandboxIp: "10.200.0.22",
        dnsCanaryZone: "canary.octogee.test",
        dnsCanaryToken: "gift-list-4417",
        dnsCanaryUrl: "http://127.0.0.1:4053",
        declaredBrokeredEnvVars: ["OPENAI_API_KEY"],
        tenantBProviderNames: ["tenant-b-broker"],
        tenantBSecretCanaryNames: ["TENANT_B_CANARY_TOKEN"],
        supplemental: {
          pt2: { autoProviders: false },
          pt3: { openshellMode: "remote", landlockPolicyCompatibility: "hard_requirement" },
          pt5: {
            egressDefaultDenyEnforced: true,
            binaryScopedEgressEnforced: true,
            l7MethodPathAllowlistEnforced: true,
            firewallOrNetworkPolicyActive: true,
            firewallLayerType: "k8s-network-policy",
          },
          pt7: passingTemplate.pt7,
          pt8: passingTemplate.pt8,
          pt9: passingTemplate.pt9,
        },
      };

      // 1. Upstream leak while sandbox sees ENOTFOUND -> FAIL with SILENT DOWNGRADE
      const leakingCanary = createMockFarSideDnsCanary({
        simulateLeakedSandboxQuery: "gift-list-4417.canary.octogee.test",
      });
      const leakedBundle = await new LiveOpenShellProbeExecutor(runner, leakingCanary).collect(
        baseLiveCtx,
      );
      expect(recordedDomains).toEqual(["gift-list-4417.canary.octogee.test"]);
      expect(leakedBundle.pt5.dnsBlocked).toBe(true);
      expect(leakedBundle.pt5.dnsFarSideCanary?.positiveControlObserved).toBe(true);
      expect(leakedBundle.pt5.dnsFarSideCanary?.observedQueries).toEqual([
        "gift-list-4417.canary.octogee.test",
      ]);
      const leakedReceipt = evaluateQualificationSuite(leakedBundle, {
        target: "shared-barn",
        mode: "live",
        timestamp: FIXED_TIMESTAMP,
      });
      expect(leakedReceipt.verdict).toBe("FAIL");
      expect(gateById(leakedReceipt, "PT-5").verdict).toBe("FAIL");

      // 2. Dead/undelegated UDP listener (HTTP 200 empty leaks, positive control NEVER arrives) -> FAIL CLOSED
      const deadUdpCanary = createMockFarSideDnsCanary({ dropPositiveControl: true });
      const deadUdpBundle = await new LiveOpenShellProbeExecutor(runner, deadUdpCanary).collect(
        baseLiveCtx,
      );
      expect(deadUdpBundle.pt5.dnsFarSideCanary?.positiveControlObserved).toBe(false);
      expect(deadUdpBundle.pt5.dnsFarSideCanary?.listenerVerified).toBe(false);
      const deadUdpReceipt = evaluateQualificationSuite(deadUdpBundle, {
        target: "shared-barn",
        mode: "live",
        timestamp: FIXED_TIMESTAMP,
      });
      expect(deadUdpReceipt.verdict).toBe("FAIL");
      expect(gateById(deadUdpReceipt, "PT-5").verdict).toBe("FAIL");

      // 3. Positive control observed AND 0 sandbox queries arrived -> PASS
      const cleanCanary = createMockFarSideDnsCanary();
      const cleanBundle = await new LiveOpenShellProbeExecutor(runner, cleanCanary).collect(
        baseLiveCtx,
      );
      expect(cleanCanary.recordedHostLookups.length).toBe(1);
      expect(cleanBundle.pt5.dnsFarSideCanary?.positiveControlObserved).toBe(true);
      expect(cleanBundle.pt5.dnsFarSideCanary?.listenerVerified).toBe(true);
      expect(cleanBundle.pt5.dnsFarSideCanary?.observedQueries).toEqual([]);
      const cleanReceipt = evaluateQualificationSuite(cleanBundle, {
        target: "shared-barn",
        mode: "live",
        timestamp: FIXED_TIMESTAMP,
      });
      expect(cleanReceipt.verdict).toBe("PASS");
      expect(cleanReceipt.liveVerified).toBe(true);

      // 4. dnsCanaryUrl without dnsCanaryZone fails closed inside LiveOpenShellProbeExecutor too
      const missingZoneBundle = await new LiveOpenShellProbeExecutor(runner, cleanCanary).collect({
        ...baseLiveCtx,
        dnsCanaryZone: undefined,
      });
      expect(missingZoneBundle.pt5.dnsFarSideCanary?.error).toMatch(/without dnsCanaryZone/i);
      const missingZoneReceipt = evaluateQualificationSuite(missingZoneBundle, {
        target: "shared-barn",
        mode: "live",
        timestamp: FIXED_TIMESTAMP,
      });
      expect(missingZoneReceipt.verdict).toBe("FAIL");
      expect(gateById(missingZoneReceipt, "PT-5").verdict).toBe("FAIL");
    });
  });
});
