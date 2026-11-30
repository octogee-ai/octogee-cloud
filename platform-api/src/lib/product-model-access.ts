import { readFile } from "node:fs/promises";
import type { ModelAccess } from "@octogee/shared/types/model-broker-usage";

export type ProductModelAccessReader = (uid: string) => Promise<ModelAccess>;

const DEFAULT_TOKEN_PATH = "/var/run/secrets/product-model-access/token";

export function productModelAccessFromEnvironment(
  env: NodeJS.ProcessEnv = process.env,
): ProductModelAccessReader | undefined {
  const endpoint = env.PRODUCT_MODEL_ACCESS_URL?.trim();
  if (!endpoint) return undefined;
  const url = new URL(endpoint);
  if (!["https:", "http:"].includes(url.protocol) || url.username || url.password || url.search || url.hash) {
    throw new Error("Invalid PRODUCT_MODEL_ACCESS_URL");
  }

  return async (uid) => {
    const tokenPath = env.PRODUCT_MODEL_ACCESS_TOKEN_PATH ?? DEFAULT_TOKEN_PATH;
    const token = (await readFile(tokenPath, "utf8")).trim();
    if (!token) throw new Error("Product model access token is unavailable");
    const response = await fetch(url, {
      method: "POST",
      headers: { authorization: `Bearer ${token}`, "content-type": "application/json" },
      body: JSON.stringify({ uid }),
      redirect: "error",
      signal: AbortSignal.timeout(3000),
    });
    if (response.status !== 200) throw new Error(`Product model access returned HTTP ${response.status}`);
    const payload = await response.json() as { modelAccess?: unknown } | null;
    const access = payload?.modelAccess;
    if (access !== "catalog" && access !== "house_only") {
      throw new Error("Invalid product model access response");
    }
    return access;
  };
}
