import { generateKeyPairSync } from "node:crypto";
import type { Request, Response } from "express";
import { describe, expect, it, vi } from "vitest";
import { SIGNATURE_HEADER } from "@octogee/shared/types/fleet-controller";
import { createDurableConfigPreflightHandler } from "../lib/fleet-http-migration/durable-config-preflight.js";
import type { MigrationHandlerDeps } from "../lib/fleet-http-migration/shared.js";
import { gatewayScopedJobId, signFleetRequest } from "../lib/fleet-signature.js";

const { publicKey, privateKey } = generateKeyPairSync("ed25519", {
  publicKeyEncoding: { type: "spki", format: "pem" },
  privateKeyEncoding: { type: "pkcs8", format: "pem" },
});

function invoke(target: "builder-b" | "builder-c", scoped: boolean) {
  const readHeldSourceSnapshot = vi.fn();
  const gatewayId = "builder-b";
  const migrationId = "mig-preview-1";
  const rawBody = JSON.stringify({
    migrationId, gatewayId, uid: "uid-alice", slug: "alice",
    expectedSystemConfigCommit: "a".repeat(40), targetOpenClawSourceSha: "b".repeat(40),
  });
  const signature = signFleetRequest(privateKey,
    gatewayScopedJobId(scoped ? `durable-rebuild-preflight/${migrationId}` : migrationId, gatewayId), rawBody);
  const req = {
    rawBody, params: { gatewayId: target },
    header: (name: string) => name === SIGNATURE_HEADER ? signature : undefined,
  } as unknown as Request;
  const result = { status: 200, body: undefined as unknown };
  const res = {
    status: (status: number) => { result.status = status; return res; },
    json: (body: unknown) => { result.body = body; return res; },
  } as Response;
  const handler = createDurableConfigPreflightHandler({
    publicKey, gatewayId, readHeldSourceSnapshot, log: () => {},
    adapter: { isIsolatedGateway: () => true, isConfiguredUser: () => true },
  } as unknown as MigrationHandlerDeps);
  return { result, readHeldSourceSnapshot, done: handler(req, res, () => {}) };
}

describe("durable config native preflight", () => {
  it("requires a phase-specific signature", async () => {
    const { result, done, readHeldSourceSnapshot } = invoke("builder-b", false);
    await done;
    expect(result.status).toBe(401);
    expect(readHeldSourceSnapshot).not.toHaveBeenCalled();
  });

  it("refuses a correctly signed request unless the isolated target is held", async () => {
    const { result, done, readHeldSourceSnapshot } = invoke("builder-b", true);
    await done;
    expect(result).toEqual({ status: 409, body: { error: "durable_config_preflight_unavailable" } });
    expect(readHeldSourceSnapshot).not.toHaveBeenCalled();
  });
});
