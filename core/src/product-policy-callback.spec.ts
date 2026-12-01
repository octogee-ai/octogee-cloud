import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { expect, it, vi } from "vitest";
import { productSizingKeysFromEnvironment } from "./product-policy-callback.js";

it("leaves the existing model-policy integration independent of sizing reads", () => {
  expect(productSizingKeysFromEnvironment({ PRODUCT_MODEL_ACCESS_URL: "http://product-api/internal/product/model-access" }))
    .toBeUndefined();
});

it("uses the authenticated optional sizing-key reader and rejects invalid Product output", async () => {
  const dir = await mkdtemp(join(tmpdir(), "product-sizing-keys-"));
  try {
    const tokenPath = join(dir, "token");
    await writeFile(tokenPath, "projected-token");
    const fetchProduct = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(Response.json({ sizingKey: "pro" }))
      .mockResolvedValueOnce(Response.json({ sizingKey: null }))
      .mockResolvedValueOnce(Response.json({ sizingKey: "../foreign" }))
      .mockResolvedValueOnce(Response.json({ sizingKey: "pro" }, { status: 503 }));
    vi.stubGlobal("fetch", fetchProduct);
    const url = "http://product-api/internal/product/model-access/sizing-key";
    const read = productSizingKeysFromEnvironment({
      PRODUCT_SIZING_KEYS_URL: url, PRODUCT_MODEL_ACCESS_TOKEN_PATH: tokenPath,
    })!;
    await expect(read("uid-active", 0)).resolves.toBe("pro");
    expect(fetchProduct).toHaveBeenCalledWith(new URL(url), expect.objectContaining({
      body: '{"uid":"uid-active"}', headers: { authorization: "Bearer projected-token", "content-type": "application/json" },
    }));
    await expect(read("uid-inactive", 0)).resolves.toBeNull();
    await expect(read("uid-malformed", 0)).rejects.toThrow("Invalid product sizing key response");
    await expect(read("uid-unavailable", 0)).rejects.toThrow("HTTP 503");
  } finally {
    vi.unstubAllGlobals();
    await rm(dir, { recursive: true, force: true });
  }
});
