#!/usr/bin/env node
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const SCRIPTS_DIR = path.resolve(HERE, "..");
const REPO_ROOT = path.resolve(SCRIPTS_DIR, "..");
const DEFAULT_TSX_CLI = path.join(SCRIPTS_DIR, "node_modules/tsx/dist/cli.mjs");
const DEFAULT_QUALIFICATION_CLI = path.join(REPO_ROOT, "tests/openshell-qualification/cli.ts");

const GATEWAY_ID_RE = /^[a-z0-9][a-z0-9-]*$/;
const DIGEST_IMAGE_RE = /^[a-z0-9][a-z0-9./:_-]*@sha256:[a-f0-9]{64}$/;
const DESKTOP_IMAGE_RE = /^octogee-computer-[a-f0-9]{24}$/;
const RESERVED_PASSTHROUGH_FLAGS = new Set(["--mode", "--target", "--output"]);
const REQUIRED_GATE_IDS = ["PT-1", "PT-2", "PT-3", "PT-4", "PT-5", "PT-6", "PT-7", "PT-8", "PT-9"];

export function sha256Hex(input) {
  return createHash("sha256").update(input).digest("hex");
}

function readFlagValue(argv, index, flag) {
  const arg = argv[index];
  const eqIndex = arg.indexOf("=");
  if (eqIndex !== -1) {
    return { value: arg.slice(eqIndex + 1), step: 1 };
  }
  const next = argv[index + 1];
  if (next === undefined) {
    throw new Error(`Missing value for flag ${flag}`);
  }
  return { value: next, step: 2 };
}

function validateGatewayId(value) {
  if (typeof value !== "string" || !GATEWAY_ID_RE.test(value)) {
    throw new Error(`Invalid --gateway-id "${value ?? ""}"; expected lowercase alphanumeric and hyphens.`);
  }
  return value;
}

function validateTarget(value) {
  if (value !== "builder" && value !== "shared-barn") {
    throw new Error(`Invalid --target "${value ?? ""}"; expected "builder" or "shared-barn".`);
  }
  return value;
}

function validateSandboxImage(value) {
  if (typeof value !== "string" || !DIGEST_IMAGE_RE.test(value)) {
    throw new Error(`Invalid --sandbox-image "${value ?? ""}"; expected an immutable @sha256:<64hex> image reference.`);
  }
  return value;
}

function validateDesktopImage(value) {
  if (typeof value !== "string" || !DESKTOP_IMAGE_RE.test(value)) {
    throw new Error(`Invalid --desktop-image "${value ?? ""}"; expected octogee-computer-<24hex>.`);
  }
  return value;
}

function validatePassThroughArgs(args) {
  for (const arg of args) {
    const flag = arg.includes("=") ? arg.slice(0, arg.indexOf("=")) : arg;
    if (RESERVED_PASSTHROUGH_FLAGS.has(flag)) {
      throw new Error(`Pass-through argument "${flag}" is controlled by qualify-openshell-canary and cannot be overridden.`);
    }
  }
  return args;
}

