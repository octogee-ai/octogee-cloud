#!/usr/bin/env node
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { pathToFileURL } from "node:url";

import {
  LEDGER_SQL,
  coachRoundTrip,
  command,
  kindDependencies,
  kubectlArgs,
  parseArgs,
  pinModel,
  placeOnSharedGateway,
  timedLog,
  waitFor,
  waitForUserMount,
} from "./kind-agent-round-trip.mjs";
import {
  GATEWAY_LEDGER_SQL,
  HOME_MARKER,
  IDENTITY_BOOT,
  POD_PROFILE,
  POD_SIZING_PROFILE,
  gatewayDiagnostics,
  isolatedDependencies,
  migrationOperationId,
  redactSecrets,
  requireBoundHome,
  requireReturnedAgentStores,
  waitForMigration,
  waitForWorkspaceIdentities,
} from "./kind-isolated-gateway.mjs";

export const SHARED_USER = "lin";
export const ISOLATED_USER = "ada";
const STATE_FILE = "kind-upgrade.json";
const FULL_SHA = /^[a-f0-9]{40}$/;
const RETURN_TIMEOUT_MS = 900_000;

const USAGE = `Usage: kind-upgrade.mjs seed|verify --state=DIR --previous=SHA --candidate=SHA [--fleet=PATH] [--park-returned]
  [--model=platform-<provider>/<model>] [--reply-timeout=SECONDS]`;

export function parseUpgradeArgs(argv) {
  const [phase, ...rest] = argv;
  if (phase !== "seed" && phase !== "verify") throw new Error(`The first argument is seed or verify\n${USAGE}`);
  const builds = {};
  const forwarded = [];
  for (const arg of rest) {
    const [flag, value] = arg.split(/=(.*)/s, 2);
    if (flag === "--previous" || flag === "--candidate") builds[flag.slice(2)] = value;
    else if (arg === "--park-returned" && phase === "verify") builds.parkReturned = true;
    else forwarded.push(arg);
  }
  for (const name of ["previous", "candidate"]) {
    if (!FULL_SHA.test(builds[name] ?? "")) throw new Error(`--${name} needs a full 40-character commit SHA\n${USAGE}`);
  }
  if (builds.previous === builds.candidate) throw new Error("--previous and --candidate name the same build");
  return { phase, ...parseArgs(forwarded), ...builds };
}

function short(sha) {
  return sha.slice(0, 7);
}

async function step(deps, options, label, action) {
  deps.log(`${label} (previous build ${short(options.previous)}, candidate ${short(options.candidate)})`);
  try {
    return await action();
  } catch (error) {
    throw new Error(redactSecrets(`Upgrade step "${label}" failed with the previous build ${options.previous} `
      + `and the candidate ${options.candidate}: ${error.message}`));
  }
}

async function withDiagnostics(deps, gatewayId, action) {
  try {
    return await action();
  } catch (error) {
    throw new Error(`${error.message}\n${gatewayDiagnostics(deps, gatewayId)}`);
  }
}

function logGatewayBuild(deps, gatewayId) {
  const gateway = (deps.fleet(["gateway", "ls"]).gateways ?? []).find(entry => entry.gatewayId === gatewayId);
  deps.log(`${gatewayId} runs ${gateway?.imageTag || "an unreported image"}`);
}

const ownerLedger = user => ({ sql: LEDGER_SQL, variables: { owner: user.id }, caller: user.name ?? "the user" });
const gatewayLedger = gatewayId => ({ sql: GATEWAY_LEDGER_SQL, variables: { gateway: gatewayId }, caller: `isolated gateway ${gatewayId}` });

async function parkWithHome(deps, gatewayId) {
  deps.fleet(["gateway", "park", gatewayId, "--apply"]);
  await waitFor(() => deps.gatewayPodCount(gatewayId) === 0,
    { timeoutMs: 300_000, intervalMs: 5_000, label: `${gatewayId}'s pod to stop after park` }, deps.clock);
  requireBoundHome(deps, gatewayId);
}

export async function seed(deps, options) {
  const shared = { ...options, user: SHARED_USER };
  const isolated = { ...options, user: ISOLATED_USER };
  pinModel(deps, options);

  await step(deps, options, `${SHARED_USER} gets a reply on ${options.gateway} on the previous build`, async () => {
    if (deps.platformBuild() !== options.previous) throw new Error(`the platform runs ${deps.platformBuild()}, not the previous build`);
    const user = await placeOnSharedGateway(deps, shared);
    logGatewayBuild(deps, options.gateway);
    await coachRoundTrip(deps, shared, ownerLedger(user));
  });

  const gatewayId = await step(deps, options, `${ISOLATED_USER} gets a reply on an isolated gateway with a home`, async () => {
    await placeOnSharedGateway(deps, isolated);
    deps.setSizingProfile(POD_SIZING_PROFILE, POD_PROFILE);
    const giving = `user migrate --to-isolated=${POD_SIZING_PROFILE}`;
    const given = deps.fleet(["user", "migrate", ISOLATED_USER, `--to-isolated=${POD_SIZING_PROFILE}`, "--apply"]).response;
    const id = given?.gatewayId;
    if (typeof id !== "string" || id === "") throw new Error(`${giving} answered without a gateway id`);
    const operationId = migrationOperationId(given, giving);
    await withDiagnostics(deps, id, async () => {
      await waitForWorkspaceIdentities(deps, id);
      await waitForMigration(deps, operationId, id, options.gateway);
      await waitForUserMount(deps, isolated, id);
      requireBoundHome(deps, id);
      logGatewayBuild(deps, id);
      await coachRoundTrip(deps, isolated, gatewayLedger(id));
    });
    return id;
  });

  const parked = await step(deps, options, `${gatewayId} parks with its home`, () => withDiagnostics(deps, gatewayId, async () => {
    const marker = `${gatewayId}-${deps.clock.now()}`;
    deps.writeGatewayFile(gatewayId, HOME_MARKER, marker);
    const bootBeforePark = deps.readGatewayFile(gatewayId, IDENTITY_BOOT);
    await parkWithHome(deps, gatewayId);
    return { gatewayId, marker, bootBeforePark };
  }));

  deps.saveState({ previous: options.previous, candidate: options.candidate, isolated: parked });
  deps.log(`Seeded ${SHARED_USER} on ${options.gateway} and ${ISOLATED_USER} on parked isolated gateway ${gatewayId}`);
  return parked;
}

