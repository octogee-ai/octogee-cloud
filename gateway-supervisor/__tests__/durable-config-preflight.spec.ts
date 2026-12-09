import { generateKeyPairSync } from "node:crypto";
import * as fs from "node:fs/promises";
import * as os from "node:os";
import * as path from "node:path";
import type { Request, Response } from "express";
import { afterEach, describe, expect, it, vi } from "vitest";
import { SIGNATURE_HEADER } from "@octogee/shared/types/fleet-controller";
import { createDurableConfigPreflightHandler } from "../lib/fleet-http-migration/durable-config-preflight.js";
import type { MigrationHandlerDeps } from "../lib/fleet-http-migration/shared.js";
import { gatewayScopedJobId, signFleetHttpRequest } from "../lib/fleet-signature.js";

vi.mock("../lib/openclaw-installed-build.js", () => ({
  readInstalledOpenClawBuild: async () => "b".repeat(40),
  PLATFORM_OPENCLAW_BINARY: "/usr/local/bin/openclaw",
}));

const sharedPreflight = vi.hoisted(() => ({
  configPath: "",
  readBrokerAuthority: vi.fn(),
  validateConfig: vi.fn(),
}));

vi.mock("@octogee/core/config", async importOriginal => ({
  ...await importOriginal<typeof import("@octogee/core/config")>(),
  get OPENCLAW_CONFIG() { return sharedPreflight.configPath; },
}));

vi.mock("../lib/fleet-broker-client.js", async importOriginal => ({
  ...await importOriginal<typeof import("../lib/fleet-broker-client.js")>(),
  createFleetBrokerClient: () => ({ disklessConfigPreflight: sharedPreflight.readBrokerAuthority }),
}));

vi.mock("../lib/durable-config-projection.js", async importOriginal => ({
  ...await importOriginal<typeof import("../lib/durable-config-projection.js")>(),
  validatePrivateConfigCandidate: sharedPreflight.validateConfig,
}));

const { publicKey, privateKey } = generateKeyPairSync("ed25519", {
  publicKeyEncoding: { type: "spki", format: "pem" },
  privateKeyEncoding: { type: "pkcs8", format: "pem" },
});

function invoke(target: "builder-b" | "builder-c" | "shared-a", scoped: boolean, options?: {
  candidate?: { targetInstanceId: string; targetRelease: { openclawSourceSha: string } };
  targetHeld?: boolean;
  sharedTarget?: boolean;
  sharedSource?: { sourcePodUid: string; sourceOpenClawSourceSha: string; mounted: boolean };
}) {
  const readHeldSourceSnapshot = vi.fn();
  const shared = options?.sharedSource || options?.sharedTarget;
  const gatewayId = shared ? "shared-a" : "builder-b";
  const log = vi.fn();
  const removeImportedUserBySlug = vi.fn();
  const migrationId = "mig-preview-1";
  const rawBody = JSON.stringify({
    migrationId, gatewayId, uid: "uid-alice", slug: "alice",
    ...(options?.sharedSource
      ? { sharedSource: { sourcePodUid: options.sharedSource.sourcePodUid, sourceOpenClawSourceSha: options.sharedSource.sourceOpenClawSourceSha } }
      : { expectedSystemConfigCommit: "a".repeat(40), targetOpenClawSourceSha: "b".repeat(40) }),
    ...(options?.candidate ? { isolatedCandidate: options.candidate } : {}),
    ...(options?.sharedTarget ? { disklessShared: {
      fromGatewayId: "shared-source", claimStartedAt: 1,
      targetRelease: { release: 2, openclawSourceSha: "b".repeat(40), payloadHash: "c".repeat(64) },
    } } : {}),
  });
  const requestPath = `/durable-rebuild-preflight/${target}`;
  const signature = signFleetHttpRequest(privateKey, {
    method: "POST",
    path: requestPath,
    jobId: gatewayScopedJobId(scoped ? `durable-rebuild-preflight/${migrationId}` : migrationId, gatewayId),
    rawBody,
  });
  const req = {
    method: "POST",
    originalUrl: requestPath,
    path: requestPath,
    rawBody, params: { gatewayId: target },
    header: (name: string) => name === SIGNATURE_HEADER ? signature : undefined,
  } as unknown as Request;
  const result = { status: 200, body: undefined as unknown };
  const res = {
    status: (status: number) => { result.status = status; return res; },
    json: (body: unknown) => { result.body = body; return res; },
  } as Response;
  const handler = createDurableConfigPreflightHandler({
    publicKey, gatewayId, readHeldSourceSnapshot, log,
    getMountedUsers: () => options?.sharedSource?.mounted ? ["alice"] : [],
    adapter: { isIsolatedGateway: () => !shared, isConfiguredUser: () => true, removeImportedUserBySlug },
  } as unknown as MigrationHandlerDeps,
  options?.targetHeld ? {
    status: async () => ({ role: "normal", phase: "held", mode: "held", podUid: process.env.POD_UID } as never),
  } : undefined);
  return { result, log, readHeldSourceSnapshot, removeImportedUserBySlug, done: handler(req, res) };
}

