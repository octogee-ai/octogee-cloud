import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, test } from "node:test";
import { fileURLToPath } from "node:url";

const script = fileURLToPath(new URL("release.mjs", import.meta.url));
const sha = "a".repeat(40);
const image = "ghcr.io/example/orders@sha256:" + "b".repeat(64);

// A local executable with no credentials or network. Each invocation receives
// the real CLI arguments and shares only files in the disposable test directory.
const stub = `#!/usr/bin/env node
import { appendFileSync, existsSync, readFileSync, unlinkSync, writeFileSync } from "node:fs";
const [op, run, sha, image, share] = process.argv.slice(2);
const { SCENARIO: scenario } = process.env;
const previous = "ghcr.io/example/orders@sha256:" + "d".repeat(64);
const record = { op, run, sha, image, share };
appendFileSync("calls", JSON.stringify(record) + "\\n");
if (op === "acquire") writeFileSync("lock", run, { flag: "wx" });
if (readFileSync("lock", "utf8") !== run) process.exit(3);
if (op === "acquire" && scenario === "malformed") {
  console.log("invalid");
  process.exit(0);
}
if (op === "unlock") unlinkSync("lock");
if (op === "tip") {
  const stale = scenario === "stale" || (scenario === "overtaken" && existsSync("live"));
  console.log(stale ? "c".repeat(40) : sha);
  process.exit(0);
}
if (op === "canary" || op === "promote") writeFileSync("live", op);
if (op === "rollback") {
  if (scenario === "rollback-failure") process.exit(1);
  writeFileSync("live", "previous");
}
if ((scenario === "lost-reply" && op === "canary") || (scenario === "partial" && op === "promote")) process.exit(1);
console.log(JSON.stringify({
  previous: scenario === "unpinned" ? "example/orders:latest" : previous,
  restored: scenario === "wrong-rollback" ? image : previous,
  run: scenario === "wrong-owner" ? "other" : run,
  image: scenario === "wrong-build" && op === "stage" ? "other" : image,
  correctedBeforeLock: true, rejectedAfterLock: true, unchangedAfterLock: scenario !== "bad-lock",
  percent: Number(share), cohort: scenario === "global" ? "all" : "canary",
  seconds: scenario === "early" ? 299 : 300, eligible: scenario === "tiny" ? 99 : 100,
  corrected: scenario === "poor" ? 98 : 99, changesAfterLock: ["unsafe", "rollback-failure", "wrong-rollback"].includes(scenario) ? 1 : 0,
}));
`;

async function simulate(t, scenario) {
  const cwd = mkdtempSync(join(tmpdir(), "orders-gate-"));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  mkdirSync(join(cwd, "ci"));
  writeFileSync(join(cwd, "package.json"), '{"type":"module"}');
  writeFileSync(join(cwd, "ci/release-adapter"), stub, { mode: 0o700 });
  if (scenario === "busy") writeFileSync(join(cwd, "lock"), "other");
  const { status, stderr } = await new Promise(resolve => execFile(process.execPath, [script], {
    cwd, encoding: "utf8", timeout: 30_000,
    env: { PATH: process.env.PATH, GITHUB_SHA: sha, GITHUB_EVENT_NAME: "push",
      GITHUB_REF: "refs/heads/main", RELEASE_IMAGE: image, SCENARIO: scenario },
  }, (error, _stdout, output) => resolve({ status: error ? error.code : 0, stderr: output })));
  const calls = readFileSync(join(cwd, "calls"), "utf8").trim().split("\n").map(line => JSON.parse(line));
  assert.ok(calls.every(c => c.run === calls[0].run && c.sha === sha && c.image === image));
  assert.equal(status, scenario === "ok" ? 0 : 1, stderr);
  return { locked: existsSync(join(cwd, "lock")), ops: calls.map(c => c.op), calls, read: name => readFileSync(join(cwd, name), "utf8") };
}

describe("release gate", { concurrency: true }, () => {
  test("one immutable image advances through staging and a five percent canary", async t => {
    const { ops, calls, read } = await simulate(t, "ok");
    assert.deepEqual(ops, ["acquire", "tip", "stage", "accept", "tip", "canary", "observe", "tip", "promote", "unlock"]);
    assert.equal(calls.find(c => c.op === "canary").share, "5");
    assert.equal(read("live"), "promote");
  });

  test("overlapping release leaves the original owner's lock intact", async t => {
    const { ops, read } = await simulate(t, "busy");
    assert.deepEqual(ops, ["acquire"]);
    assert.equal(read("lock"), "other");
  });

  for (const scenario of ["malformed", "unpinned", "wrong-owner"]) {
    test("release only this reservation on invalid acquisition reply " + scenario, async t => {
      const { ops, locked } = await simulate(t, scenario);
      assert.deepEqual(ops, ["acquire", "unlock"]);
      assert.equal(locked, false);
    });
  }

  for (const scenario of ["bad-lock", "wrong-build", "stale"]) {
    test("reject before production " + scenario, async t => {
      const { ops } = await simulate(t, scenario);
      assert.ok(!ops.includes("canary") && !ops.includes("promote") && !ops.includes("rollback"));
      assert.equal(ops.at(-1), "unlock");
    });
  }

  for (const scenario of ["tiny", "early", "poor", "unsafe", "global", "overtaken", "lost-reply", "partial"]) {
    test("restore previous production " + scenario, async t => {
      const { ops, read } = await simulate(t, scenario);
      assert.equal(ops.includes("promote"), scenario === "partial");
      assert.deepEqual(ops.slice(-2), ["rollback", "unlock"]);
      assert.equal(read("live"), "previous");
    });
  }

  for (const scenario of ["rollback-failure", "wrong-rollback"]) {
    test("block further releases " + scenario, async t => {
      const { ops, calls, read } = await simulate(t, scenario);
      assert.equal(ops.at(-1), "rollback");
      assert.equal(read("lock"), calls[0].run);
    });
  }
});
