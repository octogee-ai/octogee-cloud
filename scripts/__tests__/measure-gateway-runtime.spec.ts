import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  captureSnapshot,
  compareSnapshots,
  detectRuntimeFromExe,
  parseCraneManifestMetrics,
  parsePodProbeOutput,
  parseProcMapsRwxCount,
  parseProcSmapsRollup,
  parseProcStatus,
  percentile,
  renderComparisonMarkdown,
  runCli,
} from "../ops/measure-gateway-runtime.mjs";

const scratch: string[] = [];
function tempDir() {
  const dir = mkdtempSync(join(tmpdir(), "measure-gateway-runtime-"));
  scratch.push(dir);
  return dir;
}

afterEach(() => {
  for (const dir of scratch.splice(0)) rmSync(dir, { recursive: true, force: true });
});

function sampleProbeOutput({
  pid = 42,
  exe = "/usr/local/bin/node",
  pssKb = 430080,
  rssKb = 460800,
  vmSizeKb = 1572864,
  rwxLines = 18,
  healthzSec = [0.012, 0.014, 0.015, 0.018, 0.022],
  readyzSec = [0.015, 0.017, 0.019, 0.021, 0.025],
} = {}) {
  const maps = [
    "555555554000-555555558000 r-xp 00000000 08:01 123 /usr/local/bin/node",
    ...Array.from({ length: rwxLines }, (_, i) => `7f00000${i}0000-7f00000${i}4000 rwxp 00000000 00:00 0`),
    "7fff00000000-7fff00021000 rw-p 00000000 00:00 0 [stack]",
  ].join("\n");
  return [
    "===META===",
    `pid=${pid}`,
    `exe=${exe}`,
    "===SMAPS_ROLLUP===",
    "555555554000-7fff00021000 ---p 00000000 00:00 0 [rollup]",
    `Rss:             ${rssKb} kB`,
    `Pss:             ${pssKb} kB`,
    `Pss_Anon:        ${pssKb - 10240} kB`,
    "Pss_File:         10240 kB",
    "SwapPss:              0 kB",
    "===STATUS===",
    "Name:\topenclaw",
    `VmSize:\t ${vmSizeKb} kB`,
    `VmRSS:\t  ${rssKb} kB`,
    "Threads:\t12",
    "===MAPS===",
    maps,
    "===HEALTHZ_MS===",
    ...healthzSec.map(String),
    "===READYZ_MS===",
    ...readyzSec.map(String),
  ].join("\n");
}

