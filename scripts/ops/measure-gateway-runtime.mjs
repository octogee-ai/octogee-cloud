#!/usr/bin/env node
// Measure and compare gateway image and runtime metrics across Node vs Bun AOT deployments:
//   measure-gateway-runtime.mjs capture [--label=...] [--env=...] [--namespace=...] [--context=...] [--shared-image=...] [--builder-image=...] [--selector=...] [--pods=...] [--health-samples=5] [--out=file.json]
//   measure-gateway-runtime.mjs compare --before=<before.json> --after=<after.json> [--format=markdown|json] [--node-ram-mib=28672] [--builder-vm-ram-mib=8192] [--out=file]
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

export const DEFAULT_SHARED_NODE_ALLOCATABLE_MIB = 28672;
export const DEFAULT_BUILDER_VM_RAM_MIB = 8192;
export const DEFAULT_HEALTH_PORT = 18789;
export const DEFAULT_HEALTH_SAMPLES = 5;

const round2 = value => (value === null || value === undefined || !Number.isFinite(value) ? null : Math.round(value * 100) / 100);

function defaultRun(command, args) {
  return execFileSync(command, args, {
    encoding: "utf8",
    maxBuffer: 32 * 1024 * 1024,
    stdio: ["ignore", "pipe", "pipe"],
  });
}

export function detectRuntimeFromExe(exePath) {
  const normalized = String(exePath ?? "").trim();
  if (!normalized) return "unknown";
  if (normalized.includes("/openclaw-aot/") || /\/openclaw$/.test(normalized)) return "bun-aot";
  if (/\/node(?:js)?$/.test(normalized)) return "node";
  return "unknown";
}

export function parseCraneManifestMetrics(manifestInput, imageRef = "") {
  const manifest = typeof manifestInput === "string" ? JSON.parse(manifestInput) : manifestInput;
  if (!manifest || typeof manifest !== "object") {
    throw new Error(`Invalid OCI manifest for ${imageRef || "image"}`);
  }
  if (!Array.isArray(manifest.layers)) {
    throw new Error(`Expected single-platform OCI manifest with layers for ${imageRef || "image"} (pass --platform linux/amd64 to crane manifest)`);
  }
  const configBytes = Number(manifest.config?.size ?? 0);
  let layerBytes = 0;
  for (const layer of manifest.layers) {
    layerBytes += Number(layer?.size ?? 0);
  }
  const compressedBytes = configBytes + layerBytes;
  return {
    ref: imageRef,
    compressedBytes,
    compressedMiB: round2(compressedBytes / 1048576),
    layerCount: manifest.layers.length,
  };
}

function parseKbField(text, fieldName) {
  const match = String(text ?? "").match(new RegExp(`^${fieldName}:\\s+(\\d+)\\s+kB`, "m"));
  return match ? Number.parseInt(match[1], 10) : null;
}

export function parseProcSmapsRollup(text) {
  const pssKb = parseKbField(text, "Pss");
  const rssKb = parseKbField(text, "Rss");
  const pssAnonKb = parseKbField(text, "Pss_Anon");
  const pssFileKb = parseKbField(text, "Pss_File");
  const swapPssKb = parseKbField(text, "SwapPss");
  return {
    pssMiB: pssKb === null ? null : round2(pssKb / 1024),
    rssMiB: rssKb === null ? null : round2(rssKb / 1024),
    pssAnonMiB: pssAnonKb === null ? null : round2(pssAnonKb / 1024),
    pssFileMiB: pssFileKb === null ? null : round2(pssFileKb / 1024),
    swapPssMiB: swapPssKb === null ? null : round2(swapPssKb / 1024),
  };
}

export function parseProcStatus(text) {
  const vmSizeKb = parseKbField(text, "VmSize");
  const vmRssKb = parseKbField(text, "VmRSS");
  const threadsMatch = String(text ?? "").match(/^Threads:\s+(\d+)/m);
  return {
    vmSizeMiB: vmSizeKb === null ? null : round2(vmSizeKb / 1024),
    vmRssMiB: vmRssKb === null ? null : round2(vmRssKb / 1024),
    threads: threadsMatch ? Number.parseInt(threadsMatch[1], 10) : null,
  };
}

export function parseProcMapsRwxCount(text) {
  let count = 0;
  for (const line of String(text ?? "").split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const fields = trimmed.split(/\s+/);
    if (fields[1] === "rwxp") count += 1;
  }
  return count;
}

