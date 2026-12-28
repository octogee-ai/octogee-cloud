import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { createServer, request as httpRequest } from "node:http";
import { generateKeyPairSync } from "node:crypto";
import { access, constants, stat, mkdir, mkdtemp, readFile, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";

const slug = "retained-prelaunch";
const podUid = "retained-prelaunch-fixture";
const log = console.log;
const homeState = "/home/node/.openclaw";
async function writeClaim(claimPath) {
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
}

const gatewayToken = "retained-prelaunch-fixture-token";
if (process.argv[2] === "init") {
  await mkdir(homeState, { recursive: true });
  await writeClaim(join(homeState, "builder-claim.json"));
  const manifest = execFileSync("/usr/local/bin/helm", [
    "template", "fixture", "/chart", "--show-only", "templates/deployment.yaml",
    "--set", `gatewayId=${slug},imageTag=fixture,image.repository=fixture,gatewayEdge.image.repository=edge`,
    "--set", `gatewayClass=isolated,imageProfile=isolated,profile=isolated,runtimeKind=gce-vm,computerDesktop=${process.env.DESKTOP}`,
    "--set", "builderAccess.controlUiEnabled=true,builderAccess.controlIdentity=per-user",
    "--set", "env.gcloudProject=fixture,env.mmInternalUrl=http://mm,env.isolatedNpmFallbackRegistry=https://registry.npmjs.org/",
    "--set", "gatewayEdge.publicAppOrigins[0]=https://app.example.com,gatewayEdge.env.APP_URL=https://app.example.com",
    "--set", "gatewayEdge.env.GCP_PROJECT_ID=fixture,gatewayEdge.env.OCTOGEE_KMS_KEY_NAME=projects/example/locations/us/keyRings/r/cryptoKeys/k",
  ]);
  const [cmd, ...args] = JSON.parse(execFileSync("/usr/local/bin/yq", [
    "-e", "-o=json", '.spec.template.spec.initContainers[] | select(.name == "fix-perms") | .command',
  ], { input: manifest }));
  execFileSync(cmd, args, {
    env: { ...process.env, GATEWAY_ID: slug, OPENCLAW_GATEWAY_TOKEN: gatewayToken },
    stdio: "inherit",
  });
  process.exit(0);
}

const resolver = "/octogee/scripts/secret-resolver.mjs";
const installed = await stat(resolver);
assert.equal(installed.uid, process.getuid());
assert.equal(installed.mode & 0o777, 0o500);
await access(resolver, constants.R_OK | constants.X_OK);

const database = process.env.OPENCLAW_AGENT_STORE_DSN;
assert.ok(database, "OPENCLAW_AGENT_STORE_DSN must point to the qualification PostgreSQL instance");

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

async function waitForGate(child, dir, phase) {
  const socketPath = join(dir, ".surge-openclaw-process-gate.sock");
  const deadline = Date.now() + 150_000;
  for (;;) {
    assert.equal(child.exitCode, null, `Gateway exited before ${phase} with code ${child.exitCode}`);
    assert.equal(child.signalCode, null);
    if ((await postGateState(socketPath))?.phase === phase) return;
    assert.ok(Date.now() < deadline, `Gateway did not reach ${phase}`);
    await delay(500);
  }
}

async function stop(child) {
  if (child.exitCode !== null || child.signalCode !== null) return;
  const exited = once(child, "exit");
  child.kill("SIGTERM");
  const timeout = setTimeout(() => child.kill("SIGKILL"), 30_000);
  try {
    await exited;
  } finally {
    clearTimeout(timeout);
  }
}

let bootMode = "durable-rebuild-held";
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
        bootMode,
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
  if (req.url === "/internal/connectors/github/materialize") {
    res.writeHead(404).end(JSON.stringify({ connectorId: "github", status: "disconnected" }));
    return;
  }
  if (req.url === "/internal/fleet/uid-for-slug") {
    res.end(JSON.stringify({ uid: "uid-retained-prelaunch" }));
    return;
  }
  if (req.url === "/internal/fleet/set-toolchain-status" || req.url === "/internal/fleet/system-config-status") {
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
  await writeClaim(claimPath);

  await mkdir(repo);
  await symlink("/octogee/extensions", join(stateDir, "extensions"));
  await symlink("/opt/openclaw-runtime-deps/npm", join(stateDir, "npm"));
  const config = JSON.parse(await readFile("/octogee/gateway/openclaw.isolated.template.json", "utf8"));
  config.agents.defaults.compaction = { mode: "safeguard", keepRecentTokens: 4096 };
  config.database.postgres.schemaPrefix = `qual_retained_${process.getuid()}`;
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
    OPENCLAW_GATEWAY_TOKEN: gatewayToken,
    OPENCLAW_OFFLINE: "1",
    POD_UID: podUid,
  };
  // Start the actual entrypoint through its normal stopped-writer gate. A held
  // rebuild uses the image template without requiring a live Gitea installation.
  const entry = spawn("/usr/local/bin/entrypoint.sh", [], {
    env: {
      ...env,
      OPENCLAW_DIR: homeState,
      OPENCLAW_STATE_DIR: homeState,
      OPENCLAW_CONFIG_PATH: join(homeState, "system_config/openclaw.json"),
      GATEWAY_COMPUTER_DESKTOP: process.env.DESKTOP,
      // Exercise the gateway inside the session without starting a display server.
      OCTOGEE_X11_SESSION: process.env.DESKTOP === "x11" ? "1" : undefined,
      OCTOGEE_API_SA_TOKEN_PATH: tokenPath,
      GATEWAY_EDGE_INTERNAL_URL: env.FLEET_BROKER_URL,
      FLEET_CONTROLLER_PUBLIC_KEY: generateKeyPairSync("ed25519").publicKey.export({ type: "spki", format: "pem" }),
    },
    stdio: "inherit",
  });
  try {
    await waitForGate(entry, homeState, "held");
    log("Gateway entrypoint reached the held Builder gate");
  } finally {
    await stop(entry);
  }
  // Exercise retained OpenClaw readiness with the accepted Git config in a
  // separate state directory, under the same UID and mounted resolver.
  assert.equal(bootClaimed, false, "A held Builder must not claim the boot");
  bootMode = "prelaunch";
  supervisor = spawn("/usr/local/bin/octogee-supervisor", ["surge-openclaw-supervisor"], {
    env,
    stdio: "inherit",
  });

  await waitForGate(supervisor, stateDir, "running");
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
    if (supervisor) await stop(supervisor);
  } finally {
    brokerServer.close();
    await rm(stateDir, { recursive: true, force: true });
  }
}
