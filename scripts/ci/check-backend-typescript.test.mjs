import { execFileSync, spawnSync } from "node:child_process";
import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import assert from "node:assert/strict";
import test from "node:test";
import { violations } from "./check-backend-typescript.mjs";

test("backend TypeScript is refused wherever it appears", () => {
  const refused = [
    "core/src/index.ts",
    "fleet-controller/go/sneak.ts",
    "new-service/index.TS",
    "new-service/index.d.mts",
    "new-service/file\nname.ts",
    "platform-api/src/server.tsx",
    "provisioning-service/src/index.ts",
    "scripts/ci/checks.mts",
    "scripts/deploy.spec.ts",
    "shared/server/writer.ts",
    "tests/journey.test.cts",
  ];
  const kept = [
    "gateway/extensions/platform/octogee-chat-tools/index.ts",
    "gateway/openclaw-plugin-types/plugin-sdk/core.d.ts",
    "new-service/main.go",
    "shared/server/user-claim.ts",
    "shared/types/catalog.ts",
  ];
  assert.deepEqual(violations([...refused, ...kept]), refused);
});

test("a check from a nested directory covers the whole repository", t => {
  const root = mkdtempSync(join(tmpdir(), "backend-guard-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const git = (...args) => execFileSync("/usr/bin/git", args, { cwd: root, encoding: "utf8" });
  const script = fileURLToPath(new URL("./check-backend-typescript.mjs", import.meta.url));
  const check = () => spawnSync(process.execPath, [script], { cwd: join(root, "nested"), encoding: "utf8" });
  git("init", "-q");
  mkdirSync(join(root, "nested"));
  writeFileSync(join(root, "main.go"), "");
  git("add", "main.go");
  assert.equal(check().status, 0);
  writeFileSync(join(root, "outside.ts"), "");
  git("add", "outside.ts");
  const run = check();
  assert.equal(run.status, 1);
  assert.match(run.stderr, /"outside[.]ts"/);
});
