import { execFileSync, spawnSync } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import path from "node:path";
import { parseAllDocuments } from "yaml";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

const root = path.resolve(import.meta.dirname, "../..");
const shim = path.join(root, "gateway/bundled-entrypoint-runner.sh");
const required = {
  "image.repository": "example/gateway",
  "gatewayEdge.image.repository": "example/edge",
  "env.mmSiteUrl": "https://example.test",
  "env.mmInternalUrl": "http://mattermost:8065",
  "gatewayEdge.publicAppOrigins[0]": "https://app-test.example.com",
};
const isolated = { gatewayClass: "isolated", imageProfile: "isolated", sizingTier: "s", rollStrategy: "recreate" };

interface Container { name: string; command?: string[]; lifecycle?: { preStop?: { exec?: { command?: string[] } } } }

function render(values: Record<string, string>): { containers: Container[]; initContainers: Container[] } {
  const args = ["template", "audit", "charts/octogee-gateway"];
  for (const [key, value] of Object.entries({ gatewayId: "audit", ...required, ...values })) args.push("--set", `${key}=${value}`);
  const rendered = execFileSync("helm", args, { cwd: root, encoding: "utf8" });
  const deployment = parseAllDocuments(rendered).map((doc) => doc.toJSON()).find((doc) => doc?.kind === "Deployment");
  return deployment.spec.template.spec;
}

let dir: string;
beforeEach(() => { dir = mkdtempSync("/tmp/octogee-prestop-"); });
afterEach(() => { rmSync(dir, { recursive: true, force: true }); });

function stubs(flushStatus: number): Record<string, string> {
  writeFileSync(path.join(dir, "timeout"), `#!/bin/sh\necho "$@" > ${dir}/timeout.args\nshift\nexec "$@"\n`, { mode: 0o700 });
  writeFileSync(path.join(dir, "octogee-supervisor"), [
    "#!/bin/sh",
    `if [ "$1" = --supports ]; then exit 0; fi`,
    `echo "$@" > ${dir}/supervisor.args`,
    "echo flush-started",
    "echo flush-detail >&2",
    `exit ${flushStatus}`,
  ].join("\n") + "\n", { mode: 0o700 });
  return { ...process.env, PATH: `${dir}:${process.env.PATH}`, OCTOGEE_SUPERVISOR_BIN: path.join(dir, "octogee-supervisor"), OCTOGEE_TEST_SHIM: shim } as Record<string, string>;
}

function localize(command: string): string {
  return command
    .replaceAll("/octogee/gateway/bundled-entrypoint-runner.sh", '"$OCTOGEE_TEST_SHIM"')
    .replaceAll("/proc/1/fd/1", `${dir}/stdout`)
    .replaceAll("/proc/1/fd/2", `${dir}/stderr`)
    .replaceAll("/home/node/.openclaw/prestop-finished", `${dir}/prestop-finished`);
}

function runHook(values: Record<string, string>, flushStatus: number) {
  const gateway = render(values).containers.find((container) => container.name === "gateway")!;
  const command = localize(gateway.lifecycle!.preStop!.exec!.command![2]);
  return spawnSync("sh", ["-c", command], { env: stubs(flushStatus), encoding: "utf8" });
}

describe("gateway preStop hook", () => {
  it.each([0, 3])("runs the supervisor prestop-flush through the entrypoint shim within the timeout and returns its exit %s", (status) => {
    const result = runHook({}, status);
    expect(result.status).toBe(status);
    expect(readFileSync(`${dir}/supervisor.args`, "utf8").trim()).toBe("prestop-flush");
    expect(readFileSync(`${dir}/timeout.args`, "utf8").trim()).toBe(`10s ${shim} /octogee/scripts/entrypoints/prestop-flush.ts`);
    expect(readFileSync(`${dir}/stdout`, "utf8")).toContain("flush-started");
    const errors = readFileSync(`${dir}/stderr`, "utf8");
    expect(errors).toContain("flush-detail");
    if (status) expect(errors).toContain(`🔴 [prestop-flush] failed exitCode=${status}`);
    else expect(errors).not.toContain("failed exitCode");
    expect(existsSync(`${dir}/prestop-finished`)).toBe(false);
  });

  it.each([0, 3])("tells the edge sidecar an ephemeral home flush finished, with exit %s", (status) => {
    const result = runHook({ ...isolated, ephemeralHomeGiB: "4" }, status);
    expect(result.status).toBe(status);
    expect(readFileSync(`${dir}/supervisor.args`, "utf8").trim()).toBe("prestop-flush");
    expect(existsSync(`${dir}/prestop-finished`)).toBe(true);
  });
});

describe("VM-isolated fix-perms init container", () => {
  it("prepares project storage through the supervisor via the entrypoint shim", () => {
    const fixPerms = render({ ...isolated, runtimeKind: "gce-vm" }).initContainers.find((container) => container.name === "fix-perms")!;
    const line = fixPerms.command![2].split("\n").map((entry) => entry.trim()).find((entry) => entry.includes("prepare-project-storage"));
    expect(line).toBe("/octogee/gateway/bundled-entrypoint-runner.sh /octogee/scripts/entrypoints/prepare-project-storage.ts");
    const result = spawnSync("sh", ["-c", localize(line!)], { env: stubs(0), encoding: "utf8" });
    expect(result.status).toBe(0);
    expect(readFileSync(`${dir}/supervisor.args`, "utf8").trim()).toBe("prepare-project-storage");
  });
});