export function parseCliArgs(argv) {
  const [command, ...rest] = argv;
  if (!command || command === "-h" || command === "--help") {
    return { command: "help" };
  }
  if (command !== "qualify" && command !== "verify-withdrawal") {
    throw new Error(`Unknown subcommand "${command}"; expected "qualify" or "verify-withdrawal".`);
  }

  if (command === "qualify") {
    const parsed = {
      command: "qualify",
      gatewayId: "",
      target: "builder",
      sandboxImage: "",
      qualifiedDesktopImage: undefined,
      receiptOut: undefined,
      receiptFile: undefined,
      observedTargetFile: undefined,
      passThroughArgs: [],
    };
    let index = 0;
    while (index < rest.length) {
      const arg = rest[index];
      if (arg === "--") {
        parsed.passThroughArgs.push(...rest.slice(index + 1));
        break;
      }
      const flag = arg.includes("=") ? arg.slice(0, arg.indexOf("=")) : arg;
      let step;
      switch (flag) {
        case "--gateway-id": {
          const res = readFlagValue(rest, index, flag);
          step = res.step;
          parsed.gatewayId = res.value;
          break;
        }
        case "--target": {
          const res = readFlagValue(rest, index, flag);
          step = res.step;
          parsed.target = res.value;
          break;
        }
        case "--sandbox-image": {
          const res = readFlagValue(rest, index, flag);
          step = res.step;
          parsed.sandboxImage = res.value;
          break;
        }
        case "--desktop-image": {
          const res = readFlagValue(rest, index, flag);
          step = res.step;
          parsed.qualifiedDesktopImage = res.value;
          break;
        }
        case "--observed-target-file": {
          const res = readFlagValue(rest, index, flag);
          step = res.step;
          parsed.observedTargetFile = res.value;
          break;
        }
        case "--receipt-out": {
          const res = readFlagValue(rest, index, flag);
          step = res.step;
          parsed.receiptOut = res.value;
          break;
        }
        case "--receipt-file": {
          const res = readFlagValue(rest, index, flag);
          step = res.step;
          parsed.receiptFile = res.value;
          break;
        }
        default:
          throw new Error(`Unknown qualify argument "${arg}". Put qualification suite flags after "--".`);
      }
      index += step;
    }

    parsed.gatewayId = validateGatewayId(parsed.gatewayId);
    parsed.target = validateTarget(parsed.target);
    parsed.sandboxImage = validateSandboxImage(parsed.sandboxImage);
    if (parsed.target === "builder" || parsed.qualifiedDesktopImage !== undefined) {
      parsed.qualifiedDesktopImage = validateDesktopImage(parsed.qualifiedDesktopImage);
    }
    if (parsed.receiptFile && parsed.observedTargetFile) {
      throw new Error("An existing receipt must already identify the observed target.");
    }
    if (parsed.receiptFile && parsed.receiptOut) {
      throw new Error("Specify either --receipt-file or --receipt-out, not both.");
    }
    parsed.passThroughArgs = validatePassThroughArgs(parsed.passThroughArgs);
    return parsed;
  }

  const parsed = {
    command: "verify-withdrawal",
    gatewayId: undefined,
    observationFile: undefined,
    configFile: undefined,
    activeContainers: undefined,
    sliceContainersFile: undefined,
  };
  let index = 0;
  while (index < rest.length) {
    const arg = rest[index];
    const flag = arg.includes("=") ? arg.slice(0, arg.indexOf("=")) : arg;
    let step;
    switch (flag) {
      case "--gateway-id": {
        const res = readFlagValue(rest, index, flag);
        step = res.step;
        parsed.gatewayId = validateGatewayId(res.value);
        break;
      }
      case "--observation-file": {
        const res = readFlagValue(rest, index, flag);
        step = res.step;
        parsed.observationFile = res.value;
        break;
      }
      case "--config-file": {
        const res = readFlagValue(rest, index, flag);
        step = res.step;
        parsed.configFile = res.value;
        break;
      }
      case "--active-containers": {
        const res = readFlagValue(rest, index, flag);
        step = res.step;
        if (!/^\d+$/.test(res.value)) {
          throw new Error(`Invalid --active-containers "${res.value}"; expected a non-negative integer.`);
        }
        parsed.activeContainers = Number.parseInt(res.value, 10);
        break;
      }
      case "--slice-containers-file": {
        const res = readFlagValue(rest, index, flag);
        step = res.step;
        parsed.sliceContainersFile = res.value;
        break;
      }
      default:
        throw new Error(`Unknown verify-withdrawal argument "${arg}".`);
    }
    index += step;
  }

  if (parsed.observationFile && (parsed.configFile || parsed.activeContainers !== undefined || parsed.sliceContainersFile)) {
    throw new Error("Specify either --observation-file or --config-file with container counts, not both.");
  }
  if (!parsed.observationFile) {
    if (!parsed.configFile) {
      throw new Error("verify-withdrawal requires --observation-file or --config-file.");
    }
    if (parsed.activeContainers === undefined && !parsed.sliceContainersFile) {
      throw new Error("verify-withdrawal with --config-file requires --active-containers or --slice-containers-file.");
    }
    if (parsed.activeContainers !== undefined && parsed.sliceContainersFile) {
      throw new Error("Specify either --active-containers or --slice-containers-file, not both.");
    }
  }
  return parsed;
}

