#!/usr/bin/env node
// Apply ordered OpenClaw AOT carry patches idempotently: apply-carry-patches.mjs --checkout=<dir> [--patches-dir=<dir>] [--record=<file>] [--dry-run] [--json]
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export const DEFAULT_PATCHES_DIR = fileURLToPath(new URL("./patches", import.meta.url));

function compareCodeUnits(left, right) {
  if (left < right) return -1;
  if (left > right) return 1;
  return 0;
}

function errorDetail(error) {
  if (typeof error?.stderr === "string") return error.stderr;
  return error instanceof Error ? error.message : String(error);
}

function defaultRun(command, args) {
  try {
    const stdout = execFileSync(command, args, {
      encoding: "utf8",
      maxBuffer: 32 * 1024 * 1024,
      stdio: ["ignore", "pipe", "pipe"],
    });
    return { ok: true, status: 0, stdout, stderr: "" };
  } catch (error) {
    return {
      ok: false,
      status: typeof error?.status === "number" ? error.status : 1,
      stdout: typeof error?.stdout === "string" ? error.stdout : "",
      stderr: errorDetail(error),
    };
  }
}

export function listCarryPatches(patchesDir = DEFAULT_PATCHES_DIR) {
  const resolvedDir = resolve(patchesDir);
  if (!existsSync(resolvedDir)) {
    throw new Error(`Carry patches directory does not exist: ${resolvedDir}`);
  }
  return readdirSync(resolvedDir)
    .filter(name => name.endsWith(".patch"))
    .sort(compareCodeUnits)
    .map(name => ({ name, path: join(resolvedDir, name) }));
}

export function carryPatchDigests(patchesDir) {
  return Object.fromEntries(
    listCarryPatches(patchesDir).map(({ name, path }) => [name, createHash("sha256").update(readFileSync(path)).digest("hex")]),
  );
}

export function differingCarryPatches(recorded, expected = carryPatchDigests()) {
  return [...new Set([...Object.keys(expected), ...Object.keys(recorded)])].filter(name => recorded[name] !== expected[name]);
}

function applySinglePatch(patch, resolvedCheckout, dryRun, run) {
  const reverseCheck = run("git", ["-C", resolvedCheckout, "apply", "--reverse", "--check", patch.path]);
  if (reverseCheck.ok) {
    return { patch: patch.name, status: "already-applied" };
  }
  const forwardCheck = run("git", ["-C", resolvedCheckout, "apply", "--check", patch.path]);
  if (forwardCheck.ok) {
    if (dryRun) return { patch: patch.name, status: "would-apply" };
    const applied = run("git", ["-C", resolvedCheckout, "apply", patch.path]);
    if (!applied.ok) {
      const reason = applied.stderr.trim() || `git apply exited ${applied.status}`;
      throw new Error(`Failed to apply carry patch ${patch.name}: ${reason}`);
    }
    return { patch: patch.name, status: "applied" };
  }
  if (!dryRun) {
    const threeWay = run("git", ["-C", resolvedCheckout, "apply", "--3way", patch.path]);
    if (threeWay.ok) return { patch: patch.name, status: "applied", method: "3way" };
  }
  const detail = forwardCheck.stderr.trim() || reverseCheck.stderr.trim() || `git apply exited ${forwardCheck.status}`;
  throw new Error(`Carry patch ${patch.name} failed both reverse-check and forward-check on ${resolvedCheckout}: ${detail}`);
}

export function applyCarryPatches({ checkout, patchesDir = DEFAULT_PATCHES_DIR, dryRun = false, run = defaultRun }) {
  if (typeof checkout !== "string" || !checkout.trim()) {
    throw new Error("--checkout is required");
  }
  const resolvedCheckout = resolve(checkout);
  if (!existsSync(resolvedCheckout)) {
    throw new Error(`OpenClaw checkout directory does not exist: ${resolvedCheckout}`);
  }
  const patches = listCarryPatches(patchesDir);
  const results = patches.map(patch => applySinglePatch(patch, resolvedCheckout, dryRun, run));
  return { checkout: resolvedCheckout, patchesDir: resolve(patchesDir), dryRun, results };
}

function parseArgs(argv) {
  const options = {};
  for (let index = 0; index < argv.length; index += 1) {
    const arg = argv[index];
    if (!arg.startsWith("--")) continue;
    const eq = arg.indexOf("=");
    if (eq !== -1) {
      options[arg.slice(2, eq)] = arg.slice(eq + 1);
    } else if (argv[index + 1] !== undefined && !argv[index + 1].startsWith("--")) {
      options[arg.slice(2)] = argv[index + 1];
      index += 1;
    } else {
      options[arg.slice(2)] = true;
    }
  }
  return options;
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const options = parseArgs(process.argv.slice(2));
  try {
    const patchesDir = typeof options["patches-dir"] === "string" ? options["patches-dir"] : DEFAULT_PATCHES_DIR;
    const report = applyCarryPatches({
      checkout: options.checkout,
      patchesDir,
      dryRun: options["dry-run"] === true,
    });
    if (typeof options.record === "string" && !report.dryRun) {
      writeFileSync(options.record, `${JSON.stringify(carryPatchDigests(patchesDir), null, 2)}\n`);
    }
    if (options.json === true) {
      process.stdout.write(`${JSON.stringify(report, null, 2)}\n`);
    } else {
      for (const entry of report.results) {
        process.stdout.write(`[${entry.status}] ${entry.patch}\n`);
      }
    }
  } catch (error) {
    console.error(error instanceof Error ? error.message : error);
    process.exit(1);
  }
}
