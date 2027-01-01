import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import test from "node:test";
import { fileURLToPath } from "node:url";

import { PINS, compareVersions, githubReleases, parseOptions, filesHolding, installScriptChanges, pickCooled, pinnedValues, rewrite } from "./weekly-image-refresh.mjs";

const cutoff = new Date("2026-12-14T23:59:59Z");
const releases = [
  { version: "2.1.337", date: "2026-12-05T00:00:00Z" },
  { version: "2.1.347", date: "2026-12-14T10:00:00Z" },
  { version: "2.1.353", date: "2026-12-18T00:00:00Z" },
  { version: "3.0.0", date: "2026-12-01T00:00:00Z" },
  { version: "2.2.0-beta.1", date: "2026-12-02T00:00:00Z" },
];

test("picks the newest release of the current line that has finished its cooldown", () => {
  assert.deepEqual(pickCooled(releases, { current: "2.1.337", cutoff }), { target: "2.1.347", newest: "3.0.0" });
});

test("keeps the current pin when nothing newer has cooled, and never moves backwards", () => {
  assert.equal(pickCooled(releases, { current: "2.1.353", cutoff }).target, "2.1.353");
  assert.equal(pickCooled([], { current: "1.0.0", cutoff }).target, "1.0.0");
});

test("holds a patch line when asked and crosses majors only when the pin allows it", () => {
  const kubectl = [
    { version: "1.36.8", date: "2026-12-09T00:00:00Z" },
    { version: "1.38.0", date: "2026-12-01T00:00:00Z" },
  ];
  assert.equal(pickCooled(kubectl, { current: "1.36.6", cutoff, sameLine: 2 }).target, "1.36.8");
  assert.equal(pickCooled(kubectl, { current: "1.36.6", cutoff, sameLine: 0 }).target, "1.38.0");
});

test("orders versions numerically", () => {
  assert.ok(compareVersions("12.29.0", "12.3.9") > 0);
  assert.equal(compareVersions("v4.3.3", "4.3.3"), 0);
});

test("rewrites only the captured value and reports values that were out of step", () => {
  const source = 'go-version: "1.27.4"\n# upload-artifact v1.27.4\ngo-version: \'1.27.5\'\n';
  const result = rewrite(source, { pattern: "go-version: [\"'](\\d+\\.\\d+\\.\\d+)[\"']" }, "1.27.4", "1.27.6");
  assert.equal(result.updated, 'go-version: "1.27.6"\n# upload-artifact v1.27.4\ngo-version: \'1.27.6\'\n');
  assert.equal(result.count, 2);
  assert.deepEqual(result.mismatched, ["1.27.5"]);
});

test("replaces a bare value only where it is not part of a longer version", () => {
  const result = rewrite("pnpm 12.27.0, not 112.27.0 or 12.27.01", {}, "12.27.0", "12.29.0");
  assert.equal(result.updated, "pnpm 12.29.0, not 112.27.0 or 12.27.01");
});

test("moves an install-script allowance with the lock and asks about anything else", () => {
  const lock = {
    "node_modules/pnpm": { version: "12.29.0", hasInstallScript: true },
    "node_modules/esbuild": { version: "0.28.2", hasInstallScript: true },
    "node_modules/fsevents": { version: "2.3.3", hasInstallScript: true, os: ["darwin"] },
    "node_modules/a/node_modules/sharp": { version: "1.0.0", hasInstallScript: true, cpu: ["x64", "arm64"] },
  };
  assert.deepEqual(installScriptChanges(["pnpm@12.27.0", "esbuild@0.28.2", "re2@1.27.0"], lock), {
    moved: [{ name: "pnpm", current: "12.27.0", next: "12.29.0" }],
    review: ["re2@1.27.0: lock has no install script for it", "sharp@1.0.0: new install script"],
  });
});

test("names only files that exist for every pin it rewrites", () => {
  const root = fileURLToPath(new URL("../../", import.meta.url));
  for (const pin of PINS) {
    for (const site of pin.sites) {
      for (const file of site.files.filter(candidate => !/[*:]/.test(candidate))) {
        assert.ok(existsSync(`${root}${file}`), `${pin.name}: ${file}`);
      }
    }
  }
});

test("pins every repeated version to one value across the repository", () => {
  for (const pin of PINS) assert.equal(pinnedValues(pin).length, 1, `${pin.name}: ${pinnedValues(pin).join(", ")}`);
});

test("follows digests only in the files a selected pin lives in", () => {
  const root = fileURLToPath(new URL("../../", import.meta.url));
  const go = PINS.find(pin => pin.name === "go");
  const [current] = pinnedValues(go);
  const files = [...filesHolding([{ pin: go, current, target: current }])];
  const dockerfiles = files.filter(file => file.includes("Dockerfile"));
  assert.ok(dockerfiles.length > 0);
  for (const file of dockerfiles) assert.match(readFileSync(`${root}${file}`, "utf8"), /golang:/, file);
  assert.ok(!files.includes("gateway/Dockerfile.base"));
});

test("checks the stable Bun compiler release against the archive builder", () => {
  const bun = PINS.find(pin => pin.name === "bun");
  const [current] = pinnedValues(bun);
  const next = `${current.split(".")[0]}.999.1`;
  const release = { published_at: "2026-12-01T00:00:00Z", tag_name: `bun-v${next}` };
  const candidates = githubReleases([
    release,
    { ...release, tag_name: "bun-v2.0.0", prerelease: true },
    { ...release, tag_name: "bun-v3.0.0", draft: true },
    { ...release, tag_name: "v9.0.0" },
  ], bun.tagPrefix);
  assert.deepEqual(pickCooled(candidates, { current, cutoff }), { target: next, newest: next });
  assert.ok(bun.manual);
});

test("requires the full seven days for Builder tools even on the cutoff date", () => {
  const now = new Date("2026-12-31T14:00:00Z");
  const { cutoff } = parseOptions(["check"], now);
  assert.equal(cutoff.toISOString(), "2026-12-24T14:00:00.000Z");
  assert.deepEqual(parseOptions(["check", "--date=2026-12-31"], now).cutoff, cutoff);
  assert.deepEqual(parseOptions(["check", "--date=2027-01-01"], now).cutoff, cutoff);
});

test("uses the entire UTC day for historical runs and rejects invalid dates", () => {
  const now = new Date("2026-12-31T14:00:00Z");
  const { cutoff } = parseOptions(["check", "--date=2026-12-30"], now);
  assert.equal(cutoff.toISOString(), "2026-12-23T23:59:59.999Z");
  for (const date of ["", "2026-02-29", "2026-12-31T15:00:00Z"]) {
    assert.throws(() => parseOptions(["check", `--date=${date}`], now), /Invalid refresh date/);
  }
});

test("only an explicit zero disables the cooldown", () => {
  const now = new Date("2026-12-31T14:00:00Z");
  for (const days of ["", " ", "-1", "1.5", "0=7"]) {
    assert.throws(() => parseOptions(["apply", `--cooldown-days=${days}`], now), /Invalid cooldown days/);
  }
  assert.deepEqual(parseOptions(["apply", "--cooldown-days=0"], now).cutoff, now);
});
