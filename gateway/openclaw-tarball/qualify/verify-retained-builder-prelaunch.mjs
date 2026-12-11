import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdir, mkdtemp, readFile, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { startSurgeOpenClawSupervisor } from "./entrypoints/surge-openclaw-supervisor.ts";
import { createSurgeReadinessGate } from "./lib/surge-readiness.ts";
import { prepareIsolatedPrelaunchConfig } from "./lib/system-config.ts";
import { prepareUserSystemStore } from "./lib/user-system-store.ts";

const slug = "retained-prelaunch";
const podUid = "retained-prelaunch-fixture";
const log = console.log;
const database = process.env.DSN;
assert.ok(database, "DSN must point to the qualification PostgreSQL instance");

const stateDir = await mkdtemp(join(tmpdir(), "retained-prelaunch-"));
const repo = join(stateDir, "system_config");
const configPath = join(repo, "openclaw.json");
const git = (...args) => execFileSync("/usr/bin/git", ["-C", repo, ...args], { encoding: "utf8" });
let supervisor;
try {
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

  Object.assign(process.env, {
    API_PUBLIC_URL: "https://api.example.test",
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
  });
  supervisor = await startSurgeOpenClawSupervisor({
    openclawDir: stateDir,
    podUid,
    log,
    prelaunchBoot: true,
    preparePrelaunch: async assertHeld => {
      await prepareUserSystemStore({ root: stateDir, assertCurrent: assertHeld, log });
      await prepareIsolatedPrelaunchConfig(stateDir, slug);
    },
    healthTimeoutMs: 120_000,
  });

  const deadline = Date.now() + 150_000;
  while ((await supervisor.state()).phase !== "running") {
    assert.ok(Date.now() < deadline, "OpenClaw did not become healthy in retained Builder prelaunch");
    await delay(500);
  }
  assert.equal(await createSurgeReadinessGate(stateDir, podUid).released(), true);
  const runtime = JSON.parse(await readFile(configPath, "utf8"));
  assert.equal(Object.hasOwn(runtime.agents.defaults.compaction, "mode"), false);
  assert.equal(runtime.agents.defaults.compaction.keepRecentTokens, 4096);
  assert.equal(git("rev-parse", "HEAD"), acceptedHead);
  assert.equal(git("show", "HEAD:openclaw.json"), accepted);
  log("Retained Builder reached OpenClaw prelaunch readiness with the accepted config intact");
} finally {
  try {
    await supervisor?.stop();
  } finally {
    await rm(stateDir, { recursive: true, force: true });
  }
}
