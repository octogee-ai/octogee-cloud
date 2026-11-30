import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { productModelAccessFromEnvironment } from "./product-model-access.js";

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

function reader() {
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
    const resolve = reader();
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
    await expect(reader()("owner")).rejects.toThrow(`HTTP ${status}`);
  });

  it.each([null, {}, { modelAccess: "anything" }])("rejects malformed allowance %j", async (body) => {
    fetchProduct.mockResolvedValueOnce(Response.json(body));
    await expect(reader()("owner")).rejects.toThrow("Invalid product model access response");
  });

  it("does not call the endpoint without the projected token", async () => {
    await writeFile(tokenPath, "");
    await expect(reader()("owner")).rejects.toThrow("token is unavailable");
    expect(fetchProduct).not.toHaveBeenCalled();
  });
});