export function evaluateQualificationReceipt(receiptRawBytes, options) {
  const gatewayId = validateGatewayId(options.gatewayId);
  const target = validateTarget(options.target);
  const sandboxImage = validateSandboxImage(options.sandboxImage);
  const qualifiedDesktopImage =
    target === "builder" || options.qualifiedDesktopImage !== undefined
      ? validateDesktopImage(options.qualifiedDesktopImage)
      : undefined;

  const rawBuffer = Buffer.isBuffer(receiptRawBytes) ? receiptRawBytes : Buffer.from(receiptRawBytes, "utf8");
  let receipt;
  try {
    receipt = JSON.parse(rawBuffer.toString("utf8"));
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    throw new Error(`Failed to parse qualification receipt JSON: ${message}`);
  }

  const failures = [];
  if (!receipt || typeof receipt !== "object" || Array.isArray(receipt)) {
    failures.push("Qualification receipt must be a JSON object.");
  } else {
    if (receipt.mode !== "live") {
      failures.push(`Qualification receipt mode must be "live", got ${JSON.stringify(receipt.mode)}.`);
    }
    if (receipt.liveVerified !== true) {
      failures.push(`Qualification receipt liveVerified must be true, got ${JSON.stringify(receipt.liveVerified)}.`);
    }
    if (receipt.verdict !== "PASS") {
      failures.push(`Qualification receipt verdict must be "PASS", got ${JSON.stringify(receipt.verdict)}.`);
    }
    if (receipt.target !== target) {
      failures.push(`Qualification receipt target must be "${target}", got ${JSON.stringify(receipt.target)}.`);
    }
    if (receipt.gatewayId !== gatewayId) {
      failures.push(`Qualification receipt gatewayId must be "${gatewayId}", got ${JSON.stringify(receipt.gatewayId)}.`);
    }
    if (receipt.sandboxImage !== sandboxImage) {
      failures.push(`Qualification receipt sandboxImage must be "${sandboxImage}", got ${JSON.stringify(receipt.sandboxImage)}.`);
    }
    if (target === "builder" || receipt.qualifiedDesktopImage !== undefined) {
      if (receipt.qualifiedDesktopImage !== qualifiedDesktopImage) {
        failures.push(
          `Qualification receipt qualifiedDesktopImage must be "${qualifiedDesktopImage}", got ${JSON.stringify(receipt.qualifiedDesktopImage)}.`,
        );
      }
    }
    if (receipt.fourLayersSummary?.allPassed !== true) {
      failures.push("Qualification receipt fourLayersSummary.allPassed must be true.");
    }
    for (const layer of ["landlockHardRequirement", "defaultDenyBinaryEgressAndFirewall", "l7HttpMethodPathAllowlist", "supervisorCredentialBrokering"]) {
      if (receipt.fourLayersSummary?.[layer]?.passed !== true) failures.push(`Missing or failed layer ${layer}.`);
    }
    if (receipt.passedCount !== REQUIRED_GATE_IDS.length || receipt.totalCount !== REQUIRED_GATE_IDS.length) {
      failures.push("Qualification gate counts do not match the required suite.");
    }
    if (!Array.isArray(receipt.gates)) {
      failures.push("Qualification receipt gates array is required.");
    } else {
      if (receipt.gates.length !== REQUIRED_GATE_IDS.length) failures.push("Expected exactly one result per gate.");
      const failedGates = receipt.gates.filter((gate) =>
        gate?.verdict !== "PASS" || !Array.isArray(gate.failures) || gate.failures.length !== 0 ||
        !Array.isArray(gate.checks) || !gate.checks.length || gate.checks.some((check) => check?.passed !== true)
      ).map((gate) => gate?.id ?? "unknown");
      if (failedGates.length > 0) {
        failures.push(`Qualification receipt contains non-passing gates: ${failedGates.join(", ")}.`);
      }
      const presentGateIds = new Set(receipt.gates.map((gate) => gate?.id));
      const missingGates = REQUIRED_GATE_IDS.filter((id) => !presentGateIds.has(id));
      if (missingGates.length > 0) {
        failures.push(`Qualification receipt is missing required gates: ${missingGates.join(", ")}.`);
      }
    }
  }

  const qualificationReceiptSha256 = sha256Hex(rawBuffer);
  const passed = failures.length === 0;
  const summary = {
    verdict: passed ? "PASS" : "FAIL",
    gatewayId,
    target,
    sandboxImage,
    ...(qualifiedDesktopImage ? { qualifiedDesktopImage } : {}),
    qualificationReceiptSha256,
    receiptMode: typeof receipt?.mode === "string" ? receipt.mode : null,
    receiptVerdict: typeof receipt?.verdict === "string" ? receipt.verdict : null,
    ...(typeof receipt?.timestamp === "string" ? { receiptTimestamp: receipt.timestamp } : {}),
    ...(typeof receipt?.passedCount === "number" ? { gatesPassed: receipt.passedCount } : {}),
    ...(typeof receipt?.totalCount === "number" ? { gatesTotal: receipt.totalCount } : {}),
    ...(options.receiptPath ? { receiptPath: options.receiptPath } : {}),
    failures,
  };

  if (passed && target === "builder") {
    summary.helmPromotion = {
      openShellCanary: {
        builder: {
          gatewayId,
          image: sandboxImage,
          qualifiedDesktopImage,
          qualificationReceiptSha256,
        },
      },
    };
  }

  return summary;
}

