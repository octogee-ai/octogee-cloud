import { existsSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { imagePlan as planSourceImage, PLATFORM_CONTEXT } from "../distribution/images.mjs";

export { IMAGE_BUILDS, NODE_BASE_DOCKERFILE, NODE_BASE_IMAGE, PLATFORM_CONTEXT, nodeBaseRef } from "../distribution/images.mjs";

export const PRODUCT_ROOT = "product";
export const productContext = (cwd = process.cwd()) => (existsSync(join(cwd, PRODUCT_ROOT)) ? { product: PRODUCT_ROOT } : {});

export function imagePlan(name, options, cwd = process.cwd()) {
  const plan = planSourceImage(name, options);
  if (plan.context === PLATFORM_CONTEXT) Object.assign(plan.contexts, productContext(cwd));
  return plan;
}

export const dockerfileUsesNodeBase = dockerfilePath =>
  existsSync(dockerfilePath) && /^ARG\s+NODE_BASE_IMAGE=octogee-node-base\b/m.test(readFileSync(dockerfilePath, "utf8"));
