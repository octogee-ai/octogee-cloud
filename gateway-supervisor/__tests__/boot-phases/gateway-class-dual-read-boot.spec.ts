import { spawnSync } from "node:child_process";
import path from "node:path";
import { describe, expect, it } from "vitest";

const repo = path.resolve(import.meta.dirname, "../../..");
const loader = path.join(repo, "gateway-supervisor/node_modules/tsx/dist/loader.mjs");
const bootModule = path.join(repo, "gateway-supervisor/lib/boot-phases/index.ts");

const RUNNER = `
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const deps = mod.createDefaultBootDeps({ env: { ...process.env } });
try {
  const validated = mod.prepareBaseEnvAndValidate(deps);
  process.stdout.write(validated.gatewayClass);
} catch (error) {
  if (error instanceof mod.BootExit) process.exit(error.exitCode);
  throw error;
}
`;

function boot(env: Record<string, string>) {
  const run = spawnSync(
    process.execPath,
    ["--import", loader, "--input-type=module", "-e", RUNNER, bootModule],
    {
      encoding: "utf8",
      env: { PATH: process.env.PATH, ...env },
    },
  );
  return { status: run.status, effectiveClass: run.stdout, stderr: run.stderr };
}

describe("gateway entrypoint class and profile", () => {
  it("boots the class and profile a previous controller renders as builder exactly as isolated", () => {
    const isolated = boot({ GATEWAY_CLASS: "isolated", GATEWAY_PROFILE: "isolated" });
    expect(isolated).toMatchObject({ status: 0, effectiveClass: "isolated" });
    expect(boot({ GATEWAY_CLASS: "builder", GATEWAY_PROFILE: "builder" })).toEqual(isolated);
    expect(boot({ GATEWAY_CLASS: "isolated", GATEWAY_PROFILE: "builder" })).toEqual(isolated);
    expect(boot({})).toMatchObject({ status: 0, effectiveClass: "shared" });
  });

  it("still refuses unknown classes and profiles", () => {
    expect(boot({ GATEWAY_CLASS: "operator" })).toMatchObject({
      status: 1,
      stderr: expect.stringContaining("GATEWAY_CLASS must be shared or isolated"),
    });
    expect(boot({ GATEWAY_CLASS: "isolated", GATEWAY_PROFILE: "operator" })).toMatchObject({
      status: 1,
      stderr: expect.stringContaining("GATEWAY_PROFILE must be standard or isolated"),
    });
  });
});