export function runQualify(options, deps = {}) {
  const spawn = deps.spawnSync ?? spawnSync;
  const tsxCli = deps.tsxCliPath ?? DEFAULT_TSX_CLI;
  const qualificationCli = deps.qualificationCliPath ?? DEFAULT_QUALIFICATION_CLI;

  if (options.receiptFile) {
    const rawBytes = readFileSync(options.receiptFile);
    const summary = evaluateQualificationReceipt(rawBytes, {
      ...options,
      receiptPath: path.resolve(options.receiptFile),
    });
    return { exitCode: summary.verdict === "PASS" ? 0 : 1, summary };
  }

  const tempDir = mkdtempSync(path.join(tmpdir(), "openshell-canary-qualify-"));
  const cliReceiptPath = path.join(tempDir, "receipt.json");
  const outReceiptPath = options.receiptOut ? path.resolve(options.receiptOut) : null;

  try {
    const cliArgs = [
      tsxCli,
      qualificationCli,
      "--mode=live",
      "--target",
      options.target,
      "--output",
      cliReceiptPath,
      ...options.passThroughArgs,
    ];
    const result = spawn(process.execPath, cliArgs, {
      cwd: deps.cwd ?? REPO_ROOT,
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
    });
    if (result.error) {
      throw new Error(`Failed to execute qualification CLI: ${result.error.message}`);
    }

    let rawBytes;
    try {
      rawBytes = readFileSync(cliReceiptPath);
    } catch (error) {
      if (error && typeof error === "object" && "code" in error && error.code === "ENOENT") {
        const stderrTail = (result.stderr ?? "").trim();
        throw new Error(
          `Qualification CLI exited with status ${result.status ?? "unknown"} without writing receipt${stderrTail ? `: ${stderrTail}` : ""}`,
        );
      }
      throw error;
    }

    // The suite measures behavior. Its caller's requested deployment is
    // never evidence of the gateway or images that ran those checks.
    if (options.observedTargetFile) {
      const observedBytes = readFileSync(options.observedTargetFile);
      const observed = JSON.parse(observedBytes.toString("utf8"));
      const receipt = JSON.parse(rawBytes.toString("utf8"));
      const keys = ["gatewayId", "sandboxImage"];
      if (options.qualifiedDesktopImage !== undefined) keys.push("qualifiedDesktopImage");
      for (const key of keys) {
        if (typeof observed?.[key] !== "string" || (receipt[key] !== undefined && receipt[key] !== observed[key])) {
          throw new Error(`Missing or inconsistent observed ${key}.`);
        }
        receipt[key] = observed[key];
      }
      receipt.observedTargetSha256 = sha256Hex(observedBytes);
      rawBytes = Buffer.from(`${JSON.stringify(receipt, null, 2)}\n`, "utf8");
    }
    const summary = evaluateQualificationReceipt(rawBytes, {
      ...options,
      ...(outReceiptPath ? { receiptPath: outReceiptPath } : {}),
    });
    if (result.status !== 0 && summary.verdict === "PASS") {
      summary.verdict = "FAIL";
      summary.failures.push(`Qualification CLI exited with non-zero status ${result.status}.`);
      delete summary.helmPromotion;
    }
    if (outReceiptPath && result.status === 0 && summary.verdict === "PASS") {
      mkdirSync(path.dirname(outReceiptPath), { recursive: true });
      writeFileSync(outReceiptPath, rawBytes);
    }
    return { exitCode: summary.verdict === "PASS" ? 0 : 1, summary };
  } finally {
    if (tempDir) {
      rmSync(tempDir, { recursive: true, force: true });
    }
  }
}