export function percentile(values, p) {
  const numeric = values.filter(value => typeof value === "number" && Number.isFinite(value)).sort((a, b) => a - b);
  if (numeric.length === 0) return null;
  if (numeric.length === 1) return round2(numeric[0]);
  const rank = (p / 100) * (numeric.length - 1);
  const lower = Math.floor(rank);
  const upper = Math.ceil(rank);
  if (lower === upper) return round2(numeric[lower]);
  const weight = rank - lower;
  return round2(numeric[lower] * (1 - weight) + numeric[upper] * weight);
}

export function buildPodProbeScript({ healthPort = DEFAULT_HEALTH_PORT, healthSamples = DEFAULT_HEALTH_SAMPLES } = {}) {
  return [
    "set -eu",
    "pid=''",
    "for p in /proc/[0-9]*; do",
    "  [ -r \"$p/cmdline\" ] || continue",
    "  cmd=$(tr '\\0' ' ' < \"$p/cmdline\" 2>/dev/null || true)",
    "  case \"$cmd\" in",
    "    *openclaw*gateway*|*/openclaw-aot/openclaw*) pid=${p#/proc/}; break ;;",
    "  esac",
    "done",
    "if [ -z \"$pid\" ]; then echo 'ERROR: openclaw process not found' >&2; exit 1; fi",
    "exe=$(readlink -f \"/proc/$pid/exe\" 2>/dev/null || echo '')",
    "echo \"===META===\"",
    "echo \"pid=$pid\"",
    "echo \"exe=$exe\"",
    "echo \"===SMAPS_ROLLUP===\"",
    "cat \"/proc/$pid/smaps_rollup\" 2>/dev/null || true",
    "echo \"===STATUS===\"",
    "cat \"/proc/$pid/status\" 2>/dev/null || true",
    "echo \"===MAPS===\"",
    "cat \"/proc/$pid/maps\" 2>/dev/null || true",
    "echo \"===HEALTHZ_MS===\"",
    `i=0; while [ "$i" -lt ${Number(healthSamples)} ]; do curl -sS -o /dev/null -w '%{time_total}\\n' "http://127.0.0.1:${Number(healthPort)}/healthz" || echo ""; i=$((i + 1)); done`,
    "echo \"===READYZ_MS===\"",
    `i=0; while [ "$i" -lt ${Number(healthSamples)} ]; do curl -sS -o /dev/null -w '%{time_total}\\n' "http://127.0.0.1:${Number(healthPort)}/readyz" || echo ""; i=$((i + 1)); done`,
  ].join("\n");
}

function splitProbeSections(raw) {
  const sections = {};
  let current = null;
  for (const line of String(raw ?? "").split(/\r?\n/)) {
    const header = line.match(/^===([A-Z0-9_]+)===$/);
    if (header) {
      current = header[1];
      sections[current] = [];
    } else if (current) {
      sections[current].push(line);
    }
  }
  return Object.fromEntries(Object.entries(sections).map(([key, lines]) => [key, lines.join("\n")]));
}

function parseCurlSecondsToMs(text) {
  return String(text ?? "")
    .split(/\r?\n/)
    .map(line => line.trim())
    .filter(Boolean)
    .map(value => Number.parseFloat(value) * 1000)
    .filter(value => Number.isFinite(value));
}

export function parsePodProbeOutput(raw, { pod, namespace = "", profile = "shared" }) {
  const sections = splitProbeSections(raw);
  const meta = Object.fromEntries(
    (sections.META ?? "")
      .split(/\r?\n/)
      .filter(line => line.includes("="))
      .map(line => {
        const index = line.indexOf("=");
        return [line.slice(0, index).trim(), line.slice(index + 1).trim()];
      }),
  );
  const smaps = parseProcSmapsRollup(sections.SMAPS_ROLLUP ?? "");
  const status = parseProcStatus(sections.STATUS ?? "");
  const rwxpCount = parseProcMapsRwxCount(sections.MAPS ?? "");
  const healthzSamplesMs = parseCurlSecondsToMs(sections.HEALTHZ_MS ?? "");
  const readyzSamplesMs = parseCurlSecondsToMs(sections.READYZ_MS ?? "");
  const exe = meta.exe ?? "";
  return {
    pod,
    namespace,
    profile,
    pid: meta.pid ? Number.parseInt(meta.pid, 10) : null,
    exe,
    runtime: detectRuntimeFromExe(exe),
    pssMiB: smaps.pssMiB,
    rssMiB: smaps.rssMiB ?? status.vmRssMiB,
    vmSizeMiB: status.vmSizeMiB,
    rwxpCount,
    healthzP50Ms: percentile(healthzSamplesMs, 50),
    healthzP95Ms: percentile(healthzSamplesMs, 95),
    readyzP50Ms: percentile(readyzSamplesMs, 50),
    readyzP95Ms: percentile(readyzSamplesMs, 95),
  };
}