describe("durable config native preflight", () => {
  let stateDir: string | undefined;
  afterEach(async () => {
    vi.unstubAllEnvs();
    if (stateDir) {
      await fs.rm(stateDir, { recursive: true, force: true });
      stateDir = undefined;
    }
  });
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

  it.each([
    ["source-pod", "b", true, 200],
    ["replacement-pod", "b", true, 409],
    ["source-pod", "c", true, 409],
    ["source-pod", "b", false, 409],
  ] as const)("attests source receipt support only for the exact mounted pod: %s %s %s", async (sourcePodUid, sha, mounted, status) => {
    vi.stubEnv("POD_UID", "source-pod");
    stateDir = await fs.mkdtemp(path.join(os.tmpdir(), "shared-source-preflight-"));
    vi.stubEnv("OPENCLAW_STATE_DIR", stateDir);
    const sourceOpenClawSourceSha = sha.repeat(40);
    const { result, done, removeImportedUserBySlug } = invoke("shared-a", true, { sharedSource: { sourcePodUid, sourceOpenClawSourceSha, mounted } });
    await done;
    expect(result.status).toBe(status);
    if (status === 200) expect(result.body).toEqual({ sourcePodUid, sourceOpenClawSourceSha, durableExclusionReceipts: true });
    expect(removeImportedUserBySlug).not.toHaveBeenCalled();
    expect(await fs.readdir(stateDir)).toEqual([]);
  });

  it("refuses an exact mounted source whose receipt path cannot store a receipt", async () => {
    vi.stubEnv("POD_UID", "source-pod");
    stateDir = await fs.mkdtemp(path.join(os.tmpdir(), "shared-source-preflight-"));
    vi.stubEnv("OPENCLAW_STATE_DIR", stateDir);
    await fs.writeFile(path.join(stateDir, ".shared-durable-unmounts"), "not a directory");
    const { result, done, removeImportedUserBySlug } = invoke("shared-a", true, { sharedSource: {
      sourcePodUid: "source-pod", sourceOpenClawSourceSha: "b".repeat(40), mounted: true,
    } });
    await done;
    expect(result.status).toBe(409);
    expect(removeImportedUserBySlug).not.toHaveBeenCalled();
  });

  async function prepareSharedTarget() {
    stateDir = await fs.mkdtemp(path.join(os.tmpdir(), "shared-target-preflight-"));
    vi.stubEnv("OPENCLAW_STATE_DIR", stateDir);
    sharedPreflight.configPath = path.join(stateDir, "openclaw.json");
    await fs.writeFile(sharedPreflight.configPath, JSON.stringify({ agents: { entries: {} } }));
    sharedPreflight.readBrokerAuthority.mockReset().mockResolvedValue({
      configRevision: "a".repeat(40), desired: {}, agentIds: ["octogee-alice-coach"],
    });
    sharedPreflight.validateConfig.mockReset().mockResolvedValue([]);
  }

  it("logs when config changes during Shared preflight without exposing config contents", async () => {
    await prepareSharedTarget();
    const privateValue = "private-config-sentinel";
    sharedPreflight.validateConfig.mockImplementationOnce(async () => {
      await fs.writeFile(sharedPreflight.configPath, JSON.stringify({ agents: { entries: {} }, internal: privateValue }));
      return [];
    });
    const { result, done, log } = invoke("shared-a", true, { sharedTarget: true });
    await done;
    expect(result).toEqual({ status: 409, body: { error: "durable_config_preflight_unavailable" } });
    expect(log).toHaveBeenCalledWith(expect.stringContaining("preflight failed"), expect.objectContaining({
      preflightReason: "target_config_changed", status: "failed",
    }));
    expect(JSON.stringify(log.mock.calls)).not.toContain(privateValue);
  });

  it.each([
    ["readBrokerAuthority", "broker_authority_unavailable"],
    ["validateConfig", "native_config_validation_failed"],
  ] as const)("logs a distinct reason when %s fails without exposing its error text", async (check, preflightReason) => {
    await prepareSharedTarget();
    const privateValue = "private-preflight-sentinel";
    sharedPreflight[check].mockRejectedValueOnce(new Error(privateValue));
    const { result, done, log } = invoke("shared-a", true, { sharedTarget: true });
    await done;
    expect(result).toEqual({ status: 409, body: { error: "durable_config_preflight_unavailable" } });
    expect(log).toHaveBeenCalledWith(expect.stringContaining("preflight failed"), expect.objectContaining({
      preflightReason, status: "failed",
    }));
    expect(JSON.stringify(log.mock.calls)).not.toContain(privateValue);
  });

  it("rejects a held candidate request addressed to a different VM instance", async () => {
    vi.stubEnv("POD_UID", "octogee-gateway-builder-b-vm-123");
    const { result, done, readHeldSourceSnapshot } = invoke("builder-b", true, { targetHeld: true, candidate: {
      targetInstanceId: "321", targetRelease: { openclawSourceSha: "b".repeat(40) },
    } });
    await done;
    expect(result.status).toBe(409);
    expect(readHeldSourceSnapshot).not.toHaveBeenCalled();
  });
});
