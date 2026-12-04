import { expect, it, vi } from "vitest";
import { centralGatewayReleasePayload } from "@octogee/core/artifact-registry";
import type { Operation } from "@octogee/shared/types/glm";
import { resolveSharedSourceRecovery } from "../lib/shared-source-runtime.js";

const manifest = {
  sourceSha: "c".repeat(40),
  manifestDigest: "sha256:" + "a".repeat(64),
  openclawVersion: "2026.12.1",
  repository: "registry.example/operator",
  surfaces: { gateway: {
    "octogee-gateway": "sha256:" + "b".repeat(64),
    "gateway-edge": "sha256:" + "c".repeat(64),
    "octogee-gateway-builder": "sha256:" + "d".repeat(64),
  }, platform: {} },
};
const payload = centralGatewayReleasePayload(manifest);
const recovery = {
  sourceSha: manifest.sourceSha, payload, postgresAgentStores: [],
  images: {
    gateway: `${payload.imageRepository}:${payload.imageTag}`,
    "gateway-edge": `${payload.gatewayEdgeImage!.imageRepository}:${payload.gatewayEdgeImage!.imageTag}`,
  },
};
const op: Operation = {
  id: "source-recovery", kind: "restart-gateway", status: "running",
  createdBy: "operator", createdAt: 1, startedAt: 2, completedAt: null, steps: [],
  input: { gatewayId: "shared-source", sourceRecovery: recovery },
};
const oldBootstrapSha = "1".repeat(40);

it("resolves recovery of the installed build without another registry read", async () => {
  const authority = { resolveManifest: vi.fn(async () => manifest) };
  await expect(resolveSharedSourceRecovery(op, manifest.sourceSha, payload, authority)).resolves.toEqual(recovery);
  expect(authority.resolveManifest).not.toHaveBeenCalled();
});

it("uses the immutable Gateway release manifest when the bootstrap image is older", async () => {
  const authority = { resolveManifest: vi.fn(async () => manifest) };
  await expect(resolveSharedSourceRecovery(op, oldBootstrapSha, payload, authority)).resolves.toEqual(recovery);
  expect(authority.resolveManifest).toHaveBeenCalledWith(manifest.sourceSha);
});

it("requires a registry authority for a release different from the installed build", async () => {
  await expect(resolveSharedSourceRecovery(op, oldBootstrapSha, payload)).rejects.toThrow("build identity");
});

it.each(["source", "digest"])("refuses a registry manifest with a different %s", async change => {
  const returned = structuredClone(manifest);
  if (change === "source") returned.sourceSha = oldBootstrapSha;
  else returned.surfaces.gateway["octogee-gateway"] = "sha256:" + "e".repeat(64);
  await expect(resolveSharedSourceRecovery(op, oldBootstrapSha, payload, { resolveManifest: async () => returned }))
    .rejects.toThrow("does not match the immutable Gateway release");
});
