import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const SCRIPT_PATH = join(dirname(fileURLToPath(import.meta.url)), "check-test-hygiene.mjs");
const GIT_BIN = "/usr/bin/git";
const FS_IMPORT = "import { readFileSync } from 'node:fs';";
const BASELINE_FILE = "baseline.json";
const EMPTY_BASELINE = { ruleA: [], ruleB: {} };

function withTempRepo(files, baselineObj, fn) {
  const root = mkdtempSync(join(tmpdir(), "hygiene-test-"));
  execFileSync(GIT_BIN, ["init", "-q"], { cwd: root });
  for (const [rel, content] of Object.entries(files)) {
    const full = join(root, rel);
    mkdirSync(dirname(full), { recursive: true });
    writeFileSync(full, content, "utf8");
  }
  execFileSync(GIT_BIN, ["add", "-A"], { cwd: root });
  const baselinePath = join(root, BASELINE_FILE);
  writeFileSync(baselinePath, JSON.stringify(baselineObj, null, 2));
  try {
    fn(root, baselinePath);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
}

function runCheck(root, baselinePath) {
  return spawnSync(
    process.execPath,
    [SCRIPT_PATH, "--root", root, "--baseline", baselinePath],
    { encoding: "utf8" },
  );
}

describe("check-test-hygiene detection", () => {
  it("passes on clean TypeScript and Go code with behavioral tests", () => {
    withTempRepo(
      {
        "src/service.ts": "export function computeTotal(a: number, b: number): number { return a + b; }\n",
        "src/service.spec.ts": [
          FS_IMPORT,
          "import { join } from 'node:path';",
          "const fixture = readFileSync(join(import.meta.dirname, 'fixtures/sample.ts'), 'utf8');",
          "export const ok = fixture.length >= 0;",
          "",
        ].join("\n"),
        "go/pkg/svc.go": "package pkg\nfunc HandleRequest() error { return nil }\n",
        "go/pkg/svc_test.go": [
          "package pkg",
          'import "os"',
          'func TestFixture(t *testing.T) { _, _ = os.ReadFile("testdata/sample.go") }',
          "",
        ].join("\n"),
      },
      EMPTY_BASELINE,
      (root, baseline) => {
        const res = runCheck(root, baseline);
        assert.equal(res.status, 0, res.stderr + res.stdout);
      },
    );
  });

  it("flags new *ForTest, *ForTesting, *ForTests, *TestOnly, and __reset*ForTest exports in TS and Go", () => {
    withTempRepo(
      {
        "src/cache.ts": [
          "export function __resetCacheForTest(): void {}",
          "export function peekStateForTesting(): number { return 0; }",
          "export const debugForTests = true;",
          "export type HookTestOnly = string;",
          "function helperForTest(): void {}",
          "export { helperForTest };",
          "",
        ].join("\n"),
        "go/pkg/store.go": [
          "package pkg",
          "func ResetStoreForTest() {}",
          "func (s *Store) SetClockForTesting() {}",
          "var AllowBypassTestOnly = false",
          "const ModeForTests = 1",
          "",
        ].join("\n"),
      },
      EMPTY_BASELINE,
      (root, baseline) => {
        const res = runCheck(root, baseline);
        assert.notEqual(res.status, 0);
        for (const name of [
          "__resetCacheForTest",
          "peekStateForTesting",
          "debugForTests",
          "HookTestOnly",
          "helperForTest",
          "ResetStoreForTest",
          "SetClockForTesting",
          "AllowBypassTestOnly",
          "ModeForTests",
        ]) {
          assert.ok(res.stderr.includes(name), `Expected stderr to include ${name}:\n${res.stderr}`);
        }
      },
    );
  });

  it("flags new test readFileSync and os.ReadFile source-scraping calls", () => {
    withTempRepo(
      {
        "src/server.spec.ts": [
          FS_IMPORT,
          "import { join } from 'node:path';",
          "const src = readFileSync(join(import.meta.dirname, '../src/server.ts'), 'utf8');",
          "export const len = src.length;",
          "",
        ].join("\n"),
        "go/pkg/server_test.go": [
          "package pkg",
          'import "os"',
          'func TestScrape(t *testing.T) { _, _ = os.ReadFile("../server.go") }',
          "",
        ].join("\n"),
      },
      EMPTY_BASELINE,
      (root, baseline) => {
        const res = runCheck(root, baseline);
        assert.notEqual(res.status, 0);
        assert.match(res.stderr, /src\/server\.spec\.ts/);
        assert.match(res.stderr, /go\/pkg\/server_test\.go/);
      },
    );
  });

  it("allows temp-dir reads and commented-out mentions without false positives", () => {
    withTempRepo(
      {
        "src/clean.ts": [
          "// export function ignoredForTest(): void {}",
          "/* export const alsoIgnoredTestOnly = true; */",
          "export function realFunc(): void {}",
          "",
        ].join("\n"),
        "src/clean.test.ts": [
          "import { mkdtempSync, readFileSync } from 'node:fs';",
          "import { tmpdir } from 'node:os';",
          "import { join } from 'node:path';",
          "const dir = mkdtempSync(join(tmpdir(), 'out-'));",
          "export const out = readFileSync(join(dir, 'bundle.js'), 'utf8');",
          "export const golden = readFileSync(join(import.meta.dirname, 'golden/app.ts'), 'utf8');",
          "",
        ].join("\n"),
        "go/pkg/clean_test.go": [
          "package pkg",
          'import ("os"; "path/filepath"; "testing")',
          "func TestTemp(t *testing.T) {",
          "  d := t.TempDir()",
          '  _, _ = os.ReadFile(filepath.Join(d, "gen.go"))',
          "}",
          "",
        ].join("\n"),
      },
      EMPTY_BASELINE,
      (root, baseline) => {
        const res = runCheck(root, baseline);
        assert.equal(res.status, 0, res.stderr + res.stdout);
      },
    );
  });
});

describe("check-test-hygiene baseline ratchet", () => {
  it("passes on allowlisted baseline entries and fails when a new violation or growth is added", () => {
    withTempRepo(
      {
        "src/legacy.ts": "export function resetLegacyForTest(): void {}\n",
        "src/legacy.spec.ts": [
          FS_IMPORT,
          "const a = readFileSync('src/legacy.ts', 'utf8');",
          "export const ok = a.length;",
          "",
        ].join("\n"),
      },
      {
        ruleA: ["src/legacy.ts::resetLegacyForTest"],
        ruleB: { "src/legacy.spec.ts": 1 },
      },
      (root, baseline) => {
        const okRes = runCheck(root, baseline);
        assert.equal(okRes.status, 0, okRes.stderr + okRes.stdout);

        writeFileSync(
          join(root, "src/legacy.spec.ts"),
          [
            FS_IMPORT,
            "const a = readFileSync('src/legacy.ts', 'utf8');",
            "const b = readFileSync('src/other.ts', 'utf8');",
            "export const ok = a.length + b.length;",
            "",
          ].join("\n"),
        );
        const growRes = runCheck(root, baseline);
        assert.notEqual(growRes.status, 0);
        assert.match(growRes.stderr, /src\/legacy\.spec\.ts/);
      },
    );
  });

  it("does not let quotes inside regex literals hide subsequent violations", () => {
    withTempRepo(
      {
        "src/regex.spec.ts": [
          FS_IMPORT,
          "const a = readFileSync('src/one.ts', 'utf8');",
          'const re = /foo="([^"]+)"/g;',
          "const b = readFileSync('src/two.ts', 'utf8');",
          "export const out = a.length + b.length + re.source.length;",
          "",
        ].join("\n"),
      },
      EMPTY_BASELINE,
      (root, baseline) => {
        const res = runCheck(root, baseline);
        assert.notEqual(res.status, 0);
        assert.match(res.stderr, /src\/regex\.spec\.ts \(2 found, baseline allows 0\)/);
      },
    );
  });

  it("fails on stale baseline entries after debt is removed", () => {
    withTempRepo(
      { "src/clean.ts": "export function ok(): void {}\n" },
      {
        ruleA: ["src/clean.ts::oldForTest"],
        ruleB: { "src/removed.spec.ts": 1 },
      },
      (root, baseline) => {
        const res = runCheck(root, baseline);
        assert.notEqual(res.status, 0);
        assert.match(res.stderr, /stale/i);
        assert.match(res.stderr, /oldForTest/);
        assert.match(res.stderr, /src\/removed\.spec\.ts/);
      },
    );
  });

  it("skips tracked files that were removed from the working tree without failing", () => {
    withTempRepo(
      {
        "src/clean.ts": "export function ok(): void {}\n",
        "src/deleted.ts": "export function goneForTest(): void {}\n",
      },
      EMPTY_BASELINE,
      (root, baseline) => {
        rmSync(join(root, "src/deleted.ts"));
        const res = runCheck(root, baseline);
        assert.equal(res.status, 0, res.stderr + res.stdout);
      },
    );
  });
});