function inferPodProfile(podObject) {
  const labels = podObject?.metadata?.labels ?? {};
  const name = String(podObject?.metadata?.name ?? "");
  if (
    labels["octogee.ai/gateway-class"] === "isolated" ||
    labels["octogee.ai/gateway-profile"] === "builder" ||
    name.includes("builder")
  ) {
    return "builder";
  }
  return "shared";
}

function summarizeProfilePods(pods) {
  if (!pods.length) return null;
  const runtimes = [...new Set(pods.map(pod => pod.runtime))];
  return {
    podCount: pods.length,
    runtime: runtimes.length === 1 ? runtimes[0] : runtimes.join(","),
    pssMiB: percentile(pods.map(pod => pod.pssMiB), 50),
    rssMiB: percentile(pods.map(pod => pod.rssMiB), 50),
    vmSizeMiB: percentile(pods.map(pod => pod.vmSizeMiB), 50),
    rwxpCount: percentile(pods.map(pod => pod.rwxpCount), 50),
    healthzP50Ms: percentile(pods.map(pod => pod.healthzP50Ms), 50),
    healthzP95Ms: percentile(pods.map(pod => pod.healthzP95Ms), 95),
    readyzP50Ms: percentile(pods.map(pod => pod.readyzP50Ms), 50),
    readyzP95Ms: percentile(pods.map(pod => pod.readyzP95Ms), 95),
  };
}

export function captureSnapshot(options = {}, deps = {}) {
  const run = deps.run ?? defaultRun;
  const now = deps.now ?? (() => new Date().toISOString());
  const namespace = options.namespace ?? "default";
  const context = options.context ?? "";
  const container = options.container ?? "openclaw";
  const healthPort = Number(options.healthPort ?? DEFAULT_HEALTH_PORT);
  const healthSamples = Number(options.healthSamples ?? DEFAULT_HEALTH_SAMPLES);

  const images = {};
  for (const profile of ["shared", "builder"]) {
    const ref = options.images?.[profile];
    if (!ref) continue;
    const rawManifest = run("crane", ["manifest", "--platform", "linux/amd64", ref]);
    images[profile] = parseCraneManifestMetrics(rawManifest, ref);
  }

  const kubectlBase = context ? ["--context", context, "-n", namespace] : ["-n", namespace];
  let podSpecs = [];
  if (Array.isArray(options.pods) && options.pods.length > 0) {
    podSpecs = options.pods.map(entry =>
      typeof entry === "string"
        ? { name: entry, profile: entry.includes("builder") ? "builder" : "shared" }
        : { name: entry.name, profile: entry.profile ?? (entry.name.includes("builder") ? "builder" : "shared") },
    );
  } else if (options.selector) {
    const rawPods = run("kubectl", [...kubectlBase, "get", "pods", "-l", options.selector, "-o", "json"]);
    const parsed = JSON.parse(rawPods);
    podSpecs = (parsed.items ?? [])
      .filter(item => item?.status?.phase === "Running")
      .map(item => ({ name: item.metadata.name, profile: inferPodProfile(item) }));
  }

  const probeScript = buildPodProbeScript({ healthPort, healthSamples });
  const pods = podSpecs.map(spec => {
    const execArgs = [...kubectlBase, "exec", spec.name, ...(container ? ["-c", container] : []), "--", "sh", "-c", probeScript];
    const output = run("kubectl", execArgs);
    return parsePodProbeOutput(output, { pod: spec.name, namespace, profile: spec.profile });
  });

  const summary = {
    shared: summarizeProfilePods(pods.filter(pod => pod.profile === "shared")),
    builder: summarizeProfilePods(pods.filter(pod => pod.profile === "builder")),
  };

  return {
    schemaVersion: 1,
    capturedAt: now(),
    label: options.label ?? "",
    environment: options.env ?? "",
    namespace,
    context,
    images,
    pods,
    summary,
  };
}