export async function verify(deps, options) {
  const shared = { ...options, user: SHARED_USER };
  const isolated = { ...options, user: ISOLATED_USER };
  const seeded = deps.loadState();
  if (seeded?.previous !== options.previous || seeded?.candidate !== options.candidate || !seeded.isolated?.gatewayId) {
    throw new Error(`The cluster was not seeded for the previous build ${options.previous} and the candidate ${options.candidate}; run seed on the previous build first`);
  }
  const { gatewayId, marker, bootBeforePark } = seeded.isolated;

  await step(deps, options, "the platform runs the candidate", () => {
    const build = deps.platformBuild();
    if (build !== options.candidate) throw new Error(`the fleet controller runs ${build || "no recorded build"}`);
  });

  // Resume is asynchronous. Exercise the other user while the pod starts.
  await step(deps, options, `request resume of parked isolated gateway ${gatewayId}`, () => withDiagnostics(deps, gatewayId, () =>
    deps.fleet(["gateway", "resume", gatewayId, "--apply"])));

  await step(deps, options, `${SHARED_USER} gets a new reply on ${options.gateway} after the platform rolled`, async () => {
    const user = await waitForUserMount(deps, shared, options.gateway);
    logGatewayBuild(deps, options.gateway);
    await coachRoundTrip(deps, shared, ownerLedger(user));
  });

  await step(deps, options, `parked isolated gateway ${gatewayId} resumes with its home and replies`, () => withDiagnostics(deps, gatewayId, async () => {
    await waitForWorkspaceIdentities(deps, gatewayId, bootBeforePark);
    await waitForUserMount(deps, isolated, gatewayId);
    if (deps.readGatewayFile(gatewayId, HOME_MARKER) !== marker) {
      throw new Error(`${gatewayId} lost its home: ${HOME_MARKER} no longer holds what was written before park`);
    }
    logGatewayBuild(deps, gatewayId);
    await coachRoundTrip(deps, isolated, gatewayLedger(gatewayId));
  }));

  await step(deps, options, `${ISOLATED_USER} returns to ${options.gateway} and replies`, async () => {
    const returning = `user migrate --to=${options.gateway}`;
    const response = deps.fleet(["user", "migrate", ISOLATED_USER, `--to=${options.gateway}`, "--apply"]).response;
    await withDiagnostics(deps, gatewayId, () => waitForMigration(deps, migrationOperationId(response, returning), options.gateway, gatewayId));
    const user = await waitForUserMount(deps, isolated, options.gateway, RETURN_TIMEOUT_MS);
    requireReturnedAgentStores(deps, user.id, options.gateway, [`octogee-${ISOLATED_USER}-coach`]);
    await coachRoundTrip(deps, isolated, ownerLedger(user));
  });

  if (options.parkReturned) {
    // Free the former guest's CPU reservation on the single-node Kind runner
    // only after both users have replied on Shared. Preserve the old home.
    await step(deps, options, "park the vacated guest", () => parkWithHome(deps, gatewayId));
  }

  deps.log(`${SHARED_USER} and ${ISOLATED_USER}, seeded on ${short(options.previous)}, kept working after the platform rolled to ${short(options.candidate)}`);
}

export function upgradeDependencies(base, options) {
  const kubectl = kubectlArgs(options.state);
  const file = join(options.state, STATE_FILE);
  return {
    ...base,
    log: timedLog("upgrade", base.clock),
    platformBuild: () => command("kubectl", [...kubectl, "get", "deployment", "glm-controller", "-o",
      'jsonpath={.spec.template.spec.containers[?(@.name=="glm-controller")].env[?(@.name=="BUILD_SHA")].value}']).trim(),
    saveState: state => writeFileSync(file, `${JSON.stringify(state, null, 2)}\n`, { mode: 0o600 }),
    loadState: () => {
      try {
        return JSON.parse(readFileSync(file, "utf8"));
      } catch (error) {
        if (error.code === "ENOENT") return null;
        throw error;
      }
    },
  };
}

async function main() {
  const options = parseUpgradeArgs(process.argv.slice(2));
  const base = await kindDependencies(options);
  try {
    const deps = upgradeDependencies(isolatedDependencies(base, options), options);
    await (options.phase === "seed" ? seed : verify)(deps, options);
  } finally {
    base.close();
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main().catch(error => {
    console.error(`[upgrade] ${redactSecrets(error instanceof Error ? error.message : String(error))}`);
    process.exit(1);
  });
}
