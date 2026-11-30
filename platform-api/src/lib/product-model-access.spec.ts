import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { productModelAccessFromEnvironment, type RuntimeModelPolicy } from "./product-model-access.js";

const endpoint = "http://octogee-product-api:3002/internal/product/model-access";
const fetchProduct = vi.fn<typeof fetch>();
let directory: string;
let tokenPath: string;

beforeEach(async () => {
  directory = await mkdtemp(join(tmpdir(), "product-model-access-"));
  tokenPath = join(directory, "token");
  await writeFile(tokenPath, "original-token\n");
  fetchProduct.mockReset();
  vi.stubGlobal("fetch", fetchProduct);
});

afterEach(async () => {
  vi.unstubAllGlobals();
  await rm(directory, { recursive: true, force: true });
});

function client() {
  return productModelAccessFromEnvironment({
    PRODUCT_MODEL_ACCESS_URL: endpoint,
    PRODUCT_MODEL_ACCESS_TOKEN_PATH: tokenPath,
  })!;
}

describe("product model access lookup", () => {
  it("is optional for standalone Cloud", () => {
    expect(productModelAccessFromEnvironment({})).toBeUndefined();
  });

  it("reads the current projected token for each policy lookup", async () => {
    fetchProduct.mockResolvedValueOnce(Response.json({ modelAccess: "house_only" }));
    const resolve = client().readModelAccess;
    await expect(resolve("owner")).resolves.toBe("house_only");
    expect(fetchProduct).toHaveBeenLastCalledWith(new URL(endpoint), expect.objectContaining({
      method: "POST",
      redirect: "error",
      headers: { authorization: "Bearer original-token", "content-type": "application/json" },
      body: '{"uid":"owner"}',
    }));
    await writeFile(tokenPath, "rotated-token");
    fetchProduct.mockResolvedValueOnce(Response.json({ modelAccess: "catalog" }));
    await expect(resolve("owner")).resolves.toBe("catalog");
    expect(fetchProduct).toHaveBeenLastCalledWith(new URL(endpoint), expect.objectContaining({
      headers: { authorization: "Bearer rotated-token", "content-type": "application/json" },
    }));
  });

  it.each([403, 404, 503])("rejects an upstream HTTP %i", async (status) => {
    fetchProduct.mockResolvedValueOnce(Response.json({ modelAccess: "catalog" }, { status }));
    await expect(client().readModelAccess("owner")).rejects.toThrow(`HTTP ${status}`);
  });

  it.each([null, {}, { modelAccess: "anything" }])("rejects malformed allowance %j", async (body) => {
    fetchProduct.mockResolvedValueOnce(Response.json(body));
    await expect(client().readModelAccess("owner")).rejects.toThrow("Invalid product model access response");
  });

  it("does not call the endpoint without the projected token", async () => {
    await writeFile(tokenPath, "");
    await expect(client().readModelAccess("owner")).rejects.toThrow("token is unavailable");
    expect(fetchProduct).not.toHaveBeenCalled();
  });
});

const policy: RuntimeModelPolicy = {
  resolvedPolicy: { modelAccess: "house_only", spendWeekUsd: 10, spendWindowUsd: 2, toolAccess: false, houseFallback: true },
  contextTemplateKey: "free",
  contextFilePolicy: { templateKey: "free", removedFiles: ["BOOTSTRAP.md"] },
};

describe("runtime policy batches", () => {
  it("deduplicates owners and caps each upstream request at 100", async () => {
    const uids = Array.from({ length: 101 }, (_, index) => `owner-${index}`);
    fetchProduct.mockImplementation(async (_url, options) => {
      const body = JSON.parse(String(options?.body)) as { uids: string[] };
      expect(body.uids.length).toBeLessThanOrEqual(100);
      return Response.json({ policies: Object.fromEntries(body.uids.map(uid => [uid, policy])) });
    });
    const { readRuntimePolicies } = client();
    await expect(readRuntimePolicies([])).resolves.toEqual(new Map());
    const result = await readRuntimePolicies([...uids, uids[0]!]);
    expect(result.size).toBe(101);
    expect(result.get("owner-100")).toEqual(policy);
    expect(fetchProduct).toHaveBeenCalledTimes(2);
  });

  it.each([{}, { wrongOwner: policy }, { owner: policy, wrongOwner: policy }])("rejects a different owner set %j", async (policies) => {
    fetchProduct.mockResolvedValueOnce(Response.json({ policies }));
    await expect(client().readRuntimePolicies(["owner"])).rejects.toThrow("does not match the requested users");
  });

  it("admits an inactive marker only with the restrictive teardown policy", async () => {
    const inactive = {
      ...policy, inactive: true,
      resolvedPolicy: { ...policy.resolvedPolicy, spendWeekUsd: 0, spendWindowUsd: 0, houseFallback: false },
    };
    fetchProduct.mockResolvedValueOnce(Response.json({ policies: { owner: inactive } }));
    const { readRuntimePolicies } = client();
    await expect(readRuntimePolicies(["owner"])).resolves.toEqual(new Map([["owner", inactive]]));

    fetchProduct.mockResolvedValueOnce(Response.json({ policies: { owner: { ...policy, inactive: true } } }));
    await expect(readRuntimePolicies(["owner"])).rejects.toThrow("Invalid inactive product runtime model policy");
  });

  it.each([
    { ...policy, resolvedPolicy: { ...policy.resolvedPolicy, spendWindowUsd: -1 } },
    { ...policy, resolvedPolicy: { ...policy.resolvedPolicy, toolAccess: undefined } },
    { ...policy, contextTemplateKey: "../free" },
    { ...policy, contextFilePolicy: { ...policy.contextFilePolicy, removedFiles: ["../other-user"] } },
  ])("rejects malformed runtime policy %j", async (malformed) => {
    fetchProduct.mockResolvedValueOnce(Response.json({ policies: { owner: malformed } }));
    await expect(client().readRuntimePolicies(["owner"])).rejects.toThrow("Invalid product");
  });
});
