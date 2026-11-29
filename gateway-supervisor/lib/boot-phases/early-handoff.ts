import {
  BOOT_ENTRYPOINTS,
  BootExit,
  GATEWAY_CLASS_ISOLATED,
  GATEWAY_CLASS_SHARED,
  resolveEntrypoint,
  type BootDeps,
} from "./types.js";

export async function runSharedMaintenanceGate(
  deps: Pick<BootDeps, "env" | "paths" | "fs" | "spawn">,
  rawGatewayClass: string,
): Promise<void> {
  if (rawGatewayClass !== GATEWAY_CLASS_SHARED) return;
  if (deps.fs.lstat(deps.paths.sharedMaintenanceMarker) === undefined) return;

  const script = resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.sharedMaintenanceStartup);
  const result = await deps.spawn.run(deps.paths.bundledRunner, [script], { env: deps.env });
  if (result.status !== 0) {
    throw new BootExit(result.status);
  }
}

export function maybeHandoffX11Desktop(
  deps: Pick<BootDeps, "env" | "paths" | "execve">,
  rawGatewayClass: string,
): void {
  if (rawGatewayClass !== GATEWAY_CLASS_ISOLATED) return;
  if (deps.env.GATEWAY_COMPUTER_DESKTOP !== "x11") return;
  if ((deps.env.OCTOGEE_X11_SESSION || "0") === "1") return;

  if (deps.env.OCTOGEE_CHECKPOINT_SLOT_ID) {
    const gateScript = resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.hobbyCheckpointGate);
    deps.execve(deps.paths.nodeBinary, [deps.paths.nodeBinary, gateScript], deps.env);
  }

  deps.execve(deps.paths.hobbyDesktopBinary, [deps.paths.hobbyDesktopBinary], deps.env);
}
