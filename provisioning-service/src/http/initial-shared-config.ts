import type { Response } from "express";
import type { GitHost } from "../hosts/git-host.js";
import { HostError } from "../hosts/host-error.js";
import type { ProvisioningStore } from "../store/provisioning-store.js";
import { ApiError, sendError } from "./errors.js";

function provisioningScope(body: unknown): { slug: string; startedAt: number; gitCreatedAt: number } {
  const { slug, startedAt, gitCreatedAt } = (body ?? {}) as Record<string, unknown>;
  if (typeof slug !== "string" || typeof startedAt !== "number" || typeof gitCreatedAt !== "number" ||
      !Number.isSafeInteger(startedAt) || !Number.isSafeInteger(gitCreatedAt) || startedAt <= 0 || startedAt > gitCreatedAt) {
    throw new ApiError(400, "invalid-request", "Initial Shared config requires its original provisioning scope");
  }
  return { slug, startedAt, gitCreatedAt };
}

export async function serveInitialSharedConfig(
  deps: { store: Pick<ProvisioningStore, "get">; git?: GitHost },
  uid: string,
  body: unknown,
  signal: AbortSignal,
  response: Response,
): Promise<void> {
  const { slug, startedAt, gitCreatedAt } = provisioningScope(body);
  const provisioning = await deps.store.get(uid);
  if (!provisioning || provisioning.spec.slug !== slug || !provisioning.spec.git.systemConfigRepository ||
      provisioning.status.observedGeneration !== provisioning.generation ||
      provisioning.status.outputs.git?.owner !== slug || !provisioning.status.outputs.git.repositories["system-config"]) {
    throw new ApiError(404, "not-found", "No provisioned Shared system config repository for this owner");
  }
  if (!deps.git?.initializeSharedSystemConfig) throw new ApiError(503, "unavailable", "Initial Shared config is unavailable");
  try {
    const commit = await deps.git.initializeSharedSystemConfig({ owner: slug, startedAt, gitCreatedAt }, signal);
    response.json({ commit });
  } catch (error) {
    if (error instanceof HostError) {
      sendError(response, error.kind === "terminal" ? 409 : 502,
        error.kind === "terminal" ? "precondition-failed" : "unavailable", error.message);
      return;
    }
    throw error;
  }
}
