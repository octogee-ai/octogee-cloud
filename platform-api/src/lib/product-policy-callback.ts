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
