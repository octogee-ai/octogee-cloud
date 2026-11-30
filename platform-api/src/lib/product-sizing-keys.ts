import type { SizingKeyReader } from "@octogee/core/sizing-key";
import { productPolicyCallbackFromEnvironment } from "./product-policy-callback.js";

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
