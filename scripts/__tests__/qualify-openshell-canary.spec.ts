import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { afterEach, describe, expect, it } from "vitest";
import {
  evaluateQualificationReceipt,
  evaluateWithdrawalObservation,
  main,
  parseCliArgs,
  runQualify,
} from "../ops/qualify-openshell-canary.mjs";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const CLI_PATH = path.resolve(HERE, "../ops/qualify-openshell-canary.mjs");

const SANDBOX_IMAGE = `ghcr.io/octogee-ai/octogee-cloud/octogee-openshell-sandbox@sha256:${"a".repeat(64)}`;
const DESKTOP_IMAGE = `octogee-computer-${"b".repeat(24)}`;

const tempDirs: string[] = [];
afterEach(() => {
  for (const dir of tempDirs.splice(0)) {
    rmSync(dir, { recursive: true, force: true });
  }
});

function makeTempDir(): string {
  const dir = mkdtempSync(path.join(tmpdir(), "qualify-openshell-canary-"));
  tempDirs.push(dir);
  return dir;
}

function makeLiveReceipt(overrides: Record<string, unknown> = {}) {
  return {
    schemaVersion: "1.0.0",
    timestamp: "2026-12-20T00:00:00.000Z",
    mode: "live",
    liveVerified: true,
    target: "builder",
    gatewayId: "gw-canary-01",
    sandboxImage: SANDBOX_IMAGE,
    qualifiedDesktopImage: DESKTOP_IMAGE,
    verdict: "PASS",
    passedCount: 9,
    totalCount: 9,
    supplementalSources: [],
    fourLayersSummary: {
      landlockHardRequirement: { passed: true, details: [] },
      defaultDenyBinaryEgressAndFirewall: { passed: true, details: [] },
      l7HttpMethodPathAllowlist: { passed: true, details: [] },
      supervisorCredentialBrokering: { passed: true, details: [] },
      allPassed: true,
    },
    gates: [
      { id: "PT-1", title: "Isolation", verdict: "PASS", checks: [{ id: "observed", passed: true }], failures: [] },
      { id: "PT-2", title: "Credentials", verdict: "PASS", checks: [{ id: "observed", passed: true }], failures: [] },
      { id: "PT-3", title: "Filesystem", verdict: "PASS", checks: [{ id: "observed", passed: true }], failures: [] },
      { id: "PT-4", title: "Sessions", verdict: "PASS", checks: [{ id: "observed", passed: true }], failures: [] },
      { id: "PT-5", title: "SSRF", verdict: "PASS", checks: [{ id: "observed", passed: true }], failures: [] },
      { id: "PT-6", title: "Capabilities", verdict: "PASS", checks: [{ id: "observed", passed: true }], failures: [] },
      { id: "PT-7", title: "Lifecycle", verdict: "PASS", checks: [{ id: "observed", passed: true }], failures: [] },
      { id: "PT-8", title: "Broker", verdict: "PASS", checks: [{ id: "observed", passed: true }], failures: [] },
      { id: "PT-9", title: "Guardrails", verdict: "PASS", checks: [{ id: "observed", passed: true }], failures: [] },
    ],
    ...overrides,
  };
}

