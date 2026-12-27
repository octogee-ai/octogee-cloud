import assert from "node:assert/strict";
import test from "node:test";
import { violations } from "./check-backend-typescript.mjs";

test("rejects new services, tests, tools, and renamed or reintroduced backend files", () => {
  const blocked = [
    "provisioning-service/conformance/smoke.ts",
    "core/src/x.spec.cts",
    "scripts/ops/tool.mts",
    "shared/server/writer.ts",
    "fleet-controller/src/other.tsx",
    "new-server/index.TS",
    "new-server/index.d.mts",
    "new-server/file\nname.ts"
  ];
  const allowed = [
    "gateway/openclaw-plugin-types/api.d.ts",
    "gateway/extensions/platform/tools.ts",
    "new-server/main.go",
    "new-server/router_test.go"
  ];
  const existing = "core/src/legacy.ts";
  const deleted = "core/src/removed.ts";
  assert.deepEqual(violations([existing, ...blocked, ...allowed], [existing, deleted]), blocked);
  assert.deepEqual(violations([deleted], [existing]), [deleted]);
});


test("the migrated service stays Go-only even against a pre-migration base", () => {
  const old = ["provisioning-service/conformance/__tests__/api.conformance.ts"];
  assert.deepEqual(violations(old, old), old);
});