function resolveSliceContainerCount(observation) {
  if (observation.activeSandboxContainers !== undefined) {
    if (observation.sliceContainers !== undefined &&
        (!Array.isArray(observation.sliceContainers) || observation.sliceContainers.length !== observation.activeSandboxContainers)) {
      return { count: null, error: "Container inventory does not match the reported count." };
    }
    if (!Number.isInteger(observation.activeSandboxContainers) || observation.activeSandboxContainers < 0) {
      return { count: null, error: "activeSandboxContainers must be a non-negative integer." };
    }
    return { count: observation.activeSandboxContainers, error: null };
  }
  if (Array.isArray(observation.sliceContainers)) {
    return { count: observation.sliceContainers.length, error: null };
  }
  return { count: null, error: "Observation must provide integer activeSandboxContainers or sliceContainers array." };
}

export function evaluateWithdrawalObservation(observation, options = {}) {
  const failures = [];
  const gatewayId = options.gatewayId ?? observation?.gatewayId;
  if (options.gatewayId && (options.observationFile || observation?.gatewayId !== undefined) &&
      options.gatewayId !== observation?.gatewayId) {
    failures.push("Withdrawal observation must identify the requested gateway.");
  }
  const config = observation?.openclawConfig ?? observation?.config;

  const hasValidConfig = Boolean(config && typeof config === "object" && !Array.isArray(config));
  if (!hasValidConfig) {
    failures.push("Withdrawal observation must include an openclawConfig object.");
  }

  const pluginEntries = hasValidConfig ? config.plugins?.entries : undefined;
  const openshellPluginAbsent =
    hasValidConfig &&
    !(pluginEntries && typeof pluginEntries === "object" && Object.prototype.hasOwnProperty.call(pluginEntries, "openshell"));
  if (hasValidConfig && !openshellPluginAbsent) {
    failures.push("plugins.entries.openshell must be absent after Builder withdrawal.");
  }

  const openshellSandboxBackendAbsent =
    hasValidConfig && config.agents?.defaults?.sandbox?.backend !== "openshell";
  if (hasValidConfig && !openshellSandboxBackendAbsent) {
    failures.push('agents.defaults.sandbox.backend must not be "openshell" after Builder withdrawal.');
  }

  const execModeDenied = hasValidConfig && config.tools?.exec?.mode === "deny";
  if (hasValidConfig && !execModeDenied) {
    failures.push(`tools.exec.mode must be "deny", got ${JSON.stringify(config.tools?.exec?.mode)}.`);
  }

  const denyList = hasValidConfig && Array.isArray(config.tools?.deny) ? config.tools.deny : [];
  const hasExecDeny = denyList.includes("exec");
  const hasProcessDeny = denyList.includes("process");
  const execAndProcessToolsDenied = hasExecDeny && hasProcessDeny;
  if (hasValidConfig && !execAndProcessToolsDenied) {
    const missing = [!hasExecDeny ? "exec" : null, !hasProcessDeny ? "process" : null].filter(Boolean);
    failures.push(`tools.deny must include both "exec" and "process" (missing: ${missing.join(", ")}).`);
  }

  const { count, error: countError } = resolveSliceContainerCount(observation ?? {});
  if (countError) {
    failures.push(countError);
  } else if (count !== 0) {
    failures.push(`Expected 0 active octosandboxes.slice containers after withdrawal, found ${count}.`);
  }

  const zeroActiveSliceContainers = countError === null && count === 0;
  const passed = failures.length === 0;
  return {
    verdict: passed ? "PASS" : "FAIL",
    ...(gatewayId ? { gatewayId } : {}),
    checks: {
      openshellPluginAbsent,
      openshellSandboxBackendAbsent,
      execModeDenied,
      execAndProcessToolsDenied,
      zeroActiveSliceContainers,
    },
    activeSliceContainerCount: count,
    failures,
  };
}

