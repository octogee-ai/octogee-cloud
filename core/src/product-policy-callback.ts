import type { SizingKeyReader } from "./sizing-key.js";
import { readFile } from "node:fs/promises";

const DEFAULT_TOKEN_PATH = "/var/run/secrets/product-model-access/token";

export function productPolicyCallbackFromEnvironment(
  env: NodeJS.ProcessEnv,
  options: { urlVariable: string; description: string; timeoutMs: number },
): ((body: object) => Promise<unknown>) | undefined {
  const endpoint = env[options.urlVariable]?.trim();
  if (!endpoint) return undefined;
  const url = new URL(endpoint);
  if (!["https:", "http:"].includes(url.protocol) || url.username || url.password || url.search || url.hash) {
    throw new Error(`Invalid ${options.urlVariable}`);
  }
  const tokenPath = env.PRODUCT_MODEL_ACCESS_TOKEN_PATH ?? DEFAULT_TOKEN_PATH;

  return async (body) => {
    const token = (await readFile(tokenPath, "utf8")).trim();
    if (!token) throw new Error(`${options.description} token is unavailable`);
    const response = await fetch(url, {
      method: "POST",
      headers: { authorization: `Bearer ${token}`, "content-type": "application/json" },
      body: JSON.stringify(body),
      redirect: "error",
      signal: AbortSignal.timeout(options.timeoutMs),
    });
    if (response.status !== 200) throw new Error(`${options.description} returned HTTP ${response.status}`);
    return response.json();
  };
}

const SIZING_PROFILE_NAME = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;

export function productSizingKeysFromEnvironment(env: NodeJS.ProcessEnv): SizingKeyReader | undefined {
  const lookup = productPolicyCallbackFromEnvironment(env, {
    urlVariable: "PRODUCT_SIZING_KEYS_URL",
    description: "Product sizing key",
    timeoutMs: 3_000,
  });
  if (!lookup) return undefined;

  return async (uid) => {
    const response = await lookup({ uid });
    if (response !== null && typeof response === "object" && Object.hasOwn(response, "sizingKey")) {
      const { sizingKey } = response as { sizingKey: unknown };
      if (sizingKey === null || (typeof sizingKey === "string" && SIZING_PROFILE_NAME.test(sizingKey))) return sizingKey;
    }
    throw new Error("Invalid product sizing key response");
  };
}