describe("gateway runtime measurement CLI", () => {
  it("parses OCI manifests, procfs files, runtime detection, and percentiles", () => {
    expect(detectRuntimeFromExe("/usr/local/bin/node")).toBe("node");
    expect(detectRuntimeFromExe("/opt/openclaw-aot/openclaw")).toBe("bun-aot");
    expect(detectRuntimeFromExe("/usr/bin/python3")).toBe("unknown");

    const manifest = parseCraneManifestMetrics(
      JSON.stringify({
        config: { size: 1048576 },
        layers: [{ size: 100 * 1048576 }, { size: 50 * 1048576 }],
      }),
      "ghcr.io/octogee-ai/octogee-cloud/octogee-gateway:abc",
    );
    expect(manifest).toEqual({
      ref: "ghcr.io/octogee-ai/octogee-cloud/octogee-gateway:abc",
      compressedBytes: 151 * 1048576,
      compressedMiB: 151,
      layerCount: 2,
    });
    expect(() => parseCraneManifestMetrics(JSON.stringify({ manifests: [] }), "img")).toThrow("single-platform OCI manifest");

    expect(parseProcSmapsRollup("Rss: 204800 kB\nPss: 153600 kB\nPss_Anon: 102400 kB\nPss_File: 51200 kB\nSwapPss: 0 kB\n")).toEqual({
      pssMiB: 150,
      rssMiB: 200,
      pssAnonMiB: 100,
      pssFileMiB: 50,
      swapPssMiB: 0,
    });
    expect(parseProcStatus("VmSize:\t1048576 kB\nVmRSS:\t204800 kB\nThreads:\t7\n")).toEqual({
      vmSizeMiB: 1024,
      vmRssMiB: 200,
      threads: 7,
    });
    expect(parseProcMapsRwxCount("001-002 r-xp 0\n002-003 rwxp 0\n003-004 rwxp 0\n")).toBe(2);
    expect(percentile([10, 20, 30, 40, 50], 50)).toBe(30);
    expect(percentile([10, 20, 30, 40, 50], 95)).toBe(48);
    expect(percentile([], 95)).toBeNull();
  });

  it("captures image and pod metrics via crane and kubectl", () => {
    const run = vi.fn((command: string, args: string[]) => {
      if (command === "crane") {
        const ref = args.at(-1)!;
        const size = ref.includes("builder") ? 1800 * 1048576 : 620 * 1048576;
        return JSON.stringify({ config: { size: 4096 }, layers: [{ size: size - 4096 }, { size: 0 }] });
      }
      if (command === "kubectl" && args.includes("get")) {
        return JSON.stringify({
          items: [
            { metadata: { name: "gw-shared-1", labels: { "octogee.ai/gateway-class": "shared" } }, status: { phase: "Running" } },
            { metadata: { name: "gw-builder-1", labels: { "octogee.ai/gateway-class": "isolated" } }, status: { phase: "Running" } },
            { metadata: { name: "gw-pending", labels: {} }, status: { phase: "Pending" } },
          ],
        });
      }
      if (command === "kubectl" && args.includes("exec")) {
        const pod = args[args.indexOf("exec") + 1];
        if (pod === "gw-shared-1") {
          return sampleProbeOutput({ exe: "/opt/openclaw-aot/openclaw", pssKb: 184320, rssKb: 204800, rwxLines: 1 });
        }
        return sampleProbeOutput({ exe: "/opt/openclaw-aot/openclaw", pssKb: 204800, rssKb: 225280, rwxLines: 1 });
      }
      throw new Error(`Unexpected call: ${command} ${args.join(" ")}`);
    });

    const snapshot = captureSnapshot(
      {
        label: "bun-aot",
        env: "staging",
        namespace: "octogee-gateways",
        selector: "app.kubernetes.io/component=gateway",
        images: {
          shared: "ghcr.io/octogee-ai/octogee-cloud/octogee-gateway:abc",
          builder: "ghcr.io/octogee-ai/octogee-cloud/octogee-gateway-builder:abc",
        },
      },
      { run, now: () => "2026-12-21T00:00:00.000Z" },
    );

    expect(snapshot.capturedAt).toBe("2026-12-21T00:00:00.000Z");
    expect(snapshot.images.shared.compressedMiB).toBe(620);
    expect(snapshot.images.builder.compressedMiB).toBe(1800);
    expect(snapshot.pods).toHaveLength(2);
    expect(snapshot.summary.shared).toMatchObject({ runtime: "bun-aot", pssMiB: 180, rssMiB: 200, rwxpCount: 1 });
    expect(snapshot.summary.builder).toMatchObject({ runtime: "bun-aot", pssMiB: 200, rssMiB: 220, rwxpCount: 1 });
  });

  it("compares before/after snapshots and renders the fleet & VM impact scorecard", () => {
    const before = {
      label: "node-26",
      capturedAt: "2026-12-20T00:00:00.000Z",
      environment: "staging",
      images: {
        shared: { compressedMiB: 800, layerCount: 14 },
        builder: { compressedMiB: 2400, layerCount: 22 },
      },
      summary: {
        shared: { runtime: "node", pssMiB: 450, rssMiB: 480, vmSizeMiB: 1600, rwxpCount: 24, healthzP95Ms: 25, readyzP95Ms: 30 },
        builder: { runtime: "node", pssMiB: 500, rssMiB: 540, vmSizeMiB: 1700, rwxpCount: 24, healthzP95Ms: 28, readyzP95Ms: 32 },
      },
    };
    const after = {
      label: "bun-1.5-aot",
      capturedAt: "2026-12-21T00:00:00.000Z",
      environment: "staging",
      images: {
        shared: { compressedMiB: 600, layerCount: 12 },
        builder: { compressedMiB: 2200, layerCount: 20 },
      },
      summary: {
        shared: { runtime: "bun-aot", pssMiB: 225, rssMiB: 240, vmSizeMiB: 900, rwxpCount: 0, healthzP95Ms: 10, readyzP95Ms: 12 },
        builder: { runtime: "bun-aot", pssMiB: 250, rssMiB: 270, vmSizeMiB: 950, rwxpCount: 0, healthzP95Ms: 11, readyzP95Ms: 14 },
      },
    };

    const comparison = compareSnapshots(before, after, { sharedNodeAllocatableMiB: 27000, builderVmRamMiB: 8192 });
    expect(comparison.shared.imageMiB).toEqual({ before: 800, after: 600, delta: -200, deltaPct: -25 });
    expect(comparison.shared.pssMiB).toEqual({ before: 450, after: 225, delta: -225, deltaPct: -50 });
    expect(comparison.shared.rwxpCount).toEqual({ before: 24, after: 0, delta: -24, deltaPct: -100 });
    expect(comparison.shared.healthzP95Ms).toEqual({ before: 25, after: 10, delta: -15, deltaPct: -60 });
    expect(comparison.fleetImpact.sharedDensity).toEqual({
      nodeAllocatableMiB: 27000,
      beforePodsPerNode: 60,
      afterPodsPerNode: 120,
      podGainPerNode: 60,
      densityGainPct: 100,
    });
    expect(comparison.fleetImpact.builderHeadroom).toEqual({
      vmRamMiB: 8192,
      beforeHeadroomMiB: 7692,
      afterHeadroomMiB: 7942,
      reclaimedMiB: 250,
      reclaimedPct: 3.05,
    });

    const markdown = renderComparisonMarkdown(comparison);
    expect(markdown).toContain("## Gateway Runtime Comparison Scorecard");
    expect(markdown).toContain("Shared Gateway (`octogee-gateway`)");
    expect(markdown).toContain("Builder Gateway (`octogee-gateway-builder`)");
    expect(markdown).toContain("-200 MiB (-25%)");
    expect(markdown).toContain("60 -> 120 pods/node (+60 pods, +100%");
    expect(markdown).toContain("+250 MiB reclaimed");
  });

  it("supports space-separated and equals-separated CLI arguments for compare", () => {
    const dir = tempDir();
    const beforePath = join(dir, "before.json");
    const afterPath = join(dir, "after.json");
    const mdOut = join(dir, "scorecard.md");
    const jsonOut = join(dir, "scorecard.json");
    const parsedProbe = parsePodProbeOutput(sampleProbeOutput(), { pod: "gw-1", namespace: "ns", profile: "shared" });
    writeFileSync(beforePath, JSON.stringify({ label: "before", images: {}, summary: { shared: parsedProbe, builder: null } }));
    writeFileSync(afterPath, JSON.stringify({ label: "after", images: {}, summary: { shared: { ...parsedProbe, runtime: "bun-aot", pssMiB: 210, rwxpCount: 0 }, builder: null } }));

    runCli(["compare", "--before", beforePath, "--after", afterPath, "--format=markdown", `--out=${mdOut}`]);
    expect(readFileSync(mdOut, "utf8")).toContain("Gateway Runtime Comparison Scorecard");

    runCli(["compare", `--before=${beforePath}`, `--after=${afterPath}`, "--format", "json", "--out", jsonOut]);
    expect(JSON.parse(readFileSync(jsonOut, "utf8")).shared.rwxpCount.delta).toBe(-18);
  });
});