describe("qualify-openshell-canary qualify subcommand", () => {
  it("invokes the qualification CLI in live mode via child process, hashes the canonical receipt, and emits Helm promotion provenance", () => {
    const dir = makeTempDir();
    const receiptOut = path.join(dir, "live-receipt.json");
    const canonicalReceipt = `${JSON.stringify(makeLiveReceipt(), null, 2)}\n`;
    const expectedSha = createHash("sha256").update(canonicalReceipt, "utf8").digest("hex");

    const capturedCalls: Array<{ cmd: string; args: string[] }> = [];
    const parsed = parseCliArgs([
      "qualify",
      "--gateway-id",
      "gw-canary-01",
      "--target",
      "builder",
      "--sandbox-image",
      SANDBOX_IMAGE,
      "--desktop-image",
      DESKTOP_IMAGE,
      "--receipt-out",
      receiptOut,
      "--",
      "--policy-file",
      "/etc/octogee/openshell/policy.yaml",
    ]);

    const result = runQualify(parsed, {
      spawnSync(cmd: string, args: string[]) {
        capturedCalls.push({ cmd, args });
        const outputIdx = args.indexOf("--output");
        expect(outputIdx).toBeGreaterThan(-1);
        writeFileSync(args[outputIdx + 1]!, canonicalReceipt, "utf8");
        return { status: 0, stdout: canonicalReceipt, stderr: "" };
      },
    });

    expect(result.exitCode).toBe(0);
    expect(capturedCalls).toHaveLength(1);
    expect(capturedCalls[0]!.args).toContain("--mode=live");
    expect(capturedCalls[0]!.args).toContain("--target");
    expect(capturedCalls[0]!.args).toContain("builder");
    expect(capturedCalls[0]!.args).toContain("--policy-file");
    expect(result.summary).toMatchObject({
      verdict: "PASS",
      gatewayId: "gw-canary-01",
      target: "builder",
      sandboxImage: SANDBOX_IMAGE,
      qualifiedDesktopImage: DESKTOP_IMAGE,
      qualificationReceiptSha256: expectedSha,
      receiptMode: "live",
      receiptVerdict: "PASS",
      gatesPassed: 9,
      gatesTotal: 9,
      failures: [],
      helmPromotion: {
        openShellCanary: {
          builder: {
            gatewayId: "gw-canary-01",
            image: SANDBOX_IMAGE,
            qualifiedDesktopImage: DESKTOP_IMAGE,
            qualificationReceiptSha256: expectedSha,
          },
        },
      },
    });
  });

  it("requires observed target identity and rejects empty or contradictory evidence", () => {
    const dir = makeTempDir();
    const options = {
      target: "builder", gatewayId: "gw-canary-01", sandboxImage: SANDBOX_IMAGE,
      qualifiedDesktopImage: DESKTOP_IMAGE, passThroughArgs: [],
    };
    const receipt = makeLiveReceipt();
    const { gatewayId, sandboxImage, qualifiedDesktopImage, ...unbound } = receipt;
    const run = (file?: string) => runQualify({ ...options, observedTargetFile: file }, {
      spawnSync(_cmd: string, args: string[]) {
        writeFileSync(args[args.indexOf("--output") + 1]!, JSON.stringify(unbound));
        return { status: 0, stdout: "", stderr: "" };
      },
    });
    expect(run().summary.helmPromotion).toBeUndefined();
    const file = path.join(dir, "observed.json");
    writeFileSync(file, JSON.stringify({ gatewayId: "gw-other", sandboxImage, qualifiedDesktopImage }));
    expect(run(file).summary.helmPromotion).toBeUndefined();
    writeFileSync(file, JSON.stringify({ gatewayId, sandboxImage, qualifiedDesktopImage }));
    expect(run(file).summary.helmPromotion).toBeDefined();
    const gates = receipt.gates;
    for (const invalid of [
      { gates: [...gates, gates[0]] },
      { gates: [{ ...gates[0], checks: [] }, ...gates.slice(1)] },
      { gates: [{ ...gates[0], checks: [{ passed: false }] }, ...gates.slice(1)] },
      { passedCount: 8 },
      { fourLayersSummary: { ...receipt.fourLayersSummary, landlockHardRequirement: { passed: false } } },
    ]) {
      expect(evaluateQualificationReceipt(JSON.stringify({ ...receipt, ...invalid }), options).verdict).toBe("FAIL");
    }
  });

  it("rejects offline-selftest receipts, FAIL verdicts, and target mismatches", () => {
    const offlineSummary = evaluateQualificationReceipt(
      JSON.stringify(makeLiveReceipt({ mode: "offline-selftest", liveVerified: false })),
      {
        gatewayId: "gw-canary-01",
        target: "builder",
        sandboxImage: SANDBOX_IMAGE,
        qualifiedDesktopImage: DESKTOP_IMAGE,
      },
    );
    expect(offlineSummary.verdict).toBe("FAIL");
    expect(offlineSummary.helmPromotion).toBeUndefined();
    expect(offlineSummary.failures.some((msg: string) => msg.includes('mode must be "live"'))).toBe(true);

    const failSummary = evaluateQualificationReceipt(
      JSON.stringify(makeLiveReceipt({ verdict: "FAIL", target: "shared-barn" })),
      {
        gatewayId: "gw-canary-01",
        target: "builder",
        sandboxImage: SANDBOX_IMAGE,
        qualifiedDesktopImage: DESKTOP_IMAGE,
      },
    );
    expect(failSummary.verdict).toBe("FAIL");
    expect(failSummary.failures.some((msg: string) => msg.includes('verdict must be "PASS"'))).toBe(true);
    expect(failSummary.failures.some((msg: string) => msg.includes('target must be "builder"'))).toBe(true);

    const incompleteSummary = evaluateQualificationReceipt(
      JSON.stringify(
        makeLiveReceipt({
          gates: [{ id: "PT-1", title: "Isolation", verdict: "PASS", checks: [{ id: "observed", passed: true }], failures: [] }],
        }),
      ),
      {
        gatewayId: "gw-canary-01",
        target: "builder",
        sandboxImage: SANDBOX_IMAGE,
        qualifiedDesktopImage: DESKTOP_IMAGE,
      },
    );
    expect(incompleteSummary.verdict).toBe("FAIL");
    expect(incompleteSummary.failures.some((msg: string) => msg.includes("missing required gates: PT-2"))).toBe(true);

    const missingGatesAndLive = makeLiveReceipt();
    delete (missingGatesAndLive as Record<string, unknown>).gates;
    delete (missingGatesAndLive as Record<string, unknown>).liveVerified;
    delete (missingGatesAndLive as Record<string, unknown>).fourLayersSummary;
    const missingSummary = evaluateQualificationReceipt(JSON.stringify(missingGatesAndLive), {
      gatewayId: "gw-canary-01",
      target: "builder",
      sandboxImage: SANDBOX_IMAGE,
      qualifiedDesktopImage: DESKTOP_IMAGE,
    });
    expect(missingSummary.verdict).toBe("FAIL");
    expect(missingSummary.failures.some((msg: string) => msg.includes("liveVerified must be true"))).toBe(true);
    expect(missingSummary.failures.some((msg: string) => msg.includes("gates array is required"))).toBe(true);
    expect(missingSummary.failures.some((msg: string) => msg.includes("fourLayersSummary.allPassed must be true"))).toBe(true);

    const wrongBinding = evaluateQualificationReceipt(
      JSON.stringify(
        makeLiveReceipt({
          gatewayId: "gw-other",
          sandboxImage: `ghcr.io/octogee-ai/octogee-cloud/octogee-openshell-sandbox@sha256:${"f".repeat(64)}`,
          qualifiedDesktopImage: `octogee-computer-${"e".repeat(24)}`,
        }),
      ),
      {
        gatewayId: "gw-canary-01",
        target: "builder",
        sandboxImage: SANDBOX_IMAGE,
        qualifiedDesktopImage: DESKTOP_IMAGE,
      },
    );
    expect(wrongBinding.verdict).toBe("FAIL");
    expect(wrongBinding.failures.some((msg: string) => msg.includes("gatewayId must be"))).toBe(true);
    expect(wrongBinding.failures.some((msg: string) => msg.includes("sandboxImage must be"))).toBe(true);
    expect(wrongBinding.failures.some((msg: string) => msg.includes("qualifiedDesktopImage must be"))).toBe(true);
  });

  it("validates CLI arguments and refuses attempts to override --mode", () => {
    expect(() =>
      parseCliArgs([
        "qualify",
        "--gateway-id",
        "gw-canary-01",
        "--sandbox-image",
        SANDBOX_IMAGE,
        "--desktop-image",
        DESKTOP_IMAGE,
        "--",
        "--mode=offline",
      ]),
    ).toThrow(/cannot be overridden/);

    expect(() =>
      parseCliArgs([
        "qualify",
        "--gateway-id",
        "gw-canary-01",
        "--sandbox-image",
        "registry.example/sandbox:latest",
        "--desktop-image",
        DESKTOP_IMAGE,
      ]),
    ).toThrow(/immutable @sha256/);

    expect(() =>
      parseCliArgs([
        "qualify",
        "--gateway-id",
        "gw-canary-01",
        "--sandbox-image",
        SANDBOX_IMAGE,
        "--desktop-image",
        "octogee-computer-short",
      ]),
    ).toThrow(/octogee-computer-<24hex>/);
  });

  it("validates an existing live receipt via --receipt-file on the CLI entrypoint", () => {
    const dir = makeTempDir();
    const receiptPath = path.join(dir, "receipt.json");
    const raw = `${JSON.stringify(makeLiveReceipt(), null, 2)}\n`;
    writeFileSync(receiptPath, raw, "utf8");

    const run = spawnSync(
      process.execPath,
      [
        CLI_PATH,
        "qualify",
        "--gateway-id",
        "gw-canary-01",
        "--sandbox-image",
        SANDBOX_IMAGE,
        "--desktop-image",
        DESKTOP_IMAGE,
        "--receipt-file",
        receiptPath,
      ],
      { encoding: "utf8" },
    );
    expect(run.status, run.stderr).toBe(0);
    const output = JSON.parse(run.stdout);
    expect(output.verdict).toBe("PASS");
    expect(output.qualificationReceiptSha256).toBe(createHash("sha256").update(raw, "utf8").digest("hex"));
  });
});

