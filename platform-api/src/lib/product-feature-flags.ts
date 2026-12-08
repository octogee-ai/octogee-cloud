import type { FeatureFlagProvider } from "./feature-policy.js";
import { productPolicyCallbackFromEnvironment } from "@octogee/core/product-policy-callback";

export const PRODUCT_FEATURE_FLAGS_REQUEST_TIMEOUT_MS = 6_000;

function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

export function productFeatureFlagsFromEnvironment(env: NodeJS.ProcessEnv): FeatureFlagProvider | undefined {
  const lookup = productPolicyCallbackFromEnvironment(env, {
    urlVariable: "PRODUCT_FEATURE_FLAGS_URL",
    description: "Product feature flags",
    timeoutMs: PRODUCT_FEATURE_FLAGS_REQUEST_TIMEOUT_MS,
  });
  if (!lookup) return undefined;

  return {
    async evaluate(subject, keys) {
      const response = await lookup({ subject, keys });
      const flags = isRecord(response) ? response.flags : undefined;
      if (!isRecord(flags) || Object.keys(flags).length !== keys.length ||
          !keys.every(key => Object.hasOwn(flags, key) && typeof flags[key] === "boolean")) {
        throw new Error("Product feature flag response does not match the requested keys");
      }
      return { isEnabled: (key) => flags[key] === true };
    },
  };
}