function metricDelta(before, after) {
  if (before === null || before === undefined || after === null || after === undefined) {
    return { before: before ?? null, after: after ?? null, delta: null, deltaPct: null };
  }
  const delta = round2(after - before);
  const deltaPct = before === 0 ? null : round2(((after - before) / before) * 100);
  return { before: round2(before), after: round2(after), delta, deltaPct };
}

function compareProfile(beforeSnapshot, afterSnapshot, profile) {
  const beforeImage = beforeSnapshot?.images?.[profile] ?? null;
  const afterImage = afterSnapshot?.images?.[profile] ?? null;
  const beforeSummary = beforeSnapshot?.summary?.[profile] ?? null;
  const afterSummary = afterSnapshot?.summary?.[profile] ?? null;
  return {
    runtime: { before: beforeSummary?.runtime ?? null, after: afterSummary?.runtime ?? null },
    imageMiB: metricDelta(beforeImage?.compressedMiB ?? null, afterImage?.compressedMiB ?? null),
    layerCount: metricDelta(beforeImage?.layerCount ?? null, afterImage?.layerCount ?? null),
    pssMiB: metricDelta(beforeSummary?.pssMiB ?? null, afterSummary?.pssMiB ?? null),
    rssMiB: metricDelta(beforeSummary?.rssMiB ?? null, afterSummary?.rssMiB ?? null),
    vmSizeMiB: metricDelta(beforeSummary?.vmSizeMiB ?? null, afterSummary?.vmSizeMiB ?? null),
    rwxpCount: metricDelta(beforeSummary?.rwxpCount ?? null, afterSummary?.rwxpCount ?? null),
    healthzP95Ms: metricDelta(beforeSummary?.healthzP95Ms ?? null, afterSummary?.healthzP95Ms ?? null),
    readyzP95Ms: metricDelta(beforeSummary?.readyzP95Ms ?? null, afterSummary?.readyzP95Ms ?? null),
  };
}

export function compareSnapshots(
  before,
  after,
  { sharedNodeAllocatableMiB = DEFAULT_SHARED_NODE_ALLOCATABLE_MIB, builderVmRamMiB = DEFAULT_BUILDER_VM_RAM_MIB } = {},
) {
  const shared = compareProfile(before, after, "shared");
  const builder = compareProfile(before, after, "builder");

  const beforeSharedPss = shared.pssMiB.before;
  const afterSharedPss = shared.pssMiB.after;
  const beforePodsPerNode = beforeSharedPss && beforeSharedPss > 0 ? Math.floor(sharedNodeAllocatableMiB / beforeSharedPss) : null;
  const afterPodsPerNode = afterSharedPss && afterSharedPss > 0 ? Math.floor(sharedNodeAllocatableMiB / afterSharedPss) : null;
  const podGainPerNode = beforePodsPerNode !== null && afterPodsPerNode !== null ? afterPodsPerNode - beforePodsPerNode : null;
  const densityGainPct =
    beforePodsPerNode && afterPodsPerNode !== null ? round2(((afterPodsPerNode - beforePodsPerNode) / beforePodsPerNode) * 100) : null;

  const beforeBuilderPss = builder.pssMiB.before;
  const afterBuilderPss = builder.pssMiB.after;
  const beforeHeadroomMiB = beforeBuilderPss !== null ? round2(builderVmRamMiB - beforeBuilderPss) : null;
  const afterHeadroomMiB = afterBuilderPss !== null ? round2(builderVmRamMiB - afterBuilderPss) : null;
  const reclaimedMiB = beforeBuilderPss !== null && afterBuilderPss !== null ? round2(beforeBuilderPss - afterBuilderPss) : null;
  const reclaimedPct = beforeHeadroomMiB && reclaimedMiB !== null ? round2((reclaimedMiB / builderVmRamMiB) * 100) : null;

  return {
    before: { label: before?.label ?? "before", capturedAt: before?.capturedAt ?? "", environment: before?.environment ?? "" },
    after: { label: after?.label ?? "after", capturedAt: after?.capturedAt ?? "", environment: after?.environment ?? "" },
    shared,
    builder,
    fleetImpact: {
      sharedDensity: {
        nodeAllocatableMiB: sharedNodeAllocatableMiB,
        beforePodsPerNode,
        afterPodsPerNode,
        podGainPerNode,
        densityGainPct,
      },
      builderHeadroom: {
        vmRamMiB: builderVmRamMiB,
        beforeHeadroomMiB,
        afterHeadroomMiB,
        reclaimedMiB,
        reclaimedPct,
      },
    },
  };
}