describe("qualify-openshell-canary verify-withdrawal subcommand", () => {
  const cleanWithdrawnConfig = {
    plugins: {
      allow: ["parallel"],
      entries: {
        parallel: { enabled: true },
      },
    },
    agents: {
      defaults: {},
    },
    tools: {
      exec: { mode: "deny" },
      deny: ["exec", "process"],
    },
  };

  it("passes when openshell plugin is absent, exec/process are denied, and active slice containers are zero", () => {
    const dir = makeTempDir();
    const obsPath = path.join(dir, "observation.json");
    writeFileSync(
      obsPath,
      JSON.stringify({
        gatewayId: "gw-canary-01",
        openclawConfig: cleanWithdrawnConfig,
        activeSandboxContainers: 0,
      }),
      "utf8",
    );

    const lines: string[] = [];
    const code = main(["verify-withdrawal", "--observation-file", obsPath], {
      writeStdout: (text: string) => lines.push(text),
    });
    expect(code).toBe(0);
    const parsed = JSON.parse(lines.join(""));
    expect(parsed).toEqual({
      verdict: "PASS",
      gatewayId: "gw-canary-01",
      checks: {
        openshellPluginAbsent: true,
        openshellSandboxBackendAbsent: true,
        execModeDenied: true,
        execAndProcessToolsDenied: true,
        zeroActiveSliceContainers: true,
      },
      activeSliceContainerCount: 0,
      failures: [],
    });
  });

  it("supports --config-file paired with --slice-containers-file via CLI entrypoint", () => {
    const dir = makeTempDir();
    const configPath = path.join(dir, "openclaw.json");
    const containersPath = path.join(dir, "containers.json");
    writeFileSync(configPath, JSON.stringify(cleanWithdrawnConfig), "utf8");
    writeFileSync(containersPath, "[]\n", "utf8");

    const run = spawnSync(
      process.execPath,
      [
        CLI_PATH,
        "verify-withdrawal",
        "--gateway-id",
        "gw-canary-01",
        "--config-file",
        configPath,
        "--slice-containers-file",
        containersPath,
      ],
      { encoding: "utf8" },
    );
    expect(run.status, run.stderr).toBe(0);
    expect(JSON.parse(run.stdout).verdict).toBe("PASS");
  });

  it("rejects contradictory inventories, empty output and observations of another gateway", () => {
    const observation = {
      gatewayId: "gw-canary-01",
      openclawConfig: cleanWithdrawnConfig,
      activeSandboxContainers: 0,
    };
    expect(evaluateWithdrawalObservation({ ...observation, sliceContainers: ["still-running"] }).verdict).toBe("FAIL");
    expect(evaluateWithdrawalObservation(observation, { gatewayId: "gw-other" }).verdict).toBe("FAIL");
    const dir = makeTempDir();
    const config = path.join(dir, "config.json");
    const inventory = path.join(dir, "inventory.json");
    writeFileSync(config, JSON.stringify(cleanWithdrawnConfig));
    writeFileSync(inventory, "");
    const run = spawnSync(process.execPath, [CLI_PATH, "verify-withdrawal", "--config-file", config, "--slice-containers-file", inventory]);
    expect(run.status).not.toBe(0);
  });

  it("fails closed when openshell plugin remains, exec is not denied, deny list is incomplete, or slice containers linger", () => {
    const failed = evaluateWithdrawalObservation({
      gatewayId: "gw-canary-01",
      openclawConfig: {
        plugins: { entries: { openshell: { enabled: false } } },
        agents: { defaults: { sandbox: { backend: "openshell" } } },
        tools: { exec: { mode: "allow" }, deny: ["exec"] },
      },
      sliceContainers: ["sbx-leftover-1"],
    });

    expect(failed.verdict).toBe("FAIL");
    expect(failed.activeSliceContainerCount).toBe(1);
    expect(failed.checks).toEqual({
      openshellPluginAbsent: false,
      openshellSandboxBackendAbsent: false,
      execModeDenied: false,
      execAndProcessToolsDenied: false,
      zeroActiveSliceContainers: false,
    });
    expect(failed.failures).toHaveLength(5);
  });
});

