import { spawn, spawnSync } from "node:child_process";
import { once } from "node:events";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { delimiter, join } from "node:path";
import { fileURLToPath } from "node:url";
import { expect, it } from "vitest";

const helper = fileURLToPath(new URL("../ops/project-home.mjs", import.meta.url));
const args = ["fixture-kubeconfig", "fixture-namespace"];
const chatAndGit = ["svc/mattermost 8065:8065", "svc/octogee-gitea-http 3000:3000"];

it.each([
  { flags: [], apiPort: 3001, services: ["svc/octogee-api 3001:3001", ...chatAndGit] },
  { flags: ["--openclaw"], apiPort: 3002, services: ["svc/octogee-api 3002:3001", "svc/gateway-router 3001:3001", ...chatAndGit] },
])("forwards Project home on localhost:$apiPort with the correct services", async ({ flags, apiPort, services }) => {
  const scratch = mkdtempSync(join(tmpdir(), "project-home-test-"));
  const log = join(scratch, "kubectl.log");
  writeFileSync(join(scratch, "kubectl"), `#!/usr/bin/env node
const args = process.argv.slice(2);
const [local, remote] = args.at(-1).split(":");
require("node:fs").appendFileSync(process.env.PROJECT_HOME_TEST_KUBECTL_LOG, args.join(" ") + "\\n");
console.log("Forwarding from 127.0.0.1:" + local + " -> " + remote);
setInterval(() => {}, 1000);
`, { mode: 0o755 });

  const child = spawn(process.execPath, [helper, ...args, ...flags], {
    env: { ...process.env, PATH: `${scratch}${delimiter}${process.env.PATH}`, PROJECT_HOME_TEST_KUBECTL_LOG: log },
    stdio: ["ignore", "pipe", "inherit"],
  });
  const exited = once(child, "exit");
  let stdout = "";
  let timeout: ReturnType<typeof setTimeout> | undefined;
  try {
    await Promise.race([
      new Promise<void>(resolve => {
        child.stdout.setEncoding("utf8").on("data", chunk => {
          stdout += chunk;
          const openClawMessage = "OpenClaw Control UI links from /ui use http://localhost:3001.";
          if (stdout.includes("Press Ctrl-C") && (!flags.length || stdout.includes(openClawMessage))) resolve();
        });
      }),
      exited.then(([code]) => { throw new Error(`Project home helper exited before announcing readiness (${code})`); }),
      new Promise<never>((_resolve, reject) => {
        timeout = setTimeout(() => reject(new Error("Project home helper did not announce readiness")), 3000);
      }),
    ]);

    expect(stdout).toContain(`http://localhost:${apiPort}/project-home/`);
    expect(stdout.includes("OpenClaw Control UI links")).toBe(Boolean(flags.length));
    const prefix = "--kubeconfig fixture-kubeconfig -n fixture-namespace port-forward --address=127.0.0.1";
    expect(readFileSync(log, "utf8").trim().split("\n").sort()).toEqual(services.map(service => `${prefix} ${service}`).sort());
  } finally {
    clearTimeout(timeout);
    child.kill("SIGTERM");
    await exited;
    rmSync(scratch, { recursive: true, force: true });
  }
});

it("rejects an unknown flag before starting forwards", () => {
  const result = spawnSync(process.execPath, [helper, ...args, "--foreign"], { encoding: "utf8" });
  expect(result.status).toBe(2);
  expect(result.stdout).toBe("");
  expect(result.stderr).toContain("Usage:");
});
