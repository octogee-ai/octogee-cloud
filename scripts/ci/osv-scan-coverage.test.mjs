import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtempSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import { lockfilePackages, scanCoverage } from "./osv-scan-coverage.mjs";

const names = count => Array.from({ length: count }, (_, index) => `package-${index}`);
const pnpmLock = packages => [
  "---",
  "lockfileVersion: '9.0'",
  "",
  "packages:",
  "",
  "  'pnpm@1.0.0':",
  "    resolution: {integrity: sha512-a}",
  "",
  "---",
  "lockfileVersion: '9.0'",
  "",
  "importers:",
  "",
  "  .:",
  "    dependencies:",
  "      package-0:",
  "        specifier: ^1.0.0",
  "",
  "packages:",
  "",
  ...packages.flatMap(name => [`  ${name}@1.0.0:`, "    resolution: {integrity: sha512-b}", ""]),
  "snapshots:",
  "",
  ...packages.flatMap(name => [`  ${name}@1.0.0: {}`, ""]),
].join("\n");
const npmLock = packages => JSON.stringify({
  packages: {
    "": { name: "root" },
    "node_modules/linked": { link: true, resolved: "packages/linked" },
    ...Object.fromEntries(packages.map(name => [`node_modules/${name}`, { version: "1.0.0" }])),
    "node_modules/package-0/node_modules/package-1": { version: "1.0.0" },
  },
});
const result = (path, packages) => ({
  source: { path, type: "lockfile" },
  packages: packages.map(name => ({ package: { name, version: "1.0.0", ecosystem: "npm" } })),
});
const PNPM_LOCK = "/repo/pnpm-lock.yaml";
const NPM_LOCK = "/repo/tool/package-lock.json";
const files = { [PNPM_LOCK]: pnpmLock(names(600)), [NPM_LOCK]: npmLock(names(40)) };
const coverage = (report, stored = files) => scanCoverage(report, Object.keys(stored), file => stored[file]);
const cutShort = [result(PNPM_LOCK, ["pnpm"]), result(NPM_LOCK, names(40))];

test("counts every package of a two-document pnpm lockfile and each installed npm package once", () => {
  assert.equal(lockfilePackages(PNPM_LOCK, files[PNPM_LOCK]).size, 601);
  assert.equal(lockfilePackages(NPM_LOCK, files[NPM_LOCK]).size, 40);
});

test("accepts a scan that read every lockfile in full", () => {
  const report = { results: [result(PNPM_LOCK, ["pnpm", ...names(600)]), result(NPM_LOCK, names(40))] };
  assert.deepEqual(coverage(report), { failures: [], packages: 641 });
});

test("fails a scan that stopped after the first document of the pnpm lockfile", () => {
  assert.deepEqual(coverage({ results: cutShort }).failures, ["/repo/pnpm-lock.yaml: the scanner read 1 of 601 packages"]);
});

test("fails the same cut-short scan when the lockfile has Windows line endings", () => {
  const stored = { ...files, [PNPM_LOCK]: files[PNPM_LOCK].replaceAll("\n", "\r\n") };
  assert.deepEqual(coverage({ results: cutShort }, stored).failures, ["/repo/pnpm-lock.yaml: the scanner read 1 of 601 packages"]);
});

test("fails a scan that reports as many packages as the lockfile holds, but different ones", () => {
  const others = Array.from({ length: 601 }, (_, index) => `unrelated-${index}`);
  const report = { results: [result(PNPM_LOCK, others), result(NPM_LOCK, names(40))] };
  assert.deepEqual(coverage(report).failures, ["/repo/pnpm-lock.yaml: the scanner read 0 of 601 packages"]);
});

test("fails a scan that never reported one of the lockfiles", () => {
  const report = { results: [result(PNPM_LOCK, ["pnpm", ...names(600)])] };
  assert.deepEqual(coverage(report).failures, ["/repo/tool/package-lock.json: the scanner did not report reading it (40 packages)"]);
});

test("refuses an npm lockfile too old to list its packages, since nothing could be compared", () => {
  const stored = { "/repo/old/package-lock.json": JSON.stringify({ lockfileVersion: 1, dependencies: { "package-0": { version: "1.0.0" } } }) };
  assert.throws(() => coverage({ results: [result("/repo/old/package-lock.json", [])] }, stored), /lockfileVersion 1 has no packages map/);
});

test("fails the job for a cut-short scan when the checkout is reached through a symlink", t => {
  const root = mkdtempSync(join(tmpdir(), "osv-scan-coverage-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const checkout = join(root, "checkout");
  symlinkSync(dirname(fileURLToPath(import.meta.url)), checkout);
  const lockfile = join(root, "pnpm-lock.yaml");
  writeFileSync(lockfile, pnpmLock(names(600)));
  const report = join(root, "osv.json");
  writeFileSync(report, JSON.stringify({ results: [result(lockfile, ["pnpm"])] }));
  const run = spawnSync(process.execPath, [join(checkout, "osv-scan-coverage.mjs"), report, lockfile], { encoding: "utf8" });
  assert.equal(run.status, 3);
  assert.match(run.stderr, /the scanner read 1 of 601 packages/);
});