describe("offline OpenShell evidence index", () => {
  const run = (kind: string, dir: string) => spawnSync(process.execPath,
    [path.join(HERE, "../ops/index-openshell-evidence.mjs"), kind, dir], { encoding: "utf8" });
  function put(dir: string, key: string, data: unknown) {
    const content = JSON.stringify(data);
    writeFileSync(path.join(dir, key + ".json"), content);
    return createHash("sha256").update(content).digest("hex");
  }
  const revision = { environment: "test", cloudSha: "c".repeat(40), productSha: "d".repeat(40), gatewayId: "gw-canary-01" };

  it("indexes only the observed Builder, exact live receipt and later withdrawal together", () => {
    const dir = makeTempDir();
    const observed = { ...revision, sandboxImage: SANDBOX_IMAGE, qualifiedDesktopImage: DESKTOP_IMAGE };
    const observedTargetSha256 = put(dir, "observed", observed);
    const receipt = makeLiveReceipt({ observedTargetSha256 });
    const digest = put(dir, "receipt", receipt);
    const withdrawal = { gatewayId: revision.gatewayId, qualificationReceiptSha256: digest,
      timestamp: "2026-12-20T00:03:00Z", activeSandboxContainers: 0,
      openclawConfig: { tools: { exec: { mode: "deny" }, deny: ["exec", "process"] } } };
    put(dir, "withdrawal", withdrawal);
    const result = run("builder", dir);
    expect(result.status).toBe(0);
    expect(JSON.parse(result.stdout)).toMatchObject({ reviewRequired: true, hashes: { receipt: digest, observed: observedTargetSha256 } });
    expect(result.stdout).not.toContain("openclawConfig");
    // Container inventory is an array. Even a number rounding to zero is invalid.
    const inventory = { ...withdrawal, activeSandboxContainers: undefined, sliceContainers: [] };
    put(dir, "withdrawal", inventory);
    expect(run("builder", dir).status).toBe(0);
    for (const literal of ["0", "0.0", "1e-400"]) {
      writeFileSync(path.join(dir, "withdrawal.json"), JSON.stringify(inventory).replace('"sliceContainers":[]', '"sliceContainers":' + literal));
      expect(run("builder", dir).status).toBe(1);
    }
    put(dir, "withdrawal", withdrawal);
    if (process.platform !== "win32") {
      // Both directories are valid. The OS visits archive/child before "..".
      const archive = path.join(dir, "archive");
      const child = path.join(archive, "child");
      mkdirSync(child, { recursive: true });
      symlinkSync(child, path.join(dir, "current"));
      const other = put(archive, "observed", { ...observed, productSha: "f".repeat(40) });
      const hash = put(archive, "receipt", { ...receipt, observedTargetSha256: other });
      put(archive, "withdrawal", { ...withdrawal, qualificationReceiptSha256: hash });
      const selected = run("builder", dir + "/current/..");
      expect(selected.status).toBe(0);
      expect(JSON.parse(selected.stdout).hashes.receipt).toBe(hash);
    }
    // Replace an already indexed input when the next one is opened.
    // Preload only in this child so the filesystem change is deterministic.
    const replace = path.join(dir, "replace.mjs");
    writeFileSync(replace, `
      import fs from "node:fs";
      import { syncBuiltinESMExports } from "node:module";
      import { basename, join } from "node:path";
      const open = fs.openSync;
      fs.openSync = (file, ...args) => {
        if (typeof file === "string" && basename(file) === "withdrawal.json") {
          const original = join(process.argv.at(-1), "observed.json");
          fs.copyFileSync(original, original + ".next");
          fs.renameSync(original + ".next", original);
          process.stderr.write("swapped");
        }
        return open(file, ...args);
      };
      syncBuiltinESMExports();
    `);
    const swapped = spawnSync(process.execPath, ["--import", pathToFileURL(replace).href,
      path.join(HERE, "../ops/index-openshell-evidence.mjs"), "builder", dir], { encoding: "utf8" });
    expect(swapped.stderr).toContain("swapped");
    expect(swapped.status).toBe(1);
    expect(swapped.stdout).toBe("");
    // An escaped spelling of a nested key must collide with the plain spelling.
    const ambiguous = JSON.stringify(withdrawal).replace('"mode":', String.raw`"m\u006fde":"allow","mode":`);
    writeFileSync(path.join(dir, "withdrawal.json"), ambiguous);
    expect(run("builder", dir).status).toBe(1);
    for (const change of [
      { timestamp: "2026-12-19T00:00:00Z" }, { activeSandboxContainers: 1 },
      { gatewayId: "different" }, { qualificationReceiptSha256: "e".repeat(64) },
    ]) {
      put(dir, "withdrawal", { ...withdrawal, ...change });
      expect(run("builder", dir).status).toBe(1);
    }
    put(dir, "withdrawal", withdrawal);
    put(dir, "observed", { ...observed, productSha: "e".repeat(40) });
    expect(run("builder", dir).status).toBe(1);
    put(dir, "observed", observed);
    const bad = put(dir, "receipt", { ...receipt, mode: "fixture" });
    put(dir, "withdrawal", { ...withdrawal, qualificationReceiptSha256: bad });
    expect(run("builder", dir).status).toBe(1);
  });

  it("binds an empty workspace to the verifier generation, owner and exact allocation window", () => {
    const dir = makeTempDir();
    const identity = { placementId: "p1", workerId: "node", realm: "private", epoch: 1,
      workspaceName: "name", workspaceId: "w1", removalGeneration: 2 };
    const owner = { tenantId: "private-tenant", builderId: "private-owner" };
    put(dir, "observed", { ...revision, ...owner, ...identity, receiptId: "audit1" });
    const receipt = { ...identity, id: "audit1", verifiedAt: "2026-12-20T00:01:15Z",
      complete: true, adminScope: true, quiesced: true, absent: true };
    const placement = { ...owner, ...identity, receipt, gatewayId: revision.gatewayId, phase: "verified",
      confirmedAt: "2026-12-20T00:00:01.123456Z", fencedAt: "2026-12-20T00:00:02Z" };
    const inspection = { placement, removedAt: "2026-12-20T00:00:02.001111Z" };
    put(dir, "inspection", inspection);
    const report = { ...owner, environment: "test", fromMs: Date.parse("2026-12-20T00:00:00Z"),
      toMs: Date.parse("2026-12-20T00:01:30Z"), builderMs: 0, runningMs: 0, sessionMs: 0, allocatedMs: 878,
      sessions: null, pending: 0 };
    put(dir, "report", report);
    const result = run("shared-empty", dir);
    expect(result.status).toBe(0);
    expect(JSON.parse(result.stdout)).toMatchObject({ reviewRequired: true, allocatedMs: 878 });
    expect(result.stdout).not.toContain("private-owner");
    // Removal at .001111 seconds is outside the interval ending at .001.
    const floor = Date.parse(inspection.removedAt);
    put(dir, "report", { ...report, toMs: floor + 1 });
    expect(run("shared-empty", dir).status).toBe(0);
    put(dir, "report", { ...report, toMs: floor });
    expect(run("shared-empty", dir).status).toBe(1);
    put(dir, "inspection", { ...inspection, removedAt: new Date(floor).toISOString() });
    expect(run("shared-empty", dir).status).toBe(0);
    put(dir, "inspection", inspection);
    for (const [file, data, key, token] of [
      ["report", report, '"pending":0', '"pending":1e-400'],
      ["inspection", inspection, '"epoch":1', '"epoch":1.0000000000000001'],
    ] as const) {
      writeFileSync(path.join(dir, file + ".json"), JSON.stringify(data).replace(key, token));
      expect(run("shared-empty", dir).status).toBe(1);
      put(dir, file, data);
    }
    writeFileSync(path.join(dir, "report.json"), '{"pending":1,' + JSON.stringify(report).slice(1));
    expect(run("shared-empty", dir).status).toBe(1);
    for (const change of [{ pending: 1 }, { builderMs: 878 }, { sessions: [{}] }, { allocatedMs: 879 },
      { builderId: "wrong" }, { toMs: report.fromMs + 1500 }]) {
      put(dir, "report", { ...report, ...change });
      expect(run("shared-empty", dir).status).toBe(1);
    }
    put(dir, "report", report);
    for (const change of [{ removalGeneration: 1 }, { complete: false }, { id: "stale" }, { epoch: 2 },
      { verifiedAt: "2026-12-20T00:00:02Z" }]) {
      put(dir, "inspection", { ...inspection, placement: { ...placement, receipt: { ...receipt, ...change } } });
      expect(run("shared-empty", dir).status).toBe(1);
    }
    writeFileSync(path.join(dir, "inspection.json"), "private evidence");
    const bad = run("shared-empty", dir);
    expect(bad.status).toBe(1);
    expect(bad.stdout).toBe("");
    expect(bad.stderr).not.toContain("private evidence");
  });
});
