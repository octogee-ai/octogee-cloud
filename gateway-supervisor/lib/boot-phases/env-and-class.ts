import * as path from "node:path";
import {
  BootExit,
  GATEWAY_CLASS_ISOLATED,
  GATEWAY_CLASS_SHARED,
  GATEWAY_PROFILE_STANDARD,
  type BootDeps,
  type GatewayClass,
  type GatewayProfile,
} from "./types.js";

const BANNER_LINE = "████████████████████████████████████████████████████████████████";

export function dualReadGatewayClass(raw: string): string {
  return raw === "builder" ? GATEWAY_CLASS_ISOLATED : raw;
}

export function resolveRawGatewayClass(env: NodeJS.ProcessEnv): string {
  return dualReadGatewayClass(env.GATEWAY_CLASS || GATEWAY_CLASS_SHARED);
}

export interface ValidatedBootEnv {
  gatewayClass: GatewayClass;
  gatewayProfile: GatewayProfile;
  openclawDir: string;
}

export function prepareBaseEnvAndValidate(
  deps: Pick<BootDeps, "env" | "paths" | "fs" | "stderr">,
): ValidatedBootEnv {
  const openclawDir = deps.paths.openclawDir;
  deps.env.OPENCLAW_DIR = openclawDir;
  deps.env.OPENCLAW_STATE_DIR = openclawDir;

  if (deps.env.GATEWAY_EPHEMERAL_HOME === "true") {
    deps.fs.rm(path.join(openclawDir, "prestop-finished"), { force: true });
  }

  const effectiveClass = resolveRawGatewayClass(deps.env);
  if (effectiveClass !== GATEWAY_CLASS_SHARED && effectiveClass !== GATEWAY_CLASS_ISOLATED) {
    deps.stderr("FATAL: GATEWAY_CLASS must be shared or isolated\n");
    throw new BootExit(1);
  }

  const effectiveProfile = dualReadGatewayClass(
    deps.env.GATEWAY_PROFILE || GATEWAY_PROFILE_STANDARD,
  );
  if (
    effectiveProfile !== GATEWAY_PROFILE_STANDARD &&
    effectiveProfile !== GATEWAY_CLASS_ISOLATED
  ) {
    deps.stderr("FATAL: GATEWAY_PROFILE must be standard or isolated\n");
    throw new BootExit(1);
  }

  return {
    gatewayClass: effectiveClass,
    gatewayProfile: effectiveProfile,
    openclawDir,
  };
}

export function configureRuntimeEnv(
  deps: Pick<BootDeps, "env" | "stderr">,
  gatewayClass: GatewayClass,
  openclawDir: string,
): { openclawConfigPath: string } {
  deps.env.MM_URL = deps.env.MM_URL ?? "";
  deps.env.MM_INTERACTIONS_CALLBACK_BASE_URL = deps.env.MM_INTERACTIONS_CALLBACK_BASE_URL ?? "";
  deps.env.MM_INTERACTIONS_ALLOWED_SOURCE_IPS = deps.env.MM_INTERACTIONS_ALLOWED_SOURCE_IPS ?? "";

  if (!deps.env.OPENCLAW_GATEWAY_TOKEN) {
    const lines = [
      BANNER_LINE,
      "FATAL: OPENCLAW_GATEWAY_TOKEN is empty or unset.",
      "The chart's secretKeyRef → gateway-auth-token-<gatewayId> didn't",
      "resolve. Likely causes:",
      "  - The fleet controller hasn't created the K8s secret yet (check glmGateways/<id>)",
      "  - The chart's env block was edited to omit OPENCLAW_GATEWAY_TOKEN",
      "  - The K8s secret was deleted out-of-band",
      BANNER_LINE,
    ];
    deps.stderr(`${lines.join("\n")}\n`);
    throw new BootExit(1);
  }

  deps.env.OCTOGEE_POD_RELAY_TOKEN = deps.env.OPENCLAW_GATEWAY_TOKEN;

  const openclawConfigPath =
    gatewayClass !== GATEWAY_CLASS_SHARED
      ? path.join(openclawDir, "system_config", "openclaw.json")
      : deps.env.OPENCLAW_CONFIG_PATH || path.join(openclawDir, "openclaw.json");
  deps.env.OPENCLAW_CONFIG_PATH = openclawConfigPath;

  return { openclawConfigPath };
}