function parseSliceContainersFile(filePath) {
  const raw = readFileSync(filePath, "utf8").trim();
  if (!raw) {
    throw new Error("Empty slice inventory. Supply an explicit JSON array, including [] for zero containers.");
  }
  if (raw.startsWith("[")) {
    const parsed = JSON.parse(raw);
    if (!Array.isArray(parsed)) {
      throw new Error(`Expected JSON array in ${filePath}`);
    }
    return parsed;
  }
  return raw.split(/\r?\n/).map((line) => line.trim()).filter(Boolean);
}

export function runVerifyWithdrawal(options) {
  let observation;
  if (options.observationFile) {
    const raw = options.observationFile === "-"
      ? readFileSync(0, "utf8")
      : readFileSync(options.observationFile, "utf8");
    observation = JSON.parse(raw);
  } else {
    const openclawConfig = JSON.parse(readFileSync(options.configFile, "utf8"));
    observation = {
      openclawConfig,
      ...(options.activeContainers !== undefined
        ? { activeSandboxContainers: options.activeContainers }
        : { sliceContainers: parseSliceContainersFile(options.sliceContainersFile) }),
    };
  }

  const summary = evaluateWithdrawalObservation(observation, options);
  return { exitCode: summary.verdict === "PASS" ? 0 : 1, summary };
}

function usageText() {
  return [
    "Usage:",
    "  qualify-openshell-canary.mjs qualify \\",
    "    --gateway-id <id> --sandbox-image <ref@sha256:...> \\",
    "    [--target builder|shared-barn] [--desktop-image octogee-computer-<24hex>] \\",
    "    [--observed-target-file <path> --receipt-out <path> | --receipt-file <path>] [-- <cli.ts flags...>]",
    "",
    "  qualify-openshell-canary.mjs verify-withdrawal \\",
    "    [--gateway-id <id>] (--observation-file <path|-> | --config-file <path> (--active-containers <n> | --slice-containers-file <path>))",
  ].join("\n");
}

export function main(argv = process.argv.slice(2), deps = {}) {
  const writeStdout = deps.writeStdout ?? ((text) => process.stdout.write(text));
  const parsed = parseCliArgs(argv);
  if (parsed.command === "help") {
    writeStdout(`${usageText()}\n`);
    return 0;
  }
  const result = parsed.command === "qualify" ? runQualify(parsed, deps) : runVerifyWithdrawal(parsed);
  writeStdout(`${JSON.stringify(result.summary, null, 2)}\n`);
  return result.exitCode;
}

const isDirectEntrypoint =
  typeof process.argv[1] === "string" &&
  import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href;

if (isDirectEntrypoint) {
  try {
    process.exitCode = main(process.argv.slice(2));
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    process.stderr.write(`qualify-openshell-canary error: ${message}\n`);
    process.exitCode = 2;
  }
}
