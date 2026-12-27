import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { createServer, request as httpRequest } from "node:http";
import { mkdir, mkdtemp, readFile, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";

const slug = "retained-prelaunch";
const podUid = "retained-prelaunch-fixture";
const log = console.log;
const database = process.env.DSN;
assert.ok(database, "DSN must point to the qualification PostgreSQL instance");

const stateDir = await mkdtemp(join(tmpdir(), "retained-prelaunch-"));
const repo = join(stateDir, "system_config");
const configPath = join(repo, "openclaw.json");
const tokenPath = join(stateDir, "sa-token");
const credTokenPath = join(stateDir, "gateway-cred-token");
const claimPath = join(stateDir, "builder-claim.json");
const git = (...args) => execFileSync("/usr/bin/git", ["-C", repo, ...args], { encoding: "utf8" });

function postGateState(socketPath) {
  return new Promise((resolve) => {
    const body = JSON.stringify({ action: "status" });
    const req = httpRequest(
      { socketPath, path: "/", method: "POST", headers: { "content-type": "application/json", "content-length": Buffer.byteLength(body) } },
      res => {
        const chunks = [];
        res.on("data", chunk => chunks.push(chunk));
        res.on("end", () => {
          try {
            const parsed = JSON.parse(Buffer.concat(chunks).toString("utf8"));
            resolve(res.statusCode === 200 ? parsed : null);
          } catch {
            resolve(null);
          }
        });
      },
    );
    req.on("error", () => resolve(null));
    req.end(body);
  });
}

let supervisor;
let bootClaimed = false;
let bootHealthy = false;
const brokerServer = createServer((req, res) => {
  res.setHeader("content-type", "application/json");
  if (req.url === "/internal/fleet/builder-identity") {
    res.end(JSON.stringify({
      identity: {
        gatewayId: slug,
        state: "claimed",
        ownerUid: "uid-retained-prelaunch",
        builderSlug: slug,
        bootMode: "prelaunch",
        leaseId: "qual-lease-1",
        generation: 1,
      },
    }));
    return;
  }
  if (req.url === "/internal/fleet/openclaw-boot/claim") {
    bootClaimed = true;
    res.end(JSON.stringify({ action: "start" }));
    return;
  }
  if (req.url === "/internal/fleet/openclaw-boot/healthy" && bootClaimed) {
    bootHealthy = true;
    res.writeHead(204).end();
    return;
  }
  res.writeHead(400).end();
});

try {
  brokerServer.listen(0, "127.0.0.1");
  await once(brokerServer, "listening");
  const brokerPort = brokerServer.address().port;
  await writeFile(tokenPath, "qual-sa-token\n", { mode: 0o600 });
  await writeFile(credTokenPath, "qual-cred-token\n", { mode: 0o600 });
  await writeFile(claimPath, JSON.stringify({
    schemaVersion: 1,
    gatewayId: slug,
    ownerUid: "uid-retained-prelaunch",
    builderSlug: slug,
    leaseId: "qual-lease-1",
    generation: 1,
    claimedAt: Date.now(),
    overlayAppliedAt: null,
  }) + "\n", { mode: 0o600 });

  await mkdir(repo);
  await symlink("/octogee/extensions", join(stateDir, "extensions"));
  await symlink("/opt/openclaw-runtime-deps/npm", join(stateDir, "npm"));
  const config = JSON.parse(await readFile("/octogee/gateway/openclaw.isolated.template.json", "utf8"));
  config.agents.defaults.compaction = { mode: "safeguard", keepRecentTokens: 4096 };
  config.database.postgres.schemaPrefix = "qual_retained_prelaunch";
  const accepted = JSON.stringify(config, null, 2) + "\n";
  await writeFile(configPath, accepted);
  git("init", "--quiet", "--initial-branch=main");
  git("add", "openclaw.json");
  git("-c", "user.name=Qualification", "-c", "user.email=qualification@example.invalid",
    "commit", "--quiet", "-m", "Seed retained Builder config");
  const acceptedHead = git("rev-parse", "HEAD");

  const env = {
    ...process.env,
    API_PUBLIC_URL: "https://api.example.test",
    FLEET_BROKER_URL: `http://127.0.0.1:${brokerPort}`,
    API_SA_TOKEN_PATH: tokenPath,
    OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH: credTokenPath,
    BUILD_SHA: process.env.BUILD_SHA ?? "qualification",
    GATEWAY_CLASS: "isolated",
    GATEWAY_ID: slug,
    GATEWAY_RUNTIME_KIND: "gce-vm",
    OPENCLAW_DIR: stateDir,
    OPENCLAW_STATE_DIR: stateDir,
    OPENCLAW_CONFIG_PATH: configPath,
    OPENCLAW_AGENT_STORE_DSN: database,
    OPENCLAW_GATEWAY_TOKEN: "retained-prelaunch-fixture-token",
    OPENCLAW_OFFLINE: "1",
    POD_UID: podUid,
  };
  supervisor = spawn("/usr/local/bin/octogee-supervisor", ["surge-openclaw-supervisor"], {
    env,
    stdio: "inherit",
  });

  const socketPath = join(stateDir, ".surge-openclaw-process-gate.sock");
  const deadline = Date.now() + 150_000;
  for (;;) {
    const current = await postGateState(socketPath);
    if (current?.phase === "running") break;
    assert.equal(supervisor.exitCode, null, `supervisor exited early with code ${supervisor.exitCode}`);
    assert.ok(Date.now() < deadline, "OpenClaw did not become healthy in retained Builder prelaunch");
    await delay(500);
  }
  assert.ok(bootHealthy, "Supervisor must claim the boot and report healthy before running");
  const readiness = JSON.parse(await readFile(join(stateDir, ".surge-handoff-ready.json"), "utf8"));
  assert.equal(readiness.targetPodUid, podUid);
  const runtime = JSON.parse(await readFile(configPath, "utf8"));
  assert.equal(Object.hasOwn(runtime.agents.defaults.compaction, "mode"), false);
  assert.equal(runtime.agents.defaults.compaction.keepRecentTokens, 4096);
  assert.equal(git("rev-parse", "HEAD"), acceptedHead);
  assert.equal(git("show", "HEAD:openclaw.json"), accepted);
  log("Retained Builder reached OpenClaw prelaunch readiness with the accepted config intact");
} finally {
  try {
    if (supervisor && supervisor.exitCode === null) {
      supervisor.kill("SIGTERM");
      await once(supervisor, "exit");
    }
  } finally {
    brokerServer.close();
    await rm(stateDir, { recursive: true, force: true });
  }
}
