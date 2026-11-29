import { spawnSync } from "node:child_process";
import path from "node:path";
import { expect, it } from "vitest";

const repo = path.resolve(import.meta.dirname, "../../..");
const loader = path.join(repo, "gateway-supervisor/node_modules/tsx/dist/loader.mjs");
const bootModule = path.join(repo, "gateway-supervisor/lib/boot-phases/index.ts");

const RUNNER = `
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const identityStatus = Number(process.env.TEST_IDENTITY_STATUS);
const deps = mod.createDefaultBootDeps({
  env: { ...process.env },
  log: () => {},
  spawn: {
    run: async () => ({ status: identityStatus, stdout: "" }),
    spawnBackground: () => { throw new Error("unexpected"); },
  },
  sleep: async () => {},
});
try {
  await mod.resolveUserIdentity(deps, { gatewayClass: "isolated", gatewayId: "old" });
  process.exit(0);
} catch (error) {
  if (error instanceof mod.BootExit) process.exit(error.exitCode);
  throw error;
}
`;

it.each([
  ["gce-vm", "omarchy", 72, 0],
  ["gce-vm", "x11", 72, 72],
  ["cluster", "x11", 72, 72],
  ["gce-vm", "omarchy", 2, 2],
])("handles %s %s identity exit %s as %s", (runtime, desktop, identityStatus, expected) => {
  const result = spawnSync(
    process.execPath,
    ["--import", loader, "--input-type=module", "-e", RUNNER, bootModule],
    {
      encoding: "utf8",
      env: {
        ...process.env,
        GATEWAY_ID: "old",
        GATEWAY_RUNTIME_KIND: runtime,
        GATEWAY_COMPUTER_DESKTOP: desktop,
        TEST_IDENTITY_STATUS: String(identityStatus),
      },
    },
  );
  expect(result.status, result.stderr).toBe(expected);
});
