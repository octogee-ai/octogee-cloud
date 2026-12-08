import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { FEATURE_FLAG_KEYS } from "@octogee/shared/types/feature-flags";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { featurePolicyFromEnvironment } from "./feature-policy.js";

const subject = { uid: "uid-alice", isAdmin: false, workspaceSlug: "alice", gatewayClass: "isolated", gatewayProfile: "builder" };
const endpoint = "http://product-api:3002/internal/feature-flags";
const fetchProduct = vi.fn<typeof fetch>();
let directory: string;
let tokenPath: string;

beforeEach(async () => {
  directory = await mkdtemp(join(tmpdir(), "product-feature-flags-"));
  tokenPath = join(directory, "token");
  await writeFile(tokenPath, "projected-token\n");
  fetchProduct.mockReset();
  vi.stubGlobal("fetch", fetchProduct);
});

afterEach(async () => {
  vi.unstubAllGlobals();
  await rm(directory, { recursive: true, force: true });
});

function policy() {
  return featurePolicyFromEnvironment({
    PRODUCT_FEATURE_FLAGS_URL: endpoint,
    PRODUCT_MODEL_ACCESS_TOKEN_PATH: tokenPath,
    ENABLED_FEATURE_FLAGS: "release-agent-import",
  });
}

describe("configured product feature flags", () => {
  it("uses an authenticated per-subject callback for snapshots and server gates", async () => {
    const flags = Object.fromEntries(FEATURE_FLAG_KEYS.map(key => [key, key === "release-agent-export"]));
    fetchProduct.mockResolvedValueOnce(Response.json({ flags }));
    const policyUnderTest = policy();
    const snapshot = await policyUnderTest.userVisibleDecisions(subject, "pwa-snapshot");
    expect(snapshot["release-agent-export"]).toEqual({ state: "enabled", value: true });
    expect(snapshot["release-agent-import"]).toEqual({ state: "disabled", value: false });
    expect(fetchProduct).toHaveBeenLastCalledWith(new URL(endpoint), expect.objectContaining({
      method: "POST",
      redirect: "error",
      headers: { authorization: "Bearer projected-token", "content-type": "application/json" },
      body: JSON.stringify({ subject, keys: FEATURE_FLAG_KEYS }),
    }));

    await writeFile(tokenPath, "rotated-token");
    const otherSubject = { uid: "uid-bo", isAdmin: false };
    fetchProduct.mockResolvedValueOnce(Response.json({ flags: { "release-agent-export": false } }));
    await expect(policyUnderTest.evaluate("release-agent-export", otherSubject, "agent-export"))
      .resolves.toEqual({ state: "disabled", value: false });
    expect(fetchProduct).toHaveBeenLastCalledWith(new URL(endpoint), expect.objectContaining({
      headers: { authorization: "Bearer rotated-token", "content-type": "application/json" },
      body: JSON.stringify({ subject: otherSubject, keys: ["release-agent-export"] }),
    }));
  });

  it("keeps the existing admin bypass out of the callback", async () => {
    await expect(policy().evaluate("release-voice-talk", { ...subject, isAdmin: true }, "voice"))
      .resolves.toEqual({ state: "enabled", value: true });
    expect(fetchProduct).not.toHaveBeenCalled();
  });

  it.each([
    Response.json({}, { status: 503 }),
    Response.json({ flags: {} }),
    Response.json({ flags: { "release-agent-import": "true" } }),
    Response.json({ flags: { "release-agent-import": true, "release-agent-export": true } }),
  ])("fails closed for an unavailable or invalid decision", async (response) => {
    fetchProduct.mockResolvedValueOnce(response);
    await expect(policy().evaluate("release-agent-import", subject, "agent-import"))
      .resolves.toEqual({ state: "unavailable", value: false, reason: "provider_error" });
  });

  it("keeps callback timeouts distinct from a disabled flag", async () => {
    fetchProduct.mockRejectedValueOnce(new DOMException("deadline", "TimeoutError"));
    await expect(policy().evaluate("release-agent-import", subject, "agent-import"))
      .resolves.toEqual({ state: "unavailable", value: false, reason: "timeout" });
  });
});
