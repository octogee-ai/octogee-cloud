import { spawnSync } from "node:child_process";
import { chmod, mkdir, mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterEach, expect, it } from "vitest";

const repo = path.resolve(import.meta.dirname, "../../..");
const loader = path.join(repo, "gateway-supervisor/node_modules/tsx/dist/loader.mjs");
const bootModule = path.join(repo, "gateway-supervisor/lib/boot-phases/index.ts");
const roots: string[] = [];
afterEach(async () => {
  for (const root of roots.splice(0)) await rm(root, { recursive: true, force: true });
});

const RUNNER = `
import fs from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const state = process.env.TEST_OPENCLAW_DIR;
const env = { ...process.env };
const deps = mod.createDefaultBootDeps({
  env,
  paths: { ...mod.createDefaultBootPaths(env), openclawDir: state },
  log: () => {},
});
const { openclawDir } = mod.prepareBaseEnvAndValidate(deps);
mod.ensureWorkspaceStructure(deps, openclawDir);
fs.mkdirSync(path.join(openclawDir, "control"), { mode: 0o700 });
for (const p of [openclawDir, path.join(openclawDir, "control")]) {
  console.log("mode=" + (fs.statSync(p).mode & 0o7777).toString(8));
}
`;

it.each(["isolated", "shared"])("makes the %s OpenClaw state root private before any pre-boot step runs", async (gatewayClass) => {
  const root = await mkdtemp(path.join(tmpdir(), "openclaw-dir-private-"));
  roots.push(root);
  const state = path.join(root, ".openclaw");
  await mkdir(state);
  await chmod(state, 0o2775);
  const result = spawnSync(
    process.execPath,
    ["--import", loader, "--input-type=module", "-e", RUNNER, bootModule],
    {
      encoding: "utf8",
      env: {
        ...process.env,
        HOME: root,
        TEST_OPENCLAW_DIR: state,
        GATEWAY_CLASS: gatewayClass,
        GATEWAY_RUNTIME_KIND: "cluster",
        GATEWAY_ID: "gw-private",
      },
    },
  );
  expect(result.status, result.stderr).toBe(0);
  expect(result.stdout).toContain("mode=700\nmode=700\n");
});