function fmtVal(value, unit = "") {
  if (value === null || value === undefined) return "n/a";
  return unit ? `${value} ${unit}` : String(value);
}

function fmtDelta(entry, unit = "", includePct = true) {
  if (entry.delta === null) return "n/a";
  const sign = entry.delta > 0 ? "+" : "";
  const base = unit ? `${sign}${entry.delta} ${unit}` : `${sign}${entry.delta}`;
  if (!includePct || entry.deltaPct === null) return base;
  const pctSign = entry.deltaPct > 0 ? "+" : "";
  return `${base} (${pctSign}${entry.deltaPct}%)`;
}

function renderProfileTable(title, profile) {
  return [
    `### ${title}`,
    "",
    "| Metric | Before | After | Delta |",
    "| --- | ---: | ---: | ---: |",
    `| Runtime | \`${profile.runtime.before ?? "n/a"}\` | \`${profile.runtime.after ?? "n/a"}\` | — |`,
    `| Compressed Image | ${fmtVal(profile.imageMiB.before, "MiB")} | ${fmtVal(profile.imageMiB.after, "MiB")} | ${fmtDelta(profile.imageMiB, "MiB")} |`,
    `| Image Layers | ${fmtVal(profile.layerCount.before)} | ${fmtVal(profile.layerCount.after)} | ${fmtDelta(profile.layerCount, "", false)} |`,
    `| Settled PSS | ${fmtVal(profile.pssMiB.before, "MiB")} | ${fmtVal(profile.pssMiB.after, "MiB")} | ${fmtDelta(profile.pssMiB, "MiB")} |`,
    `| Settled RSS | ${fmtVal(profile.rssMiB.before, "MiB")} | ${fmtVal(profile.rssMiB.after, "MiB")} | ${fmtDelta(profile.rssMiB, "MiB")} |`,
    `| Virtual Size (VmSize) | ${fmtVal(profile.vmSizeMiB.before, "MiB")} | ${fmtVal(profile.vmSizeMiB.after, "MiB")} | ${fmtDelta(profile.vmSizeMiB, "MiB")} |`,
    `| \`rwxp\` Memory Regions | ${fmtVal(profile.rwxpCount.before)} | ${fmtVal(profile.rwxpCount.after)} | ${fmtDelta(profile.rwxpCount, "", false)} |`,
    `| \`/healthz\` p95 | ${fmtVal(profile.healthzP95Ms.before, "ms")} | ${fmtVal(profile.healthzP95Ms.after, "ms")} | ${fmtDelta(profile.healthzP95Ms, "ms")} |`,
    `| \`/readyz\` p95 | ${fmtVal(profile.readyzP95Ms.before, "ms")} | ${fmtVal(profile.readyzP95Ms.after, "ms")} | ${fmtDelta(profile.readyzP95Ms, "ms")} |`,
  ].join("\n");
}

export function renderComparisonMarkdown(comparison) {
  const { sharedDensity, builderHeadroom } = comparison.fleetImpact;
  const densityLine = sharedDensity.podGainPerNode !== null
    ? `${sharedDensity.beforePodsPerNode} -> ${sharedDensity.afterPodsPerNode} pods/node (${sharedDensity.podGainPerNode >= 0 ? "+" : ""}${sharedDensity.podGainPerNode} pods, ${sharedDensity.densityGainPct >= 0 ? "+" : ""}${sharedDensity.densityGainPct}% at ${sharedDensity.nodeAllocatableMiB} MiB allocatable)`
    : "n/a";
  const headroomLine = builderHeadroom.reclaimedMiB !== null
    ? `${builderHeadroom.beforeHeadroomMiB} -> ${builderHeadroom.afterHeadroomMiB} MiB (${builderHeadroom.reclaimedMiB >= 0 ? "+" : ""}${builderHeadroom.reclaimedMiB} MiB reclaimed, ${builderHeadroom.reclaimedPct}% of ${builderHeadroom.vmRamMiB} MiB VM RAM)`
    : "n/a";

  return [
    "## Gateway Runtime Comparison Scorecard",
    "",
    `- **Before**: \`${comparison.before.label || "before"}\`${comparison.before.environment ? ` (${comparison.before.environment})` : ""}${comparison.before.capturedAt ? ` at ${comparison.before.capturedAt}` : ""}`,
    `- **After**: \`${comparison.after.label || "after"}\`${comparison.after.environment ? ` (${comparison.after.environment})` : ""}${comparison.after.capturedAt ? ` at ${comparison.after.capturedAt}` : ""}`,
    "",
    renderProfileTable("Shared Gateway (`octogee-gateway`)", comparison.shared),
    "",
    renderProfileTable("Builder Gateway (`octogee-gateway-builder`)", comparison.builder),
    "",
    "### Fleet & VM Impact",
    "",
    `- **Shared Pod Density**: ${densityLine}`,
    `- **Builder VM OpenShell RAM Headroom**: ${headroomLine}`,
    "",
  ].join("\n");
}

