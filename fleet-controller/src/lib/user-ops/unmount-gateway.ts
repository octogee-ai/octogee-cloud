import type { GatewayRuntime } from "@octogee/shared/types/glm";

export type UnmountOutcome = "unmounted" | "skipped-no-live-pod";

export interface SuspensionUnmountScope {
  uid: string;
  deletionId: string;
}

export interface GatewayUnmountTarget {
  gatewayId: string;
  revisionId: string;
  profile: "standard" | "isolated";
  runtime: GatewayRuntime;
}

export interface UnmountFromGatewayDeps {
  resolveGatewayUnmountTarget: (gatewayId: string) => Promise<GatewayUnmountTarget | null>;
  isRetiredSharedGateway: (gatewayId: string) => Promise<boolean>;
  isGatewayAbsent: (gatewayId: string) => Promise<boolean>;
  isInactiveRetiredNativeVmForSuspension?: (gatewayId: string, scope: SuspensionUnmountScope) => Promise<boolean>;

  isRuntimeAbsent: (gatewayId: string, revisionId: string) => Promise<boolean>;

  unmountRpc: (opts: { gatewayId: string; revisionId: string; slug: string }) => Promise<void>;

  wait: (ms: number) => Promise<void>;
  now: () => number;
  retryDeadlineMs?: number;
  retryIntervalMs?: number;
  log: (msg: string) => void;
}

const DEFAULT_RETRY_DEADLINE_MS = 90_000;
const DEFAULT_RETRY_INTERVAL_MS = 5_000;

// undici surfaces connection-level failures (refused/reset/DNS) as exactly
// TypeError("fetch failed"); any other TypeError is a programming error and
// must not be retried. HTTP and timeout failures mean the server was reached
// and stay loud.
function isConnectionFailure(err: unknown): err is TypeError {
  return err instanceof TypeError && err.message === "fetch failed";
}

function causeCode(err: unknown): string {
  const cause = (err as { cause?: { code?: string; message?: string } }).cause;
  return cause?.code ?? cause?.message ?? "";
}

function describeFailure(err: TypeError): string {
  const cause = causeCode(err);
  return cause ? `${err.message} (${cause})` : err.message;
}

async function skipRetiredGatewayUnmount(
  deps: UnmountFromGatewayDeps, gatewayId: string, slug: string, suspension?: SuspensionUnmountScope,
): Promise<boolean> {
  if (/^shared-/.test(gatewayId)) {
    if (!await deps.isRetiredSharedGateway(gatewayId)) return false;
    deps.log(`[deprovision] unmount skipped for ${slug}: Shared gateway ${gatewayId} has completed retirement and no runtime`);
    return true;
  }
  if (await deps.isGatewayAbsent(gatewayId)) {
    deps.log(`[deprovision] unmount skipped for ${slug}: Isolated gateway ${gatewayId} has no root record, runtime record, deployment, pods or tenant references`);
    return true;
  }
  if (!suspension || !await deps.isInactiveRetiredNativeVmForSuspension?.(gatewayId, suspension)) return false;
  deps.log(`[deprovision] unmount skipped for ${slug}: gateway ${gatewayId} has verified inactive native retirement custody`);
  return true;
}

export function createUnmountFromGateway(
  deps: UnmountFromGatewayDeps,
): (gatewayId: string, slug: string, suspension?: SuspensionUnmountScope) => Promise<UnmountOutcome> {
  const retryDeadlineMs = deps.retryDeadlineMs ?? DEFAULT_RETRY_DEADLINE_MS;
  const retryIntervalMs = deps.retryIntervalMs ?? DEFAULT_RETRY_INTERVAL_MS;

  return async (gatewayId, slug, suspension) => {
    const target = await deps.resolveGatewayUnmountTarget(gatewayId);
    if (!target && await skipRetiredGatewayUnmount(deps, gatewayId, slug, suspension)) return "skipped-no-live-pod";
    if (!target || target.gatewayId !== gatewayId) {
      throw new Error(`gateway ${gatewayId} has no validated serving revision`);
    }

    const deadline = deps.now() + retryDeadlineMs;
    let attempts = 0;
    for (;;) {
      if (target.runtime === "cluster" && await deps.isRuntimeAbsent(gatewayId, target.revisionId)) {
        deps.log(
          `[deprovision] unmount skipped for ${slug}: gateway ${gatewayId} revision ${target.revisionId} has no deployment or pods`,
        );
        return "skipped-no-live-pod";
      }

      attempts += 1;
      try {
        await deps.unmountRpc({ gatewayId, revisionId: target.revisionId, slug });
        return "unmounted";
      } catch (err) {
        if (!isConnectionFailure(err)) throw err;
        if (deps.now() + retryIntervalMs > deadline) {
          throw new Error(
            `unmount unreachable after ${attempts} attempts over ${retryDeadlineMs}ms gatewayId=${gatewayId} revisionId=${target.revisionId} slug=${slug}: ${describeFailure(err)}`,
          );
        }
        deps.log(
          `[deprovision] unmount attempt ${attempts} unreachable for ${slug} on ${gatewayId}/${target.revisionId}: ${describeFailure(err)} — retrying in ${retryIntervalMs}ms`,
        );
        await deps.wait(retryIntervalMs);
      }
    }
  };
}
