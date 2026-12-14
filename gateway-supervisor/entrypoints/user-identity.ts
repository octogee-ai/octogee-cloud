import { pathToFileURL } from "node:url";
import {
  UserClaimError,
  DEFAULT_OPENCLAW_DIR,
  userClaimFromIdentity,
  writeUserClaim,
} from "@octogee/shared/server/user-claim";
import type { ClaimedUserIdentity, UserIdentity } from "@octogee/shared/types/user-identity";
import { GATEWAY_BINDING_MISMATCH_REASON } from "@octogee/shared/types/fleet-broker";
import { createFleetBrokerClient, FleetBrokerHttpError } from "../lib/fleet-broker-client.js";
import { disableSystemConfigWatch } from "../lib/system-config-watch-state.js";

export const USER_IDENTITY_FATAL_EXIT = 2;
export const USER_IDENTITY_REBOUND_EXIT = 72;
const CONFIG_WATCH_FENCED_BOOT_MODES = new Set<ClaimedUserIdentity["bootMode"]>(["prelaunch", "activating"]);

export type UserIdentityBootResult =
  | { exitCode: 0; builderSlug: string; durableRebuildHeld?: true }
  | { exitCode: 1 | typeof USER_IDENTITY_FATAL_EXIT | typeof USER_IDENTITY_REBOUND_EXIT };

export async function resolveUserIdentityBoot(input: {
  env: NodeJS.ProcessEnv;
  fetchIdentity: () => Promise<UserIdentity>;
  now: () => number;
  log: (message: string) => void;
}): Promise<UserIdentityBootResult> {
  const gatewayId = input.env.GATEWAY_ID?.trim();
  if (!gatewayId) {
    input.log("[builder-identity] FATAL: GATEWAY_ID is required");
    return { exitCode: USER_IDENTITY_FATAL_EXIT };
  }
  let identity: UserIdentity;
  try {
    identity = await input.fetchIdentity();
  } catch (error) {
    if (error instanceof FleetBrokerHttpError && error.status === 403 &&
      error.denialReason === GATEWAY_BINDING_MISMATCH_REASON) {
      input.log(`[builder-identity] FATAL: gateway ${gatewayId} does not match the bound gateway`);
      return { exitCode: USER_IDENTITY_REBOUND_EXIT };
    }
    input.log(`[builder-identity] broker read failed: ${error instanceof Error ? error.message : String(error)}`);
    return { exitCode: 1 };
  }
  const openclawDir = input.env.OPENCLAW_DIR?.trim() || DEFAULT_OPENCLAW_DIR;
  if (identity.state === "unavailable") {
    input.log(`[builder-identity] FATAL: gateway ${gatewayId} has no claimed user: unavailable (${identity.reason})`);
    return { exitCode: USER_IDENTITY_FATAL_EXIT };
  }
  try {
    const claim = writeUserClaim(openclawDir, userClaimFromIdentity(identity, input.now()));
    if (CONFIG_WATCH_FENCED_BOOT_MODES.has(identity.bootMode)) {
      // The supervisor and the watcher start concurrently later in boot.
      await disableSystemConfigWatch(openclawDir, claim.builderSlug, { runtimeProjection: true });
    }
    return { exitCode: 0, builderSlug: claim.builderSlug,
      ...(identity.bootMode === "durable-rebuild-held" ? { durableRebuildHeld: true } : {}) };
  } catch (error) {
    if (!(error instanceof UserClaimError)) throw error;
    input.log(`[builder-identity] FATAL: ${error.message}`);
    return { exitCode: USER_IDENTITY_FATAL_EXIT };
  }
}

interface SlugOutput {
  write(chunk: string, callback: (error?: Error | null) => void): boolean;
}

export async function runUserIdentityEntrypoint(input: Parameters<typeof resolveUserIdentityBoot>[0] & {
  stdout: SlugOutput;
}): Promise<number> {
  const result = await resolveUserIdentityBoot(input);
  if (result.exitCode !== 0) return result.exitCode;
  await new Promise<void>((resolve, reject) => {
    input.stdout.write(`${result.builderSlug}\n${result.durableRebuildHeld ? "durable-rebuild-held\n" : ""}`, (error) => (error ? reject(error) : resolve()));
  });
  return 0;
}

export async function main(): Promise<void> {
  const gatewayId = process.env.GATEWAY_ID?.trim() ?? "";
  const client = createFleetBrokerClient(gatewayId);
  const exitCode = await runUserIdentityEntrypoint({
    env: process.env,
    fetchIdentity: async () => {
      const runtimeKind = process.env.GATEWAY_RUNTIME_KIND;
      const vmBoot = runtimeKind === "gce-vm";
      const nativeBoot = vmBoot || runtimeKind === "cluster";
      const vmOptions = vmBoot ? { durableRebuildHeld: true as const } : {};
      return client.builderIdentity(nativeBoot ? { nativeBoot: true, ...vmOptions } : undefined);
    },
    now: Date.now,
    log: (message) => process.stderr.write(`${message}\n`),
    stdout: process.stdout,
  });
  if (exitCode !== 0) process.exit(exitCode);
  process.exitCode = 0;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main().catch((error) => {
    process.stderr.write(`[builder-identity] FATAL: ${error instanceof Error ? error.stack ?? error.message : String(error)}\n`);
    process.exit(USER_IDENTITY_FATAL_EXIT);
  });
}