function parseCliArgs(argv) {
  const options = {};
  for (let index = 0; index < argv.length; index += 1) {
    const arg = argv[index];
    if (!arg.startsWith("--")) continue;
    const eq = arg.indexOf("=");
    if (eq !== -1) {
      options[arg.slice(2, eq)] = arg.slice(eq + 1);
    } else {
      const next = argv[index + 1];
      if (next !== undefined && !next.startsWith("--")) {
        options[arg.slice(2)] = next;
        index += 1;
      } else {
        options[arg.slice(2)] = true;
      }
    }
  }
  return options;
}

function writeOutput(text, outPath) {
  if (typeof outPath === "string" && outPath) {
    writeFileSync(outPath, text);
  } else {
    process.stdout.write(text);
  }
}

export function runCli(argv, deps = {}) {
  const [subcommand, ...rest] = argv;
  const opts = parseCliArgs(rest);
  if (subcommand === "capture") {
    const pods = typeof opts.pods === "string" && opts.pods ? opts.pods.split(",").filter(Boolean) : [];
    const snapshot = captureSnapshot(
      {
        label: typeof opts.label === "string" ? opts.label : "",
        env: typeof opts.env === "string" ? opts.env : "",
        namespace: typeof opts.namespace === "string" ? opts.namespace : "default",
        context: typeof opts.context === "string" ? opts.context : "",
        container: typeof opts.container === "string" ? opts.container : "openclaw",
        selector: typeof opts.selector === "string" ? opts.selector : "",
        pods,
        healthPort: opts["health-port"] ? Number(opts["health-port"]) : DEFAULT_HEALTH_PORT,
        healthSamples: opts["health-samples"] ? Number(opts["health-samples"]) : DEFAULT_HEALTH_SAMPLES,
        images: {
          ...(typeof opts["shared-image"] === "string" ? { shared: opts["shared-image"] } : {}),
          ...(typeof opts["builder-image"] === "string" ? { builder: opts["builder-image"] } : {}),
        },
      },
      deps,
    );
    const json = `${JSON.stringify(snapshot, null, 2)}\n`;
    writeOutput(json, opts.out);
    return snapshot;
  }
  if (subcommand === "compare") {
    if (typeof opts.before !== "string" || typeof opts.after !== "string") {
      throw new Error("Usage: measure-gateway-runtime.mjs compare --before=<before.json> --after=<after.json> [--format=markdown|json]");
    }
    const before = JSON.parse(readFileSync(opts.before, "utf8"));
    const after = JSON.parse(readFileSync(opts.after, "utf8"));
    const comparison = compareSnapshots(before, after, {
      sharedNodeAllocatableMiB: opts["node-ram-mib"] ? Number(opts["node-ram-mib"]) : DEFAULT_SHARED_NODE_ALLOCATABLE_MIB,
      builderVmRamMiB: opts["builder-vm-ram-mib"] ? Number(opts["builder-vm-ram-mib"]) : DEFAULT_BUILDER_VM_RAM_MIB,
    });
    const format = typeof opts.format === "string" ? opts.format : "markdown";
    if (format !== "markdown" && format !== "json") {
      throw new Error(`Unsupported --format: ${format}`);
    }
    const rendered = format === "json" ? `${JSON.stringify(comparison, null, 2)}\n` : renderComparisonMarkdown(comparison);
    writeOutput(rendered, opts.out);
    return comparison;
  }
  throw new Error("Usage: measure-gateway-runtime.mjs capture|compare [--options]");
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  try {
    runCli(process.argv.slice(2));
  } catch (error) {
    console.error(error instanceof Error ? error.message : error);
    process.exit(1);
  }
}
