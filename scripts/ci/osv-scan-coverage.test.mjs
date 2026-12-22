import assert from "node:assert/strict";
import test from "node:test";

import { lockfilePackageCount, scanCoverage } from "./osv-scan-coverage.mjs";

const names = count => Array.from({ length: count }, (_, index) => `package-${index}`);
const pnpmLock = packages => [
  "---",
  "lockfileVersion: '9.0'",
  "",
  "packages:",
  "",
  "  'pnpm@12.23.0':",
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
const files = { "/repo/pnpm-lock.yaml": pnpmLock(names(600)), "/repo/tool/package-lock.json": npmLock(names(40)) };
const coverage = report => scanCoverage(report, Object.keys(files), file => files[file]);

test("counts every package of a two-document pnpm lockfile and each installed npm package once", () => {
  assert.equal(lockfilePackageCount("/repo/pnpm-lock.yaml", files["/repo/pnpm-lock.yaml"]), 601);
  assert.equal(lockfilePackageCount("/repo/tool/package-lock.json", files["/repo/tool/package-lock.json"]), 40);
});

test("accepts a scan that read every lockfile in full", () => {
  const report = { results: [result("/repo/pnpm-lock.yaml", ["pnpm", ...names(600)]), result("/repo/tool/package-lock.json", names(40))] };
  assert.deepEqual(coverage(report), { failures: [], packages: 641 });
});

test("fails a scan that stopped after the first document of the pnpm lockfile", () => {
  const report = { results: [result("/repo/pnpm-lock.yaml", ["pnpm"]), result("/repo/tool/package-lock.json", names(40))] };
  assert.deepEqual(coverage(report).failures, ["/repo/pnpm-lock.yaml: the scanner read 1 of 601 packages"]);
});

test("fails a scan that never reported one of the lockfiles", () => {
  const report = { results: [result("/repo/pnpm-lock.yaml", ["pnpm", ...names(600)])] };
  assert.deepEqual(coverage(report).failures, ["/repo/tool/package-lock.json: the scanner did not report reading it (40 packages)"]);
});
